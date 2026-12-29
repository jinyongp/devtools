"""Verify encrypted recovery using only the installed executable."""
import json
import os
from pathlib import Path
import subprocess
import uuid

home = Path.home()
env = dict(os.environ, PATH=str(home / '.local/bin') + ':' + os.environ['PATH'])
def call(args, input=None, error=None):
    r = subprocess.run(args, env=env, input=input, text=True, capture_output=True, timeout=20)
    assert 'BACKUP_CANARY' not in r.stdout + r.stderr
    data = json.loads(r.stdout if r.returncode == 0 else r.stderr)
    if error:
        assert not data['ok'] and data['error']['code'] == error, data
        return data['error']
    assert r.returncode == 0, r.stderr
    return data['data']
def api(*args, **kwargs): return call(['devtools', *args], **kwargs)
call(['sh',os.environ['DEVTOOLS_TEST_INSTALLER'],'install','--version','0.0.0-test.1','--source',os.environ['DEVTOOLS_TEST_RELEASES']])
password = 'synthetic-recoverable-backup-passphrase\n'
api('var','set','MODE','--profile','fixture','--value','development')
api('backup','create',error='passphrase_required')
pass_archive = api('backup','create','--passphrase-stdin',input=password)['item']['path']
assert b'\n-> scrypt ' in Path(pass_archive).read_bytes()
assert api('backup','inspect','--file',pass_archive,'--passphrase-stdin',input=password)['item']['profiles'][0]['profile'] == 'fixture'
pass_restore = ['--isolated-root',str(home / 'recovery-fixture'),'backup','restore','--file',pass_archive,'--profile','fixture','--passphrase-stdin']
pass_plan = api(*pass_restore,input=password)
assert api(*pass_restore,'--apply',pass_plan['digest'],input=password)['applied']
assert api('--isolated-root',str(home / 'recovery-fixture'),'var','get','MODE','--profile','fixture-restored')['value'] == 'development'
identity, recipient = str(home / 'identity'), str(home / 'recipient')
api('backup','keygen','--identity-file',identity,'--recipient-file',recipient)
assert Path(recipient).read_text().startswith('age1pq1')
api('backup','configure','--directory',str(home / 'backups'),'--recipient-file',recipient)
api('vault','init','--backend','passphrase','--passphrase-stdin',input='synthetic-test-vault-passphrase\n')
api('sec','set','TOKEN','--profile','fixture','--stdin',input='BACKUP_CANARY')
api('var','set','MODE','--profile','fixture','--value','development')
task = api('task','add','--profile','fixture','--title','Recover me','--request-id',str(uuid.uuid4()))
api('task','claim',task['item']['id'],'--profile','fixture','--request-id',str(uuid.uuid4()))
archive = api('backup','create')['item']['path']
encrypted = Path(archive).read_bytes()
assert b'BACKUP_CANARY' not in encrypted
assert b'\n-> mlkem768x25519 ' in encrypted
assert api('backup','inspect','--file',archive,'--identity-file',identity)['item']['profiles'][0]['profile'] == 'fixture'
transfer = str(home / 'fixture-transfer.age')
exported = api('profile','export','--profile','fixture','--output',transfer,'--recipient-file',recipient)
assert exported['changed'] and exported['item']['profile'] == 'fixture' and exported['item']['path'] == transfer
transfer_request = str(uuid.uuid4())
transfer_base = ['profile','import','--file',transfer,'--identity-file',identity,'--as','portable']
transfer_preview = api(*transfer_base)
assert not transfer_preview['changed'] and not transfer_preview['target_exists']
transfer_args = [*transfer_base,'--apply',transfer_preview['digest'],'--request-id',transfer_request]
imported = api(*transfer_args)
assert imported['changed'] and not imported['replayed'] and imported['item']['source_profile'] == 'fixture' and imported['item']['profile'] == 'portable'
assert api(*transfer_args)['replayed']
assert api('var','get','MODE','--profile','portable')['value'] == 'development'
assert any(item['key'] == 'TOKEN' for item in api('sec','list','--profile','portable')['items'])
assert api('task','show',task['item']['id'],'--profile','portable')['item']['id'] == task['item']['id']
existing_preview = api(*transfer_base)
assert existing_preview['target_exists'] and not existing_preview['changed']
api(*transfer_base,'--apply',existing_preview['digest'],'--request-id',str(uuid.uuid4()),error='profile_exists')
args = ['backup','restore','--file',archive,'--identity-file',identity,'--profile','fixture','--as','recovered']
plan = api(*args)
assert not plan['changed'] and not plan['replayed']
request = str(uuid.uuid4())
result = api(*args,'--apply',plan['digest'],'--request-id',request)
assert result['applied'] and result['changed'] and not result['replayed']
assert api(*args,'--apply',plan['digest'],'--request-id',request) == {**result, 'replayed': True}
assert api('var','get','MODE','--profile','recovered')['value'] == 'development'
scope = ['--profile', 'recovered']
claim = api('task','claim',task['item']['id'],*scope,'--request-id',str(uuid.uuid4()))
assert claim['context_valid']
token = api('task', 'show', task['item']['id'], *scope)['edit_token']
slot = api('values', 'revision', '--key', 'MODE', *scope)['edit_token']
replace = [*args,'--replace']
plan = api(*replace)
api('var','set','MODE','--profile','recovered','--value','changed')
api(*replace,'--apply',plan['digest'],'--request-id',str(uuid.uuid4()),error='revision_conflict')
plan = api(*replace)
result = api(*replace,'--apply',plan['digest'],'--request-id',str(uuid.uuid4()))
assert result['safety_backup']
api('task', 'update', task['item']['id'], '--title', 'stale', *scope, '--if-match', token, error='revision_conflict')
api('var', 'set', 'MODE', '--value', 'stale', *scope, '--if-match', slot, error='revision_conflict')
env['DEVTOOLS_TASK_CONTEXT'] = claim['context']
api('task', 'checkpoint', claim['run']['id'], '--summary', 'stale', *scope, error='context_invalid')
del env['DEVTOOLS_TASK_CONTEXT']
assert api('var', 'get', 'MODE', *scope)['value'] == 'development'
assert not api('task', 'show', task['item']['id'], *scope)['item']['running']
api('backup','inspect','--file',result['safety_backup'],'--identity-file',identity)
damaged = home / 'damaged.age'
data = bytearray(Path(archive).read_bytes()); data[-1] ^= 1; damaged.write_bytes(data); damaged.chmod(0o600)
api('backup','inspect','--file',str(damaged),'--identity-file',identity,error='invalid_backup')
print('Installed setup-free passphrase backup, hybrid backup, restore, claim recovery, retry and safety backup verified')
