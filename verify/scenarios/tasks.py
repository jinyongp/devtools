"""Exercise installed task workflows."""
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import uuid

home = Path.home()
env = dict(os.environ, PATH=str(home / ".local/bin") + ":" + os.environ["PATH"])
project = home / "project"
project.mkdir()

def execute(args, input=None, expected=0, cwd=project):
    result = subprocess.run(args, cwd=cwd, env=env, input=input, text=True,
                            capture_output=True, timeout=20)
    assert result.returncode == expected, (args, result.returncode, result.stderr)
    return json.loads(result.stdout if expected == 0 else result.stderr)["data" if expected == 0 else "error"]

execute(["sh", os.environ["DEVTOOLS_TEST_INSTALLER"], "install", "--version", "0.0.0-test.1", "--source", os.environ["DEVTOOLS_TEST_RELEASES"]])
def api(*args, **kwargs):
    return execute(["devtools", *args], **kwargs)
def mutate(command, target=None, body=None, revision=None, **options):
    args = ["task", *command.split()]
    if target:
        args.append(target)
    args += ["--request-id", str(uuid.uuid4())]
    if revision is not None:
        args += ["--if-revision", str(revision)]
    for key, value in options.items():
        args += ["--" + key.replace("_", "-"), value]
    if body is not None:
        args += ["--stdin"]
    return api(*args, input=json.dumps(body) if body is not None else None)
def revision():
    return api("task", "list")["revision"]

api("init", "--profile", "fixture")
subprocess.run(["git", "init", "-q"], cwd=project, check=True, env=env)
subprocess.run(["git", "add", "devtools.toml"], cwd=project, check=True, env=env)
subprocess.run(["git", "-c", "user.name=Tester", "-c", "user.email=test@example.invalid", "commit", "-qm", "Initialize"], cwd=project, check=True, env=env)
worktree = home / "worktree"
subprocess.run(["git", "worktree", "add", "-qb", "parallel", str(worktree)], cwd=project, check=True, env=env)
ambient_args = ["task", "add", "--title", "Context-free retry"]
env["DEVTOOLS_TASK_CONTEXT"] = "ambient-old"
ambient_task = api(*ambient_args)
ambient_request = ambient_task["request_id"]
assert str(uuid.UUID(ambient_request)) == ambient_request
ambient_args += ["--request-id", ambient_request]
env["DEVTOOLS_TASK_CONTEXT"] = "ambient-new"
ambient_replay = api(*ambient_args)
assert ambient_replay["replayed"] and ambient_replay["revision"] == ambient_task["revision"]
assert "context" not in api("schema", "task", "add")["input_schema"]["properties"]
ambient_id = ambient_task["item"]["id"]
err = api("task", "detach", ambient_id, "--if-revision", str(revision()),
          "--request-id", str(uuid.uuid4()), expected=3)
assert err["code"] == "no_change" and err["details"]["facts"]["affected_count"] == 0
mutate("cancel", ambient_id, {"reason": "Context-free fixture complete"}, revision())
del env["DEVTOOLS_TASK_CONTEXT"]
w = mutate("workstream create", body={"title": "Installed workflow"})["item"]["id"]
mutate("workstream spec set", w, {"body": "Share progress across worktrees.", "requirements": [{"key": "R1", "text": "Recover execution"}], "acceptance": [{"key": "A1", "text": "Recovered execution completes", "requirement_keys": ["R1"]}]}, revision())
t = mutate("add", body={"title": "Implement recovery", "workstream_id": w, "acceptance_keys": ["A1"]})["item"]["id"]
v = mutate("validation add", body={"title": "Recovery check", "method": "Installed CLI scenario", "task_id": t})["item"]["id"]
mutate("workstream plan set", w, {"body": "Implement, validate, finish.", "task_ids": [t], "validation_ids": [v]}, revision())
assert api("task", "workstream", "check", w)["valid"]
mutate("workstream activate", w, revision=revision())
assert api("task", "next", cwd=worktree)["item"]["id"] == t

def compete(_):
    result = subprocess.run(["devtools", "task", "claim", t, "--request-id", str(uuid.uuid4())], cwd=worktree, env=env, text=True, capture_output=True, timeout=20)
    return result.returncode, json.loads(result.stdout or result.stderr)
with concurrent.futures.ThreadPoolExecutor(max_workers=6) as pool:
    results = list(pool.map(compete, range(6)))
assert sum(code == 0 for code, _ in results) == 1
claim = next(response["data"] for code, response in results if code == 0)
assert api("task", "current", "--dir", str(worktree))["items"][0]["id"] == claim["run"]["id"]
err = api("task", "update", t, "--title", "Rejected context", "--if-revision", str(revision()),
          "--context", "unknown-context", "--request-id", str(uuid.uuid4()), expected=3)
assert err["code"] == "context_invalid" and err["details"]["facts"]["context_reason"] == "unknown"
guarded = mutate("update", t, {"title": "Implement recovery safely"}, revision(), context=claim["context"])
assert guarded["changed"] and t in guarded["affected_ids"] and guarded["affected_count"] > 0
err = api("task", "update", t, "--title", "Implement recovery safely", "--if-revision", str(revision()),
          "--context", claim["context"], "--request-id", str(uuid.uuid4()), expected=3)
assert err["code"] == "no_change" and err["details"]["facts"]["affected_count"] == 0
before_checkpoint = api("task", "show", t)
checkpoint = mutate("checkpoint", claim["run"]["id"], {"summary": "Implementation saved", "next_action": "Run verification"}, context=claim["context"])
after_checkpoint = api("task", "show", t)
assert checkpoint["previous_revision"] == before_checkpoint["revision"]
assert checkpoint["revision"] == after_checkpoint["revision"] and checkpoint["current_revision"] == checkpoint["revision"]
assert checkpoint["affected_ids"] == [t] and checkpoint["affected_count"] == 1
assert before_checkpoint["item"]["definition_revision"] == after_checkpoint["item"]["definition_revision"]
takeover = mutate("takeover", t, expected_run=claim["run"]["id"])
err = api("task", "checkpoint", claim["run"]["id"], "--summary", "Stale session", "--context", claim["context"], "--request-id", str(uuid.uuid4()), expected=3)
assert err["code"] == "context_invalid" and err["details"]["facts"]["context_reason"] == "inactive"
err = api("task", "validation", "basis", v, "--stdin", "--context", claim["context"],
          "--request-id", str(uuid.uuid4()), input=json.dumps({"code": []}), expected=3)
assert err["code"] == "context_invalid" and err["details"]["facts"]["context_reason"] == "inactive"
basis = mutate("validation basis", v, {"code": []}, context=takeover["context"])["basis_id"]
mutate("validation record", v, {"basis_id": basis, "result": "pass", "summary": "Recovery verified", "evidence": [{"kind": "command", "reference": "installed CLI scenario", "description": "claim, checkpoint, and takeover passed"}]}, context=takeover["context"])
request_id = str(uuid.uuid4())
done_args = ["task", "done", t, "--summary", "Recovery works", "--context", takeover["context"], "--request-id", request_id]
first, repeated = api(*done_args), api(*done_args)
assert repeated["replayed"] and not repeated["context_valid"] and first["revision"] == repeated["revision"]
mutate("workstream close", w, revision=revision())
err = api("task", "workstream", "close", w, "--if-revision", str(revision()),
          "--request-id", str(uuid.uuid4()), expected=3)
assert err["code"] == "no_change" and err["details"]["facts"]["affected_count"] == 0
history = json.dumps(api("task", "workstream", "export", w))
assert claim["context"] not in history and takeover["context"] not in history
assert "Implementation saved" in history

# A revoked run keeps its context out of the task, and the task can go on.
created = mutate("add", body={"title": "Revoked run"})["item"]["id"]
agent_run = mutate("claim", created)
assert mutate("unclaim", created, {"reason": "Ended agent session"}, expected_run=agent_run["run"]["id"], revision=revision())["changed"]
assert api("task", "show", created)["item"]["current_run"] is None
err = api("task", "checkpoint", agent_run["run"]["id"], "--summary", "Late write",
          "--context", agent_run["context"], "--request-id", str(uuid.uuid4()), expected=3)
assert err["code"] == "context_invalid"
next_run = mutate("claim", created)
mutate("unclaim", created, {"reason": "CLI management check"}, expected_run=next_run["run"]["id"], revision=revision())

# Protecting the values leaves the tasks of the same profile as they are.
api("vault", "init", "--backend", "passphrase", "--passphrase-stdin", input="synthetic-test-vault-passphrase\n")
secret = api("secret", "set", "TOKEN", "--stdin", input="synthetic-private-input")
assert secret["changed"] and "synthetic-private-input" not in json.dumps([secret, api("values", "list")])
assert api("task", "show", t)["item"]["state"] == "done"
print("Installed task/workstream recovery, concurrency, and worktree sharing verified")
