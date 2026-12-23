#!/usr/bin/env python3
"""Accept the Docker mode gateway and the web example in a real browser.

Boots examples/docker/web as two projects whose names differ only by `_` and
`-`, and checks from Chromium and the engine: both are reached over HTTPS
trusted through their exported CA, foreign CAs, hosts and origins are refused,
an edit on the host arrives as a hot update without a reload, the dashboard
opens from its login link, stopping one project leaves the other, and a new
gateway port asks to replace only the service that was given an address.
Everything it creates is named after two random projects and removed.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import secrets
import shutil
import socket
import ssl
import subprocess
import tempfile
import time
from urllib import error, parse, request

import docker_mode_values as base
from docker_mode_values import expect, sh

ROOT = Path(__file__).resolve().parent.parent
EXAMPLE = ROOT / "examples/docker/web"

# A service without an address, to see that a port change leaves it alone.
OVERRIDE = """
services:
  store:
    image: busybox:1.37
    profiles: [managed]
    command: ["sh", "-c", "trap 'exit 0' TERM; sleep 3600 & wait"]
    volumes: ["kept:/kept"]
    networks: [project]
volumes: {kept: {}}
"""
CONFIG = """
[commands.store]
compose = { service = "store" }
"""


# Browsers send *.localhost to loopback themselves; the system resolver may not.
resolve = socket.getaddrinfo
socket.getaddrinfo = lambda host, *rest, **options: resolve("127.0.0.1" if str(host).endswith(".localhost") else host, *rest, **options)


class Project(base.Fixture):
    def __init__(self, name, image):
        self.name, self.canaries = name, []
        self.root = Path(tempfile.mkdtemp(prefix=name + "-"))
        self.root.chmod(0o755)
        shutil.copytree(EXAMPLE, self.root, dirs_exist_ok=True)
        engine = base.os.environ.get("DVT_DOCKER_SOCKET", "/var/run/docker.sock")
        gid = sh("docker", "run", "--rm", "-v", engine + ":/s", "busybox:1.37", "stat", "-c", "%g", "/s").stdout.strip()
        self.write(".env", f"COMPOSE_PROJECT_NAME={name}\nDEVTOOLS_IMAGE={image}\nDVT_DOCKER_GID={gid}\nDVT_DOCKER_SOCKET={engine}\n")
        self.write("docker-compose.override.yml", OVERRIDE)
        self.write("devtools.toml", (EXAMPLE / "devtools.toml").read_text() + CONFIG)

    def boot(self):
        self.compose("--profile", "managed", "build", "web", timeout=300)
        self.compose("up", "-d", "--wait")
        self.started = self.up("web", "store")
        self.dvt("proxy", "ca", "export", "--output", "/tmp/ca.pem")
        self.compose("cp", "devtools:/tmp/ca.pem", str(self.root / "ca.pem"))

    def addresses(self):
        ingress = self.api("project", "status")["docker"]["ingress"]
        return ingress["proxies"][0]["url"], ingress["dashboard"]

    def close(self):
        super().close()
        sh("docker", "image", "rm", self.name + "-web", check=False)


def get(url, ca, host=None, **options):
    context = ssl.create_default_context(cafile=ca)
    call = request.Request(url, **options)
    if host:
        call.add_header("Host", host)
    try:
        with request.urlopen(call, timeout=10, context=context) as answer:
            return answer.status, answer.read().decode()
    except error.HTTPError as answer:
        return answer.code, answer.read().decode()


def trust(home, *projects):
    """Give a browser home the exported CAs, as a user registers them."""
    (home / ".pki/nssdb").mkdir(parents=True)
    commands = ["apk add -q nss-tools", "certutil -N --empty-password -d sql:/home/.pki/nssdb"]
    mounts = ["-v", f"{home}:/home"]
    for p in projects:
        mounts += ["-v", f"{p.root}/ca.pem:/{p.name}.pem:ro"]
        commands.append(f"certutil -A -d sql:/home/.pki/nssdb -n {p.name} -t C,, -i /{p.name}.pem")
    commands.append(f"chown -R {base.os.getuid()}:{base.os.getgid()} /home/.pki")
    sh("docker", "run", "--rm", *mounts, "alpine:3.22", "sh", "-ec", "\n".join(commands))


def browse(p, home, message, screenshot=None):
    web, _ = p.addresses()
    link = p.api("dashboard")["item"]["url"]
    p.canaries.append(parse.parse_qs(parse.urlsplit(link).fragment)["token"][0])
    body = {"home": str(home), "web": web, "dashboard": link, "edit": str(p.root / "src/message.js"), "message": message, "screenshot": screenshot}
    seen = json.loads(sh("node", ROOT / "verify/docker_mode_gateway.mjs", stdin=json.dumps(body), cwd=ROOT).stdout)
    expect(seen["address"] == web, f"the page was given {seen['address']}, served at {web}")
    expect(seen["count"] == "1" and seen["loads"] == 1, f"the edit reloaded the page: {seen}")
    origin = web.replace("https://", "wss://")
    expect(seen["sockets"] and all(s.startswith(origin + "/") for s in seen["sockets"]), f"hot updates left {origin}: {seen['sockets']}")
    expect(not seen["errors"], f"page errors {seen['errors']}")
    expect(f"docker compose -p {p.name} exec devtools dvt dashboard" in seen["expired"], f"reused link said {seen['expired']!r}")


def both_projects_are_trusted(a, b):
    with ThreadPoolExecutor() as pool:
        for booted in [pool.submit(p.boot) for p in (a, b)]:
            booted.result()
    aliases = [p.api("project", "status")["docker"]["ingress"]["alias"] for p in (a, b)]
    expect(aliases[0] != aliases[1] and "_" not in "".join(aliases), f"aliases {aliases}")
    for p, other in ((a, b), (b, a)):
        web, dashboard = p.addresses()
        ca = p.root / "ca.pem"
        expect("/src/main.js" in get(web + "/", ca)[1], "the web service did not answer")
        expect(get(dashboard + "/", ca)[0] == 200, "the dashboard did not answer")
        try:
            get(web + "/", other.root / "ca.pem")
            raise AssertionError("another project's CA was accepted")
        except error.URLError as refused:
            expect("CERTIFICATE_VERIFY_FAILED" in str(refused), f"unexpected failure {refused}")
        expect(get(web + "/", ca, host="evil.test")[0] == 404, "an unknown host was served")
        foreign = get(dashboard + "/session", ca, data=b'{"token":"x"}', headers={"Origin": web, "Content-Type": "application/json"})
        expect(foreign[0] == 403, f"a foreign origin got {foreign}")


def one_stops_alone(a, b):
    b.compose("stop")
    expect("/src/main.js" in get(a.addresses()[0] + "/", a.root / "ca.pem")[1], "stopping one project took the other down")


def new_port_replaces_the_bound_service(a, b):
    old = a.addresses()[0]
    volumes = a.volumes()
    for _ in range(3):
        a.compose("up", "-d", "--wait", "--force-recreate", "--no-deps", "devtools")
        if a.addresses()[0] != old:
            break
    new = a.addresses()[0]
    expect(new != old, "the engine kept publishing the same port")
    services, _ = a.status()
    expect(old in services["web"]["reason"] and new in services["web"]["reason"], f"web status {services['web']}")
    expect(services["web"]["next"][-3:] == ["project", "up", "web"], f"guidance {services['web']}")
    expect(not services["store"].get("next"), f"store status {services['store']}")
    a.follow(services["web"]["next"])
    services, _ = a.status()
    expect(not services["web"].get("reason"), f"still pending {services['web']}")
    expect(services["web"]["container_id"] != a.started["web"]["container_id"], "web was not replaced")
    expect(services["store"]["container_id"] == a.started["store"]["container_id"], "store was replaced too")
    kept = [v for v in volumes if "-kept-" in v or v.endswith("_kept")]
    expect(kept and set(kept) <= a.volumes(), f"data volume lost: {volumes - a.volumes()}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True, help="Built Docker mode image to accept")
    parser.add_argument("--screenshot", help="Save the dashboard as the browser rendered it")
    args = parser.parse_args()
    suffix = secrets.token_hex(3)
    a, b = Project("dvtg_" + suffix, args.image), Project("dvtg-" + suffix, args.image)
    home = Path(tempfile.mkdtemp(prefix="dvtg-browser-"))
    done, failure, watch = {}, None, None

    def hot_update(a, b):
        nonlocal watch
        trust(home, a, b)
        watch = subprocess.Popen(["docker", "compose", "--profile", "managed", "watch", "--no-up"], cwd=a.root, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        for line in watch.stdout:
            if "Watch enabled" in line or "watching" in line.lower():
                break
        browse(a, home, "Edited on the host", args.screenshot)

    def hot_update_on_the_new_port(a, b):
        browse(a, home, "Edited after the port changed")

    try:
        for step in (both_projects_are_trusted, hot_update, one_stops_alone, new_port_replaces_the_bound_service, hot_update_on_the_new_port):
            started = time.monotonic()
            step(a, b)
            done[step.__name__] = round(time.monotonic() - started, 1)
    except (AssertionError, KeyError, ValueError, OSError, subprocess.TimeoutExpired) as problem:
        failure = f"{step.__name__}: {type(problem).__name__}: {problem}"
        for canary in a.canaries + b.canaries:
            failure = failure.replace(canary, "[secret]")
    finally:
        if watch:
            watch.terminate()
            watch.wait(timeout=20)
        a.close()
        b.close()
        shutil.rmtree(home, ignore_errors=True)
    print(json.dumps({"result": "fail" if failure else "pass", "image": args.image, "seconds": done, **({"reason": failure} if failure else {})}, ensure_ascii=False))
    return 1 if failure else 0


if __name__ == "__main__":
    raise SystemExit(main())
