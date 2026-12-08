"""Replace a live managed service with a populated, multi-profile execution store."""
import gzip
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import time
import uuid


def private_directory_factory(template):
    if os.name != "nt":
        return lambda path: path.mkdir(mode=0o700)

    import ctypes
    from ctypes import wintypes

    class SecurityAttributes(ctypes.Structure):
        _fields_ = [("length", wintypes.DWORD), ("descriptor", ctypes.c_void_p),
                    ("inherit_handle", wintypes.BOOL)]

    # Copy the ACL from the real execution created by the installed CLI.
    get_security = ctypes.WinDLL("advapi32", use_last_error=True).GetFileSecurityW
    get_security.argtypes = [wintypes.LPCWSTR, wintypes.DWORD, ctypes.c_void_p,
                             wintypes.DWORD, ctypes.POINTER(wintypes.DWORD)]
    get_security.restype = wintypes.BOOL
    owner_and_dacl = 0x1 | 0x4
    required = wintypes.DWORD()
    get_security(str(template), owner_and_dacl, None, 0, ctypes.byref(required))
    descriptor = ctypes.create_string_buffer(required.value)
    if not get_security(str(template), owner_and_dacl, descriptor, required.value, ctypes.byref(required)):
        raise ctypes.WinError(ctypes.get_last_error())
    create = ctypes.WinDLL("kernel32", use_last_error=True).CreateDirectoryW
    create.argtypes = [wintypes.LPCWSTR, ctypes.POINTER(SecurityAttributes)]
    create.restype = wintypes.BOOL

    def mkdir(path, descriptor=descriptor):
        security = SecurityAttributes(ctypes.sizeof(SecurityAttributes), ctypes.addressof(descriptor), False)
        if not create(str(path), ctypes.byref(security)):
            raise ctypes.WinError(ctypes.get_last_error())

    return mkdir


def seed_history(data, project, count, predecessor):
    # Generate the same versioned metadata and content-addressed bodies that a
    # completed run writes. Starting thousands of child processes would test
    # fixture setup time rather than execution discovery.
    ended = "2025-01-02T03:04:05Z"
    profiles = [f"history-{number}" for number in range(32)]
    for profile in profiles:
        (project.parent / profile).mkdir()
    records = data / "processes"
    bodies = data / "retained-bodies"
    private_mkdir = private_directory_factory(records / predecessor)
    for number in range(1, count + 1):
        execution = str(uuid.UUID(int=number, version=4))
        profile = profiles[number % len(profiles)]
        record = {
            "id": execution, "profile": profile, "directory": str(project.parent / profile),
            "command": "web", "mode": "managed", "state": "exited", "exit_code": 0,
            "created_at": ended, "started_at": ended, "ended_at": ended,
            "cleanup": {"state": "complete", "scope": "process_group"},
        }
        body = json.dumps(record).encode()
        digest = hashlib.sha256(b"process_record\0" + body).hexdigest()
        reference = {"version": 1, "kind": "process_record", "digest": digest, "bytes": len(body)}
        body_file = bodies / digest
        body_file.write_bytes(b"DTRBODY1" + gzip.compress(body, compresslevel=1))
        if os.name != "nt":
            body_file.chmod(0o600)
        directory = records / execution
        private_mkdir(directory)
        metadata = directory / "record.json"
        metadata.write_text(json.dumps({"storage_version": 2, "metadata": record, "body": reference}))
        if os.name != "nt":
            metadata.chmod(0o600)


def exercise(binary, root, count, observe_baseline):
    project = root / "project"
    project.mkdir()
    state = root / "state"
    ready = project / "ready"
    script = project / "serve.py"
    script.write_text(
        "import os, pathlib, socket, sys\n"
        "with socket.socket() as server:\n"
        "    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)\n"
        "    server.bind(('127.0.0.1', int(os.environ['PORT'])))\n"
        "    server.listen()\n"
        "    marker = pathlib.Path('ready')\n"
        "    temporary = marker.with_suffix('.new')\n"
        "    temporary.write_text(str(server.getsockname()[1]))\n"
        "    temporary.replace(marker)\n"
        "    if len(sys.argv) > 1:\n"
        "        print('replacement-ready', flush=True)\n"
        "    connection, _ = server.accept()\n"
        "    connection.close()\n"
    )
    (project / "devtools.toml").write_text(
        'profile = "target"\n[ports.web]\n[commands.web]\n'
        'inject = false\nserve = ["web"]\nexec = ' + json.dumps([sys.executable, str(script)]) +
        '\n[commands.web.bind]\nPORT = {port = "web"}\n'
    )
    argv = [str(binary), "--format", "json", "--isolated-root", str(state)]

    def run(*args, timeout=20):
        return subprocess.run([*argv, *args], cwd=project, capture_output=True, text=True, timeout=timeout)

    def read(*args):
        result = run(*args)
        assert result.returncode == 0, (args, result.stdout, result.stderr)
        return json.loads(result.stdout)["data"]

    def await_port():
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline and not ready.exists():
            time.sleep(.05)
        return int(ready.read_text())

    def replace(previous, original_port, label, wait_seconds):
        ready.unlink()
        started = time.monotonic()
        with subprocess.Popen([*argv, "run", "--no-proxy", "--replace", "web", "successor"],
                              cwd=project, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as child:
            try:
                deadline = started + wait_seconds
                while time.monotonic() < deadline and child.poll() is None and not ready.exists():
                    time.sleep(.02)
                if ready.exists():
                    assert int(ready.read_text()) == original_port
                    socket.create_connection(("127.0.0.1", original_port), timeout=2).close()
                stdout, stderr = child.communicate(timeout=5)
            finally:
                if child.poll() is None:
                    child.terminate()
                    child.communicate(timeout=5)
        print(f"{label}: {time.monotonic() - started:.3f}s, exit {child.returncode}", flush=True)
        if observe_baseline and child.returncode != 0:
            assert child.returncode == 3, (stdout, stderr)
            error = json.loads(stderr)["error"]
            assert error["code"] == "deadline_exceeded", error
            assert any(f"{stage} the execution to replace" in error["message"]
                       for stage in ("finding", "verifying")), error
            assert error["details"]["effects"] == "none", error
            assert read("process", "status", previous)["item"]["state"] == "running"
        else:
            assert (child.returncode, stdout, stderr) == (0, "replacement-ready\n", ""), (stdout, stderr)
            assert read("process", "status", previous)["item"]["cleanup"]["state"] == "complete"

    previous = read("process", "start", "--no-proxy", "web")["item"]["id"]
    try:
        original_port = await_port()
        print(f"Seeding {count} completed execution records", flush=True)
        seed_history(state / "data", project, count, previous)
        direct = time.monotonic()
        assert read("process", "status", previous)["item"]["state"] == "running"
        print(f"Direct lookup: {time.monotonic() - direct:.3f}s with {count} records across 32 profiles", flush=True)
        replace(previous, original_port, "First replacement", 35)
        if not observe_baseline:
            ready.unlink()
            started = time.monotonic()
            previous = read("process", "start", "--no-proxy", "web")["item"]["id"]
            assert await_port() == original_port
            print(f"Indexed managed start: {time.monotonic() - started:.3f}s", flush=True)
            replace(previous, original_port, "Indexed replacement", 20)
    finally:
        read("process", "stop", previous)


if __name__ == "__main__":
    import argparse
    import tempfile

    parser = argparse.ArgumentParser()
    parser.add_argument("binary", type=Path)
    parser.add_argument("--records", type=int, default=64000)
    parser.add_argument("--observe-baseline", action="store_true")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="dvt-replace-history-") as temporary:
        exercise(args.binary.resolve(), Path(temporary).resolve(), args.records, args.observe_baseline)
