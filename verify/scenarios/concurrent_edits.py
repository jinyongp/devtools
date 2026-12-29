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


def invoke(*args, context=None):
    env = os.environ.copy()
    if context:
        env["DEVTOOLS_TASK_CONTEXT"] = context
    result = subprocess.run([binary, "--format", "json", "task", *args, "--profile", "concurrent"],
                            capture_output=True, env=env, timeout=30)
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
