"""Exercise protocol 29 and 32 CLI processes on one private v3 generation."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import subprocess
import tempfile
import uuid


def exercise(old, new, home):
    env = {k: v for k, v in os.environ.items() if not k.startswith("DEVTOOLS_")}
    env.update(HOME=str(home), XDG_DATA_HOME=str(home / "data"), XDG_CONFIG_HOME=str(home / "config"),
               XDG_CACHE_HOME=str(home / "cache"), XDG_RUNTIME_DIR=str(home / "runtime"))
    store = str(home / "store")

    def api(binary, *args, context=None, error=None, stdin=None):
        child = env if context is None else dict(env, DEVTOOLS_TASK_CONTEXT=context)
        r = subprocess.run([binary, "--isolated-root", store, "--format", "json", *args],
                           input=stdin, text=True, env=child, cwd=home, capture_output=True, timeout=60)
        response = json.loads(r.stdout or r.stderr)
        code = response.get("error", {}).get("code")
        assert code == error and response["ok"] == (r.returncode == 0) == (not error), (args[0], args[1:2], code)
        if not error:
            return response["data"]

    def request():
        return ["--request-id", str(uuid.uuid4())]

    assert api(old, "version")["protocol_version"] == 29
    assert api(new, "version")["protocol_version"] == 32
    scope = ["--profile", "previous"]
    empty = ["task", "claim", *scope, *request()]
    assert not api(old, *empty)["claimed"]
    create = ["task", "add", "--title", "previous", *scope, *request()]
    key = api(old, *create)["item"]["id"]
    assert api(new, *create)["replayed"]
    replay = api(new, *empty)
    assert replay["replayed"] and not replay["claimed"] and replay["revision"] == 0

    show = ["task", "show", key, *scope]
    seen = api(new, *show)
    add = ["task", "add", "--title", "new", *scope, *request()]
    api(new, *add)
    assert api(old, *add)["replayed"]
    update = ["task", "update", key, "--title", "current", *scope]
    api(old, *update, "--if-revision", str(seen["revision"]), *request(), error="revision_conflict")
    guarded = [*update, "--if-match", seen["edit_token"], *request()]
    api(new, *guarded)
    assert api(old, *show)["item"]["title"] == "current"
    assert api(new, *guarded)["replayed"]

    claim = api(old, "task", "claim", key, *scope, *request())
    run = claim["run"]["id"]
    for binary in (new, old):
        api(binary, "task", "checkpoint", run, "--summary", "progress", *scope,
            *request(), context=claim["context"])
    snapshot, = Path(store).rglob("snapshot.json")
    snapshot.unlink()
    assert api(new, *show)["item"]["current_run"]["id"] == run
    api(new, "task", "release", run, "--summary", "saved", *scope, *request(), context=claim["context"])
    assert snapshot.is_file()
    assert api(old, *show)["item"]["running"] is False
    with ThreadPoolExecutor(2) as pool:
        writes = list(pool.map(lambda b: api(b, "task", "add", "--title", "peer", *scope, *request()),
                               [old, new]))
    expected = {w["item"]["id"] for w in writes}
    for binary in (new, old):
        items = api(binary, "task", "list", *scope)["items"]
        assert len(items) == 4 and expected <= {i["id"] for i in items}

    api(old, "var", "set", "MODE", "--value", "old", *scope)
    slot = api(new, "values", "revision", "--key", "MODE", *scope)
    api(old, "var", "set", "OTHER", "--value", "other", *scope)
    change = ["var", "set", "MODE", "--value", "new", "--if-match", slot["edit_token"], *scope, *request()]
    api(new, *change)
    assert api(new, *change)["replayed"]
    assert api(old, "var", "get", "MODE", *scope)["value"] == "new"
    password = "synthetic-compatibility-passphrase\n"
    archive = api(new, "backup", "create", "--passphrase-stdin", stdin=password)["item"]["path"]
    restore = ["backup", "restore", "--file", archive, *scope, "--as", "restored", "--passphrase-stdin"]
    plan = api(old, *restore, stdin=password)
    assert api(old, *restore, "--apply", plan["digest"], *request(), stdin=password)["applied"]
    assert len(api(new, "task", "list", "--profile", "restored")["items"]) == 4
    api(new, "task", "update", key, "--title", "stale", "--if-match", seen["edit_token"],
        "--profile", "restored", *request(), error="revision_conflict")
    api(old, "profile", "rename", "previous", "renamed")
    assert api(new, "var", "get", "OTHER", "--profile", "renamed")["value"] == "other"
    assert api(new, "task", "show", key, "--profile", "renamed")["item"]["title"] == "current"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("candidate", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="devtools-v3-compat-") as directory:
        exercise(args.baseline.resolve(), args.candidate.resolve(), Path(directory))
    print("Protocol 29 and 30 interoperation verified")
