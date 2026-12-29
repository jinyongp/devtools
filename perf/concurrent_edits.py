"""Paired installed-CLI contention samples. Only operates on disposable Linux fixtures."""
import argparse
import concurrent.futures
import hashlib
import json
import math
from pathlib import Path
import platform
import shutil
import statistics
import subprocess
import tempfile
import threading
import time

import run


def summary(samples):
    completed = [s for s in samples if s["complete"]]
    elapsed = sorted(s["seconds"] for s in completed)
    result = {"failed_batches": len(samples) - len(completed), "completed_batches": len(completed)}
    if elapsed:
        result.update(median=statistics.median(elapsed), p95=elapsed[math.ceil(.95 * len(elapsed)) - 1],
                      maximum=max(elapsed), throughput=sum(len(s["requests"]) for s in completed) / sum(elapsed))
    return result


def call(binary, root, *args, context=None, profile="perf"):
    env = run.isolated_env(root)
    if context:
        env["DEVTOOLS_TASK_CONTEXT"] = context
    p = subprocess.run([binary, "--format", "json", *args, "--profile", profile],
                       env=env, cwd=root, capture_output=True, timeout=90)
    response = json.loads(p.stdout or p.stderr)
    if response["ok"] and not p.returncode:
        return response["data"]
    if p.returncode == 3 and response["error"]["code"] in ("revision_conflict", "value_revision_conflict"):
        return None
    raise RuntimeError(f"{args[0]} failed ({p.returncode}, {response.get('error', {}).get('code')})")


def measure(binary, root, ids, case, scoped):
    run.assert_owned(root)

    def cli(*args, **opts):
        return call(binary, root, *args, **opts)

    if case == "cross":
        ids = ids[:3]
        if len(ids) != 3:
            raise ValueError("cross requires three workers")
        cli("task", "add", "--title", "reader", profile="reader")
    claims = [cli("task", "claim", key) for key in ids] if case == "checkpoint" else []
    start = []
    gate = threading.Barrier(len(ids), action=lambda: start.append(time.monotonic()), timeout=30)

    def worker(i):
        key = ids[i]
        observed = cli("task", "show", key) if case == "edit" else None
        gate.wait()
        attempts = 0
        while True:
            attempts += 1
            if case == "edit":
                condition = ("--if-match", observed["item"]["edit_token"]) if scoped else (
                    "--if-revision", str(observed["revision"]))
                value = cli("task", "update", key, "--title", f"edited-{i}", *condition)
            elif case == "add":
                value = cli("task", "add", "--title", f"added-{i}")
            elif case == "claim":
                value = cli("task", "claim", key)
            elif case == "checkpoint":
                value = cli("task", "checkpoint", claims[i]["run"]["id"], "--summary", f"step-{i}",
                            context=claims[i]["context"])
            elif case == "history" or (case == "cross" and i == 0):
                value = cli("task", "history", ids[0], "--limit", "5")
            elif case == "cross" and i == 2:
                value = cli("task", "list", profile="reader")
            elif case == "cross" or case == "value":
                value = cli("var", "set", f"NAME_{i}", "--value", f"value-{i}", profile="writer")
            else:
                raise ValueError(case)
            if value is not None or attempts >= len(ids) + 1:
                break
            if case == "edit":
                observed = cli("task", "show", key)
        elapsed = time.monotonic() - start[0]
        return elapsed, attempts, value

    def verify(i, result):
        key = ids[i]
        elapsed, attempts, value = result
        if value is None:
            return {"seconds": elapsed, "attempts": attempts, "ok": False}
        if case in ("add", "edit"):
            actual = cli("task", "show", value["item"]["id"])["item"]
            valid = actual["title"] == (f"added-{i}" if case == "add" else f"edited-{i}")
        elif case == "claim":
            valid = cli("task", "show", key)["item"]["current_run"]["id"] == value["run"]["id"]
        elif case == "checkpoint":
            valid = value["changed"] and key in value["affected_ids"]
        elif case == "value" or (case == "cross" and i == 1):
            valid = cli("var", "get", f"NAME_{i}", profile="writer")["value"] == f"value-{i}"
        else:
            valid = bool(value["items"])
        return {"seconds": elapsed, "attempts": attempts, "ok": valid}

    with concurrent.futures.ThreadPoolExecutor(max_workers=len(ids)) as pool:
        results = list(pool.map(worker, range(len(ids))))
        rows = list(pool.map(verify, range(len(ids)), results))
    return {"seconds": max(r["seconds"] for r in rows), "requests": rows,
            "first_success": sum(r["ok"] and r["attempts"] == 1 for r in rows),
            "retries": sum(r["attempts"] - 1 for r in rows), "complete": all(r["ok"] for r in rows)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("baseline", "candidate"):
        parser.add_argument(name, type=lambda p: Path(p).resolve(strict=True))
    parser.add_argument("--case", choices=["edit", "add", "claim", "checkpoint", "history", "cross", "value"],
                        default="edit")
    parser.add_argument("--strict", action="store_true", help="Use whole-profile guards on both arms")
    parser.add_argument("--size", type=run.positive, default=100)
    parser.add_argument("--width", type=run.positive, default=8)
    parser.add_argument("--history", type=run.nonnegative, default=0)
    parser.add_argument("--completed", type=run.nonnegative, default=0)
    parser.add_argument("--body-kib", type=run.nonnegative, default=0)
    parser.add_argument("--warmup", type=run.nonnegative, default=3)
    parser.add_argument("--runs", type=run.positive, default=30)
    a = parser.parse_args()
    if a.width > a.size or (a.case == "cross" and a.width != 3):
        parser.error("width must fit the fixture and cross requires --width 3")
    arms = {"baseline": a.baseline, "candidate": a.candidate}
    samples = {k: [] for k in arms}
    with tempfile.TemporaryDirectory(prefix="dvt-bench-") as scratch:
        temp = Path(scratch).resolve()
        seed = temp / "fixture"
        run.execute(["go", "build", "-o", seed, "./perf/fixture"], cwd=run.REPO)
        original = temp / "source"
        original.mkdir(mode=0o700)
        (original / ".devtools-perf").touch(mode=0o600)
        run.assert_owned(original)
        rows = json.loads(run.execute([seed, "--root", original, "--size", str(a.size),
                                       "--history", str(a.history), "--body-kib", str(a.body_kib),
                                       "--completed-workstreams", str(a.completed)],
                                      cwd=run.REPO, env=run.isolated_env(original)))
        ids = rows["all_task_ids"][:a.width]
        print(json.dumps({"system": platform.platform(), "filesystem": run.execute(
            ["stat", "-f", "-c", "%T", temp]).strip(), "input": vars(a),
            "sha256": {k: hashlib.sha256(b.read_bytes()).hexdigest() for k, b in arms.items()}},
                         default=str), flush=True)
        for pair in range(-a.warmup, a.runs):
            for name in (reversed(arms) if pair % 2 else arms):
                with tempfile.TemporaryDirectory(dir=temp) as path:
                    root = Path(path)
                    shutil.copytree(original, root, dirs_exist_ok=True)
                    try:
                        s = measure(arms[name], root, ids, a.case, not a.strict and name == "candidate")
                    except (subprocess.TimeoutExpired, RuntimeError) as exc:
                        s = {"complete": False, "error": type(exc).__name__}
                    if pair >= 0:
                        samples[name].append(s)
                    print(json.dumps(dict(s, arm=name, pair=pair)), flush=True)
        print(json.dumps({k: summary(v) for k, v in samples.items()}))
        if any(not r["complete"] for v in samples.values() for r in v):
            raise SystemExit(1)


if __name__ == "__main__":
    main()
