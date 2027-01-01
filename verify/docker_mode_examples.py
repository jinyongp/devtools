#!/usr/bin/env python3
"""Accept docs/docker.md by running every command it shows.

Each `sh` block runs in order in a fresh copy of the example its section
names, exactly as written apart from what a terminal or a person supplies: the
values of .env, the vault passphrase and Ctrl-C for the watch. The results the
guide promises are then observed, along with the commands a Devtools installed
on the host prints for the same checkout. Everything created is removed.
"""

import argparse
import json
from pathlib import Path
import re
import secrets
import shlex
import shutil
import subprocess
import tempfile
import time

import docker_mode_values as base
from docker_mode_gateway import ROOT, get
from docker_mode_values import expect, sh

GUIDE = ROOT / "docs/docker.md"
# Section heading: the example it runs in. Stopping is shown once and is run
# for the last example.
SECTIONS = {"처음 실행하기": "web", "API와 데이터베이스": "api-db", "큐와 워커": "queue", "멈추기와 지우기": "queue"}


def guide():
    """Return the commands of each section and require that none is missed."""
    found, section = {}, ""
    for part in re.split(r"(?m)^(?=## |```)", GUIDE.read_text()):
        if part.startswith("## "):
            section = part.splitlines()[0][3:]
        elif part.startswith("```sh"):
            expect(section in SECTIONS, f"section {section!r} has commands but no example")
            found.setdefault(section, []).extend(part.splitlines()[1:])
    expect(list(found) == list(SECTIONS), f"sections with commands: {list(found)}")
    return found


class Example(base.Fixture):
    def __init__(self, example, image):
        self.example, self.image, self.canaries = example, image, []
        self.name = f"dvte-{example}-{secrets.token_hex(3)}"
        self.root = Path(tempfile.mkdtemp(prefix=self.name + "-"))
        self.root.chmod(0o755)
        shutil.copytree(ROOT / "examples/docker" / example, self.root, dirs_exist_ok=True)
        self.phrase = self.secret() + "\n"
        self.watch = None
        self.output = {}
        self.fill_env()

    def fill_env(self):
        engine = base.os.environ.get("DVT_DOCKER_SOCKET", "/var/run/docker.sock")
        gid = sh("docker", "run", "--rm", "-v", engine + ":/s", "busybox", "stat", "-c", "%g", "/s").stdout.strip()
        text = (self.root / ".env.example").read_text()
        for key, value in {"COMPOSE_PROJECT_NAME": self.name, "DEVTOOLS_IMAGE": self.image, "DVT_DOCKER_GID": gid}.items():
            text, count = re.subn(rf"(?m)^{key}=.*$", f"{key}={value}", text)
            expect(count == 1, f".env.example does not name {key}")
        self.write(".env", text + f"DVT_DOCKER_SOCKET={engine}\n")

    def run(self, line):
        if line.startswith("cp "):
            sh("sh", "-ec", line, cwd=self.root)
            self.fill_env()
            return
        if line.endswith("watch --no-up"):
            self.watch = subprocess.Popen(shlex.split(line), cwd=self.root, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            for shown in self.watch.stdout:
                if "Watch enabled" in shown:
                    return
            raise AssertionError("watch ended")
        stdin = None
        if " dvt vault " in line:
            line, stdin = line + " --passphrase-stdin", self.phrase
        line = line.replace("compose exec devtools", "compose exec -T devtools")
        self.output[line] = sh("sh", "-ec", line, stdin=stdin, cwd=self.root, timeout=300).stdout
        self.no_canary(self.output[line], line)

    def url(self):
        self.write("check.pem", self.api("proxy", "ca", "export")["item"]["certificate"])
        return self.api("project", "status")["docker"]["ingress"]["proxies"][0]["url"]

    def get(self, path, **options):
        status, body = get(self.url() + path, self.root / "check.pem", **options)
        expect(status == 200, f"{path} answered {status}: {body}")
        return body

    def close(self):
        if self.watch:
            self.watch.terminate()
            self.watch.wait(timeout=20)
        images = [f"{self.name}-{service}" for service in ("web", "api", "worker", "tools")]
        super().close()
        sh("docker", "image", "rm", *images, check=False)


def web(f):
    get_message = lambda: f.get("/src/message.js")
    expect("Hello from Docker" in get_message(), "the page did not load")
    expect((f.root / "ca.pem").read_text().startswith("-----BEGIN CERTIFICATE"), "ca.pem is not a certificate")
    shown = f.output["docker compose exec -T devtools dvt project status"]
    expect(f.name in shown and "https://" in shown, "no address")
    f.write("src/message.js", 'export const message = "saved";\n')
    deadline = time.monotonic() + 15
    while "saved" not in get_message():
        expect(time.monotonic() < deadline, "watch did not deliver the edit")
        time.sleep(0.3)


def api_db(f):
    expect("migrated" in f.output["docker compose exec -T devtools dvt run migrate"], "the migration did not run")
    expect("pass 1" in f.output["docker compose exec -T devtools dvt run test"], "the test did not run")
    first = json.loads(f.get("/"))["visits"]
    f.api("project", "restart", "db", "api")
    expect(json.loads(f.get("/"))["visits"] == first + 1, "the database lost its rows")


def queue(f):
    expect("hello, job" in f.output["docker compose exec -T devtools dvt run job"], "the job got no answer")
    expect("processed" in f.output["docker compose exec -T devtools dvt project logs worker"], "the worker logged nothing")
    f.get("/jobs", data=b"", method="POST")
    f.api("project", "down", "worker")
    refused = f.dvt("run", "job", check=False)
    expect(refused.returncode == 1, f"a job without a worker exited {refused.returncode}")


def host_guidance(f, binary):
    """The host's own Devtools refuses Compose targets with a command that works."""
    environment = {**base.os.environ, "HOME": str(f.root / ".home")}
    for args in (["project", "up", "api"], ["run", "job"]):
        refused = subprocess.run([binary, "--format", "json", "--isolated-root", str(f.root / ".host"), *args], cwd=f.root, env=environment, capture_output=True, text=True, timeout=60)
        body = json.loads(refused.stdout if refused.stdout.strip() else refused.stderr)
        expect(refused.returncode != 0 and body["error"]["code"] == "docker_mode_required", f"host {args}: {body}")
        f.follow(body["error"]["details"]["remedies"][0]["argv"])


def stopped(f):
    expect(not f.containers(), f"containers left after the guide: {f.containers()}")
    kept = f.volumes()
    expect(any("redis-data" in v for v in kept), f"the queue's volume was removed: {kept}")
    f.compose("down", "-v")
    after = f.volumes()
    expect(any("redis-data" in v for v in after), f"down -v removed a service volume: {after}")
    expect(not any(v.endswith("_devtools-state") for v in after), f"down -v kept the Devtools state: {after}")
    f.compose("up", "-d", "--wait")
    unrecorded = f.status()[1]
    expect(unrecorded, "the volume without a record is not reported")
    for item in unrecorded:
        f.follow(item["next"])
    expect(not any("redis-data" in v for v in f.volumes()), "the guided command did not remove the volume")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True, help="Built Docker mode image to accept")
    args = parser.parse_args()
    done, failure, step, f = {}, None, "guide", None
    tools = Path(tempfile.mkdtemp(prefix="dvte-host-"))
    try:
        commands = guide()
        holder = sh("docker", "create", args.image).stdout.strip()
        try:
            sh("docker", "cp", holder + ":/usr/local/bin/devtools", tools / "devtools")
        finally:
            sh("docker", "rm", holder)
        for section, example in SECTIONS.items():
            step, started = section, time.monotonic()
            if f and f.example != example:
                f.close()
                f = None
            f = f or Example(example, args.image)
            for line in commands[section]:
                step = f"{section}: {line}"
                f.run(line)
            step = section
            if section == "멈추기와 지우기":
                stopped(f)
            else:
                {"web": web, "api-db": api_db, "queue": queue}[example](f)
            if section == "큐와 워커":
                f.api("project", "up", "worker")
                host_guidance(f, str(tools / "devtools"))
            done[section] = round(time.monotonic() - started, 1)
    except (AssertionError, KeyError, ValueError, OSError, subprocess.TimeoutExpired) as problem:
        failure = f"{step}: {type(problem).__name__}: {problem}"
        for canary in f.canaries if f else []:
            failure = failure.replace(canary, "[secret]")
    finally:
        if f:
            f.close()
        shutil.rmtree(tools, ignore_errors=True)
    print(json.dumps({"result": "fail" if failure else "pass", "image": args.image, "seconds": done, **({"reason": failure} if failure else {})}, ensure_ascii=False))
    return 1 if failure else 0


if __name__ == "__main__":
    raise SystemExit(main())
