"""The Linux CLI in a disposable WSL2 distribution runs commands on this Windows computer over SSH."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import time
import urllib.request
import uuid

# Canonical's published 24.04 initial WSL image, as in wsl_vault.py.
IMAGE = 'https://cloud-images.ubuntu.com/wsl/releases/24.04/current/ubuntu-noble-wsl-amd64-24.04lts.rootfs.tar.gz'
CHECKSUM = '2a790896740b14d637dbdc583cce1ba081ac53b9e9cdb46dc09a2f73abbd9934'
REPOSITORY = Path(__file__).resolve().parents[1]
SYSTEM = Path(os.environ.get('SystemRoot', 'C:/Windows')) / 'System32'


def execute(*words, timeout=120):
    result = subprocess.run([str(word) for word in words], capture_output=True, timeout=timeout)
    output, errors = (stream.replace(b'\0', b'').decode('utf-8-sig', errors='replace').strip() for stream in (result.stdout, result.stderr))
    if result.returncode:
        raise RuntimeError(f'{words[0]} ended with {result.returncode}\n{output}\n{errors}')
    return output


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--releases', type=Path, required=True, help='packages 0.0.0-test.1 for Linux and Windows x64')
    args = parser.parse_args()
    if os.name != 'nt' or os.environ.get('DEVTOOLS_DISPOSABLE_HOST') != '1':
        parser.error('Requires an explicitly disposable Windows host')
    name = 'devtools-remote-' + uuid.uuid4().hex
    temporary = Path(tempfile.mkdtemp(prefix='devtools-wsl-remote-'))
    server, log = None, temporary / 'sshd.log'

    def linux(*words, user='root', timeout=120):
        return execute('wsl.exe', '--distribution', name, '--user', user, '--exec', *words, timeout=timeout)

    def path(value):
        return linux('/usr/bin/wslpath', '-u', Path(value).resolve())

    try:
        image = temporary / 'ubuntu.rootfs.tar.gz'
        with urllib.request.urlopen(IMAGE, timeout=120) as source, image.open('wb') as output:
            shutil.copyfileobj(source, output, 1 << 20)
        if hashlib.sha256(image.read_bytes()).hexdigest() != CHECKSUM:
            raise RuntimeError('Canonical WSL rootfs checksum mismatch')
        execute('wsl.exe', '--import', name, temporary / 'instance', image, '--version', '2')
        linux('/usr/sbin/useradd', '--create-home', '--shell', '/bin/bash', 'dvtfixture')
        linux('/bin/sh', '-c', 'command -v git && command -v ssh || { apt-get update -q && apt-get install -qy git openssh-client; }', timeout=300)

        for key in ('host', 'user'):
            execute(SYSTEM / 'OpenSSH/ssh-keygen.exe', '-q', '-t', 'ed25519', '-N', '', '-f', temporary / key)
        with socket.socket() as listener:
            listener.bind(('0.0.0.0', 0))
            port = listener.getsockname()[1]
        directory = temporary.as_posix()
        (temporary / 'sshd_config').write_text(f'HostKey {directory}/host\nAuthorizedKeysFile {directory}/user.pub\nPidFile none\nStrictModes no\nPasswordAuthentication no\n')
        execute('netsh', 'advfirewall', 'firewall', 'add', 'rule', f'name={name}', 'dir=in', 'action=allow', 'protocol=TCP', f'localport={port}')
        with log.open('w') as errors:
            server = subprocess.Popen([str(SYSTEM / 'OpenSSH/sshd.exe'), '-D', '-e', '-f', str(temporary / 'sshd_config'), '-p', str(port)], stderr=errors)
        # What the installer of Git for Windows suggests.
        execute('git', 'config', '--global', 'core.autocrlf', 'true')

        home, user = '/home/dvtfixture', 'dvtfixture'
        address = linux('/usr/sbin/ip', 'route', 'show', 'default').split()[2]
        profile = Path(os.environ['USERPROFILE'])
        linux('/usr/bin/install', '-d', '-m', '700', '-o', user, '-g', user, f'{home}/ssh', f'{home}/releases', f'{home}/scenario')
        copies = [(temporary / key, 'ssh') for key in ('host.pub', 'user')] + [(file, 'releases') for file in args.releases.iterdir() if file.is_file()] + \
            [(REPOSITORY / file, 'scenario') for file in ('scripts/install.sh', 'verify/scenarios/remote_run.py')]
        for source, target in copies:
            linux('/usr/bin/install', '-m', '600', '-o', user, '-g', user, path(source), f'{home}/{target}/')
        other = {'address': address, 'port': port, 'user': os.environ['USERNAME'], 'home': path(profile), 'system': path(SYSTEM),
                 'shown': '/' + profile.drive[0].lower() + profile.as_posix()[2:]}
        for deadline in range(50):
            try:
                socket.create_connection(('127.0.0.1', port), timeout=1).close()
                break
            except OSError:
                time.sleep(.1)
        print(linux('/usr/bin/env', f'HOME={home}', 'PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin', 'DEVTOOLS_FORMAT=json',
                    'GIT_CONFIG_GLOBAL=/dev/null', 'GIT_CONFIG_NOSYSTEM=1', f'DEVTOOLS_TEST_RELEASES={home}/releases',
                    f'DEVTOOLS_TEST_INSTALLER={home}/scenario/install.sh', f'DEVTOOLS_TEST_WINDOWS_HOST={json.dumps(other)}',
                    '/bin/sh', '-c', 'cd && exec /usr/bin/python3 -B scenario/remote_run.py', user=user, timeout=600), flush=True)
    except BaseException:
        if log.exists():
            print(log.read_text(errors='replace')[-10000:], flush=True)
        raise
    finally:
        if server:
            server.kill()
            server.wait()
        # Everything here belongs to this run, whose name is unique.
        subprocess.run(['netsh', 'advfirewall', 'firewall', 'delete', 'rule', f'name={name}'], capture_output=True, timeout=60)
        subprocess.run(['wsl.exe', '--unregister', name], capture_output=True, timeout=120)
        shutil.rmtree(temporary, ignore_errors=True)


if __name__ == '__main__':
    main()
