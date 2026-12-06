import fcntl
import json
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import time
import uuid

home = Path.home()
root = home / "project"
root.mkdir()
env = dict(os.environ, PATH=str(home / ".local/bin") + ":" + os.environ["PATH"])

def execute(*args, expected=0):
    result = subprocess.run(args, cwd=root, env=env, text=True, capture_output=True, timeout=20)
    assert result.returncode == expected, (args, result.returncode, result.stdout, result.stderr)
    payload = result.stdout if expected == 0 else result.stderr
    return json.loads(payload)["data" if expected == 0 else "error"]

execute("sh", os.environ["DEVTOOLS_TEST_INSTALLER"], "install",
        "--version", "0.0.0-test.1", "--source", os.environ["DEVTOOLS_TEST_RELEASES"])
execute("devtools", "init", "--profile", "probe")
execute("devtools", "var", "set", "READY", "--value", "yes")

data_root = Path(execute("devtools", "project", "inspect")["paths"]["data"])
lock_dir = data_root / ".maintenance"
lock_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
lock_path = lock_dir / "lock"
fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
lock = os.fdopen(fd, "r+")
fcntl.flock(lock, fcntl.LOCK_EX)

def interrupt_while_locked(*args):
    process = subprocess.Popen(
        ["devtools", *args],
        cwd=root,
        env=env,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        time.sleep(0.12)
        assert process.poll() is None, (args, "request crossed the held lock")
        process.send_signal(signal.SIGINT)
        stdout, stderr = process.communicate(timeout=4)
    finally:
        if process.poll() is None:
            process.kill()
            process.wait(timeout=2)
    assert process.returncode == 130, (args, process.returncode, stdout, stderr)
    error = json.loads(stderr)["error"]
    assert error["code"] == "canceled", (args, error)
    return error

try:
    interrupt_while_locked("var", "list")
    interrupt_while_locked("task", "list")
finally:
    fcntl.flock(lock, fcntl.LOCK_UN)
    lock.close()

with (root / "devtools.toml").open("a", encoding="utf-8") as config:
    config.write(
        '\n[ports.web]\n[commands.web]\ninject = false\nserve = ["web"]\nexec = '
        + json.dumps([sys.executable, "-c", "import time; print('READY', flush=True); time.sleep(60)"])
        + "\n"
    )
request_id = str(uuid.uuid4())
predecessor = execute("devtools", "process", "start", "--no-proxy", "web",
                      "--request-id", request_id)["item"]["id"]
try:
    missing = home / "missing-project"
    missing.mkdir()
    (missing / "devtools.toml").write_text('profile = "probe"\n[ports.other]\n')
    execute("devtools", "port", "allocate", "other", "--dir", str(missing))
    missing.rename(home / "moved-project")
    with (data_root / ".retained-bodies.lock").open("rb") as retained:
        fcntl.flock(retained, fcntl.LOCK_EX)
        for args in (
            ("run", "--replace", "--no-proxy", "web"),
            ("process", "check", predecessor),
            ("process", "request", "show", request_id),
            ("profile", "list"),
            ("cleanup", "preview"),
            ("port", "prune", "--profile", "probe"),
        ):
            failure = interrupt_while_locked("--format", "json", *args)
            assert failure["details"]["effects"] == "none", (args, failure)
        readiness = execute("devtools", "process", "wait", predecessor, "--timeout", "80ms", expected=3)
        assert readiness["code"] == "readiness_timeout", readiness
    assert execute("devtools", "process", "status", predecessor)["item"]["state"] == "running"
    locations = execute("devtools", "instance", "list", "--profile", "probe")["items"]
    assert any(item["directory"] == str(missing) for item in locations), locations
finally:
    execute("devtools", "process", "stop", predecessor, "--request-id", str(uuid.uuid4()))

foreground = subprocess.Popen(
    ["devtools", "--format", "json", "run", "--no-proxy", "web"], cwd=root, env=env,
    text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True,
)
try:
    ready, _, _ = select.select([foreground.stdout], [], [], 5)
    assert ready and foreground.stdout.readline().strip() == "READY"
    with (data_root / ".retained-bodies.lock").open("rb") as retained:
        fcntl.flock(retained, fcntl.LOCK_EX)
        foreground.send_signal(signal.SIGINT)
        _, stderr = foreground.communicate(timeout=5)
        assert foreground.returncode == 130, (foreground.returncode, stderr)
        error = json.loads(stderr)["error"]
        assert error["code"] == "canceled" and error["details"]["effects"] == "unknown", error
finally:
    if foreground.poll() is None:
        os.killpg(foreground.pid, signal.SIGKILL)
        foreground.wait(timeout=2)

stdin_process = subprocess.Popen(
    [
        "devtools", "task", "add", "--stdin",
        "--request-id", "11111111-1111-4111-8111-111111111111",
    ],
    cwd=root,
    env=env,
    text=True,
    stdin=subprocess.PIPE,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
)
try:
    time.sleep(0.12)
    assert stdin_process.poll() is None, "task stdin unexpectedly completed before input"
    stdin_process.send_signal(signal.SIGINT)
    stdin_process.wait(timeout=2)
    assert stdin_process.returncode == 130, stdin_process.returncode
    error = json.loads(stdin_process.stderr.read())["error"]
    assert error["code"] == "canceled", error
finally:
    if stdin_process.stdin is not None:
        stdin_process.stdin.close()
    if stdin_process.poll() is None:
        stdin_process.kill()
        stdin_process.wait(timeout=2)

assert execute("devtools", "var", "list")["profile"] == "probe"
assert execute("devtools", "task", "list")["profile"] == "probe"
print("Installed maintenance-lock, retained-record, and open-stdin cancellation verified")
