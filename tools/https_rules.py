import argparse
import json
import subprocess
from pathlib import Path


def generate_rules(config, published):
    plugin = config['providers']['plugin']['upnp']
    client = plugin.get('clientIP', 'auto')
    rules = []
    external_ports = set()
    for name, entry in config['entryPoints'].items():
        if not name.lower().startswith('https'):
            continue
        address, _, protocol = entry['address'].partition('/')
        if protocol and protocol.lower() != 'tcp':
            continue
        port = int(address.rsplit(':', 1)[-1])
        bindings = published.get(f'{port}/tcp') or []
        hosts = {int(binding['HostPort']) for binding in bindings
                 if binding.get('HostIp', '') in ('', '0.0.0.0', client)}
        if len(hosts) != 1:
            raise ValueError(f'{name} requires one published IPv4 port for {port}/tcp')
        host = hosts.pop()
        if not 1 <= port <= 65535 or not 1 <= host <= 65535 or ':' in name:
            raise ValueError(f'Invalid mapping for {name}')
        if port in external_ports:
            raise ValueError(f'Duplicate external TCP port {port}')
        external_ports.add(port)
        rules.append(f'{name}:tcp:{port}:{host}')
    if not rules:
        raise ValueError('No HTTPS TCP entry points found')
    return rules


def main():
    import yaml

    parser = argparse.ArgumentParser(description='Print UPnP rules for HTTPS entry points')
    parser.add_argument('config', type=Path, help='Traefik static YAML configuration')
    parser.add_argument('--container', default='traefik')
    args = parser.parse_args()
    config = yaml.safe_load(args.config.read_text(encoding='utf-8'))
    output = subprocess.check_output([
        'docker', 'inspect', '--type', 'container', '--format',
        '{{json .NetworkSettings.Ports}}', args.container,
    ], text=True)
    try:
        rules = generate_rules(config, json.loads(output))
    except (KeyError, ValueError, TypeError) as error:
        parser.error(str(error))
    print(yaml.safe_dump({'rules': rules}, sort_keys=False), end='')


if __name__ == '__main__':
    main()
