"""Installed presentation selection over real Unix PTYs and redirected streams."""
import errno
import fcntl
import json
import os
from pathlib import Path
import re
import select
import signal
import socket
import struct
import subprocess
import termios
import threading
import time
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from init_fixture import run as check_init, unix_terminal
from network_fixture import free_port


binary = str(Path.home() / '.local/bin/devtools')
subprocess.run(['sh', os.environ['DEVTOOLS_TEST_INSTALLER'], 'install',
                '--version', '0.0.0-test.1', '--source', os.environ['DEVTOOLS_TEST_RELEASES']],
               check=True, capture_output=True, timeout=30)
# This scenario deliberately removes the harness's JSON preference and inherited
# agent signals; all subsequent mutations stay inside its runner-owned home.
agents = ('AI_AGENT', 'CODEX_THREAD_ID', 'CODEX_CI', 'CLAUDECODE', 'CLAUDE_CODE',
          'CURSOR_AGENT', 'GEMINI_CLI', 'OPENCODE', 'OPENCODE_CLIENT')
environment = {k: v for k, v in os.environ.items() if k not in agents
               and k not in ('DEVTOOLS_FORMAT', 'NO_COLOR')}
environment.update(TERM='xterm-256color', PATH=str(Path(binary).parent) + os.pathsep + environment['PATH'])
assert check_init(binary, Path.home() / 'init-contract', environment, unix_terminal)['result'] == 'pass'
project = Path.home() / '프로젝트 공백'
project.mkdir()
(project / 'devtools.toml').write_text('''profile="presentation-fixture"
[commands.echo]
exec=["sh","-c","printf child-native"]
inject=false
[commands.echo-tail]
exec=["echo","last-command"]
''', encoding='utf-8')
ansi = re.compile(r'\x1b\[[0-9;]*m')
hide_cursor, show_cursor = '\x1b[?25l', '\x1b[?25h'


def call(*args, extra=None, tty_out=False, tty_err=False, width=80, interrupt_after=None):
    env = dict(environment, **(extra or {}))
    descriptors = []
    readers = {}
    streams = {}
    for name, terminal in [('stdout', tty_out), ('stderr', tty_err)]:
        if terminal:
            master, slave = os.openpty()
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 24, width, 0, 0))
            descriptors.extend([master, slave])
            readers[master] = name
            streams[name] = slave
        else:
            streams[name] = subprocess.PIPE
    process = subprocess.Popen([binary, *args], cwd=project, env=env,
                               stdin=subprocess.DEVNULL, **streams)
    for slave in streams.values():
        if isinstance(slave, int) and slave >= 0:
            os.close(slave)
            descriptors.remove(slave)
    for name in ('stdout', 'stderr'):
        stream = getattr(process, name)
        if stream is not None:
            readers[stream.fileno()] = name
    output = {'stdout': bytearray(), 'stderr': bytearray()}
    deadline = time.monotonic() + 15
    interrupt_at = time.monotonic() + interrupt_after if interrupt_after is not None else None
    try:
        while readers:
            assert time.monotonic() < deadline, 'presentation fixture timed out'
            if interrupt_at is not None and time.monotonic() >= interrupt_at:
                process.send_signal(signal.SIGINT)
                interrupt_at = None
            for fd in select.select(list(readers), [], [], .1)[0]:
                try:
                    part = os.read(fd, 65536)
                except OSError as error:
                    if error.errno != errno.EIO:
                        raise
                    part = b''
                if part:
                    output[readers[fd]].extend(part)
                else:
                    del readers[fd]
        code = process.wait(timeout=2)
        text, diagnostic = (output[name].decode('utf-8').replace('\r\n', '\n') for name in ('stdout', 'stderr'))
        if not tty_err and not text.startswith('{'):
            # Human output says what still runs after 250 ms, which a slow
            # machine reaches. JSON output never does, so it stays checked.
            diagnostic = re.sub(r'\ARunning devtools [a-z -]+\n', '', diagnostic)
        return code, text, diagnostic
    finally:
        if process.poll() is None:
            process.kill()
            process.wait()
        for fd in descriptors:
            os.close(fd)
        for stream in (process.stdout, process.stderr):
            if stream is not None:
                stream.close()


code, plain, error = call('version')
assert code == 0 and error == '' and json.loads(plain)['data']['protocol_version'] == 31
code, terminal, error = call('version', tty_out=True)
assert code == 0 and error == '' and not ansi.sub('', terminal).lstrip().startswith('{')
assert '0.0.0-test.1' in terminal and '\x1b[1m' in terminal
for name in agents:
    code, output, error = call('version', extra={name: '1'}, tty_out=True)
    assert code == 0 and error == '' and json.loads(output)['ok'], name
code, output, error = call('version', extra={'AI_AGENT': 'false', 'CI': 'true'}, tty_out=True)
assert code == 0 and not output.lstrip().startswith('{')
code, output, error = call('--format', 'text', 'version', extra={'DEVTOOLS_FORMAT': 'invalid', 'AI_AGENT': '1'})
assert code == 0 and '0.0.0-test.1' in output and '\x1b[' not in output
code, output, error = call('--format', 'auto', 'version', extra={'DEVTOOLS_FORMAT': 'json'}, tty_out=True)
assert code == 0 and not output.lstrip().startswith('{')
code, output, error = call('version', extra={'DEVTOOLS_FORMAT': 'json'}, tty_out=True)
assert code == 0 and json.loads(output)['ok']
code, output, error = call('--format=invalid', 'version', tty_out=True, tty_err=True)
assert code == 2 and not output and json.loads(error)['error']['code'] == 'invalid_argument'
code, output, error = call('no-such-command', tty_err=True)
assert code == 2 and not output and json.loads(error)['error']['details']['reason'] == 'unknown_command'
code, output, error = call('no-such-command', tty_out=True)
assert code == 2 and not output and 'Unknown command' in error and '\x1b[' not in error
for args in [('schema', 'version'), ('config', 'schema')]:
    code, output, error = call(*args, extra={'DEVTOOLS_FORMAT': 'text'}, tty_out=True)
    assert code == 0 and error == '' and json.loads(output)['ok']
code, output, error = call('--format', 'text', 'schema', 'version')
assert code == 2 and not output and json.loads(error)['error']['code'] == 'invalid_argument'
code, output, error = call('--format', 'json', '--help', tty_out=True)
assert code == 0 and 'Usage:' in output and error == ''
code, output, error = call('--format', 'text', 'completion', 'bash')
assert code == 0 and '_devtools()' in output and error == ''
code, output, error = call('--format', 'json', 'run', 'echo', '--format', 'text', '--output', 'raw')
assert code == 0 and output == 'child-native' and error == ''

for width in (40, 79, 80, 120):
    code, output, error = call('command', 'list', '--dir', str(project), tty_out=True, width=width)
    assert code == 0 and error == '' and 'echo' in output
    code, mono, error = call('command', 'list', '--dir', str(project), tty_out=True, width=width,
                             extra={'NO_COLOR': '1'})
    assert code == 0 and ansi.sub('', output) == ansi.sub('', mono)

code, output, error = call('--format', 'text', 'command', 'list', '--limit', '1', '--sort', 'name')
assert code == 0 and not error and 'Command ↑' in output, (code, output, error)
assert output.count('1 command on this page.') == 1 and 'Showing ' not in output, output
assert 'echo-tail' not in output, output
next_page = next(line for line in output.splitlines() if line.startswith('  devtools '))
next_result = subprocess.run(['sh', '-c', next_page], cwd=project.parent,
                             env=dict(environment, DEVTOOLS_FORMAT='text'),
                             text=True, capture_output=True, timeout=15)
assert next_result.returncode == 0 and 'echo-tail' in next_result.stdout, next_result
assert next_result.stdout.count('1 command on this page.') == 1 and 'Next' not in next_result.stdout, next_result

code, output, error = call('version', tty_out=True, extra={'TERM': 'dumb'})
assert code == 0 and '\x1b[' not in output and '0.0.0-test.1' in output

layout_project = Path.home() / 'layout example with a deliberately long directory name'
layout_project.mkdir()
layout_port = free_port()
(layout_project / 'devtools.toml').write_text(f'''profile="layout-fixture"
[ports.web]
port={layout_port}
strict=true
[commands.web]
exec=["sh","-c","printf child-native"]
serve=["web"]
[commands.web.bind]
HTTP_PORT={{port="web"}}
[commands.missing]
exec=["__missing_presentation_fixture_executable__"]
''')
directory = ('--dir', str(layout_project))
code, output, error = call('--format', 'text', 'command', 'env', 'web', *directory)
assert code == 0 and not error and 'Pending bindings' in output and 'HTTP_PORT' in output, (code, output, error)
assert '[0]' not in output and 'Env keys' not in output, output
code, output, error = call('--format', 'json', 'port', 'allocate', 'web', *directory)
assert code == 0 and not error, (code, output, error)
port = json.loads(output)['data']['item']['port']
code, output, error = call('--format', 'text', 'port', 'check', 'web', *directory)
assert code == 0 and not error and output.startswith(f'Port web ({port}): Free.'), (code, output, error)
with socket.socket() as listener:
    listener.bind(('127.0.0.1', port))
    listener.listen()
    code, output, error = call('--format', 'text', 'port', 'check', 'web', *directory)
    assert code == 0 and not error and output.startswith(f'Port web ({port}): In use.'), (code, output, error)
    assert 'TCP reachable  Yes' in output, output
code, output, error = call('--format', 'text', 'command', 'env', 'web', *directory)
assert code == 0 and not error and output.count('HTTP_PORT') == 1 and str(port) in output, (code, output, error)
code, output, error = call('--format', 'text', 'config', 'inspect', *directory, tty_out=True, width=40)
assert code == 0 and not error, (code, output, error)
plain = ansi.sub('', output)
assert '\n  ' + str(layout_project / 'devtools.toml') + '\n' in plain, plain
assert '\nDeclared configuration\n' in plain and '\n  commands\n    missing\n' in plain, plain
assert '\n    web\n' in plain and '[0]' not in plain, plain
code, output, error = call('--format', 'text', 'doctor', *directory)
assert code == 0 and not error, (code, output, error)
assert 0 < output.index('__missing_presentation_fixture_executable__') < output.index('1 other command is ready.'), output

code, output, error = call('--format', 'text', 'cleanup', 'maintain', '--dry-run')
assert code == 0 and not error and output.startswith('Preview: Retention maintenance.'), (code, output, error)
assert 'Artifacts examined' in output and 'dry_run' not in output, output
code, output, error = call('--format', 'text', 'profile', 'rename', 'layout-fixture', 'layout-renamed')
assert code == 0 and not error and output.startswith('The current profile name is "layout-renamed".') and 'layout-fixture' not in output, (code, output, error)
code, output, error = call('--format', 'json', 'profile', 'inspect', 'layout-renamed')
assert code == 0 and not error and json.loads(output)['data']['item']['profile'] == 'layout-renamed', (code, output, error)

# Hold a real storage lock while the installed CLI runs through its normal
# terminal observer. Progress must stop before the final diagnostic, including
# on SIGINT; machine output must remain exactly one JSON envelope.
progress_root = Path.home() / 'progress-contract'
progress_root.mkdir(mode=0o700)
(progress_root / 'data').mkdir(mode=0o700)
progress_args = ('doctor', '--storage', '--fix', '--isolated-root', str(progress_root))
code, output, error = call('--format', 'json', *progress_args)
assert code == 0 and not error and json.loads(output)['data']['ready']
with (progress_root / 'data/.maintenance/lock').open('r+b') as lock:
    fcntl.flock(lock, fcntl.LOCK_EX)
    for extra, tty, expected_feedback in [({}, True, True), ({'NO_COLOR': '1'}, True, True), ({'TERM': 'dumb'}, True, True),
                                            ({}, False, True), ({'AI_AGENT': '1'}, True, False)]:
        code, output, error = call('--format', 'text', *progress_args, '--timeout', '1250ms',
                                   extra=extra, tty_out=tty, tty_err=tty, width=110)
        assert code != 0 and not output, (code, output, error)
        assert ('Waiting for storage access' in error) == expected_feedback, error
        assert '\u00b7' not in error, error
        if tty and 'TERM' not in extra and 'AI_AGENT' not in extra:
            assert '\r\x1b[2K' in error and 'Error:' in error.rsplit('\r\x1b[2K', 1)[1], error
            assert re.findall(r'\r\x1b\[2K([\u2800-\u28ff])', ansi.sub('', error))[:1] == ['⠁'], error
            assert error.count(hide_cursor) == error.count(show_cursor) == 1, error
            assert error.index(hide_cursor) < error.index('Waiting for storage access') < error.index(show_cursor) < error.index('Error:'), error
            assert '(1s elapsed)' in error, error
        elif not tty or extra.get('TERM') == 'dumb':
            assert '\x1b' not in error and '\r' not in error, error
        else:
            assert hide_cursor not in error and show_cursor not in error, error
    code, output, error = call('--format', 'json', *progress_args, '--timeout', '700ms',
                               tty_out=True, tty_err=True)
    assert code != 0 and not output and not json.loads(error)['ok'] and '\x1b' not in error, error
    code, output, error = call('--format', 'text', *progress_args, '--timeout', '5s',
                               tty_out=True, tty_err=True, interrupt_after=.7)
    assert code == 130 and not output and 'Waiting for storage access' in error, (code, error)
    assert 'Error:' in error.rsplit('\r\x1b[2K', 1)[1], error
    assert error.count(hide_cursor) == error.count(show_cursor) == 1, error
    assert error.index(show_cursor) < error.index('Error:'), error

    # Ordinary collection commands use the same progress/lock observer and
    # cancellation path, even though they have no command-specific progress UI.
    code, output, error = call('--format', 'text', 'profile', 'list', '--isolated-root', str(progress_root),
                               tty_out=True, tty_err=True, interrupt_after=.7)
    assert code == 130 and not output and 'Waiting for storage access' in error, (code, error)
    assert 'Error:' in error.rsplit('\r\x1b[2K', 1)[1], error

# A current task store can time out solely on a writer's profile lock. Retain
# that profile, avoid claiming an upgrade is needed, and offer an executable
# read-only check scoped to the same isolated store.
code, output, error = call('--format', 'json', 'task', 'add', '--profile', 'progress-check',
                           '--title', 'private-task-sentinel', '--isolated-root', str(progress_root))
assert code == 0, (code, output, error)
task_locks = list((progress_root / 'data/tasks').glob('p1-*.json.lock'))
assert len(task_locks) == 1, task_locks
with task_locks[0].open('rb') as lock:
    # A writer first captures a shared read point. A shared holder lets
    # preparation finish, then blocks only exclusive publication.
    add = ('add', '--title', 'never-published')
    for command, stage, mode in [(('list',), 'read', fcntl.LOCK_EX),
                                 (add, 'read', fcntl.LOCK_EX),
                                 (add, 'write', fcntl.LOCK_SH)]:
        fcntl.flock(lock, mode)
        code, output, error = call('--format', 'text', '--isolated-root', str(progress_root),
                                   'task', *command, '--profile', 'progress-check',
                                   tty_out=True, tty_err=True, interrupt_after=.7)
        assert code == 130 and not output and f'profile {stage}' in error, (code, error)
        assert 'never-published' not in error and 'private-task-sentinel' not in error
        assert error.count(hide_cursor) == error.count(show_cursor) == 1, error
    fcntl.flock(lock, fcntl.LOCK_EX)
    code, output, error = call('--format', 'json', *progress_args, '--timeout', '700ms')
    result = json.loads(error)['error']
    report = result['details']['report']
    assert code == 3 and not output and result['code'] == 'deadline_exceeded', result
    assert report['effects'] == 'none' and not report['changed'] and not report['ready'], report
    blocked = next(item for item in report['items'] if item['domain'] == 'tasks')
    assert blocked['profile'] == 'progress-check' and blocked['reason'] == 'deadline_exceeded', blocked
    recovery = result['details']['remedies'][0]
    assert recovery['state'] == 'ready' and recovery['effect'] == 'read', recovery
    assert recovery['argv'][:3] == ['devtools', '--isolated-root', str(progress_root)], recovery
    assert '--check' in recovery['argv'] and '--fix' not in recovery['argv'], recovery
    code, output, error = call('--format', 'text', *progress_args, '--timeout', '700ms',
                               tty_out=True, tty_err=True)
    final_error = error.rsplit('\r\x1b[2K', 1)[1]
    assert code == 3 and not output and 'timed out' in final_error and 'progress-check' in final_error, error
    assert 'Storage upgrade required' not in error and 'private-task-sentinel' not in error, error
    recovery_lines = [line for line in final_error.splitlines()
                      if line.startswith('  devtools ') and 'doctor --storage --check' in line]
    assert recovery_lines, final_error
code, output, error = call('--format', 'json', '--isolated-root', str(progress_root),
                           'task', 'list', '--profile', 'progress-check')
assert code == 0 and not error and len(json.loads(output)['data']['items']) == 1
code, output, error = call('--format', 'json', *recovery['argv'][1:])
assert code == 0 and not error and json.loads(output)['data']['ready'], (code, output, error)
for line in recovery_lines:
    result = subprocess.run(['sh', '-c', line], cwd=project,
                            env=dict(environment, DEVTOOLS_FORMAT='json'),
                            text=True, capture_output=True, timeout=15)
    assert result.returncode == 0 and not result.stderr and json.loads(result.stdout)['data']['ready'], result

# A later corrupt profile must not erase an earlier verified result or label
# the uninspected remainder as current. Fix must leave this input untouched.
for profile in ('a-checked', 'b-broken', 'c-unchecked'):
    code, output, error = call('--format', 'json', '--isolated-root', str(progress_root),
                               'variable', 'set', 'DEMO', '--value', 'private-value-sentinel',
                               '--profile', profile)
    assert code == 0, (code, output, error)
profiles = progress_root / 'data/profiles'
identity = next(path for path in (profiles / '.identity').glob('*.json')
                if json.loads(path.read_bytes())['profile'] == 'b-broken')
broken = profiles / identity.name
original = broken.read_bytes()
corrupt = b'{"invalid":"private-value-sentinel"'
try:
    broken.write_bytes(corrupt)
    code, output, error = call('--format', 'json', *progress_args)
    report = json.loads(error)['error']['details']['report']
    values = [item for item in report['items'] if item['domain'] == 'values']
    assert code == 3 and not output and report['effects'] == 'none' and not report['changed'], report
    assert [(item['profile'], item['state']) for item in values] == [
        ('a-checked', 'current'), ('b-broken', 'blocked')], values
    code, output, error = call('--format', 'text', *progress_args, tty_out=True, tty_err=True)
    assert code == 3 and not output and 'b-broken' in error and 'Storage could not be verified' in error, error
    assert all(value not in error for value in ('private-value-sentinel', 'c-unchecked', 'a-checked')), error
    assert error.count('Directory') == 1 and '2 storage items are current.' in error, error
    assert broken.read_bytes() == corrupt, 'diagnosis rewrote unreadable fixture data'
finally:
    broken.write_bytes(original)
code, output, error = call('--format', 'json', *progress_args)
report = json.loads(output)['data']
assert code == 0 and not error and report['ready'] and report['effects'] == 'none', (code, output, error)
assert {item.get('profile') for item in report['items']} >= {'a-checked', 'b-broken', 'c-unchecked'}, report
code, output, error = call('--format', 'text', *progress_args)
assert code == 0 and 'Storage is current.' in output and '4 storage items are current.' in output and 'No changes.' in output, (code, output, error)
assert all(profile not in output for profile in ('a-checked', 'b-broken', 'c-unchecked')), output

# A foreground program owns both streams for its whole lifetime. Its exit status
# and output remain native even when it is quiet for longer than the UI delay.
code, output, error = call('--format', 'text', 'run', '--', 'sh', '-c',
                           'printf native-start; sleep .7; printf native-end; printf native-error >&2; exit 17',
                           tty_out=True, tty_err=True)
assert code == 17 and output == 'native-startnative-end' and error == 'native-error', (code, output, error)

# Keep real password prompts open past the progress delay. No redraw or feedback
# may appear between a prompt and its terminating newline, and input stays secret.
vault_root = Path.home() / 'progress-vault'
code, transcript = unix_terminal(
    [binary, '--format', 'text', 'vault', 'init', '--backend', 'passphrase', '--isolated-root', str(vault_root)],
    environment, project,
    [('Vault passphrase: ', 'progress-passphrase-canary\n'),
     ('Confirm vault passphrase: ', 'progress-passphrase-canary\n')], input_delay=.7)
assert code == 0 and 'progress-passphrase-canary' not in transcript, (code, transcript)
for prompt in ('Vault passphrase: ', 'Confirm vault passphrase: '):
    after_prompt = transcript.split(prompt, 1)[1].split('\n', 1)[0]
    assert after_prompt == '', (prompt, after_prompt)

# The Unix installer captures a child JSON result. Its parent still reports an
# honest overall update stage while the new executable waits for storage access.
code, output, error = call('--format', 'json', 'project', 'inspect', '--profile', 'presentation-fixture')
assert code == 0 and not error
data_root = Path(json.loads(output)['data']['paths']['data'])
code, output, error = call('--format', 'json', 'doctor', '--storage', '--fix')
assert code == 0 and not error
before_image = Path(binary).read_bytes()
with (data_root / '.maintenance/lock').open('r+b') as lock:
    fcntl.flock(lock, fcntl.LOCK_EX)
    release = threading.Timer(.9, lambda: fcntl.flock(lock, fcntl.LOCK_UN))
    release.start()
    try:
        code, output, error = call('--format', 'text', 'update', '--version', '0.0.0-test.1',
                                   '--source', os.environ['DEVTOOLS_TEST_RELEASES'], tty_out=True, tty_err=True)
    finally:
        release.join()
assert code == 0 and output and 'Updating the executable and preparing storage' in error, (code, output, error)
assert Path(binary).read_bytes() == before_image

# Execute the exact standalone Next line; the path requires shell literal quoting.
code, output, error = call('--format', 'text', 'doctor', 'not-declared', '--dir', str(project))
assert code == 0 and not error
lines = [line for line in output.splitlines() if line.startswith('  devtools ') and 'command list' in line]
assert lines, output
for line in lines:
    assert '\x1b' not in line and not line.lstrip().startswith(('$', '>'))
    result = subprocess.run(['sh', '-c', line], cwd=project, env=dict(environment, DEVTOOLS_FORMAT='json'),
                            text=True, capture_output=True, timeout=15)
    assert result.returncode == 0 and json.loads(result.stdout)['data']['items'][0]['name'] == 'echo'
print('Installed progress: locks/cancellation, secret prompts, quiet native child, captured installer wait, JSON/agent silence and copyable Next passed')
