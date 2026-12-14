import unittest

from tools.https_rules import generate_rules


class HttpsRulesTest(unittest.TestCase):
    def setUp(self):
        self.config = {
            'providers': {'plugin': {'upnp': {'clientIP': '192.168.1.20'}}},
            'entryPoints': {
                'http80': {'address': ':80'},
                'https443': {'address': ':443'},
                'https3000': {'address': ':3000/tcp'},
                'https7023': {'address': ':7023'},
                'httpsUDP': {'address': ':443/udp'},
                'traefik': {'address': ':8080'},
            },
        }
        self.ports = {
            '443/tcp': [{'HostIp': '192.168.1.20', 'HostPort': '9443'}],
            '3000/tcp': [{'HostIp': '0.0.0.0', 'HostPort': '3000'},
                         {'HostIp': '::', 'HostPort': '3000'}],
            '7023/tcp': [{'HostIp': '', 'HostPort': '7023'}],
        }

    def test_all_https_ports_including_inactive_entries(self):
        self.assertEqual(generate_rules(self.config, self.ports), [
            'https443:tcp:443:9443', 'https3000:tcp:3000:3000', 'https7023:tcp:7023:7023',
        ])

    def test_missing_or_ambiguous_bindings_abort_generation(self):
        for bindings in (None, [], [{'HostIp': '127.0.0.1', 'HostPort': '443'}],
                         [{'HostPort': '443'}, {'HostPort': '9443'}]):
            with self.subTest(bindings=bindings):
                self.ports['443/tcp'] = bindings
                with self.assertRaisesRegex(ValueError, 'https443'):
                    generate_rules(self.config, self.ports)

    def test_duplicate_external_port(self):
        self.config['entryPoints']['httpsOther'] = {'address': ':3000'}
        with self.assertRaisesRegex(ValueError, 'Duplicate external'):
            generate_rules(self.config, self.ports)
