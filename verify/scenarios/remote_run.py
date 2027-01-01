"""Commands on another computer through the installed CLI and a real SSH server."""
import contextlib
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import time

home = Path.home()
binary = home / '.local/bin/devtools'
subprocess.run(['sh', os.environ['DEVTOOLS_TEST_INSTALLER'], 'install', '--version', '0.0.0-test.1',
                '--source', os.environ['DEVTOOLS_TEST_RELEASES']], check=True, capture_output=True, timeout=30)

project, host, ssh = (home / name for name in ('project', 'host', 'ssh'))
for directory in (project, host, ssh):
    directory.mkdir(mode=0o700)

# The server is the one of this operating system. Its sessions get another home
# directory, and the wrapper keeps the settings of this user out.
for key in ('host', 'user'):
    subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', str(ssh / key)], check=True, timeout=30)
(ssh / 'sshd_config').write_text(f'''ListenAddress 127.0.0.1
HostKey {ssh}/host
AuthorizedKeysFile {ssh}/user.pub
PidFile none
UsePAM no
StrictModes no
PasswordAuthentication no
SetEnv HOME={host}
''')


def free_port():
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        return listener.getsockname()[1]


def serve():
    for _ in range(5):
        port = free_port()
        server = subprocess.Popen(['/usr/sbin/sshd', '-D', '-e', '-f', str(ssh / 'sshd_config'), '-p', str(port)],
                                  stderr=(ssh / 'log').open('a'), start_new_session=True)
        for _ in range(100):
            with contextlib.suppress(OSError), socket.create_connection(('127.0.0.1', port), timeout=1):
                return server, port
            time.sleep(.02)
        server.kill()
        server.wait()
    raise AssertionError((ssh / 'log').read_text())


server, port = serve()
(ssh / 'config').write_text(f'''Host builder-alias
  HostName 127.0.0.1
  Port {port}
Host off-alias
  HostName 127.0.0.1
  Port {free_port()}
Host *
  IdentityFile {ssh}/user
  IdentitiesOnly yes
  IdentityAgent none
  UserKnownHostsFile {ssh}/known_hosts
  GlobalKnownHostsFile none
''')
(ssh / 'known_hosts').write_text(f'[127.0.0.1]:{port} {(ssh / "host.pub").read_text()}')
real = subprocess.check_output(['sh', '-c', 'command -v ssh'], text=True).strip()
(ssh / 'bin').mkdir()
(ssh / 'bin/ssh').write_text(f'#!/bin/sh\nexec {real} -F {ssh}/config "$@"\n')
(ssh / 'bin/ssh').chmod(0o755)
env = dict(os.environ, PATH=f'{ssh}/bin:{os.environ["PATH"]}')
env.pop('BUILDER_HOST', None)
there = dict(env, BUILDER_HOST='builder-alias')


def run(*args, env=there, timeout=60):
    return subprocess.run([str(binary), *args], cwd=project, env=env, stdin=subprocess.DEVNULL,
                          text=True, capture_output=True, timeout=timeout)


def api(*args, error=None, env=there):
    result = run(*args, env=env)
    assert (result.returncode != 0) == bool(error), (args, result.returncode, result.stdout, result.stderr)
    envelope = json.loads(result.stderr if error else result.stdout)
    if error:
        assert envelope['error']['code'] == error, envelope['error']
        return envelope['error']
    return envelope['data']


def git(*args):
    return subprocess.check_output(['git', *args], cwd=project, env=env, text=True, timeout=30).strip()


def wait_for(condition, message):
    deadline = time.monotonic() + 30
    while not condition():
        assert time.monotonic() < deadline, message
        time.sleep(.02)


def sessions():
    """Return the processes of the connections to the server."""
    listed = subprocess.check_output(['ps', '-axww', '-o', 'pid=,ppid=,comm='], text=True, timeout=10)
    children = {}
    for line in listed.splitlines():
        pid, parent, name = line.split(None, 2)
        if os.path.basename(name).startswith('sshd'):
            children.setdefault(int(parent), []).append(int(pid))
    found, next_ones = [], children.get(server.pid, [])
    while next_ones:
        found += next_ones
        next_ones = [child for pid in next_ones for child in children.get(pid, [])]
    return found


def break_connections():
    for pid in sessions():
        with contextlib.suppress(ProcessLookupError):
            os.kill(pid, signal.SIGKILL)


def start(name):
    """Start a command that waits for the file "go" in the home directory of the host."""
    for file in ('go', 'started'):
        (host / file).unlink(missing_ok=True)
    process = subprocess.Popen([str(binary), 'run', name], cwd=project, env=there, stdin=subprocess.DEVNULL,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    wait_for((host / 'started').exists, f'{name} did not start on the host')
    return process


(project / 'devtools.toml').write_text('''profile = "remote-fixture"

[remote]
run_on = ["builder", "local"]

[remote.hosts.builder]
host_env = "BUILDER_HOST"

[commands.place]
exec = ["sh", "-c", "echo $HOME; echo $GREETING; git status --short"]
inject = true

[commands.release]
exec = ["sh", "-c", "mkdir -p dist; cp source dist/result; echo 2 > version; git commit -qm release version; git tag v2; exit 7"]
outputs = ["dist"]

[commands.slow]
exec = ["sh", "-c", "echo first; echo x >> ~/count; touch ~/started; while [ ! -e ~/go ]; do sleep 0.05; done; echo there > version; echo last; exit 5"]

[commands.plain]
exec = ["sh", "-c", "touch ~/started; while [ ! -e ~/go ]; do sleep 0.05; done; echo there > version"]
''')
for name, text in {'source': 'not committed', 'version': '1', '.gitignore': 'dist/\n'}.items():
    (project / name).write_text(text + '\n')
git('init', '-q', '-b', 'main')
git('config', 'user.name', 'Fixture')
git('config', 'user.email', 'fixture@example.com')
git('add', 'devtools.toml', 'version', '.gitignore')
git('commit', '-qm', 'chore: start')

try:
    # Nothing changes for those who did not set the variable.
    assert api('remote', 'check', env=env)['items'] == [{'name': 'builder', 'host_env': 'BUILDER_HOST', 'state': 'not_set'}]
    api('var', 'set', 'GREETING', '--value', 'hello')
    result = run('run', 'place', env=env)
    assert result.returncode == 0 and result.stdout.splitlines()[:2] == [str(home), 'hello'], (result.stdout, result.stderr)
    assert api('run', '--on', 'builder', 'place', error='remote_host_missing', env=env)['details']['effects'] == 'none'

    # The host gets the devtools of this computer and the folder as it is.
    item, = api('remote', 'check')['items']
    assert item['state'] == 'ready' and item['git'], item
    result = run('run', 'place')
    assert result.returncode == 0 and result.stdout.splitlines() == [str(host), 'hello', '?? source'], (result.stdout, result.stderr)
    assert [path.name for path in (host / '.local/share').iterdir()] == ['devtools-remote']

    # Files, outputs, commits and tags come back, and so does the exit code.
    result = run('run', 'release')
    assert result.returncode == 7, (result.stdout, result.stderr)
    assert (project / 'dist/result').read_text() == 'not committed\n' and (project / 'version').read_text() == '2\n'
    assert git('log', '-1', '--format=%s %D') == 'release HEAD -> main, tag: v2' and git('status', '--short') == '?? source'

    # A broken connection neither ends the command nor starts it again.
    process = start('slow')
    break_connections()
    (host / 'go').touch()
    output, errors = process.communicate(timeout=60)
    assert process.returncode == 5 and output == 'first\nlast\n', (process.returncode, output, errors)
    assert (host / 'count').read_text() == 'x\n' and (project / 'version').read_text() == 'there\n'
    git('checkout', '-q', 'version')

    # The result of a command waits for a devtools that was killed here.
    process = start('slow')
    process.kill()
    process.communicate(timeout=30)
    (host / 'go').touch()
    result = run('remote', 'attach')
    assert result.returncode == 5 and result.stdout == 'first\nlast\n', (result.returncode, result.stdout, result.stderr)
    assert (host / 'count').read_text() == 'x\nx\n' and (project / 'version').read_text() == 'there\n'
    assert api('remote', 'attach', error='remote_run_not_found')
    git('checkout', '-q', 'version')

    # A stopped command leaves no result.
    process = start('slow')
    process.kill()
    process.communicate(timeout=30)
    stopped = api('remote', 'stop')
    assert stopped['changed'] and stopped['item']['command'] == 'slow' and stopped['item']['host'] == 'builder', stopped
    assert api('remote', 'stop', error='remote_run_not_found')

    # What changed on both sides stays here. The other version is next to it.
    process = start('plain')
    (project / 'version').write_text('here\n')
    (host / 'go').touch()
    output, errors = process.communicate(timeout=60)
    error = json.loads(errors)['error']
    assert process.returncode == 3 and error['code'] == 'remote_changes_kept' and error['details']['effects'] == 'partial', error
    kept, = error['details']['facts']['remote_kept']
    assert kept['name'] == 'version' and Path(kept['saved']).read_text() == 'there\n', kept
    assert (project / 'version').read_text() == 'here\n'

    # A host that cannot be reached is not used.
    off = dict(env, BUILDER_HOST='off-alias')
    result = run('run', 'place', env=off)
    assert result.returncode == 0 and result.stdout.splitlines()[0] == str(home), (result.stdout, result.stderr)
    assert api('run', '--on', 'builder', 'place', error='remote_unreachable', env=off)['details']['effects'] == 'none'
finally:
    break_connections()
    server.kill()
    server.wait()
print('remote run: installed CLI, real SSH server, lost connection, attach, stop and changes on both sides passed')
