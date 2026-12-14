import json
import os
import threading
import time
import urllib.request
import xml.etree.ElementTree as xml
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


service = 'urn:schemas-upnp-org:service:WANIPConnection:1'
table = {}
events = []
queries = set()
reconnect = os.environ.get('RECONNECT') == '1'


class Gateway(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def respond(self, text, status=200):
        self.send_response(status)
        self.send_header('Content-Type', 'text/xml')
        self.end_headers()
        self.wfile.write(text.encode())

    def do_GET(self):
        if self.path == '/root.xml':
            self.respond(f'<root><device><serviceList><service><serviceType>{service}</serviceType>'
                         '<controlURL>/wan</controlURL></service></serviceList></device></root>')
        else:
            self.respond('upstream ok')

    def do_POST(self):
        assert self.path == '/wan'
        action = self.headers['SOAPAction'].strip('"').split('#')[1]
        request = xml.fromstring(self.rfile.read(int(self.headers['Content-Length'])))
        operation = request.find(f'.//{{{service}}}{action}')
        protocol = operation.findtext('NewProtocol')
        port = operation.findtext('NewExternalPort')
        mapping = (protocol, port)
        assert mapping in expected_mappings
        status = 200
        fields = ''
        if action == 'AddPortMapping':
            assert operation.findtext('NewInternalClient') == self.client_address[0]
            assert operation.findtext('NewInternalPort') == expected_mappings[mapping]
            assert operation.findtext('NewLeaseDuration') == '60'
            assert operation.findtext('NewPortMappingDescription') == 'traefik-upnp-lab'
            table[mapping] = ''.join(xml.tostring(child, encoding='unicode') for child in operation)
            events.append(('add', mapping))
        elif action == 'DeletePortMapping':
            del table[mapping]
            events.append(('delete', mapping))
        else:
            assert action == 'GetSpecificPortMappingEntry'
            queries.add(mapping)
            if mapping not in table:
                status = 500
            else:
                fields = table[mapping]
        result = f'<u:{action}Response xmlns:u="{service}">{fields}</u:{action}Response>'
        if status == 500:
            result = '<s:Fault><detail><UPnPError><errorCode>714</errorCode></UPnPError></detail></s:Fault>'
        self.respond(f'<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">'
                     f'<s:Body>{result}</s:Body></s:Envelope>', status)


def routes(count):
    routers = {f'site{index}': {'rule': f'PathPrefix(`/app{index}`)', 'service': 'app', 'entryPoints': ['web']}
               for index in range(count)}
    data = {'http': {'routers': routers, 'services': {'app': {'loadBalancer': {
        'servers': [{'url': 'http://127.0.0.1:9095'}]}}}}}
    if count:
        data['tcp'] = {'routers': {'stream': {'rule': 'HostSNI(`*`)', 'entryPoints': ['stream'], 'service': 'stream'}},
                       'services': {'stream': {'loadBalancer': {'servers': [{'address': '127.0.0.1:9095'}]}}}}
        data['udp'] = {'routers': {'game': {'entryPoints': ['game'], 'service': 'game'}},
                       'services': {'game': {'loadBalancer': {'servers': [{'address': '127.0.0.1:9999'}]}}}}
    else:
        del data['http']['routers']
    temporary = Path('/routes/config.tmp')
    temporary.write_text(json.dumps(data))
    temporary.replace('/routes/config.yml')


def wait_for(expected):
    for attempt in range(100):
        if set(table) == expected:
            return
        time.sleep(0.2)
    print('Mapping events', events)
    with urllib.request.urlopen('http://127.0.0.1:8080/api/rawdata', timeout=2) as response:
        print(response.read()[:2000])
    raise AssertionError(f'expected {expected}, got {table.keys()}')


expected_mappings = {('TCP', '8443'): '9080', ('TCP', '8444'): '9081', ('UDP', '8443'): '9090'}
routes(2)
server = HTTPServer(('10.203.197.2' if reconnect else '127.0.0.1', 9095), Gateway)
threading.Thread(target=server.serve_forever, daemon=True).start()
if reconnect:
    wait_for(set(expected_mappings))
    assert all('>10.203.197.3<' in record for record in table.values())
    print('READY first address mapped')
    for attempt in range(100):
        if set(table) == set(expected_mappings) and all('>10.203.197.4<' in record for record in table.values()):
            break
        time.sleep(0.2)
    assert set(table) == set(expected_mappings) and all('>10.203.197.4<' in record for record in table.values()), events
    assert all([action for action, key in events if key == mapping] == ['add', 'delete', 'add'] for mapping in expected_mappings)
    print('PASS migrated all three mappings after network reconnect')
    raise SystemExit(0)
if os.environ.get('PREVIEW') == '1':
    for attempt in range(100):
        if queries == set(expected_mappings):
            break
        time.sleep(0.2)
    time.sleep(2)
    assert queries == set(expected_mappings) and not events, (queries, events)
    print('PASS default preview made no writes')
    raise SystemExit(0)
wait_for(set(expected_mappings))
with urllib.request.urlopen('http://127.0.0.1:9080/app0', timeout=2) as response:
    assert response.read() == b'upstream ok'
print('PASS HTTP forwarding with File provider and TCP/UDP mapping')
routes(1)
time.sleep(3)
with urllib.request.urlopen('http://127.0.0.1:8080/api/rawdata', timeout=2) as response:
    current = json.load(response)['routers']
    assert 'site0@file' in current and 'site1@file' not in current
assert len(events) == 3, events
print('PASS shared entry point retained without duplicate writes')
table.clear()
wait_for(set(expected_mappings))
assert len(events) == 6, events
print('PASS gateway reset recovery')
time.sleep(33)
assert sorted(events[6:]) == [('add', key) for key in sorted(expected_mappings)], events
print('PASS finite lease renewed at half-life')
routes(0)
wait_for(set())
assert len(events) == 12, events
print('PASS last router removed', events)
