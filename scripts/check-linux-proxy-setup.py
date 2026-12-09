"""Low-port proxy setup on a daemon that already runs, on disposable Linux CI only.

proxy setup refuses isolated mode, so this uses a private HOME and grants the
capability to a freshly built executable. A daemon keeps its start-time
capabilities; the next listener start must replace it and restore listeners.
"""
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parent.parent
BIND_CAPABILITY = 1 << 10


def free_port():
    with socket.socket() as probe:
        probe.bind(('127.0.0.1', 0))
        return probe.getsockname()[1]


def daemons(data):
    found = []
    for entry in Path('/proc').iterdir():
        if not entry.name.isdigit():
            continue
        try:
            argv = (entry / 'cmdline').read_bytes().split(b'\0')
        except OSError:
            continue
        if b'__proxy-serve' in argv and str(data).encode() in argv:
            found.append(int(entry.name))
    return found


def capable(pid):
    for line in Path(f'/proc/{pid}/status').read_text().splitlines():
        if line.startswith('CapEff:'):
            return int(line.split()[1], 16) & BIND_CAPABILITY != 0
    raise RuntimeError('Process status has no effective capabilities')


def only_daemon(data):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        found = daemons(data)
        if len(found) == 1:
            return found[0]
        time.sleep(.1)
    raise RuntimeError(f'Expected one proxy daemon, found {daemons(data)}')


def main():
    if os.environ.get('DEVTOOLS_DISPOSABLE_HOST') != '1' or sys.platform != 'linux' or os.getuid() == 0:
        raise SystemExit('Run only as a non-root user on a disposable Linux host')
    start = int(Path('/proc/sys/net/ipv4/ip_unprivileged_port_start').read_text())
    if start <= 80:
        raise SystemExit('Port 80 needs no privilege on this host')
    subprocess.run(['sudo', '-n', 'true'], check=True, timeout=20)
    fixture = Path(tempfile.mkdtemp(prefix='devtools-proxy-setup-'))
    home = fixture / 'home'
    home.mkdir()
    data = home / '.local' / 'share' / 'devtools'
    binary = fixture / 'bin' / 'devtools'
    commit = subprocess.run(['git', 'rev-parse', 'HEAD'], cwd=ROOT, capture_output=True, text=True, check=True).stdout.strip()
    subprocess.run(['go', 'build', '-ldflags', f'-X main.version=0.0.0-ci -X main.commit={commit}', '-o', str(binary), './cmd/devtools'],
                   cwd=ROOT, check=True, timeout=300)
    env = {key: value for key, value in os.environ.items() if not key.startswith(('XDG_', 'DEVTOOLS_', 'CLAUDE'))}
    env.update(HOME=str(home), DEVTOOLS_FORMAT='json')

    def api(*args):
        result = subprocess.run([str(binary), *args], env=env, cwd=home, stdin=subprocess.DEVNULL,
                                capture_output=True, text=True, timeout=60)
        if result.returncode:
            try:
                error = json.loads(result.stderr or result.stdout)['error']
                detail = f"{error['code']}: {error['message']}"
            except (ValueError, KeyError, TypeError):
                detail = f'exit {result.returncode}'
            raise RuntimeError(f"devtools {' '.join(args)} failed ({detail})")
        return json.loads(result.stdout)

    try:
        port = free_port()
        api('proxy', 'configure', '--listener', 'default', '--http-address', f'127.0.0.1:{port}')
        api('proxy', 'start')
        before = only_daemon(data)
        if capable(before):
            raise RuntimeError('Daemon started with the bind capability before setup')

        api('proxy', 'setup')
        if api('proxy', 'setup', '--check')['data']['item']['enabled'] is not True:
            raise RuntimeError('Setup did not grant the executable capability')
        if daemons(data) != [before]:
            raise RuntimeError('Setup itself replaced the daemon')
        api('proxy', 'configure', '--listener', 'low', '--http-address', '127.0.0.1:80')

        api('proxy', 'start', '--listener', 'low')
        after = only_daemon(data)
        if after == before or not capable(after):
            raise RuntimeError('Listener start kept the daemon without the bind capability')
        default = api('proxy', 'status', '--listener', 'default')['data']['item']
        if default.get('running') is not True or default.get('port') != port:
            raise RuntimeError('Running listener was not restored on the replacement daemon')
        try:
            status = urllib.request.urlopen('http://127.0.0.1:80/', timeout=10).status
        except urllib.error.HTTPError as response:
            status = response.code
        print(f'Low-port listener answered HTTP {status} after daemon {before} became {after}.')
    finally:
        for pid in daemons(data):
            os.kill(pid, signal.SIGTERM)
        shutil.rmtree(fixture, ignore_errors=True)


if __name__ == '__main__':
    main()
