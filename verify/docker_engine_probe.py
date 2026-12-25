"""Probe Docker engine boundaries that the planned Docker mode depends on.

Runs only owned, labeled containers and removes them afterwards. Checks the
socket group handoff, read-only directory bind updates after an atomic host
replace, loopback port publishing, and whether a container that holds the
socket can bind parts of its own checkout into other containers. Observes
whether port 443 can be published. Writes a JSON evidence file.
"""
import argparse
import json
import os
import platform
import subprocess
import sys
import tempfile
import time
import urllib.request
import uuid
from pathlib import Path

PYTHON_IMAGE = 'python:3.13-alpine'
CLI_IMAGE = 'docker:29-cli'


class Probe:
    def __init__(self, docker, label):
        self.docker = docker
        self.label = label

    def run(self, *args, timeout=120, check=False):
        result = subprocess.run([self.docker, *args], capture_output=True, text=True, timeout=timeout)
        if check and result.returncode != 0:
            raise RuntimeError(f'{args[0]} failed ({result.returncode}): {result.stderr.strip()[-600:]}')
        return result

    def container(self, *args):
        name = f'dvt-probe-{uuid.uuid4().hex[:12]}'
        result = self.run('run', '-d', '--name', name, '--label', self.label, *args, check=True)
        return result.stdout.strip()

    def once(self, *args, timeout=120):
        return self.run('run', '--rm', '--label', self.label, *args, timeout=timeout)

    def cleanup(self):
        listed = self.run('ps', '-aq', '--filter', f'label={self.label}')
        ids = listed.stdout.split()
        if ids:
            self.run('rm', '-f', '-v', *ids)
        left = self.run('ps', '-aq', '--filter', f'label={self.label}').stdout.split()
        return {'removed': len(ids), 'remaining': len(left)}


def engine_facts(probe):
    info = json.loads(probe.run('info', '--format', '{{json .}}', check=True).stdout)
    compose = probe.run('compose', 'version', '--short')
    return {
        'server_version': info.get('ServerVersion'),
        'operating_system': info.get('OperatingSystem'),
        'kernel_version': info.get('KernelVersion'),
        'architecture': info.get('Architecture'),
        'name': info.get('Name'),
        'compose_version': compose.stdout.strip() if compose.returncode == 0 else None,
        'client_os': platform.system(),
    }


def socket_group(probe, socket):
    mount = f'type=bind,source={socket},target=/var/run/docker.sock'
    stat = probe.once('--mount', mount, PYTHON_IMAGE, 'stat', '-c', '%u %g %a', '/var/run/docker.sock')
    if stat.returncode != 0:
        return {'status': 'fail', 'reason': 'socket_not_mountable', 'stderr': stat.stderr.strip()[-600:]}
    uid, gid, mode = stat.stdout.split()
    command = ['-e', 'DOCKER_HOST=unix:///var/run/docker.sock', '--user', '1000:1000', '--mount', mount]
    version = ['version', '--format', '{{.Server.Version}}']
    granted = probe.once(*command, '--group-add', gid, CLI_IMAGE, 'docker', *version)
    without = probe.once(*command, CLI_IMAGE, 'docker', *version)
    return {
        'status': 'pass' if granted.returncode == 0 else 'fail',
        'socket_owner': {'uid': uid, 'gid': gid, 'mode': mode},
        'uid_1000_with_socket_gid': {'exit': granted.returncode, 'server': granted.stdout.strip(),
                                     'stderr': granted.stderr.strip()[-300:]},
        'uid_1000_without_group': {'exit': without.returncode, 'stderr': without.stderr.strip()[-300:]},
    }


def write_exact(path, text):
    # Bytes keep LF on Windows hosts, so the container reads the expected text.
    path.write_bytes(text.encode('utf-8'))


def replace_atomically(path, text):
    temporary = path.with_name(f'.{path.name}.{uuid.uuid4().hex}')
    write_exact(temporary, text)
    os.replace(temporary, path)


def read_until(probe, container, path, expected, seconds):
    start = time.monotonic()
    seen = None
    while time.monotonic() - start < seconds:
        seen = probe.run('exec', container, 'cat', path).stdout
        if seen == expected:
            return True, round((time.monotonic() - start) * 1000), seen
        time.sleep(0.2)
    return False, None, seen


def bind_updates(probe, root):
    workspace = root / 'workspace'
    workspace.mkdir()
    config = workspace / 'devtools.toml'
    write_exact(config, 'revision = 1\n')
    single = root / 'single.toml'
    write_exact(single, 'revision = 1\n')
    container = probe.container(
        '--mount', f'type=bind,source={workspace},target=/workspace,readonly',
        '--mount', f'type=bind,source={single},target=/single/single.toml,readonly',
        PYTHON_IMAGE, 'sleep', '600')
    initial = probe.run('exec', container, 'cat', '/workspace/devtools.toml').stdout
    replace_atomically(config, 'revision = 2\n')
    dir_seen, dir_ms, dir_last = read_until(probe, container, '/workspace/devtools.toml', 'revision = 2\n', 15)
    write_exact(workspace / 'added.txt', 'added\n')
    new_seen, new_ms, _ = read_until(probe, container, '/workspace/added.txt', 'added\n', 15)
    replace_atomically(single, 'revision = 2\n')
    file_seen, file_ms, file_last = read_until(probe, container, '/single/single.toml', 'revision = 2\n', 5)
    write_denied = probe.run('exec', container, 'sh', '-c', 'echo x > /workspace/devtools.toml')
    return {
        'status': 'pass' if initial == 'revision = 1\n' and dir_seen and new_seen and write_denied.returncode != 0 else 'fail',
        'directory_atomic_replace': {'seen': dir_seen, 'latency_ms': dir_ms, 'last_read': dir_last},
        'directory_new_file': {'seen': new_seen, 'latency_ms': new_ms},
        'container_write_denied': write_denied.returncode != 0,
        'single_file_atomic_replace_observation': {'seen': file_seen, 'latency_ms': file_ms, 'last_read': file_last},
    }


def loopback_publish(probe):
    container = probe.container('-p', '127.0.0.1::8000', PYTHON_IMAGE, 'python', '-m', 'http.server', '8000')
    published = probe.run('port', container, '8000/tcp', check=True).stdout.split()
    address = published[0] if published else ''
    host, _, port = address.rpartition(':')
    start = time.monotonic()
    error = None
    while time.monotonic() - start < 30:
        try:
            with urllib.request.urlopen(f'http://127.0.0.1:{port}/', timeout=3) as response:
                return {'status': 'pass' if response.status == 200 and host == '127.0.0.1' else 'fail',
                        'published': published, 'http_status': response.status,
                        'latency_ms': round((time.monotonic() - start) * 1000)}
        except OSError as caught:
            error = str(caught)
            time.sleep(0.5)
    return {'status': 'fail', 'published': published, 'error': error}


def host_path_discovery(probe, root, socket):
    """Whether a container that holds the socket can bind parts of its own
    checkout into others, knowing only what the engine says about itself."""
    workspace = root / 'project'
    (workspace / 'data').mkdir(parents=True)
    write_exact(workspace / 'data' / 'seed.txt', 'seed\n')
    # Compose creates the control service, so the source has the form Compose
    # sends on this host.
    key, _, value = probe.label.partition('=')
    write_exact(workspace / 'compose.yaml', json.dumps({
        'name': f'dvt-probe-{uuid.uuid4().hex[:12]}',
        'services': {'control': {
            'image': CLI_IMAGE, 'command': ['sleep', '600'], 'network_mode': 'none', 'labels': {key: value},
            'environment': {'DOCKER_HOST': 'unix:///var/run/docker.sock'},
            'volumes': [
                {'type': 'bind', 'source': '.', 'target': '/workspace', 'read_only': True, 'bind': {'create_host_path': False}},
                {'type': 'bind', 'source': socket, 'target': '/var/run/docker.sock'}]}}}))
    compose = ['compose', '-f', str(workspace / 'compose.yaml')]
    probe.run(*compose, 'up', '-d', check=True)
    control = probe.run(*compose, 'ps', '-q', 'control', check=True).stdout.strip()

    def inside(*args):
        return probe.run('exec', control, 'docker', *args)

    seen = json.loads(inside('inspect', control).stdout)[0]
    candidates = {
        'host_config': [m['Source'] for m in seen['HostConfig'].get('Mounts') or [] if m['Target'] == '/workspace']
        + [b.rsplit(':/workspace', 1)[0] for b in seen['HostConfig'].get('Binds') or [] if ':/workspace' in b],
        'mounts': [m['Source'] for m in seen['Mounts'] if m['Destination'] == '/workspace'],
    }
    observed = {}
    for form, sources in candidates.items():
        for source in sources[:1]:
            separator = '\\' if '\\' in source else '/'
            data = source.rstrip('/\\') + separator + 'data'
            name = f'{form}.txt'
            script = f'cat /data/seed.txt && echo {form} > /data/{name} && chown 70:70 /data/{name} && stat -c %u:%g /data/{name}'
            ran = inside('run', '--rm', '--label', probe.label, '--mount', f'type=bind,source={data},target=/data',
                         PYTHON_IMAGE, 'sh', '-c', script)
            written = workspace / 'data' / name
            observed[form] = {
                'source': source, 'exit': ran.returncode, 'stdout': ran.stdout, 'stderr': ran.stderr.strip()[-400:],
                'reached_the_host': written.exists() and written.read_text(encoding='utf-8').strip() == form}
    worked = [form for form, item in observed.items() if item['exit'] == 0 and item['reached_the_host']]
    return {'status': 'pass' if worked else 'fail', 'usable': worked, 'observed': observed}


def https_port_observation(probe):
    """Whether port 443 can be published. Observed only: it may be taken."""
    observed = {}
    for address in ('127.0.0.1', '0.0.0.0'):
        name = f'dvt-probe-{uuid.uuid4().hex[:12]}'
        ran = probe.run('run', '-d', '--name', name, '--label', probe.label, '-p', f'{address}:443:8000',
                        PYTHON_IMAGE, 'python', '-m', 'http.server', '8000')
        item = {'exit': ran.returncode, 'stderr': ran.stderr.strip()[-400:], 'http_status': None}
        for _ in range(20 if ran.returncode == 0 else 0):
            try:
                with urllib.request.urlopen('http://127.0.0.1:443/', timeout=3) as response:
                    item['http_status'] = response.status
                    break
            except OSError as caught:
                item['error'] = str(caught)
                time.sleep(0.5)
        probe.run('rm', '-f', '-v', name)
        observed[address] = item
    return {'status': 'pass', 'observed': observed}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--docker', default='docker', help='Docker CLI executable')
    parser.add_argument('--socket', default='/var/run/docker.sock',
                        help='Engine socket path as the daemon sees it, mounted into probe containers')
    parser.add_argument('--evidence', type=Path, required=True)
    args = parser.parse_args()
    label = f'dev.devtools.docker-probe={uuid.uuid4().hex}'
    probe = Probe(args.docker, label)
    report = {'result': 'fail', 'label': label, 'checks': {}}
    try:
        report['engine'] = engine_facts(probe)
        for image in (PYTHON_IMAGE, CLI_IMAGE):
            probe.run('pull', '-q', image, timeout=600, check=True)
        with tempfile.TemporaryDirectory(prefix='dvt-probe-', dir=os.environ.get('RUNNER_TEMP')) as directory:
            checks = {'socket_group': lambda: socket_group(probe, args.socket),
                      'bind_updates': lambda: bind_updates(probe, Path(directory).resolve()),
                      'loopback_publish': lambda: loopback_publish(probe),
                      'host_path_discovery': lambda: host_path_discovery(probe, Path(directory).resolve(), args.socket),
                      'https_port': lambda: https_port_observation(probe)}
            for name, check in checks.items():
                try:
                    report['checks'][name] = check()
                except Exception as caught:
                    report['checks'][name] = {'status': 'error', 'error': str(caught)[-600:]}
            report['cleanup'] = probe.cleanup()
        passed = all(item.get('status') == 'pass' for item in report['checks'].values())
        report['result'] = 'pass' if passed and report['cleanup']['remaining'] == 0 else 'fail'
    except Exception as caught:
        report['error'] = str(caught)[-600:]
        try:
            report['cleanup'] = probe.cleanup()
        except Exception as cleanup_error:
            report['cleanup_error'] = str(cleanup_error)[-300:]
    args.evidence.parent.mkdir(parents=True, exist_ok=True)
    args.evidence.write_text(json.dumps(report, indent=2) + '\n', encoding='utf-8')
    print(json.dumps(report, indent=2))
    return 0 if report['result'] == 'pass' else 1


if __name__ == '__main__':
    sys.exit(main())
