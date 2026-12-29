"""Installed listener and sharing start failures: rollback, retry, and live sibling isolation."""

import copy
import json
import os
from pathlib import Path
import socket
import ssl
import sys
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from network_fixture import NetworkFixture, WebSocket, free_port


fixture = NetworkFixture()
with fixture.network():
    certificate = fixture.home / "public-ca.pem"
    fixture.api("proxy", "ca", "export", "--output", str(certificate))
    context = ssl.create_default_context(cafile=str(certificate))
    sibling = {"origin_port": fixture.tls_port, "url": f"https://app.localhost:{fixture.tls_port}"}
    live = WebSocket(sibling, tls_context=context)
    try:
        http_port, tls_port = free_port(), free_port()
        while tls_port == http_port:
            tls_port = free_port()
        fixture.mutate("proxy", "configure", "--listener", "preview",
                       "--http-address", f"127.0.0.1:{http_port}",
                       "--https-address", f"127.0.0.1:{tls_port}")
        operation = str(uuid.uuid4())
        with socket.socket() as busy:
            busy.bind(("127.0.0.1", tls_port))
            busy.listen()
            failure = fixture.api("proxy", "start", "--listener", "preview", "--request-id", operation,
                                  error="port_in_use")
            facts = failure["details"]["facts"]
            assert f"HTTPS address 127.0.0.1:{tls_port}" in failure["message"], failure
            assert facts["port"] == tls_port, facts
            assert any(process["pid"] == os.getpid() for process in facts["listener"]["processes"]), facts
            # Opening HTTP succeeded before TLS failed; that first socket must roll back.
            with socket.socket() as probe:
                probe.bind(("127.0.0.1", http_port))
            live.echo()
            fresh = WebSocket(sibling, tls_context=context)
            fresh.close()
            assert not fixture.api("proxy", "status", "--listener", "preview")["item"]["running"]
        started = fixture.api("proxy", "start", "--listener", "preview", "--request-id", operation)
        assert started["item"]["running"]
        assert fixture.api("proxy", "start", "--listener", "preview", "--request-id", operation)["replayed"]
        fixture.mutate("proxy", "stop", "--listener", "preview")
        live.echo()
        fixture.mutate("proxy", "start", "--listener", "preview")
        live.echo()
        assert fixture.api("proxy", "status")["item"]["running"]
        assert fixture.api("proxy", "ca", "status")["item"]["present"]
        print("Installed listener: second-socket failure rolls back HTTP, same request retries, sibling TLS/WebSocket survives failure/stop/restart")
    finally:
        live.close()

# Sharing on the LAN needs a listener that other devices can reach.
fixture = copy.copy(fixture)
fixture.state = fixture.home / "shared"
with fixture.network(wildcard=True):
    fixture.mutate("proxy", "add", "other", str(free_port()), "--global", "--host", "other.localhost")
    fixture.mutate("proxy", "up", "other", "--global")

    def share(name, request, **kwargs):
        return fixture.api("expose", "start", name, "--global", "--provider", "lan", "--alias", "shared.local",
                           "--no-auth", "--request-id", request, **kwargs)

    def expect(*ids):
        found = [item["id"] for item in fixture.api("expose", "list", "--all-profiles")["items"]]
        assert found == list(ids), found
        pins = json.loads((fixture.state / "data/ports/registry.json").read_text())["network"].get("pins") or []
        assert [pin["id"] for pin in pins] == list(ids), pins

    first = share("app", str(uuid.uuid4()))["item"]
    refused = str(uuid.uuid4())
    share("other", refused, error="host_conflict")
    expect(first["id"])
    fixture.mutate("expose", "stop", first["id"])
    second = share("other", refused)["item"]
    assert second["state"] == "active", second
    fixture.mutate("expose", "stop", second["id"])
    # The refused start must not have kept the route it was meant to share.
    fixture.mutate("proxy", "down", "other", "--global")
    fixture.mutate("proxy", "rm", "other", "--global")

    fixture.mutate("proxy", "stop")
    blocked = str(uuid.uuid4())
    with socket.socket() as busy:
        busy.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        busy.bind(("0.0.0.0", fixture.http_port))
        busy.listen()
        share("app", blocked, error="port_in_use")
        expect()
    third = share("app", blocked)["item"]
    assert third["state"] == "active", third
    fixture.mutate("expose", "stop", third["id"])
    print("Installed sharing: a refused alias and a busy listener release the route, and the same request starts once the cause is gone")
