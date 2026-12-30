"""Installed pull, push, status and unlink with a local fake infisical command.

A person links the first environment on a real pseudo-terminal; everything else
runs without one. No provider account or network is used.
"""
import json
import os
from pathlib import Path
import sys

# pty imports the standard tty module, not the scenario of the same name.
here = Path(__file__).resolve().parent
sys.path = [entry for entry in sys.path if Path(entry or '.').resolve() != here]

import pty
import select
import signal
import subprocess
import time

home = Path.home()
binary = home / '.local/bin/devtools'
subprocess.run(['sh', os.environ['DEVTOOLS_TEST_INSTALLER'], 'install', '--version', '0.0.0-test.1',
                '--source', os.environ['DEVTOOLS_TEST_RELEASES']], capture_output=True, check=True, timeout=30)
project = home / 'demo'
project.mkdir()
(project / 'devtools.toml').write_text(
    'profile = "demo"\n[commands.show]\nexec = ["sh", "-c", "test \\"$TOKEN\\" = \\"$EXPECTED\\""]\ninject = true\nvars = ["PUBLIC_URL"]\n')
state_file = home / 'provider.json'
provider = home / 'provider-bin/infisical'
provider.parent.mkdir()
provider.write_text(r'''#!/usr/bin/env python3
"""Keeps projects and shared values in a file and answers like infisical 0.46.4."""
import fcntl, json, os, sys
argv = sys.argv[1:]
if argv == ['--version']:
    print('infisical version 0.46.4')
    sys.exit()
path = os.environ['FAKE_INFISICAL']
alone = open(path + '.lock', 'w')  # devtools reads in parallel
fcntl.flock(alone, fcntl.LOCK_EX)
with open(path) as file:
    state = json.load(file)
state['argv'].append(argv)
assert 'INFISICAL_TOKEN' not in os.environ and 'DEVTOOLS_TASK_CONTEXT' not in os.environ


def finish(code=0, out=None, notice=None):
    with open(path, 'w') as file:
        json.dump(state, file)
    if out is not None:
        print(json.dumps(out))
    if notice is not None:
        print(notice if isinstance(notice, str) else json.dumps(notice), file=sys.stderr)
    sys.exit(code)


def option(name):
    return argv[argv.index(name) + 1]


def refuse(code):
    finish(1, notice={'error': {'code': code, 'message': 'refused', 'next': []}})


if argv[:2] == ['login', 'status']:
    if not state['signed_in']:
        refuse('auth_required')
    finish(out={'sessions': [{'status': 'authenticated', 'domain': 'https://app.infisical.com'}]})
if argv[0] == 'login':
    answer = input('Fake browser sign-in, answer yes: ')
    state['signed_in'] = answer == 'yes'
    finish(0 if state['signed_in'] else 1)
if not state['signed_in']:
    refuse('auth_required')
if argv[1:3] == ['projects', 'get']:
    finish(out=state['projects'])
if argv[1:3] == ['projects', 'create']:
    name = option('--name')
    created = {'id': 'id-' + name, 'name': name, 'slug': name + '-x1', 'environments': [{'slug': 'dev'}, {'slug': 'prod'}]}
    state['projects'].append(created)
    finish(out=created)
assert argv[1] == 'secrets', argv
values = state['values'].setdefault(option('--projectId') + '/' + option('--env'), {})
action = argv[2]
if action == 'export':
    finish(out=[{'key': key, 'value': value, 'type': 'shared'} for key, value in values.items()])
assert '--type=shared' in argv
if action == 'delete':
    for key in argv[argv.index('--yes') + 1:argv.index('--type=shared')]:
        del values[key]
    finish(out=[])
if state.get('accept') == 0:  # as Infisical Cloud answers above its limit
    del state['accept']
    finish(1, notice='error: unable to retrieve secrets [status-code=429] [message="Rate limit exceeded. Please try again in 1 seconds"]')
if 'accept' in state:
    state['accept'] -= 1
given = dict(item.split('=@', 1) for item in argv if '=@' in item)
if action == 'create' and set(given) & set(values):
    refuse('secret_exists')
if action == 'update' and set(given) - set(values):
    refuse('secret_not_found')
for key, source in given.items():
    values[key] = open(source).read()
finish(out=[{'secretKey': key, 'secretValue': values[key]} for key in given])
''')
provider.chmod(0o700)
SECRET, NEWER, PASSWORD = 'synthetic-sync-value', 'synthetic-sync-newer', 'synthetic-sync-passphrase'
state_file.write_text(json.dumps({
    'signed_in': False, 'argv': [], 'values': {'id-shop/dev': {'TOKEN': SECRET, 'PUBLIC_URL': 'http://shop.localhost'}},
    'projects': [{'id': 'id-docs', 'name': 'docs', 'slug': 'docs-a1', 'environments': [{'slug': 'dev'}]},
                 {'id': 'id-shop', 'name': 'shop', 'slug': 'shop-b2', 'environments': [{'slug': 'dev'}, {'slug': 'prod'}]}]}))
env = dict(os.environ, PATH=f"{provider.parent}:{os.environ['PATH']}", FAKE_INFISICAL=str(state_file),
           INFISICAL_TOKEN='synthetic-token', TERM='xterm')
root = ['--isolated-root', str(home / 'state')]


def remote(place=None):
    state = json.loads(state_file.read_text())
    return state if place is None else state['values'].get(place, {})


def edit_remote(place, **values):
    state = remote()
    state['values'][place].update(values)
    state_file.write_text(json.dumps(state))


def private(text):
    assert SECRET not in text and NEWER not in text and PASSWORD not in text, 'a value was shown'
    return text


def api(*args, input=None, code=0, error=None):
    place = [] if args[0] == '--isolated-root' else root  # suggested commands name it themselves
    result = subprocess.run([str(binary), '--format', 'json', *place, *args], cwd=project, env=env, input=input,
                            text=True, capture_output=True, timeout=40)
    private(result.stdout + result.stderr)
    assert result.returncode == code, (args, result.returncode, result.stdout, result.stderr)
    if code:
        failure = json.loads(result.stderr)['error']
        assert failure['code'] == error, failure
        return failure
    return json.loads(result.stdout)['data']


def person(*args, answers=(), code=0):
    """Runs one command on its own terminal and answers its questions."""
    pid, master = pty.fork()
    if pid == 0:
        os.chdir(project)
        personal = {key: value for key, value in env.items() if key not in (
            'AI_AGENT', 'CODEX_THREAD_ID', 'CODEX_CI', 'CLAUDECODE', 'CLAUDE_CODE', 'CURSOR_AGENT', 'GEMINI_CLI',
            'OPENCODE', 'OPENCODE_CLIENT', 'CI', 'DEVTOOLS_FORMAT')}
        os.execve(binary, [str(binary), *root, *args], personal)
    shown, seen, waiting, deadline = b'', 0, list(answers), time.monotonic() + 40
    try:
        while True:
            assert time.monotonic() < deadline, (args, waiting, shown)
            if not select.select([master], [], [], 1)[0]:
                continue
            try:
                chunk = os.read(master, 4096)
            except OSError:  # Linux reports the closed terminal as an error
                chunk = b''
            if not chunk:
                break
            shown += chunk
            while waiting and waiting[0][0].encode() in shown[seen:]:
                token, keys = waiting.pop(0)
                seen = shown.index(token.encode(), seen) + len(token)
                # The list drops keys typed before it is ready to read them.
                time.sleep(0.3)
                os.write(master, keys.encode())
    finally:
        if time.monotonic() >= deadline:
            os.kill(pid, signal.SIGKILL)
        _, status = os.waitpid(pid, 0)
        os.close(master)
    text = private(shown.decode().replace('\r\n', '\n'))
    assert os.waitstatus_to_exitcode(status) == code and not waiting, (args, status, waiting, text)
    return text


def run_app(expected):
    """Runs the project command while the provider would never answer."""
    silent = home / 'silent-bin/infisical'
    if not silent.exists():
        silent.parent.mkdir()
        silent.write_text('#!/bin/sh\ntouch "$0.called"\nsleep 60\n')
        silent.chmod(0o700)
    subprocess.run([str(binary), *root, 'run', 'show'], cwd=project, check=True, timeout=30,
                   env=dict(env, EXPECTED=expected, PATH=f"{silent.parent}:{env['PATH']}"))
    assert not Path(f'{silent}.called').exists(), 'running a command asked the provider'


DOWN, ENTER, ESCAPE, CTRL_C = '\x1b[B', '\r', '\x1b', '\x03'
api('vault', 'init', '--backend', 'passphrase', '--passphrase-stdin', input=PASSWORD + '\n')
try:
    # Without a person, each gap is an error that names the next step.
    failure = api('values', 'pull', 'infisical', code=3, error='provider_login_required')
    assert failure['details']['remedies'][0]['argv'] == ['infisical', 'login'], failure
    assert api('values', 'status')['items'] == []

    # A refused sign-in changes nothing.
    text = person('values', 'pull', 'infisical', answers=[('answer yes: ', 'no\r')], code=3)
    assert 'Infisical is not signed in. Starting infisical login.' in text and 'was not completed' in text, text
    # Leaving the question changes nothing either.
    text = person('values', 'pull', 'infisical', answers=[('answer yes: ', 'yes\r'), ('Esc cancel', ESCAPE)], code=130)
    assert 'Link demo (common) to an Infisical project.' in text and 'No project was selected. Nothing was changed.' in text, text
    assert 'Create a new project' not in text, text
    assert api('values', 'status')['items'] == []

    text = person('values', 'pull', 'infisical', answers=[('Esc cancel', 'sho'), ('Project: sho', ENTER), ('Environment: ', ENTER)])
    assert 'Project: shop' in text and 'Environment: dev' in text and 'Pulled 2 keys from Infisical.' in text, text
    link, = api('values', 'status')['items']
    assert link['remote']['project'] == 'shop-b2' and link['remote']['env'] == 'dev' and link['env'] == ''
    assert [(key['key'], key['kind'], key['state']) for key in link['keys']] == [
        ('PUBLIC_URL', 'variable', 'unchanged'), ('TOKEN', 'secret', 'unchanged')], link
    assert [(item['kind'], item['key']) for item in api('values', 'list')['items']] == [
        ('variable', 'PUBLIC_URL'), ('secret', 'TOKEN')]
    run_app(SECRET)

    # A push sends the vault change through a private pipe.
    api('secret', 'set', 'TOKEN', '--stdin', input=NEWER)
    status = api('values', 'status')
    assert status['items'][0]['keys'][1]['state'] == 'vault_changed', status
    preview = api(*status['next_actions'][0]['argv'][1:])
    assert preview['dry_run'] and preview['changed'] is False
    assert api(*preview['next_actions'][0]['argv'][1:])['changed'] is True
    assert remote('id-shop/dev')['TOKEN'] == NEWER
    assert not any(NEWER in part for argv in remote()['argv'] for part in argv), 'a value is in the arguments'

    # Both sides changed: nothing moves until one side is chosen.
    api('secret', 'set', 'TOKEN', '--stdin', input='mine')
    edit_remote('id-shop/dev', TOKEN=SECRET)
    failure = api('values', 'push', code=3, error='sync_conflict')
    assert remote('id-shop/dev')['TOKEN'] == SECRET
    preview = api(*failure['details']['remedies'][0]['argv'][1:])
    api(*preview['next_actions'][0]['argv'][1:])
    assert api('values', 'status')['items'][0]['keys'][1]['state'] == 'unchanged'

    # A new project is created only when a person asks a push for one.
    api('env', 'create', 'staging')
    text = person('values', 'push', 'infisical', '--env', 'staging', answers=[
        ('Esc cancel', DOWN + DOWN + ENTER), ('New project name [demo]: ', '\r'), ('Esc cancel', DOWN + ENTER)])
    assert 'Link demo (staging)' in text and 'Environment: prod' in text and 'No changes to Infisical.' in text, text
    api('secret', 'set', 'ONLY', '--env', 'staging', '--stdin', input=SECRET)
    failure = api('values', 'push', '--env', 'staging', '--key', 'TOKEN', code=3, error='key_not_found')
    assert failure['details']['reason'] == 'inherited', failure
    assert api(*failure['details']['remedies'][0]['argv'][1:])['env'] == ''
    api('values', 'push', '--env', 'staging', '--key', 'ONLY')
    assert remote('id-demo/prod') == {'ONLY': SECRET}
    api('values', 'push', '--env', 'staging', '--delete', 'ONLY', code=3, error='key_still_in_vault')
    api('secret', 'unset', 'ONLY', '--env', 'staging')
    api('values', 'push', '--env', 'staging', '--delete', 'ONLY')
    assert remote('id-demo/prod') == {}

    # One command sends every key, even when the provider limits requests.
    many = {f'KEY_{number}': 'many' for number in range(25)}
    (project / 'many.env').write_text(''.join(f'{key}={value}\n' for key, value in many.items()))
    api('import', '--file', 'many.env', '--env', 'staging')
    state = remote()
    state['accept'] = 1
    state_file.write_text(json.dumps(state))
    assert len(api('values', 'push', '--env', 'staging', '--all')['items']) == 25
    assert 'accept' not in remote() and remote('id-demo/prod') == many
    for key in many:
        api('secret', 'unset', key, '--env', 'staging')

    # A locked vault still shows where values go.
    api('vault', 'lock')
    status = api('values', 'status')
    assert status['complete'] is False and len(status['items']) == 2, status
    assert {key['state'] for item in status['items'] for key in item['keys']} == {'unknown'}
    assert status['next_actions'][0]['message'] == 'Unlock the vault to check for changes.', status
    api('vault', 'unlock', '--passphrase-stdin', input=PASSWORD + '\n')

    # Unlinking keeps every value, and the environment can be linked elsewhere.
    before = remote()['values']
    assert api('values', 'unlink', '--key', 'TOKEN')['items'] == [{'key': 'TOKEN', 'kind': 'secret'}]
    failure = api('values', 'pull', 'infisical', '--remote-project', 'docs-a1', '--remote-env', 'dev', code=3, error='provider_link_conflict')
    assert api(*failure['details']['remedies'][0]['argv'][1:])['unlinked'] is True
    assert remote()['values'] == before
    run_app(SECRET)
    assert api('values', 'pull', 'infisical', '--remote-project', 'docs-a1', '--remote-env', 'dev')['link_created'] is True

    # A damaged record of the links stops a transfer, not the values.
    before = remote()['values']
    record, = (home / 'state').rglob('value-links/*.json')
    record.write_text(record.read_text().replace('docs-a1', 'else-a1'))
    api('env', 'remove', 'staging')
    failure = api('values', 'push', '--dry-run', code=3, error='invalid_storage')
    run_app(SECRET)
    gone = api(*failure['details']['remedies'][0]['argv'][1:])
    assert gone['unlinked'] is True and 'remote' not in gone and not record.exists(), gone
    assert remote()['values'] == before
    assert api('values', 'pull', 'infisical', '--remote-project', 'docs-a1', '--remote-env', 'dev')['link_created'] is True
finally:
    subprocess.run([str(binary), *root, 'vault', 'lock'], cwd=project, env=env, capture_output=True, timeout=30)
print('Installed value pull, push, status and unlink verified with a person and without one')
