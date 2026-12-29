"""Installed protocol-23 guidance follows the observed target and failure phase."""
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import uuid

home = Path.home()
project = home / "project"
project.mkdir()
env = dict(os.environ, PATH=str(home / ".local/bin") + os.pathsep + os.environ["PATH"])
subprocess.run(["sh", os.environ["DEVTOOLS_TEST_INSTALLER"], "install", "--version",
                "0.0.0-test.1", "--source", os.environ["DEVTOOLS_TEST_RELEASES"]],
               cwd=project, env=env, capture_output=True, check=True, timeout=30)
binary = str(home / ".local/bin/devtools")
canary = "synthetic-private-guidance-canary"
passphrase = "synthetic-guidance-passphrase"


def execute(args, *, body=None, expected=0, cwd=project):
    result = subprocess.run([binary, *args], cwd=cwd, env=env, input=body, text=True,
                            capture_output=True, timeout=25)
    assert result.returncode == expected, (args[:3], result.returncode, result.stderr)
    assert canary not in result.stdout + result.stderr
    assert passphrase not in result.stdout + result.stderr
    return result


def api(*args, body=None, expected=0, cwd=project):
    result = execute(args, body=body, expected=expected, cwd=cwd)
    response = json.loads(result.stdout or result.stderr)
    assert response["schema_version"] == 1 and response["ok"] == (expected == 0)
    return response["data"] if expected == 0 else response["error"]


def checks(failure):
    return {c["id"]: c for c in failure["details"]["checks"]}


assert api("version")["protocol_version"] == 29
config = project / "devtools.toml"
config.write_text("profile='guidance'\n[commands.missing]\nexec=['__missing_guidance__']\n")
root_a, root_b = home / "A", home / "B"
env["DEVTOOLS_ISOLATED_ROOT"] = str(root_a)
api("vault", "init", "--backend", "passphrase", "--passphrase-stdin", body=passphrase + "\n")

# Explicit B must survive an A environment, a relative flag and a changed cwd.
failure = api("sec", "set", "TOKEN", "--stdin", "--isolated-root", "../B",
              body=canary, expected=3)
remedy = failure["details"]["remedies"][0]
assert remedy["effect"] == "read" and not remedy["required_inputs"]
assert str(root_b) in remedy["argv"]
status = api(*remedy["argv"][1:], cwd=home)["item"]
assert status["state"] == "uninitialized"

# Reopen the actual target from another directory. Only confirmed conflicts
# use a new request id and a new observation.
scope = ["--profile", "edits", "--isolated-root", str(root_b)]
api("env", "create", "local", *scope)
slot = ["var", "set", "URL", "--env", "local", *scope]
seen = api("values", "revision", "--env", "local", "--key", "URL", *scope)
api(*slot, "--value", "other")
failure = api(*slot, "--value", "draft", "--if-match", seen["edit_token"], expected=3)
assert failure["details"]["facts"]["condition_kind"] == "target"
refresh = failure["details"]["remedies"][0]["argv"]
assert all(arg in refresh for arg in (str(root_b), "URL", "local", "edits"))
now = api(*refresh[1:], cwd=home)
api(*slot, "--value", "draft", "--if-match", now["edit_token"])
assert api("var", "get", "URL", "--env", "local", *scope)["value"] == "draft"
item = api("task", "add", "--title", "first", *scope)["item"]["id"]
seen = api("task", "show", item, *scope)["edit_token"]
update = ["task", "update", item, *scope]
api(*update, "--title", "other", "--if-match", seen)
failure = api(*update, "--title", "draft", "--if-match", seen, expected=3)
assert failure["details"]["facts"]["field"] == "title"
now = api(*failure["details"]["remedies"][0]["argv"][1:], cwd=home)
api(*update, "--title", "draft", "--if-match", now["edit_token"])
assert api("task", "show", item, *scope)["item"]["title"] == "draft"

edit_project = home / "edit project"
edit_project.mkdir()
(edit_project / "devtools.toml").write_text("profile='edits'\n[commands.web]\nexec=['node']\n")
seen = api("config","inspect",cwd=edit_project)["edit_tokens"]["commands"]["web"]
update = ["command","update","web","--dir",str(edit_project),"--stdin"]
api(*update,"--if-match",seen,body='{"exec":["node","other"]}')
failure = api(*update,"--if-match",seen,body='{"exec":["node","draft"]}',expected=3)
now = api(*failure["details"]["remedies"][0]["argv"][1:],cwd=home)
api(*update,"--if-match",now["edit_tokens"]["commands"]["web"],body='{"exec":["node","draft"]}')
assert api("config","inspect",cwd=edit_project)["document"]["commands"]["web"]["exec"] == ["node","draft"]

failure = api("run", "--isolated-root", str(root_b), "missing", expected=127)
assert failure["details"]["target"]["directory"] == str(project)
assert failure["details"]["target"]["profile"] == "guidance"
assert checks(failure)["command_executable"]["reason"] == "not_found"
assert all(not r["argv"] for r in failure["details"]["remedies"])
assert "--isolated-root" in json.dumps(api("command", "explain", "missing", "--env", "", "--isolated-root", str(root_b)))

explain_project = home / "configuration details"
explain_project.mkdir()
(explain_project / "devtools.toml").write_text('''profile="explain-fixture"
[ports.web]
port=24900
[commands.web]
exec=["sh", "-c", "printf ready"]
serve=["web"]
[commands.web.bind]
PORT={port="web"}
''')
arguments = ("command", "explain", "web", "--dir", str(explain_project), "--env", "",
             "--isolated-root", str(root_b))
explanation = api(*arguments, cwd=home)
assert {item["facts"]["field"] for item in explanation["unresolved"]} == {"bind", "serve", "values"}, explanation
shown = execute(("--format", "text", *arguments), cwd=home).stdout
assert "Resolved during preflight: bindings, served routes, value inputs." in shown, shown
assert shown.count("Next:") == 1 and shown.index("Next:") < shown.index("Provenance"), shown
assert "Config commands.web.exec (line 5)" in shown and "CLI --env" in shown, shown
assert "end_offset" not in shown and "[0]" not in shown and "[]" not in shown, shown
line = next(line for line in shown.splitlines() if line.startswith("  devtools "))
diagnosed = api(*shlex.split(line)[1:], cwd=home)
assert diagnosed["directory"] == str(explain_project) and diagnosed["profile"] == "explain-fixture", diagnosed

# Direct diagnostics identify the actual argv token, without a fictitious config path.
api("vault", "init", "--isolated-root", str(root_b), "--backend", "passphrase", "--passphrase-stdin", body=passphrase + "\n")
direct = ["--isolated-root", str(root_b), "command", "run", "--", "__missing_guidance__"]
failure = api(*direct, expected=127)
assert failure["details"]["target"]["kind"] == "direct"
assert checks(failure)["command_executable"]["sources"] == [
    {"kind": "argv", "path": ["child_args", "0"], "offset": len(direct) - 1}]
assert all("doctor" not in r["argv"] for r in failure["details"]["remedies"])

env["DEVTOOLS_ISOLATED_ROOT"] = str(root_b)
failure = api("run", "--profile", "invalid-new", "--env", "missing", "--", sys.executable, expected=3)
assert failure["details"]["effects"] == "none"
assert "invalid-new" not in {p["profile"] for p in api("profile", "list")["items"]}
failure = api("run", "--profile", "valid-new", "--", "__missing_guidance__", expected=127)
assert failure["details"]["effects"] == "partial"

marker = project / "child-started"
config.write_text("profile='guidance'\n[commands.need]\nexec=" + json.dumps(
    [sys.executable, "-c", "from pathlib import Path;Path('child-started').touch()"])
    + "\ninject=true\n[commands.need.requirements]\nsecs=['TOKEN']\n")
api("var", "set", "TOKEN", "--value", "public")
failure = api("run", "need", expected=3)
assert checks(failure)["sec:TOKEN"]["reason"] == "kind_mismatch"
assert checks(failure)["sec:TOKEN"]["facts"] == {"expected_kind": "secret", "actual_kind": "variable"}
assert all(not r["argv"] for r in checks(failure)["sec:TOKEN"]["remedies"])
assert not marker.exists()

# Revisions and uncertain responses require different investigations.
revision = api("values", "revision")["revision"]
request = str(uuid.uuid4())
argv = ["var", "set", "MODE", "--value", "first", "--revision", revision, "--request-id", request]
api(*argv)
assert api(*argv)["replayed"] is True
failure = api("var", "set", "MODE", "--value", "other", "--revision", revision,
              "--request-id", request, expected=3)
assert failure["details"]["retry"] == "inspect_first"
assert api(*failure["details"]["remedies"][0]["argv"][1:])["item"]["state"] == "completed"
failure = api("var", "set", "MODE", "--value", "other", "--revision", revision,
              "--request-id", str(uuid.uuid4()), expected=3)
assert failure["details"]["retry"] == "after_refresh"
api(*failure["details"]["remedies"][0]["argv"][1:])

for args in (["help", "missing"], ["help", "values", "missing"]):
    failure = api(*args, expected=2)
    execute(failure["details"]["remedies"][0]["argv"][1:])
api("values", "execution", "status", expected=2)
api("values", "execution", "status", "0" * 32, "--request-id", str(uuid.uuid4()), expected=2)
assert api("schema", "secret", "generate")["workflow"]

dotenv = project / "input.env"
dotenv.write_text("TOKEN=" + canary + "\n")
failure = api("import", "--file", str(dotenv), expected=3)
assert failure["details"]["facts"]["import_items"] == [
    {"key": "TOKEN", "kind": "variable", "action": "conflict"}]
dotenv.write_text("OK=public\nTOKEN=\"" + canary + "\n")
failure = api("import", "--file", str(dotenv), expected=2)
assert failure["details"]["sources"] == [{"kind": "dotenv", "path": [], "line": 2}]

valid = config.read_text()
config.write_text(valid.replace("inject=true", "inject='" + canary + "'"))
failure = api("config", "check", expected=3)
assert any(c["facts"].get("expected_type") == "boolean" and c["facts"].get("observed_type") == "string"
           for c in failure["details"]["causes"])
assert all(r["argv"][:3] != ["devtools", "config", "check"] for r in failure["details"]["remedies"])
config.write_text(valid.replace("secs=['TOKEN']", "secs=[]"))

# The installed managed child must carry the same safe limit facts as foreground.
api("sec", "set", "LARGE", "--stdin", body="x" * 66000)
for args in (["run", "need"], ["process", "start", "need", "--request-id", str(uuid.uuid4())]):
    failure = api(*args, expected=3)
    facts = failure["details"]["facts"]
    assert failure["code"] == "redaction_unavailable"
    assert {k: facts[k] for k in ("limit_kind", "observed", "limit")} == {
        "limit_kind": "pattern_bytes", "observed": 66000, "limit": 65536}
    assert all("raw" not in r["argv"] for r in failure["details"]["remedies"])
assert not marker.exists()
api("vault", "lock")
failure = api("run", "need", expected=3)
assert failure["details"]["retry"] == "after_dependency_change"
unlock = failure["details"]["remedies"][0]
assert unlock["state"] == "needs_input" and unlock["argv"] == [] and unlock["required_inputs"] == ["stdin"]
assert unlock["inputs"] and unlock["input_steps"]
execute(unlock["input_steps"][0]["argv"][1:])
inspection = api("values", "execution", "status", "0" * 32, expected=3)
assert inspection["details"]["retry"] == "after_dependency_change"
assert inspection["details"]["remedies"][0]["required_inputs"] == ["stdin"]
api("vault", "unlock", "--passphrase-stdin", body=passphrase + "\n")
api("vault", "lock")
api("vault", "lock", "--isolated-root", str(root_a))
print("Installed guidance: roots, direct sources, effects, prerequisite kinds, recovery, help, imports, config and launcher limits passed")
