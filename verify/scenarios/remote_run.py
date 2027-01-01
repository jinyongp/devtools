"""Commands on another computer through the installed CLI and a real SSH server.

Without DEVTOOLS_TEST_WINDOWS_HOST, the server is one of this operating system.
verify/wsl_remote.py sets it to the description of a server of Windows.
"""
import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import select
import shutil
import signal
import socket
import struct
import subprocess
import termios
import time

home = Path.home()
binary = home / '.local/bin/devtools'
subprocess.run(['sh', os.environ['DEVTOOLS_TEST_INSTALLER'], 'install', '--version', '0.0.0-test.1',
                '--source', os.environ['DEVTOOLS_TEST_RELEASES']], check=True, capture_output=True, timeout=30)

windows = json.loads(os.environ.get('DEVTOOLS_TEST_WINDOWS_HOST', 'null'))
project, host, ssh = (home / name for name in ('project', 'host', 'ssh'))
project.mkdir(mode=0o700)
if windows:
    # ssh already has the keys.
    host = Path(windows['home'])
    version = '0.0.0-test.1'
    cache = home / '.cache/devtools/remote' / version
    cache.mkdir(parents=True)
    for suffix in ('', '.sha256'):
        shutil.copy(Path(os.environ['DEVTOOLS_TEST_RELEASES']) / f'devtools_{version}_windows_amd64.zip{suffix}', cache)
else:
    host.mkdir(mode=0o700)
    ssh.mkdir(mode=0o700)
    for key in ('host', 'user'):
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', str(ssh / key)], check=True, timeout=30)
# The files with which the commands and this program wait for each other.
flags = host / 'remote-fixture'
flags.mkdir()
# The sessions get another home directory, and the wrapper keeps the settings of
# this user out.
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


server, address, port, user = None, '127.0.0.1', None, ''
if windows:
    address, port, user = windows['address'], windows['port'], '  User ' + windows['user']
else:
    server, port = serve()
(ssh / 'config').write_text(f'''Host builder-alias
  HostName {address}
  Port {port}
{user}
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
(ssh / 'known_hosts').write_text(f'[{address}]:{port} {(ssh / "host.pub").read_text()}')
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
    """Return the processes of the connections, on the side that is here."""
    if windows:
        return [int(pid) for pid in subprocess.run(['pgrep', '-x', 'ssh'], capture_output=True, text=True, timeout=10).stdout.split()]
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
    """Start a command that waits for the file "go" on the host."""
    for file in ('go', 'started'):
        (flags / file).unlink(missing_ok=True)
    process = subprocess.Popen([str(binary), 'run', name], cwd=project, env=there, stdin=subprocess.DEVNULL,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    wait_for((flags / 'started').exists, f'{name} did not start on the host')
    return process


def terminal(*args, when='', keys=b'', rows=33, columns=91):
    """Run devtools in a terminal, and press keys once some text is there."""
    screen, other = os.openpty()
    fcntl.ioctl(other, termios.TIOCSWINSZ, struct.pack('HHHH', rows, columns, 0, 0))
    process = subprocess.Popen([str(binary), *args], cwd=project, env=dict(there, TERM='xterm-256color', DEVTOOLS_FORMAT='text'),
                               stdin=other, stdout=other, stderr=other, start_new_session=True,
                               preexec_fn=lambda: fcntl.ioctl(0, termios.TIOCSCTTY, 0))
    os.close(other)
    shown, deadline = b'', time.monotonic() + 60
    while True:
        assert time.monotonic() < deadline, shown
        if not select.select([screen], [], [], 1)[0]:
            continue
        with contextlib.suppress(OSError):
            if text := os.read(screen, 1 << 16):
                shown += text
                if keys and when.encode() in shown:
                    os.write(screen, keys)
                    keys = b''
                continue
        break
    os.close(screen)
    return process.wait(timeout=30), shown.decode(errors='replace')


def check_windows():
    """Cover what is different on Windows."""
    for name, text in {'run.sh': b'#!/bin/sh\necho ran\n', 'ends': b'one\r\ntwo\n', 'sub/target': b'target\n'}.items():
        (project / name).parent.mkdir(exist_ok=True)
        (project / name).write_bytes(text)
    (project / 'run.sh').chmod(0o755)
    (project / 'again').symlink_to('link')
    (project / 'link').symlink_to('sub')
    git('add', 'run.sh', 'ends', 'sub', 'again', 'link')
    git('commit', '-qm', 'chore: add files')
    before = git('status', '--short')
    # Git cannot have a file of this name there. The branch is only here then.
    git('branch', 'aux')

    # Permissions, links and line ends are the same after a command that changes a script.
    result = run('run', 'script')
    assert result.returncode == 0 and result.stdout == 'target\nran\n' + before + '\n', (result.stdout, result.stderr)
    assert git('status', '--short').splitlines() == ['M run.sh', *before.splitlines()] and 'mode' not in git('diff', '--summary')
    assert (project / 'run.sh').stat().st_mode & 0o777 == 0o755 and (project / 'run.sh').read_bytes() == b'#!/bin/sh\necho ran\necho more\n'
    assert (project / 'ends').read_bytes() == b'one\r\ntwo\n' and os.readlink(project / 'link') == 'sub'
    assert git('rev-parse', 'aux') == git('rev-parse', 'main')
    git('checkout', '-q', 'run.sh')

    # A program that was made there arrives whole.
    result = run('run', 'program')
    made, source = (project / 'dist/tool.exe').read_bytes(), (Path(windows['system']) / 'where.exe').read_bytes()
    assert result.returncode == 0 and hashlib.sha256(made).digest() == hashlib.sha256(source).digest(), (result.stdout, result.stderr)

    # A program that follows the code page of its console writes UTF-8 for this side.
    result = run('run', 'text')
    assert result.returncode == 0 and result.stdout == '한글\n', (result.stdout, result.stderr)

    # Names that Windows does not tell apart or does not allow stop the run before it starts.
    for names in (['README', 'readme'], ['a:b'], ['aux']):
        for name in names:
            (project / name).write_text(name)
        error = api('run', 'place', error='remote_source_unsupported')
        assert error['details']['effects'] == 'none' and sorted(error['details']['facts']['remote_names']) == names, error
        for name in names:
            (project / name).unlink()

    # The terminal there is as large as the one here, and Ctrl-C reaches the command.
    code, shown = terminal('run', 'size')
    assert code == 0 and '33' in shown and '91' in shown, (code, shown)
    began = time.monotonic()
    code, shown = terminal('run', 'wait', when='TTL', keys=b'\x03')
    assert code == 130 and time.monotonic() - began < 30, (code, shown)
    assert api('remote', 'attach', error='remote_run_not_found')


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
exec = ["sh", "-c", "echo first; echo x >> ~/remote-fixture/count; touch ~/remote-fixture/started; while [ ! -e ~/remote-fixture/go ]; do sleep 0.05; done; echo there > version; echo last; exit 5"]

[commands.plain]
exec = ["sh", "-c", "touch ~/remote-fixture/started; while [ ! -e ~/remote-fixture/go ]; do sleep 0.05; done; echo there > version"]

[commands.outer]
exec = ["dvt", "run", "place"]

[commands.script]
exec = ["sh", "-c", "cat again/target; ./run.sh; git status --short; echo echo more >> run.sh"]

[commands.program]
exec = ["cmd", "/c", "mkdir dist & copy /b %SystemRoot%\\\\System32\\\\where.exe dist\\\\tool.exe"]
outputs = ["dist"]

[commands.text]
exec = ["cmd", "/c", "echo 한글"]

[commands.size]
exec = ["cmd", "/c", "mode con"]

[commands.wait]
exec = ["ping", "-n", "60", "127.0.0.1"]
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
    for name in ('place', 'outer'):
        # A "dvt run" in the command gets its values from here, too.
        result = run('run', name)
        assert result.returncode == 0 and result.stdout.splitlines() == [windows['shown'] if windows else str(host), 'hello', '?? source'], (name, result.stdout, result.stderr)
    assert [path.name for path in (host / '.local/share').iterdir()] == ['devtools-remote']

    # Files, outputs, commits and tags come back, and so does the exit code.
    result = run('run', 'release')
    assert result.returncode == 7, (result.stdout, result.stderr)
    assert (project / 'dist/result').read_text() == 'not committed\n' and (project / 'version').read_text() == '2\n'
    assert git('log', '-1', '--format=%s %D') == 'release HEAD -> main, tag: v2' and git('status', '--short') == '?? source'

    # A broken connection neither ends the command nor starts it again.
    process = start('slow')
    break_connections()
    (flags / 'go').touch()
    output, errors = process.communicate(timeout=60)
    assert process.returncode == 5 and output == 'first\nlast\n', (process.returncode, output, errors)
    assert (flags / 'count').read_text() == 'x\n' and (project / 'version').read_text() == 'there\n'
    git('checkout', '-q', 'version')

    # The result of a command waits for a devtools that was killed here.
    process = start('slow')
    process.kill()
    process.communicate(timeout=30)
    (flags / 'go').touch()
    result = run('remote', 'attach')
    assert result.returncode == 5 and result.stdout == 'first\nlast\n', (result.returncode, result.stdout, result.stderr)
    assert (flags / 'count').read_text() == 'x\nx\n' and (project / 'version').read_text() == 'there\n'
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
    (flags / 'go').touch()
    output, errors = process.communicate(timeout=60)
    error = json.loads(errors)['error']
    assert process.returncode == 3 and error['code'] == 'remote_changes_kept' and error['details']['effects'] == 'partial', error
    kept, = error['details']['facts']['remote_kept']
    assert kept['name'] == 'version' and Path(kept['saved']).read_text() == 'there\n', kept
    assert (project / 'version').read_text() == 'here\n'

    if windows:
        (project / 'version').write_text('2\n')
        check_windows()

    # A host that cannot be reached is not used.
    off = dict(env, BUILDER_HOST='off-alias')
    result = run('run', 'place', env=off)
    assert result.returncode == 0 and result.stdout.splitlines()[0] == str(home), (result.stdout, result.stderr)
    assert api('run', '--on', 'builder', 'place', error='remote_unreachable', env=off)['details']['effects'] == 'none'
finally:
    break_connections()
    if server:
        server.kill()
        server.wait()
    # The sockets of the connections are outside the home directory.
    data = hashlib.sha256(f'{os.getuid()}\0{home}/.local/share/devtools/remote'.encode()).hexdigest()
    shutil.rmtree(f'/tmp/devtools-{data[:12]}', ignore_errors=True)
print('remote run: installed CLI, real SSH server, lost connection, attach, stop and changes on both sides passed')
