"""Exercise independent writers against one installed store and a shared observation."""
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import threading
import uuid

subprocess.run(["sh", os.environ["DEVTOOLS_TEST_INSTALLER"], "install",
                "--version", "0.0.0-test.1", "--source", os.environ["DEVTOOLS_TEST_RELEASES"]],
               check=True, capture_output=True)
binary = Path.home() / ".local/bin/devtools"
width = 8


def invoke(*args, context=None, domain="task", body=None):
    env = os.environ.copy()
    if context:
        env["DEVTOOLS_TASK_CONTEXT"] = context
    command = [binary, "--format", "json", domain, *args, "--profile", "concurrent"]
    if body is not None:
        command.append("--stdin")
    result = subprocess.run(command, input=json.dumps(body) if body is not None else None,
                            capture_output=True, env=env, text=True, timeout=30)
    payload = json.loads(result.stdout or result.stderr)
    assert result.returncode in (0, 3), (args[0], result.returncode)
    assert payload["ok"] == (result.returncode == 0)
    return payload


def ok(*args, **options):
    result = invoke(*args, **options)
    assert result["ok"], (args[0], result.get("error", {}).get("code"))
    return result["data"]


def race(fn):
    gate = threading.Barrier(width, timeout=20)

    def worker(index):
        gate.wait()
        return fn(index)

    with concurrent.futures.ThreadPoolExecutor(max_workers=width) as workers:
        return list(workers.map(worker, range(width)))


def single_winner(results, code):
    winners = [i for i, item in enumerate(results) if item["ok"]]
    assert len(winners) == 1, len(winners)
    assert all(item["ok"] or item["error"]["code"] == code for item in results)
    return winners[0]


ids = [ok("add", "--title", f"original-{i}")["item"]["id"] for i in range(width)]
revision = ok("list")["revision"]
edits = [("update", task, "--title", f"changed-{i}", "--if-revision", str(revision),
          "--request-id", str(uuid.uuid4())) for i, task in enumerate(ids)]
results = race(lambda i: invoke(*edits[i]))
winner = single_winner(results, "revision_conflict")
replay = ok(*edits[winner])
assert replay["replayed"] and replay["revision"] == revision + 1
for i, task in enumerate(ids):
    current = ok("show", task)
    assert current["revision"] == revision + 1
    assert current["item"]["title"] == (f"changed-{i}" if i == winner else f"original-{i}")

claims = race(lambda i: ok("claim", ids[i]))
assert all(item["claimed"] and item["context_valid"] for item in claims)
assert len({item["run"]["id"] for item in claims}) == width
race(lambda i: ok("checkpoint", claims[i]["run"]["id"], "--summary", f"working-{i}",
                  context=claims[i]["context"]))
race(lambda i: ok("release", claims[i]["run"]["id"], "--summary", "saved",
                  context=claims[i]["context"]))
contenders = race(lambda _: invoke("claim", ids[0]))
winner = single_winner(contenders, "claim_conflict")
claim = contenders[winner]["data"]
assert claim["claimed"] and claim["context_valid"]
assert ok("show", ids[0])["item"]["current_run"]["id"] == claim["run"]["id"]
ok("release", claim["run"]["id"], "--summary", "finished", context=claim["context"])
assert all(not item["running"] for item in ok("list")["items"])


def condition(token):
    return ["--if-match", token, "--request-id", str(uuid.uuid4())]


# All observations precede every write. Each independent request is sent once.
seen = [ok("show", key)["edit_token"] for key in ids]
edits = [["update", key, "--title", f"independent-{i}", *condition(seen[i])] for i, key in enumerate(ids)]
race(lambda i: ok(*edits[i]))
for i, key in enumerate(ids):
    assert ok("show", key)["item"]["title"] == f"independent-{i}"
assert ok(*edits[0])["replayed"]
changed = edits[0].copy()
changed[changed.index("--if-match") + 1] = ok("show", ids[0])["edit_token"]
assert invoke(*changed)["error"]["code"] == "request_conflict"

token = ok("show", ids[0])["edit_token"]
results = race(lambda i: invoke("update", ids[0], "--title", f"contender-{i}", *condition(token)))
winner = single_winner(results, "revision_conflict")
current = ok("show", ids[0])
assert current["item"]["title"] == f"contender-{winner}"
token = current["edit_token"]
ok("update", ids[0], "--title", "first field", *condition(token))
ok("update", ids[0], "--description", "second field", *condition(token))
item = ok("show", ids[0])["item"]
assert (item["title"], item["description"]) == ("first field", "second field")

streams = [ok("workstream", "create", "--title", f"stream-{i}")["item"]["id"] for i in range(width)]
seen = [ok("workstream", "show", key)["edit_token"] for key in streams]
race(lambda i: ok("workstream", "update", streams[i], "--title", f"saved-{i}", *condition(seen[i])))
for i, key in enumerate(streams):
    assert ok("workstream", "show", key)["item"]["title"] == f"saved-{i}"

parent = streams[0]
children = [ok("add", "--title", f"sibling-{i}", "--workstream", parent)["item"]["id"] for i in range(width)]
token = ok("workstream", "show", parent)["edit_token"]


def sibling(i):
    body = {"reason": "edit sibling", "operations": [
        {"op": "task.update", "id": children[i], "value": {"title": f"child-{i}"}}]}
    return ok("workstream", "edit", parent, *condition(token), body=body)


race(sibling)
for i, key in enumerate(children):
    assert ok("show", key)["item"]["title"] == f"child-{i}"

keys = [f"KEY_{i}" for i in range(width)]
race(lambda i: ok("set", keys[i], "--value", str(i), domain="var"))
for i, key in enumerate(keys):
    assert ok("get", key, domain="var")["value"] == str(i)
seen = [ok("revision", "--key", key, domain="values")["edit_token"] for key in keys]
race(lambda i: ok("set", keys[i], "--value", f"saved-{i}", *condition(seen[i]), domain="var"))
for i, key in enumerate(keys):
    assert ok("get", key, domain="var")["value"] == f"saved-{i}"
print("Eight first-attempt task, workstream, sibling and value edits persisted with one winner per conflicting race")
