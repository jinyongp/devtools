"""Diagnose installed project prerequisites without exposing values or probes."""
import json
import os
from pathlib import Path
import subprocess
import uuid

home = Path.home()
env = dict(os.environ, PATH=str(home / ".local/bin") + ":" + os.environ["PATH"])
project = home / "project"
project.mkdir()
canary = "doctor-canary-secret"

def execute(args, input=None, expected=0, cwd=project):
    result = subprocess.run(args, cwd=cwd, env=env, input=input, text=True,
                            capture_output=True, timeout=20)
    assert result.returncode == expected, (args, result.returncode, result.stderr)
    assert canary not in result.stdout + result.stderr, "Diagnostic leaked a value or probe output"
    return result

execute(["sh", os.environ["DEVTOOLS_TEST_INSTALLER"], "install", "--version", "0.0.0-test.1", "--source", os.environ["DEVTOOLS_TEST_RELEASES"]])
def api(*args, **kwargs):
    result = execute(["devtools", *args], **kwargs)
    return json.loads(result.stdout or result.stderr)

paths = api("project", "inspect", "--profile", "fixture")["data"]["paths"]
assert api("doctor", "--profile", "fixture")["data"]["ready"]
assert not (Path(paths["data"]) / "profiles").exists(), "Diagnosis initialized storage"
assert not api("doctor", "--dir", "missing")["data"]["ready"]

config = '''profile = "fixture"
[requirements]
vars = ["PORT"]
[requirements.tools.fixture]
executable = "./fixture-tool"
version = "1.2.3"
[requirements.tools.devtools]
version = "0.0.0-test.1"
version_args = ["version"]
[commands.check]
exec = ["/bin/sh", "-c", "test -n \\"$TOKEN\\" && printf completed > marker"]
inject = true
env = "dev"
[commands.check.requirements]
secs = ["TOKEN"]
[commands.plain]
exec = ["true"]
'''
(project / "devtools.toml").write_text(config)
tool = project / "fixture-tool"
tool.write_text(f"#!/bin/sh\necho 'fixture 1.2.3'\necho '{canary}' >&2\n")
tool.chmod(0o700)
assert not api("doctor", "check")["data"]["ready"]
api("env", "create", "dev")
api("var", "set", "PORT", "--value", "3000")
missing = api("doctor", "check")["data"]
assert not missing["ready"]
for check in missing["checks"] + missing['commands'][0]['checks']:
    assert 'remedy' not in check and isinstance(check['remedies'], list)
    for remedy in check['remedies']:
        required_fields = {'state', 'argv', 'required_inputs', 'message', 'effect'}
        assert required_fields <= set(remedy) <= required_fields | {'bindings', 'inputs', 'input_steps'}
        assert remedy['state'] in ('ready', 'needs_input', 'manual')
secret_check = next(check for check in missing['commands'][0]['checks'] if check['id'] == 'sec:TOKEN')
remedy = secret_check['remedies'][0]
assert remedy['state'] == 'needs_input' and remedy['argv'] == []
assert remedy['bindings'] == {'key': 'TOKEN', 'profile': 'fixture', 'env': 'dev'}
execute(remedy['input_steps'][0]['argv'])
assert remedy['required_inputs'] == ['stdin']
failure = api("run", "check", expected=3)
assert failure["error"]["code"] == "requirements_failed"
assert not (project / "marker").exists()
api("vault", "init", "--backend", "passphrase", "--passphrase-stdin", input="synthetic-test-vault-passphrase\n")
api("sec", "set", "TOKEN", "--env", "dev", "--stdin", input=canary)
nested = project / "nested"
nested.mkdir()
report = api("doctor", "check", cwd=nested)["data"]
assert report["ready"] and report['commands'][0]['env'] == "dev"
assert report["directory"] == str(project)
assert all(c["status"] == "pass" for c in report["checks"] + report['commands'][0]['checks'])
execute(["devtools", "run", "check"], cwd=nested)
assert (project / "marker").read_text() == "completed"
assert not api("doctor", "plain")["data"]["ready"]
api("run", "plain", expected=3)
assert not api("doctor", "check", "--env", "missing")["data"]["ready"]

# Partial, wildcard, caret, tilde, AND and OR requirements share preflight rules.
for requirement in ("1", "1.2", "1.x", "^1.2.0", "~1.2.3", ">=1 <2", "1 || 3"):
    (project / "devtools.toml").write_text(config.replace('version = "1.2.3"', f'version = "{requirement}"'))
    report = api("doctor", "check")["data"]
    assert report["ready"], (requirement, report)
    assert api("doctor", "check", "--mode", "managed")["data"]["ready"]
    execute(["devtools", "run", "check"])
(project / "devtools.toml").write_text(config)

# Exact matching, missing executables, and corrupted storage stay actionable.
(project / "marker").unlink()
tool.write_text(f"#!/bin/sh\necho 'fixture 1.2.30 {canary}'\n")
assert not api("doctor", "check")["data"]["ready"]
api("run", "check", expected=3)
api("process", "start", "check", "--request-id", str(uuid.uuid4()), expected=3)
assert not (project / "marker").exists()

# All aliases refer to one file. Every pair overlaps, but all three do not.
tool.write_text(f"#!/bin/sh\necho 'fixture-tool 1.2.30 {canary}'\n")
alias_config = '''profile = "fixture"
[tools]
a = { executable = "./fixture-tool", version = "1 || 2" }
b = { executable = "././fixture-tool", version = "1 || 3" }
c = { executable = "./fixture-tool", version = "2 || 3" }
[commands.ranges]
exec = ["true"]
tools = ["a", "b", "c"]
'''
(project / "devtools.toml").write_text(alias_config)
report = api("doctor", "ranges")["data"]
checks = [c for c in report["commands"][0]["checks"] if c["id"].startswith("tool:")]
assert len(checks) == 3 and all(c["reason"] == "version_conflict" for c in checks), report
(project / "devtools.toml").write_text(alias_config.replace('version = "2 || 3"', 'version = "1 || 3"'))
assert api("doctor", "ranges")["data"]["ready"]
execute(["devtools", "run", "ranges"])
(project / "devtools.toml").write_text(config)
tool.unlink()
assert not api("doctor")["data"]["ready"]
profile_file = next((Path(paths["data"]) / "profiles").glob("p1-*.json"))
profile_file.write_text(canary)
report = api("doctor")["data"]
assert not report["ready"]
assert any(c["id"] == "value_inputs" and c["status"] == "fail" for row in report['commands'] for c in row['checks'])
print("Installed doctor metadata, npm version ranges, complete alias intersections, safe diagnostics, and run preflight verified")
