"""Packaged provider failure/recovery and WebSocket frames without public DNS."""

from concurrent.futures import ThreadPoolExecutor
import copy
import json
import os
from pathlib import Path
import signal
import socket
import sys
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from network_fixture import NetworkFixture, WebSocket


fixture = NetworkFixture()
fakebin = fixture.home / "provider-bin"
fakebin.mkdir()
mode = fixture.home / "provider-mode"
mode.write_text("active")
provider = fakebin / "cloudflared"
provider.write_text(f'''#!/usr/bin/env python3
import os,sys,time
from pathlib import Path
from urllib.parse import urlparse
assert sys.argv[1:4]==['tunnel','--no-autoupdate','--url']
if Path({str(mode)!r}).read_text()=='fail':raise SystemExit(7)
port=urlparse(sys.argv[4]).port
Path({str(fakebin)!r},str(port)+'.pid').write_text(str(os.getpid()))
print('https://fault-fixture.trycloudflare.com',file=sys.stderr,flush=True)
while True:time.sleep(1)
''')
provider.chmod(0o700)
fixture.env["PATH"] = str(fakebin) + ":" + fixture.env["PATH"]


def start(request_id=None, **kwargs):
    options = ["--auth-stdin"] if kwargs.get("auth") else ["--no-auth"]
    return fixture.api("expose", "start", "app", "--global", "--provider", "cloudflared", *options,
                       "--request-id", request_id or str(uuid.uuid4()), **kwargs)


def wait_until(check, message):
    deadline = time.monotonic() + 6
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(.05)
    raise AssertionError(message)


def gone(pid):
    try:
        os.kill(pid, 0)
        return False
    except ProcessLookupError:
        return True


with fixture.network():
    mode.write_text("fail")
    failed_request = str(uuid.uuid4())
    registry = fixture.state / "data/ports/registry.json"
    before = json.loads(registry.read_text())
    start(request_id=failed_request, error="cloudflared_exited_without_url")
    assert fixture.api("expose", "list", "--all-profiles")["items"] == []
    after = json.loads(registry.read_text())
    assert after["network"]["pins"] == before["network"]["pins"]
    assert after["reservations"] == before["reservations"]
    mode.write_text("active")
    start(request_id=failed_request, error="cloudflared_exited_without_url")
    assert fixture.api("expose", "list", "--all-profiles")["items"] == []
    first = start(auth="reader:CLOUD_FAULT_AUTH_CANARY\n")["item"]
    sibling = start()["item"]
    first_ws, sibling_ws = None, None
    try:
        first_ws = WebSocket(first, "reader:CLOUD_FAULT_AUTH_CANARY")
        sibling_ws = WebSocket(sibling)
        owned_pid = int((fakebin / f'{first["origin_port"]}.pid').read_text())
        os.kill(owned_pid, signal.SIGKILL)
        wait_until(lambda: fixture.api("expose", "status", first["id"])["item"]["state"] == "recovery_required",
                   "provider crash did not revoke exposure")
        first_ws.assert_closed()
        sibling_ws.echo()
        assert fixture.request(sibling)[0] == 200
        fixture.mutate("expose", "stop", first["id"])

        crashed = start(auth="reader:CLOUD_FAULT_AUTH_CANARY\n")["item"]
        daemon_ws = WebSocket(crashed, "reader:CLOUD_FAULT_AUTH_CANARY")
        try:
            fixture.kill_daemon()
            daemon_ws.assert_closed()
            sibling_ws.assert_closed()
            for item in (sibling, crashed):
                pid = int((fakebin / f'{item["origin_port"]}.pid').read_text())
                wait_until(lambda: gone(pid), "daemon crash left provider process alive")
            assert fixture.api("expose", "status", crashed["id"])["item"]["state"] == "auth_required"
            fixture.mutate("proxy", "start")
            for item in (sibling, crashed):
                fixture.mutate("expose", "stop", item["id"])
                assert fixture.api("expose", "status", item["id"])["item"]["state"] == "stopped"
        finally:
            daemon_ws.close()
    finally:
        if first_ws:
            first_ws.close()
        if sibling_ws:
            sibling_ws.close()
    # A recycled display name must never recycle the identity behind an operation or pin.
    old_route = fixture.api("proxy", "list", "--global")["items"][0]
    old_start, old_stop = str(uuid.uuid4()), str(uuid.uuid4())
    old = start(request_id=old_start)["item"]
    blocked = fixture.mutate("proxy", "rm", "app", "--global", error="pinned")
    recovery = blocked["details"]["remedies"][0]
    assert recovery["state"] == "ready"
    argv = recovery["argv"]
    assert argv == ["devtools", "--isolated-root", str(fixture.state), "expose", "stop", old["id"]]
    fixture.api(*argv[3:], "--request-id", old_stop)
    with socket.socket() as probe:
        probe.settimeout(.5)
        assert probe.connect_ex(("127.0.0.1", old["origin_port"])) != 0, "deleted exposure retained its bridge"
    fixture.mutate("proxy", "rm", "app", "--global")
    fixture.mutate("proxy", "add", "app", str(old_route["target_port"]), "--global", "--host", "app.localhost")
    fixture.mutate("proxy", "up", "app", "--global")
    new_route = fixture.api("proxy", "list", "--global")["items"][0]
    assert old_route["route_id"] != new_route["route_id"]
    start(request_id=old_start, error="request_conflict")
    new = start()["item"]
    replay = fixture.api("expose", "stop", old["id"], "--request-id", old_stop)
    assert replay["replayed"] and fixture.request(new)[0] == 200
    assert fixture.api("expose", "status", old["id"])["item"]["state"] == "stopped"
    # New origins may reuse freed ports; ownership and authority remain generation-bound.
    assert new["route_ref"]["route_id"] != old["route_ref"]["route_id"]
    fixture.mutate("expose", "stop", new["id"])
    markers = list((fixture.state / "data/exposure-providers").glob("*.json"))
    assert markers and all(json.loads(path.read_text())["state"] == "stopped" for path in markers)
    assert all(b"CLOUD_FAULT_AUTH_CANARY" not in path.read_bytes() for path in fixture.state.rglob("*") if path.is_file())
    fixture.mutate("proxy", "down", "app", "--global")  # Failed/crashed sessions released every pin.
    print("SIMULATED Cloudflared: packaged start-failure rollback, WebSocket isolation, provider/daemon SIGKILL cleanup/auth loss, route deletion/recreation and stale operation/pin isolation passed; public ingress remains separate")

# Separate data directories cannot see each other's reservations, so commands
# that start together choose the same origin port.
peers = [copy.copy(fixture) for _ in range(3)]
for number, peer in enumerate(peers):
    peer.state = fixture.home / f"peer-{number}"
with peers[0].network(), peers[1].network(), peers[2].network(), ThreadPoolExecutor(len(peers)) as pool:
    for _ in range(3):
        items = list(pool.map(lambda peer: peer.mutate("expose", "start", "app", "--global", "--provider", "cloudflared", "--no-auth")["item"], peers))
        assert len({item["origin_port"] for item in items}) == len(peers), items
        for peer, item in zip(peers, items):
            assert item["state"] == "active" and peer.request(item)[0] == 200, item
            peer.mutate("expose", "stop", item["id"])
    print("SIMULATED Cloudflared: simultaneous starts from separate data directories each opened their own origin")
