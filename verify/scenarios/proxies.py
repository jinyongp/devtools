"""Installed local proxy: routes, daemon lifetime, reservation and live changes."""
import json
import os
from pathlib import Path
import shlex
import socket
import ssl
import subprocess
import time
import urllib.error
import urllib.request
import uuid

home = Path.home()
env = dict(os.environ, PATH=str(home / ".local/bin") + ":" + os.environ["PATH"])
main = home / "main"
feature = home / "feature"
main.mkdir()
feature.mkdir()

def execute(*args, cwd=main, expected=0):
    result = subprocess.run(args, cwd=cwd, env=env, text=True, capture_output=True, timeout=20)
    assert result.returncode == expected, (args, result.returncode, result.stdout, result.stderr)
    return json.loads(result.stdout if expected == 0 else result.stderr)

def api(*args, **kwargs):
    expected = kwargs.get("expected", 0)
    return execute("devtools", *args, **kwargs)["data" if expected == 0 else "error"]

def text_api(*args, cwd=main):
    return subprocess.run(["devtools", "--format", "text", *args], cwd=cwd, env=env,
                          text=True, capture_output=True, timeout=20, check=True).stdout

def mutate(action, *args, **kwargs):
    return api("proxy", action, *args, "--request-id", str(uuid.uuid4()), **kwargs)

def config(port, *, profile="shop", host="${instance.alias}.${profile}.localhost"):
    return f'''profile="{profile}"
[ports.web]
port={port}
strict=true
[proxies.app]
host="{host}"
port="web"
'''

def read(port, host, path="/", timeout=2):
    request = urllib.request.Request(f"http://127.0.0.1:{port}{path}", headers={"Host": host})
    return urllib.request.urlopen(request, timeout=timeout).read().decode()

def status(port, host, path="/"):
    try:
        read(port, host, path)
        return 200
    except urllib.error.HTTPError as error:
        return error.code

execute("sh", os.environ["DEVTOOLS_TEST_INSTALLER"], "install", "--version", "0.0.0-test.1", "--source", os.environ["DEVTOOLS_TEST_RELEASES"])
(main / "devtools.toml").write_text(config(24300))
(feature / "devtools.toml").write_text(config(24301))
server = home / "server.py"
server.write_text('''import socket,sys
port,label=int(sys.argv[1]),sys.argv[2]
s=socket.socket();s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1);s.bind(('127.0.0.1',port));s.listen()
while True:
 c,_=s.accept();data=b''
 while b'\\r\\n\\r\\n' not in data:data+=c.recv(4096)
 if b'GET /socket ' in data and b'Upgrade: websocket' in data:
  c.sendall(b'HTTP/1.1 101 Switching Protocols\\r\\nConnection: Upgrade\\r\\nUpgrade: websocket\\r\\n\\r\\n'+label.encode())
 else:
  body=label.encode();c.sendall(b'HTTP/1.1 200 OK\\r\\nContent-Length: '+str(len(body)).encode()+b'\\r\\nConnection: close\\r\\n\\r\\n'+body)
 c.close()
''')
for directory, alias in ((main, "main"), (feature, "feature")):
    api("port", "allocate", "web", cwd=directory)
    api("instance", "name", alias, cwd=directory)
servers = [subprocess.Popen(["python3", str(server), "24300", "main"], env=env), subprocess.Popen(["python3", str(server), "24301", "feature"], env=env)]
running = False
try:
    time.sleep(.1)
    started = mutate("start", "--port", "24400")
    running = True
    assert started["changed"] and not started["replayed"] and started["item"]["running"] and started["item"]["port"] == 24400
    assert read(24400, "main.shop.localhost") == "main"
    assert read(24400, "feature.shop.localhost") == "feature"
    healthy = text_api("proxy", "list", "--profile", "shop")
    assert healthy.count("2 routes (all ready).") == 1 and "Showing " not in healthy, healthy
    with socket.create_connection(("127.0.0.1", 24400), timeout=2) as connection:
        connection.sendall(b"GET /socket HTTP/1.1\r\nHost: main.shop.localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
        assert b"101 Switching Protocols" in connection.recv(4096)

    conflict = config(24301).replace('host="${instance.alias}.${profile}.localhost"', 'host="main.shop.localhost"')
    (feature / "devtools.toml").write_text(conflict)
    assert status(24400, "main.shop.localhost") == 503
    routes = [route for route in api("proxy", "list", "--profile", "shop")["items"] if route["host"] == "main.shop.localhost"]
    assert len(routes) == 2 and all(route["status"] == "host_conflict" for route in routes), routes
    (feature / "devtools.toml").write_text(config(24301))
    assert read(24400, "feature.shop.localhost") == "feature"

    servers[0].terminate();servers[0].wait(timeout=5)
    # The proxy waits up to two seconds for a restarting backend before it fails.
    refused_at = time.monotonic()
    try:
        read(24400, "main.shop.localhost", timeout=10)
        raise AssertionError("stopped backend answered")
    except urllib.error.HTTPError as error:
        assert time.monotonic() - refused_at < 5, "refused backend was not failed within the connect budget"
        body = error.read().decode()
        assert error.code == 502 and error.headers["X-Devtools-Proxy-Error"] == "connection_refused", (error.code, error.headers, body)
        assert error.headers["Server-Timing"] == 'devtools-proxy;desc="connection_refused"', error.headers
        assert "127.0.0.1:24300" in body and body.count("devtools run --proxy <command>") == 1, body
    # The daemon writes its snapshot at most every five seconds.
    deadline = time.monotonic() + 10
    while True:
        report = api("proxy", "errors")
        refused = [item for item in report["items"] or [] if item["category"] == "connection_refused"]
        if refused:
            break
        assert time.monotonic() < deadline, report
        time.sleep(.2)
    assert report["available"] and refused[0]["host"] == "main.shop.localhost" and refused[0]["listener"] == "default" and refused[0]["port"] == 24300 and refused[0]["failure"], report
    assert "main.shop.localhost (backend port 24300)" in report["next_actions"][0]["message"], report
    shown = text_api("proxy", "errors")
    assert shown.index("main.shop.localhost") < shown.index("Recorded by the proxy") and "Next: " in shown and "Connection refused" in shown, shown
    assert read(24400, "feature.shop.localhost") == "feature"
    api("port", "release", "web")
    (main / "devtools.toml").write_text(config(24302))
    api("port", "allocate", "web")
    servers[0] = subprocess.Popen(["python3", str(server), "24302", "replacement"], env=env)
    time.sleep(.1)
    assert read(24400, "main.shop.localhost") == "replacement"
    assert api("proxy", "status")["item"]["started_at"] == started["item"]["started_at"]

    mutate("stop")
    running = False
    reserved = home / "reserved"
    reserved.mkdir()
    (reserved / "devtools.toml").write_text('profile="reserved"\n[ports.listener]\nport=24400\nstrict=true\n')
    assert api("port", "allocate", "listener", cwd=reserved, expected=3)["code"] == "port_in_use"
    assert mutate("start")["item"]["port"] == 24400
    running = True
    assert read(24400, "feature.shop.localhost") == "feature"
    if socket.has_ipv6:
        probe = socket.socket(socket.AF_INET6, socket.SOCK_STREAM)
        try:
            probe.bind(("::1", 0))
        except OSError:
            pass
        else:
            probe.close()
            with socket.create_connection(("::1", 24400), timeout=2) as ipv6:
                ipv6.sendall(b"GET / HTTP/1.1\r\nHost: feature.shop.localhost\r\nConnection: close\r\n\r\n")
                assert b"200 OK" in ipv6.recv(4096)
            probe = None
        finally:
            if probe is not None:
                probe.close()

    # Literal .localhost routes remain implicit across the real v2 -> v4 upgrade.
    registry = next(home.rglob("ports/registry.json"))
    before = json.loads(registry.read_text())
    assert before["version"] == 4
    normalized_assignments = before["assignments"]
    assert all(set(a) == {"instance_id", "name", "port"} for a in normalized_assignments)
    mutate("stop")
    running = False
    # Seed the historical joined format after stopping the daemon. New writes
    # already use v4, so normal setup alone cannot exercise legacy migration.
    instances = {i["instance_id"]: i for i in before["instances"]}
    legacy = {
        "version": 2,
        "instances": before["instances"],
        "assignments": [dict(instances[a["instance_id"]], name=a["name"], port=a["port"])
                        for a in normalized_assignments],
        "reservations": before["reservations"],
    }
    registry.write_text(json.dumps(legacy))
    legacy_bytes = registry.read_bytes()
    assert all(r["status"] == "ready" for r in api("proxy", "list", "--profile", "shop")["items"])
    assert registry.read_bytes() == legacy_bytes, "Read migrated the legacy registry"
    with socket.socket() as candidate:
        candidate.bind(("127.0.0.1", 0))
        tls_port = candidate.getsockname()[1]
    mutate("configure", "--http-address", "127.0.0.1:24400", "--https-address", f"127.0.0.1:{tls_port}")
    after = json.loads(registry.read_text())
    assert after["version"] == 4 and after["assignments"] == normalized_assignments
    assert after["instances"] == before["instances"]
    assert all(r in after["reservations"] for r in before["reservations"])
    mutate("start")
    running = True
    public_ca = home / "public-ca.pem"
    api("proxy", "ca", "export", "--output", str(public_ca))
    def https_read(host):
        with socket.create_connection(("127.0.0.1", tls_port), timeout=3) as raw:
            with ssl.create_default_context(cafile=str(public_ca)).wrap_socket(raw, server_hostname=host) as connection:
                connection.sendall(f"GET / HTTP/1.1\r\nHost: {host}:{tls_port}\r\nConnection: close\r\n\r\n".encode())
                data = b""
                while part := connection.recv(4096): data += part
                assert b"200 OK" in data
                return data
    assert b"feature" in https_read("feature.shop.localhost")
    assert b"replacement" in https_read("main.shop.localhost")
    api("proxy", "down", "app", "--dir", str(feature), "--request-id", str(uuid.uuid4()))
    saved = (feature / "devtools.toml").read_text()
    (feature / "devtools.toml").unlink()
    (feature / "devtools.toml").write_text(saved)
    mutate("stop");running = False
    mutate("start");running = True
    items = api("proxy", "list", "--profile", "shop")["items"]
    assert next(r for r in items if r["host"] == "feature.shop.localhost")["status"] == "inactive"
    assert b"replacement" in https_read("main.shop.localhost")
    api("proxy", "up", "app", "--dir", str(feature), "--request-id", str(uuid.uuid4()))
    assert b"feature" in https_read("feature.shop.localhost")
    print("Packaged v2-to-v4 migration, normalized assignments, implicit .localhost TLS and persistent down tombstone verified")
finally:
    if running:
        try: mutate("stop")
        except Exception: pass
    for process in servers:
        if process.poll() is None:
            process.terminate()
        process.wait(timeout=5)

with socket.socket() as candidate:
    candidate.bind(("127.0.0.1", 0))
    shared_port = candidate.getsockname()[1]
mutate("add", "shared", str(shared_port), "--global", "--host", "shared.localhost", cwd=home)
feature.rename(home / "moved-feature")
catalog = home / "catalog"
catalog.mkdir()
(catalog / "devtools.toml").write_text(config(24303, profile="catalog", host="zeta.localhost"))
api("port", "allocate", "web", cwd=catalog)
inventory_args = ("proxy", "list", "--all-profiles")
inventory = api(*inventory_args, cwd=home)
assert inventory["page"]["count"] == 4, inventory
assert [row["host"] for row in inventory["items"]] == [None, "main.shop.localhost", "shared.localhost", "zeta.localhost"], inventory
# An explicitly registered global route has neither a profile nor a directory.
shared = next(row for row in inventory["items"] if row["host"] == "shared.localhost")
assert shared["scope"] == "global" and shared["profile"] == shared["directory"] == "", shared
missing = next(row for row in inventory["items"] if row["kind"] == "instance")
assert missing["status"] == "location_missing" and Path(missing["directory"]) == feature.resolve(), missing

rendered = text_api(*inventory_args, cwd=home)
routes, locations = rendered.split("Missing locations (1)")
heading, projects = routes.split("Project proxies\n")
projects, global_section = projects.split("Global proxies\n")
assert heading.strip() == "All proxies" and "Profile ↑" in projects, rendered
assert "Host / Route ↑" in projects and "Host / Route ↑" in global_section, rendered
assert projects.index("zeta.localhost") < projects.index("main.shop.localhost"), rendered
assert "shared.localhost" not in projects and "shop.localhost" not in global_section, rendered
assert "Directory" in projects and all(label not in global_section for label in ("Profile", "Directory", "—")), rendered
shared_line = next(line for line in global_section.splitlines() if line.lstrip().startswith("shared.localhost"))
assert shared_line.endswith("Inactive"), rendered
assert missing["directory"] in locations and missing["directory"] not in routes, rendered
assert routes.count("3 routes (2 ready, 1 inactive).") == 1, rendered
assert '""' not in rendered and "route:" not in rendered and "Optional columns omitted." not in rendered, rendered
assert all(label not in rendered for label in ("Showing ", "Kind ", "Sort ", "Order ")), rendered

assignments = text_api("port", "list", "--all-profiles", cwd=home)
assert "Project port assignments" in assignments and "Profile ↑" in assignments and "Name ↑" in assignments, assignments
assert assignments.index("catalog") < assignments.index("shop") and "Showing " not in assignments, assignments

descending = text_api(*inventory_args, "--order", "desc", cwd=home)
assert descending.count("Host / Route ↓") == 1, descending
assert descending.index("zeta.localhost") < descending.index("shared.localhost") < descending.index("main.shop.localhost"), descending
ascending = text_api(*inventory_args, "--sort", "name", cwd=home)
assert ascending.count("Host / Route ↑") == 1, ascending
assert ascending.index("main.shop.localhost") < ascending.index("shared.localhost") < ascending.index("zeta.localhost"), ascending
global_routes = text_api("proxy", "list", "--global", cwd=home)
assert global_routes.startswith("Global proxies\n") and "Host / Route ↑" in global_routes, global_routes
assert all(label not in global_routes for label in ("Directory", "DNS issue", "Unavailable", "Showing ", "Kind ", "Sort ", "Order ")), global_routes

custom_columns = text_api("proxy", "list", "--global", "--state", "inactive",
                          "--columns", "profile", "--columns", "directory", "--columns", "status", cwd=home)
assert "Global proxies" in custom_columns and "Global  " in custom_columns, custom_columns
assert "—" in custom_columns and "Inactive" in custom_columns and '""' not in custom_columns, custom_columns
assert "↑" not in custom_columns and "↓" not in custom_columns, custom_columns
custom_host_column = text_api(*inventory_args, "--columns", "host", cwd=home)
assert custom_host_column.count("host ↑") == 1, custom_host_column
assert custom_host_column.index("main.shop.localhost") < custom_host_column.index("shared.localhost") < custom_host_column.index("zeta.localhost"), custom_host_column
project_routes = text_api("proxy", "list")
assert "Proxies for shop" in project_routes and "main.shop.localhost" in project_routes, project_routes
assert project_routes.count(str(main.resolve())) == 1 and "shared.localhost" not in project_routes, project_routes

page = api(*inventory_args, "--limit", "1", cwd=home)
rendered_page = text_api(*inventory_args, "--limit", "1", cwd=home)
assert page["page"]["has_more"] and page["next_cursor"], page
assert "No proxy routes on this page." in rendered_page and "More results are available." not in rendered_page, rendered_page
for expected in inventory["items"][1:]:
    next_page = next(line.strip() for line in rendered_page.splitlines() if line.strip().startswith("devtools "))
    argv = shlex.split(next_page)
    assert "--cursor" in argv and "--all-profiles=true" in argv, rendered_page
    continued = execute(*argv, cwd=home)["data"]
    assert continued["items"] == [expected], continued
    rendered_page = text_api(*argv[1:], cwd=home)
    assert "1 route on this page" in rendered_page and "Showing " not in rendered_page, rendered_page
    section = "Global proxies" if expected.get("scope") == "global" else "Project proxies"
    assert section in rendered_page and expected["host"] in rendered_page, rendered_page
assert not continued["page"]["has_more"] and "Next" not in rendered_page, rendered_page
assert text_api("proxy", "hosts", "status", cwd=home).strip() == "No pending hosts operation."

ops = home / "listener-conflict"
ops.mkdir()
root = home / "listener-conflict-state"
scope = ["--isolated-root", str(root)]
(ops / "devtools.toml").write_text(
    'profile="ops-fixture"\n[ports.ops]\nrange=[47000,55000]\n[proxies.ops]\n'
    'host="ops.localhost"\nport="ops"\n[commands."serve:ops"]\n'
    'exec=["python3","-c","print(\'ops-started\')"]\ninject=false\nserve=["ops"]\n'
)
with socket.socket() as probe:
    probe.bind(("127.0.0.1", 0))
    endpoint = probe.getsockname()
address = f"{endpoint[0]}:{endpoint[1]}"
try:
    api(*scope, "proxy", "configure", "--http-address", address, "--disable-https",
        "--request-id", str(uuid.uuid4()), cwd=ops)
    with socket.socket() as occupied:
        occupied.bind(endpoint)
        occupied.listen()
        failure = api(*scope, "run", "serve:ops", cwd=ops, expected=3)
        assert failure["code"] == "port_in_use" and address in failure["message"], failure
        assert failure["details"]["effects"] == "partial", failure
        facts = failure["details"]["facts"]
        assert facts["port"] == endpoint[1], facts
        assert any(process["pid"] == os.getpid() and process["program"]
                   for process in facts["listener"]["processes"]), facts
        assert failure["details"]["remedies"] == [], failure
        listener = api(*scope, "proxy", "status", "--listener", "default", cwd=ops)["item"]
        assert not listener["running"] and listener["port"] == endpoint[1], listener
        text = subprocess.run(["devtools", "--format", "text", *scope, "run", "serve:ops"],
                              cwd=ops, env=env, text=True, capture_output=True, timeout=20)
        assert text.returncode == 3 and not text.stdout, text
        assert address in text.stderr and "Free that port" in text.stderr, text.stderr
        assert "Port assignment for ops" in text.stderr and "not started" in text.stderr, text.stderr
        assert f"PID {os.getpid()}" in text.stderr, text.stderr
        assert "proxy status" not in text.stderr and "help command run" not in text.stderr, text.stderr
        assignment = api(*scope, "port", "show", "ops", cwd=ops)["item"]
    assert text_api(*scope, "run", "serve:ops", cwd=ops).strip() == "ops-started"
    assert api(*scope, "port", "show", "ops", cwd=ops)["item"] == assignment
finally:
    api(*scope, "proxy", "stop", "--all", "--request-id", str(uuid.uuid4()), cwd=ops)

# A removed declaration and a changed one, followed only through the commands
# the queries suggest. The isolated root keeps the OS hosts file out of reach.
records = home / "records"
records.mkdir()
record_scope = ["--isolated-root", str(home / "records-state")]

def declare(*routes):
    (records / "devtools.toml").write_text('profile="records"\n[ports.web]\nrange=[47000,55000]\n' + "".join(
        f'[proxies.{name}]\nhost="{host}"\nport="web"\n' for name, host in routes))

def scoped(*args, **kwargs):
    return api(*record_scope, *args, cwd=records, **kwargs)

def follow(remedy):
    assert remedy["state"] == "ready" and remedy["argv"][0] == "devtools", remedy
    assert str(home / "records-state") in remedy["argv"], remedy
    return execute(*remedy["argv"], cwd=records)["data"]

declare(("app", "app.records.localhost"), ("old", "old.records.localhost"))
with socket.socket() as candidate:
    candidate.bind(("127.0.0.1", 0))
    records_port = candidate.getsockname()[1]
try:
    scoped("proxy", "configure", "--http-address", f"127.0.0.1:{records_port}", "--request-id", str(uuid.uuid4()))
    scoped("instance", "name", "main")
    scoped("port", "allocate", "web")
    for name in ("app", "old"):
        scoped("proxy", "up", name, "--request-id", str(uuid.uuid4()))
    quiet = scoped("proxy", "hosts", "status")
    assert "orphaned_records" not in quiet and quiet["next_actions"] == [], quiet
    assert all(check["id"] != "proxy_records" for check in scoped("doctor")["checks"])

    declare(("app", "new.records.localhost"))
    listed = scoped("proxy", "list")
    assert listed["items"][0]["activation_drift"] == ["host"], listed
    follow(listed["next_actions"][0])
    listed = scoped("proxy", "list")
    assert "activation_drift" not in listed["items"][0] and "next_actions" not in listed, listed

    removal = scoped("proxy", "hosts", "remove", "old", "--request-id", str(uuid.uuid4()), expected=3)
    assert removal["code"] == "route_not_found", removal
    narrowed = follow(removal["details"]["remedies"][0])
    assert [item["route_ref"]["proxy"] for item in narrowed["item"]["activations"]] == ["old"], narrowed

    teardown = scoped("proxy", "teardown")["item"]
    assert [ref["proxy"] for ref in teardown["orphaned_routes"]] == ["old"], teardown
    assert {row["route_ref"]["proxy"]: row["reason"] for row in teardown["route_details"]} == {
        "app": "effective_listener", "old": "activation_record"}, teardown

    check = next(check for check in scoped("doctor")["checks"] if check["id"] == "proxy_records")
    assert check["reason"] == "orphaned_proxy_records" and not check["required"], check
    status = scoped("proxy", "hosts", "status")
    assert status["orphaned_records"] == {"hosts_owners": 0, "activations": 1}, status
    preview = follow(status["next_actions"][0])
    assert preview["dry_run"] and [item["status"] for item in preview["item"]["activations"]] == ["route_undeclared"], preview
    applied = follow(preview["next_actions"][0])
    assert applied["changed"] and not applied["replayed"], applied
    assert follow(preview["next_actions"][0])["replayed"]
    status = scoped("proxy", "hosts", "status")
    assert "orphaned_records" not in status and status["next_actions"] == [], status
    routes = scoped("proxy", "list")["items"]
    assert [(row["host"], row["status"]) for row in routes] == [("new.records.localhost", "ready")], routes
finally:
    scoped("proxy", "stop", "--all", "--request-id", str(uuid.uuid4()))

print("Installed proxy routes, conflict and backend failures, WebSocket, dynamic assignments, restart and persistent reservation verified")
print("Installed activation drift, removed-route guidance, teardown detail and prune preview/apply/replay verified")
print("Packaged proxy inventory labels, missing locations, scoping, pagination and empty hosts status verified")
