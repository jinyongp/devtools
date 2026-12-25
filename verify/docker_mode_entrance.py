#!/usr/bin/env python3
"""Accept the HTTPS entrance that Docker mode projects share.

Boots examples/docker/web as two projects with `[ingress] shared = true` while
another container holds port 443, and checks that both explain it and keep
their own ports. Once the port is free both take the entrance at the same
time: one container, addresses without a port, and one CA that Chromium trusts
for both, including hot updates and the dashboards. The entrance comes back
after it was killed, a stopped or recreated project leaves the other and its
services alone, `docker compose down` removes the project's network, and the
entrance goes away once no project uses it.

It needs port 443 on 127.0.0.1 and refuses to run where an entrance or its
volume exists already.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import secrets
import shutil
import ssl
import subprocess
import tempfile
import time
import traceback
from urllib import error

import docker_mode_gateway as gateway
from docker_mode_gateway import get
from docker_mode_values import expect, sh

ENTRANCE = "devtools-entrance"


def until(what, seconds, check):
    """Wait for check to return something true; its failures mean not yet."""
    deadline, last = time.monotonic() + seconds, None
    while time.monotonic() < deadline:
        try:
            if value := check():
                return value
        except (AssertionError, KeyError, OSError) as problem:
            last = problem
        time.sleep(0.5)
    raise AssertionError(f"{what} did not happen within {seconds} s; last: {last}")


def entrance():
    """The ID of the entrance, or None."""
    out = sh("docker", "container", "inspect", "--format", "{{.Id}}", ENTRANCE, check=False)
    return out.stdout.strip() if out.returncode == 0 else None


def networks(p):
    return sh("docker", "network", "ls", "-q", "--filter", "label=com.docker.compose.project=" + p.name).stdout.split()


class Project(gateway.Project):
    def __init__(self, name, image):
        super().__init__(name, image)
        self.write("devtools.toml", (self.root / "devtools.toml").read_text() + "\n[ingress]\nshared = true\n")

    def ingress(self):
        return self.api("project", "status")["docker"]["ingress"]

    def export(self, name):
        self.dvt("proxy", "ca", "export", "--output", "/tmp/" + name)
        self.compose("cp", "devtools:/tmp/" + name, str(self.root / name))
        return (self.root / name).read_text()

    def answers(self, ca):
        web, dashboard = self.addresses()
        return "/src/main.js" in get(web + "/", ca)[1] and get(dashboard + "/", ca)[0] == 200

    def close(self):
        # A killed control service cannot take the entrance off the network.
        self.compose("--profile", "managed", "down", check=False)
        super().close()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True, help="Built Docker mode image to accept")
    args = parser.parse_args()
    existing = entrance() or sh("docker", "volume", "inspect", ENTRANCE, check=False).returncode == 0
    if existing:
        parser.error(f"a container or volume named {ENTRANCE} exists; this check would use and remove it")
    suffix = secrets.token_hex(3)
    a, b = Project("dvte_" + suffix, args.image), Project("dvte-" + suffix, args.image)
    holder = "dvte-holder-" + suffix
    home = Path(tempfile.mkdtemp(prefix="dvte-browser-"))
    watches, done, failure, ca = [], {}, None, None

    def taken_port_is_explained():
        sh("docker", "run", "-d", "--rm", "--name", holder, "-p", "127.0.0.1:443:80", "busybox:1.37", "sleep", "3600")
        with ThreadPoolExecutor() as pool:
            for booted in [pool.submit(p.boot) for p in (a, b)]:
                booted.result()
        for p in (a, b):
            ingress = p.ingress()
            condition = ingress["condition"]
            expect(condition["code"] == "entrance_port_in_use", f"condition {condition}")
            expect(holder in p.follow(condition["next"]).stdout, f"{condition['next']} did not show what uses the port")
            expect("443" in p.dvt("project", "status").stdout, "the status does not mention the port")
            expect(ingress["dashboard"].rpartition(":")[2].isdigit() and p.answers(p.root / "ca.pem"), f"no own address: {ingress}")
        expect(entrance() is None, "an entrance that could not start was left")

    def both_take_the_free_port():
        nonlocal ca
        sh("docker", "stop", "-t", "0", holder)
        for p in (a, b):
            until(f"{p.name} using the entrance", 45, lambda p=p: p.ingress().get("shared"))
            web, dashboard = p.addresses()
            expect(web.count(":") == 1 and dashboard.count(":") == 1, f"addresses {web} {dashboard}")
            services, _ = p.status()
            expect(services["web"]["next"][-3:] == ["project", "up", "web"], f"the web service was not told of its address: {services['web']}")
            p.follow(services["web"]["next"])
        exported = [p.export("shared.pem") for p in (a, b)]
        expect(exported[0] == exported[1] and exported[0] != (a.root / "ca.pem").read_text(), "the projects do not share a CA")
        ca = a.root / "shared.pem"
        for p in (a, b):
            expect(p.answers(ca), f"{p.name} did not answer")
        try:
            get("https://unknown.localhost/", ca)
            raise AssertionError("a host nobody registered was served")
        except (error.URLError, ConnectionError, ssl.SSLError):
            pass
        reach = sh("docker", "run", "--rm", "--network", a.name + "_project", "busybox:1.37", "nc", "-w", "3", "-z", ENTRANCE, "8443", check=False)
        expect(reach.returncode != 0, "a project's containers reach the entrance")

    def one_ca_serves_both_in_a_browser():
        # The browser trusts this one certificate only.
        shutil.copy(ca, a.root / "ca.pem")
        gateway.trust(home, a)
        for p in (a, b):
            watch = subprocess.Popen(["docker", "compose", "--profile", "managed", "watch", "--no-up"], cwd=p.root, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            watches.append(watch)
            for line in watch.stdout:
                if "watch" in line.lower():
                    break
            gateway.browse(p, home, "Edited in " + p.name)

    def settings_apply_while_running():
        # Another domain shares the port and keeps the project's own CA.
        original, other = (a.root / "devtools.toml").read_text(), "other.example.test"
        web, _ = a.addresses()
        a.write("devtools.toml", original + f'\n[proxies.other]\nhost = "{other}"\ncompose = {{ service = "web", port = 5173 }}\n')
        resolve = gateway.socket.getaddrinfo
        gateway.socket.getaddrinfo = lambda host, *rest, **options: resolve("127.0.0.1" if host == other else host, *rest, **options)
        try:
            # The hosts that stay answer while the new one is registered.
            with ThreadPoolExecutor() as pool:
                asked = pool.submit(a.ingress)
                while not asked.done():
                    get(web + "/", ca)
            urls = {proxy["name"]: proxy["url"] for proxy in asked.result()["proxies"]}
            expect(urls["other"] == f"https://{other}", f"addresses {urls}")
            a.dvt("proxy", "ca", "export", "--host", other, "--output", "/tmp/other.pem")
            a.compose("cp", "devtools:/tmp/other.pem", str(a.root / "other.pem"))
            expect("/src/main.js" in get(urls["other"] + "/", a.root / "other.pem")[1], "the other domain did not answer")
            try:
                get(urls["other"] + "/", ca)
                raise AssertionError("the shared CA signed another domain")
            except error.URLError as refused:
                expect("CERTIFICATE_VERIFY_FAILED" in str(refused), f"unexpected failure {refused}")
        finally:
            gateway.socket.getaddrinfo = resolve
            a.write("devtools.toml", original)
        expect(a.answers(ca), "the first host stopped answering")
        # A new gateway port waits for a new container; until then the old
        # one serves.
        a.write("devtools.toml", original + "port = 9443\n")
        time.sleep(7)
        expect(a.ingress().get("shared") and a.answers(ca), "a port edit broke the shared addresses")
        a.write("devtools.toml", original)
        # A project that stops sharing goes back to its own port and CA.
        shared = (b.root / "devtools.toml").read_text()
        b.write("devtools.toml", shared.replace("shared = true", "shared = false"))
        ingress = b.ingress()
        expect(not ingress.get("shared") and ingress["dashboard"].rpartition(":")[2].isdigit(), f"still shared: {ingress}")
        b.export("own.pem")
        until("the entrance leaving the network", 15, lambda: ENTRANCE not in sh("docker", "network", "inspect", b.name + "_project").stdout)
        expect(b.answers(b.root / "own.pem") and a.answers(ca), "a project stopped answering")
        b.write("devtools.toml", shared)
        # The first answer about the entrance already holds.
        ingress = b.ingress()
        expect(ingress.get("shared") and get(ingress["dashboard"] + "/", ca)[0] == 200, f"the project did not share again: {ingress}")

    def entrance_comes_back():
        before = entrance()
        sh("docker", "kill", ENTRANCE)
        until("a new entrance", 30, lambda: entrance() not in (None, before) and a.answers(ca) and b.answers(ca))
        # What an older Devtools left has a lower contract in its label.
        sh("docker", "rm", "-f", ENTRANCE)
        older = sh("docker", "run", "-d", "--name", ENTRANCE, "--label", "io.github.jinyongp.devtools.entrance=0", "busybox:1.37", "sleep", "3600", check=False).stdout.strip()
        expect(older, "a project took the name before the older entrance; run the check again")
        until("replacing an older entrance", 30, lambda: entrance() not in (None, older) and a.answers(ca) and b.answers(ca))

    def recreated_gateway_keeps_its_address():
        web = a.addresses()[0]
        a.compose("up", "-d", "--wait", "--force-recreate", "--no-deps", "devtools")
        expect(a.addresses()[0] == web, "the address changed")
        expect(a.answers(ca), "the recreated gateway did not answer")
        services, _ = a.status()
        expect(not services["web"].get("next"), f"the web service was told to change: {services['web']}")

    def one_goes_alone():
        for watch in watches:
            watch.terminate()
            watch.wait(timeout=20)
        watches.clear()
        b.api("project", "down")
        # A host the other project serves is refused, and also a project that
        # never registered leaves its network to Compose.
        original, host = (b.root / "devtools.toml").read_text(), a.addresses()[0].removeprefix("https://")
        b.write("devtools.toml", original + f'\n[proxies.taken]\nhost = "{host}"\ncompose = {{ service = "web", port = 5173 }}\n')
        b.compose("up", "-d", "--wait", "--force-recreate")
        ingress = b.ingress()
        expect(ingress["condition"]["code"] == "entrance_host_taken" and a.name in ingress["condition"]["message"], f"condition {ingress}")
        expect(a.name in b.dvt("project", "status").stdout, "the status does not name the other project")
        b.compose("down")
        b.write("devtools.toml", original)
        expect(not networks(b), "docker compose down left the project's network")
        expect(a.answers(ca), "removing one project took the other down")

    def entrance_ends_unused():
        a.api("project", "down")
        a.compose("down")
        expect(not networks(a), "docker compose down left the project's network")
        until("the unused entrance ending", 90, lambda: entrance() is None)
        # Both now make the entrance at the same time.
        with ThreadPoolExecutor() as pool:
            for up in [pool.submit(p.compose, "up", "-d", "--wait") for p in (a, b)]:
                up.result()
        for p in (a, b):
            p.up("web")
            expect(p.answers(ca), f"{p.name} does not use the CA that is already trusted")

    try:
        for step in (taken_port_is_explained, both_take_the_free_port, one_ca_serves_both_in_a_browser, settings_apply_while_running, entrance_comes_back, recreated_gateway_keeps_its_address, one_goes_alone, entrance_ends_unused):
            started = time.monotonic()
            step()
            done[step.__name__] = round(time.monotonic() - started, 1)
    except (AssertionError, KeyError, ValueError, OSError, subprocess.TimeoutExpired) as problem:
        lines = [frame.lineno for frame in traceback.extract_tb(problem.__traceback__) if frame.filename == __file__][1:]
        failure = f"{step.__name__}, lines {lines}: {type(problem).__name__}: {problem}"
        for canary in a.canaries + b.canaries:
            failure = failure.replace(canary, "[secret]")
    finally:
        for watch in watches:
            watch.terminate()
            watch.wait(timeout=20)
        sh("docker", "rm", "-f", holder, check=False)
        a.close()
        b.close()
        sh("docker", "rm", "-f", ENTRANCE, check=False)
        sh("docker", "volume", "rm", ENTRANCE, check=False)
        shutil.rmtree(home, ignore_errors=True)
    print(json.dumps({"result": "fail" if failure else "pass", "image": args.image, "seconds": done, **({"reason": failure} if failure else {})}, ensure_ascii=False))
    return 1 if failure else 0


if __name__ == "__main__":
    raise SystemExit(main())
