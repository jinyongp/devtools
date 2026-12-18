"""Run opt-in Keychain tests in a disposable Actions keychain, then restore it."""
import json
import os
from pathlib import Path
import platform
import re
import shlex
import subprocess
import sys
import tempfile


def security(*args):
    return subprocess.check_output(['/usr/bin/security', *args], text=True, timeout=20).strip()


def main():
    if sys.platform != 'darwin' or os.environ.get('DEVTOOLS_DISPOSABLE_HOST') != '1':
        raise RuntimeError('Requires an explicitly disposable macOS host')
    original_default = shlex.split(security('default-keychain', '-d', 'user'))
    original_search = shlex.split(security('list-keychains', '-d', 'user'))
    if len(original_default) != 1:
        raise RuntimeError('Cannot preserve original keychain selection')
    with tempfile.TemporaryDirectory(prefix='devtools-native-keychain-') as temporary:
        keychain = str(Path(temporary) / 'synthetic.keychain-db')
        created = False
        try:
            # Empty password belongs only to this disposable synthetic keychain.
            security('create-keychain', '-p', '', keychain)
            created = True
            security('set-keychain-settings', keychain)
            security('unlock-keychain', '-p', '', keychain)
            security('list-keychains', '-d', 'user', '-s', keychain)
            security('default-keychain', '-d', 'user', '-s', keychain)
            env = dict(os.environ, DEVTOOLS_TEST_NATIVE_KEYCHAIN='1', DEVTOOLS_TEST_KEYCHAIN=keychain)
            with open('vault-keychain-results.jsonl', 'w') as output, open('vault-keychain-results.stderr', 'w') as diagnostics:
                result = subprocess.run(['go', 'test', '-json', '-count=1', '-timeout', '3m',
                                         './internal/vault', '-run', '^TestNativeKeychain'],
                                        env=env, stdout=output, stderr=diagnostics, timeout=210)
            if result.returncode:
                raise RuntimeError('Native Keychain tests failed; inspect value-free JSON test evidence')
            events = [json.loads(line) for line in Path('vault-keychain-results.jsonl').read_text().splitlines()]
            passed = {event.get('Test') for event in events if event.get('Action') == 'pass'}
            if not {'TestNativeKeychainSyntheticVault', 'TestNativeKeychainLockedCollectionRefusesSilentAccess', 'TestNativeKeychainSessionReuseCounts'} <= passed:
                raise RuntimeError('Required native Keychain tests did not actually pass')
            # The remedy table distinguishes locked and denied collections only
            # with the unmapped OSStatus, which the Go test logs without values.
            statuses = [match[1] for event in events if event.get('Action') == 'output'
                        for match in [re.search(r'locked_osstatus=(-?\d+) mapped=(\w+)', event.get('Output', ''))] if match]
            if len(statuses) != 1:
                raise RuntimeError('Locked Keychain OSStatus evidence was not recorded exactly once')
            subprocess.run([sys.executable, '-B', 'scripts/check-macos-installed-vault.py'], env=env, check=True, timeout=300)
        finally:
            try:
                security('default-keychain', '-d', 'user', '-s', original_default[0])
                security('list-keychains', '-d', 'user', '-s', *original_search)
            finally:
                if created:
                    security('delete-keychain', keychain)
    print(json.dumps({'platform': platform.platform(), 'architecture': platform.machine(),
                      'keychain_tests': 'pass', 'locked_osstatus': int(statuses[0]),
                      'synthetic_keychain_removed': True}))


if __name__ == '__main__':
    main()
