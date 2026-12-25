#!/usr/bin/env python3
"""Accept value delivery and kept state of Docker mode against a real engine.

Boots an owned Compose project from a built Docker mode image and checks, from
what the engine and the services observe: each service gets only its declared
values, stored secrets stay out of `docker inspect` and Devtools output, a
missing value starts nothing, a hardened service that its restart policy starts
again gets its values each time, recreated services keep data, variables, task
history and protected values, a changed database password is guided to
completion, and a restored profile never adopts another profile's resources.
Everything it creates is named after one random project and removed.
"""

import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import time

COMPOSE = """
services:
  devtools:
    image: &image "${DEVTOOLS_IMAGE:?}"
    init: true
    command: ["docker", "serve", "--project", "${COMPOSE_PROJECT_NAME}"]
    healthcheck: &health
      test: ["CMD", "devtools", "docker", "serve", "check"]
      interval: 2s
      timeout: 10s
      retries: 25
    volumes:
      - &checkout {type: bind, source: ., target: /workspace, read_only: true}
      - devtools-state:/var/lib/devtools
      - control:/run/dvt-control:ro
    networks: [project]
  docker-control:
    image: *image
    init: true
    network_mode: none
    command: ["docker", "controller", "--project", "${COMPOSE_PROJECT_NAME}"]
    group_add: ["${DVT_DOCKER_GID:?}"]
    healthcheck:
      <<: *health
      test: ["CMD", "devtools", "docker", "controller", "check"]
    volumes:
      - *checkout
      - control:/run/dvt-control
      - controller-state:/var/lib/devtools
      - {type: bind, source: "${DVT_DOCKER_SOCKET:-/var/run/docker.sock}", target: /run/docker.sock, read_only: true}
  db:
    image: postgres:17-alpine
    profiles: [managed]
    environment:
      POSTGRES_USER: app
      POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256"
      POSTGRES_PASSWORD_FILE: /run/secrets/db_password
    secrets: [{source: db_password, uid: "70", gid: "70", mode: 0400}]
    volumes: ["db-data:/var/lib/postgresql/data"]
    healthcheck:
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "app"]
      interval: 1s
      timeout: 2s
      retries: 40
    networks: [project]
  web:
    image: busybox:1.37
    profiles: [managed]
    command: ["sh", "-c", "echo token=$$API_TOKEN greeting=$$GREETING; trap 'exit 0' TERM; sleep 3600 & wait"]
    networks: [project]
  plain:
    image: busybox:1.37
    profiles: [managed]
    command: ["sh", "-c", "trap 'exit 0' TERM; sleep 3600 & wait"]
    networks: [project]
  hardened:
    image: busybox:1.37
    profiles: [managed]
    command: ["sh", "-c", "echo x >> /starts/log; [ $$(wc -l < /starts/log) -ge 3 ] || exit 7; touch /tmp/up; trap 'exit 0' TERM; sleep 3600 & wait"]
    healthcheck: {test: ["CMD", "test", "-f", "/tmp/up"], interval: 1s, timeout: 2s, retries: 20}
    restart: unless-stopped
    mem_limit: 64m
    pids_limit: 50
    read_only: true
    tmpfs: ["/tmp:mode=1777"]
    volumes: ["./starts:/starts", "./devtools.toml:/etc/devtools.toml:ro"]
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    extra_hosts: ["host.docker.internal:host-gateway"]
    init: true
    secrets: [db_password]
    networks: [project]
  tools:
    image: postgres:17-alpine
    profiles: [managed]
    command: ["true"]
    environment: {PGHOST: db, PGUSER: app, PGDATABASE: app}
    secrets: [db_password]
    depends_on: {db: {condition: service_healthy}}
    networks: [project]
secrets:
  db_password: {environment: DVT_DB_PASSWORD}
networks: {project: {}}
volumes: {devtools-state: {}, controller-state: {}, control: {}, db-data: {}}
"""

CONFIG = """
profile = "%s"
[compose]
secret_env = { DVT_DB_PASSWORD = "DB_PASSWORD" }
[commands.db]
compose = { service = "db" }
[commands.web]
compose = { service = "web" }
inject = true
bundle = "web"
vars = ["GREETING"]
secs = ["API_TOKEN"]
[commands.plain]
compose = { service = "plain" }
[commands.hardened]
compose = { service = "hardened" }
[commands.query]
compose = { service = "tools" }
exec = ["sh", "-ec", "PGPASSWORD=\\"$(cat /run/secrets/db_password)\\" psql -qAt -v ON_ERROR_STOP=1 -c 'CREATE TABLE IF NOT EXISTS kept(id int)' -c 'SELECT count(*) FROM kept'"]
[commands.insert]
compose = { service = "tools" }
exec = ["sh", "-ec", "PGPASSWORD=\\"$(cat /run/secrets/db_password)\\" psql -qAt -v ON_ERROR_STOP=1 -c 'INSERT INTO kept VALUES (1)'"]
"""


def sh(*argv, stdin=None, check=True, timeout=120, cwd=None):
    p = subprocess.run([str(a) for a in argv], input=stdin, capture_output=True, text=True, timeout=timeout, cwd=cwd)
    if check and p.returncode != 0:
        raise AssertionError(f"{' '.join(map(str, argv))} exited {p.returncode}: {p.stdout[-1500:]}{p.stderr[-1500:]}")
    return p


def expect(condition, message):
    if not condition:
        raise AssertionError(message)


class Fixture:
    def __init__(self, image):
        self.name = "dvtv-" + secrets.token_hex(4)
        self.root = Path(tempfile.mkdtemp(prefix=self.name + "-"))
        self.root.chmod(0o755)
        # The service that writes here runs without the right to pass over
        # the owner of a folder.
        (self.root / "starts").mkdir()
        (self.root / "starts").chmod(0o777)
        self.canaries = []
        socket = os.environ.get("DVT_DOCKER_SOCKET", "/var/run/docker.sock")
        gid = sh("docker", "run", "--rm", "-v", socket + ":/s", "busybox:1.37", "stat", "-c", "%g", "/s").stdout.strip()
        self.write("docker-compose.yml", COMPOSE)
        self.write(".env", f"COMPOSE_PROJECT_NAME={self.name}\nDEVTOOLS_IMAGE={image}\nDVT_DOCKER_GID={gid}\nDVT_DOCKER_SOCKET={socket}\n")
        self.write("devtools.toml", CONFIG % "accept")

    def write(self, name, text):
        # Atomic replacement, as host editors do it.
        path = self.root / (name + ".new")
        path.write_text(text)
        path.chmod(0o644)
        path.replace(self.root / name)

    def secret(self):
        value = "canary" + secrets.token_hex(12)
        self.canaries.append(value)
        return value

    def compose(self, *argv, **options):
        return sh("docker", "compose", *argv, cwd=self.root, **options)

    def dvt(self, *argv, **options):
        return self.compose("exec", "-T", "devtools", "dvt", *argv, **options)

    def api(self, *argv, check=True, **options):
        p = self.dvt("--format", "json", *argv, check=False, **options)
        self.no_canary(p.stdout + p.stderr, " ".join(argv))
        body = json.loads(p.stdout if p.stdout.strip() else p.stderr)
        if check:
            expect(body["ok"], f"{argv}: {body.get('error')}")
            return body["data"]
        return body

    def no_canary(self, text, where):
        for canary in self.canaries:
            expect(canary not in text, f"a stored secret appears in {where}")

    def items(self, data):
        return {item["command"]: item for item in data["docker"]["items"]}

    def up(self, *names):
        """Start services and require every one to be ready."""
        data = self.api("project", "up", *names)
        for item in data["items"]:
            expect(item["status"] == "ready", f"{item['command']}: {item}")
        return self.items(data)

    def held(self, name):
        """Start a service that must be held; return its reason and command."""
        body = self.api("project", "up", name, check=False)
        expect(not body["ok"] and body["error"]["code"] == "project_operation_failed", f"{name} was not held: {body}")
        cause = body["error"]["details"]["causes"][0]
        expect(cause["code"] == "docker_start_held" and cause["target"]["name"] == name, f"{name} was not held: {cause}")
        return cause["message"], cause["remedies"][0]["argv"]

    def status(self):
        data = self.api("project", "status")["docker"]
        return {s["command"]: s for s in data["services"]}, data["unrecorded"]

    def containers(self):
        out = sh("docker", "ps", "-aq", "--no-trunc", "--filter", "label=com.docker.compose.project=" + self.name).stdout.split()
        return set(out)

    def volumes(self):
        names = set()
        for volume in sh("docker", "volume", "ls", "-q").stdout.split():
            if self.name in volume:
                names.add(volume)
        return names

    def environment(self, container):
        # Container root lacks SYS_PTRACE, so read it as the service's own user.
        user = sh("docker", "exec", container, "stat", "-c", "%u:%g", "/proc/1").stdout.strip()
        raw = sh("docker", "exec", "--user", user, container, "cat", "/proc/1/environ").stdout
        return dict(e.split("=", 1) for e in raw.split("\0") if "=" in e)

    def follow(self, argv):
        """Run a guided command exactly as printed, from the checkout."""
        expect(argv[0] == "docker", f"guidance is not a host command: {argv}")
        if "exec" in argv:
            argv = [*argv[:argv.index("exec") + 1], "-T", *argv[argv.index("exec") + 1:]]
        return sh(*argv, cwd=self.root)

    def close(self):
        ids = self.containers()
        if ids:
            sh("docker", "rm", "-f", "-v", *ids, check=False)
        self.compose("--profile", "managed", "down", "-v", "--remove-orphans", check=False)
        volumes = self.volumes()
        if volumes:
            sh("docker", "volume", "rm", *volumes, check=False)
        shutil.rmtree(self.root, ignore_errors=True)
        left = self.containers() | self.volumes()
        expect(not left, f"cleanup left {left}")


def boot(f):
    f.compose("up", "-d", "--wait")
    f.passphrase = f.secret()
    f.dvt("vault", "init", "--backend", "passphrase", "--passphrase-stdin", stdin=f.passphrase + "\n")
    f.dvt("vault", "unlock", "--passphrase-stdin", stdin=f.passphrase + "\n")


def missing_value_starts_nothing(f):
    f.api("var", "set", "GREETING", "--value", "hello")
    before = f.containers()
    for name in ("db", "query"):
        body = f.api("project", "up", name, check=False) if name == "db" else f.api("run", name, check=False)
        expect(not body["ok"] and body["error"]["code"] == "value_missing", f"{name}: {body}")
        argv = body["error"]["details"]["remedies"][0]["argv"]
        expect(argv == ["docker", "compose", "-p", f.name, "exec", "devtools", "dvt", "secret", "set", "DB_PASSWORD", "--stdin"], f"guidance {argv}")
    expect(f.containers() == before, "a missing value still created a container")


def declared_values_only(f):
    f.token, f.password = f.secret(), f.secret()
    # A stored line end, which the service's echo drops, still masks the value.
    f.dvt("sec", "set", "API_TOKEN", "--stdin", stdin=f.token + "\n")
    f.dvt("sec", "set", "DB_PASSWORD", "--stdin", stdin=f.password)
    revision = f.api("bundle", "list")["revision"]
    revision = f.api("bundle", "set", "web", "--key", "GREETING", "--revision", revision)["revision"]
    left_out = f.api("project", "up", "web", check=False)
    expect(not left_out["ok"] and left_out["error"]["details"].get("reason") == "outside_selection", f"a secret outside the bundle: {left_out}")
    f.api("bundle", "set", "web", "--key", "GREETING", "--key", "API_TOKEN", "--revision", revision)
    f.api("task", "add", "--title", "kept task")
    items = f.up("db", "web", "plain")
    web = f.environment(items["web"]["container_id"])
    expect(web.get("API_TOKEN", "").rstrip("\n") == f.token and web.get("GREETING") == "hello", "web did not get its values")
    expect("DB_PASSWORD" not in web, "web got a value outside its bundle")
    for name in ("db", "plain"):
        env = f.environment(items[name]["container_id"])
        expect(not {"API_TOKEN", "DB_PASSWORD", "GREETING"} & set(env), f"{name} got undeclared values")
        f.no_canary(json.dumps(env), name + " environment")
    held = sh("docker", "exec", items["db"]["container_id"], "sh", "-c", "cat /run/secrets/db_password; stat -c ' %u:%g:%a' /run/secrets/db_password").stdout
    expect(held.strip() == f.password + " 70:70:400", "db secret file differs from its declaration")
    f.no_canary(sh("docker", "inspect", *f.containers()).stdout, "docker inspect")
    logs = f.api("project", "logs", "web")["content"]
    expect("greeting=hello" in logs and "token=" in logs, f"web logs {logs!r}")


def hardened_service_restarts_with_values(f):
    """It fails twice; its restart policy and the control service carry it on."""
    container = f.up("hardened")["hardened"]["container_id"]
    expect(f.status()[0]["hardened"]["restarts"] == 2, f"restarts: {f.status()[0]['hardened']}")
    inside = sh("docker", "exec", container, "sh", "-c", "cat /run/secrets/db_password; echo; grep CapBnd /proc/$(pgrep -o sleep)/status; grep -c host.docker.internal /etc/hosts; touch /x 2>/dev/null || echo read-only").stdout.split()
    expect(inside == [f.password, "CapBnd:", "0" * 16, "1", "read-only"], "the hardened service differs from its declaration")
    limits = sh("docker", "inspect", container, "--format", "{{.HostConfig.Memory}} {{.HostConfig.PidsLimit}} {{.HostConfig.RestartPolicy.Name}}").stdout.strip()
    expect(limits == "67108864 50 unless-stopped", f"limits {limits}")
    sh("docker", "stop", container)
    expect((f.root / "starts" / "log").read_text() == "x\n" * 3, "the bound project folder does not hold what the service wrote")
    expect(sh("docker", "cp", container + ":/etc/devtools.toml", "-").returncode == 0, "the bound file is not mounted")
    code = sh("docker", "inspect", container, "--format", "{{.State.ExitCode}}").stdout.strip()
    expect(code == "0", f"a stop did not reach the hardened service: exit code {code}")
    f.api("project", "down", "hardened")


def recreated_services_keep_state(f):
    expect(f.dvt("run", "query").stdout.strip() == "0", "the new database is not empty")
    f.dvt("run", "insert")
    before = f.up("db", "web")
    replaced = f.items(f.api("project", "restart", "db", "web"))
    for name in ("db", "web"):
        expect(replaced[name]["container_id"] != before[name]["container_id"], name + " was not recreated")
    expect(f.dvt("run", "query").stdout.strip() == "1", "the database lost data when it was recreated")
    f.compose("up", "-d", "--wait", "--force-recreate", "devtools", "docker-control")
    expect(f.api("var", "get", "GREETING")["value"] == "hello", "the variable was lost")
    expect([t["title"] for t in f.api("task", "list")["items"]] == ["kept task"], "the task history was lost")
    locked = f.api("project", "up", "web", check=False)
    expect(not locked["ok"] and locked["error"]["details"]["remedies"][0]["argv"] == ["docker", "compose", "-p", f.name, "exec", "devtools", "dvt", "vault", "unlock"], f"locked vault guidance: {locked}")
    f.dvt("vault", "unlock", "--passphrase-stdin", stdin=f.passphrase + "\n")
    expect(f.dvt("run", "query").stdout.strip() == "1", "the kept secret no longer opens the database")
    items = f.up("web")
    expect(f.environment(items["web"]["container_id"]).get("API_TOKEN", "").rstrip("\n") == f.token, "the protected value was lost")


def changed_password_is_guided(f):
    f.password = f.secret()
    f.dvt("sec", "set", "DB_PASSWORD", "--stdin", stdin=f.password)
    item = f.up("db")["db"]
    expect(item.get("next") and "password" in item["next"], f"no password guidance: {item}")
    refused = f.dvt("run", "query", check=False)
    expect(refused.returncode != 0, "the database accepted a password it was never given")
    f.no_canary(refused.stdout + refused.stderr, "refused job output")
    f.follow(item["next"])
    expect(f.dvt("run", "query").stdout.strip() == "1", "the guided command did not change the password")
    expect(not f.status()[0]["db"].get("next"), "status still reports the password")


def restored_profile_is_separate(f):
    phrase = f.secret()
    f.dvt("backup", "create", "--profile", "accept", "--output", "/var/lib/devtools/accept.age", "--passphrase-stdin", stdin=phrase + "\n")
    restore = ["backup", "restore", "--file", "/var/lib/devtools/accept.age", "--profile", "accept", "--as", "restored", "--passphrase-stdin"]
    preview = f.api(*restore, stdin=phrase + "\n")
    digest = preview.get("digest") or preview["item"]["digest"]
    f.api(*restore, "--apply", digest, stdin=phrase + "\n")
    original = f.status()[0]["db"]
    containers, volumes = f.containers(), f.volumes()

    f.write("devtools.toml", CONFIG % "restored")
    reason, command = f.held("db")
    expect("accept" in reason, f"the hold does not name the other profile: {reason}")
    expect(command[:3] == ["docker", "container", "rm"] and command[-1] == original["container_id"], f"guidance {command}")
    expect(f.containers() == containers, f"a held start changed containers: {f.containers() ^ containers}")
    expect(volumes <= f.volumes(), f"a held start removed volumes: {volumes - f.volumes()}")
    expect(f.volumes() == volumes, f"a held start left new volumes: {f.volumes() - volumes}")
    reported = {u["id"] for u in f.status()[1] if u["kind"] == "volume"}
    expect(set(original["volumes"]) <= reported, f"volumes {original['volumes']} not reported: {reported}")
    f.follow(command)
    f.up("db")
    expect(f.dvt("run", "query").stdout.strip() == "0", "the restored profile adopted the original data")
    expect(volumes <= f.volumes(), "a volume of the original profile was removed")

    f.write("devtools.toml", CONFIG % "accept")
    f.follow(f.held("db")[1])
    f.up("db")
    expect(f.dvt("run", "query").stdout.strip() == "1", "the original profile lost its records")


STEPS = [boot, missing_value_starts_nothing, declared_values_only, hardened_service_restarts_with_values, recreated_services_keep_state, changed_password_is_guided, restored_profile_is_separate]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True, help="Built Docker mode image to accept")
    args = parser.parse_args()
    f = Fixture(args.image)
    done, failure = {}, None
    try:
        for step in STEPS:
            started = time.monotonic()
            step(f)
            done[step.__name__] = round(time.monotonic() - started, 1)
    except (AssertionError, KeyError, ValueError, subprocess.TimeoutExpired) as error:
        failure = f"{step.__name__}: {type(error).__name__}: {error}"
        for canary in f.canaries:
            failure = failure.replace(canary, "[secret]")
    finally:
        f.close()
    print(json.dumps({"result": "fail" if failure else "pass", "image": args.image, "seconds": done, **({"reason": failure} if failure else {})}, ensure_ascii=False))
    return 1 if failure else 0


if __name__ == "__main__":
    raise SystemExit(main())
