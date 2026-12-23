#!/usr/bin/env python3
"""Accept recovery in Docker mode by following only the guidance it prints.

Starts the web example with a wrong socket group and no app image, edits the
checkout while nothing watches it, and then takes away what Devtools relies
on: its creation records, its services, and the container it started. After
each step the printed command must be enough to continue, and no container or
volume may be adopted or removed without it.
"""

import argparse
import json
from pathlib import Path
import re
import subprocess
import time

from docker_mode_examples import Example
from docker_mode_values import expect, sh


class Checkout(Example):
    def container(self, service="web"):
        """The running containers of a service, whoever created them."""
        out = sh("docker", "ps", "-q", "--no-trunc", "--filter", f"label=com.docker.compose.project={self.name}", "--filter", f"label=com.docker.compose.service={service}").stdout.split()
        expect(len(out) == 1, f"{service} runs in {len(out)} containers")
        return out[0]

    def refused(self, *argv):
        """Run a command that must fail; return its message and next command."""
        body = self.api(*argv, check=False)
        expect(not body["ok"], f"{argv} succeeded: {body}")
        details = body["error"]["details"]
        message = " ".join([body["error"]["message"], *(cause["message"] for cause in details.get("causes", []))])
        return message, details["remedies"][0]["argv"]

    def source(self, name):
        return sh("docker", "exec", self.container(), "cat", "/app/src/" + name, check=False).stdout


def wrong_group_is_guided(f):
    env = (f.root / ".env").read_text()
    f.write(".env", re.sub(r"(?m)^DVT_DOCKER_GID=.*$", "DVT_DOCKER_GID=54321", env))
    f.compose("up", "-d")
    deadline = time.monotonic() + 15
    # Until the control service answers, the check reports only that.
    while not (setting := re.search(r"set (DVT_DOCKER_GID=\d+) in \.env", (answer := f.refused("docker", "serve", "check"))[0])):
        expect(time.monotonic() < deadline, f"the message does not name the group: {answer[0]}")
        time.sleep(0.3)
    command = answer[1]
    expect(setting[1] in env, f"the message names another group: {setting[1]}")
    f.write(".env", re.sub(r"(?m)^DVT_DOCKER_GID=.*$", setting[1], env))
    f.follow(command)
    f.api("docker", "serve", "check")


def missing_image_is_guided(f):
    message, command = f.refused("project", "up", "web")
    expect("not on the engine" in message, message)
    f.follow(command)
    f.up("web")


def edits_without_watch_apply(f):
    f.write("src/old.js", "export {}\n")
    f.up("web")
    expect(f.source("old.js"), "a new file was not copied")
    (f.root / "src/old.js").unlink()
    f.write("src/message.js", 'export const message = "offline";\n')
    f.up("web")
    expect("offline" in f.source("message.js"), "an edit made without watch is missing")
    expect(not f.source("old.js"), "a deleted file is still in the container")


def replaced_files_apply(f):
    """An editor replaces a file; both services must follow it by path."""
    control, before = f.container("docker-control"), f.container()
    text = (f.root / "docker-compose.yml").read_text()
    f.write("docker-compose.yml", text.replace("  web:\n", "  web:\n    labels: {edited: 'yes'}\n", 1))
    message, command = f.refused("project", "up", "web")
    expect("labels" in message, f"the rejected field is not named: {message}")
    f.write("docker-compose.yml", text.replace("  web:\n", "  web:\n    environment: {EDITED: 'yes'}\n", 1))
    f.follow(command)
    f.write("devtools.toml", (f.root / "devtools.toml").read_text() + '\n[commands.version]\ncompose = { service = "web" }\nexec = ["node", "--version"]\n')
    expect(f.container() == before, "editing a file replaced the app")
    expect("version" in [item["name"] for item in f.api("command", "list")["items"]], "devtools.toml was not read again")
    f.up("web")
    expect(f.container("docker-control") == control, "the control service was replaced")
    expect("EDITED=yes" in sh("docker", "exec", f.container(), "env").stdout, "the new Compose definition was not used")


def configuration_edit_reaches_the_host(f):
    """Only a run that mounts the checkout writable may change devtools.toml."""
    edit = json.dumps({"exec": ["node", "-p", "1"]})
    path = f.root / "devtools.toml"
    before = path.read_text()
    revision = f.api("config", "inspect")["revision"]
    argv = ["command", "update", "version", "--revision", revision, "--stdin"]
    expect(not f.api(*argv, check=False, stdin=edit)["ok"] and path.read_text() == before, "the read-only checkout was changed")
    owner = f.root.stat()
    f.compose("run", "--rm", "--no-deps", "-T", "-u", f"{owner.st_uid}:{owner.st_gid}", "-v", f"{f.root}:/workspace", "devtools", "--format", "json", "--isolated-root", "/tmp/dvt", *argv, stdin=edit)
    expect(path.read_text() != before, "the host file was not edited")
    expect(f.api("config", "inspect")["revision"] != revision, "the service did not read the edit")


def held_until_removed(f, old):
    """A container without a record is never adopted; its removal is guided."""
    volumes = f.volumes()
    message, command = f.refused("project", "up", "web")
    expect(f.container() == old and f.volumes() == volumes, "a held start changed something")
    expect(command[:3] == ["docker", "container", "rm"] and command[-1] in old, f"{message}: {command}")
    f.follow(command)
    f.up("web")
    expect(f.container() != old, "the old container was adopted")


def lost_records_are_held(f):
    old = f.container()
    f.compose("rm", "-sf", "docker-control")
    sh("docker", "volume", "rm", f.name + "_controller-state")
    f.compose("up", "-d", "--wait")
    expect(old in json.dumps(f.status()[1]), "the container without a record is not reported")
    held_until_removed(f, old)


def compose_down_keeps_the_app(f):
    volumes = f.volumes()
    f.compose("down", check=False)
    f.compose("up", "-d", "--wait")
    expect(volumes <= f.volumes(), "docker compose down removed a volume")
    f.up("web")
    f.container()


def compose_up_is_held(f):
    f.api("project", "down", "web")
    f.compose("--profile", "managed", "up", "-d", "web")
    held_until_removed(f, f.container())


STEPS = [wrong_group_is_guided, missing_image_is_guided, edits_without_watch_apply, replaced_files_apply, configuration_edit_reaches_the_host, lost_records_are_held, compose_down_keeps_the_app, compose_up_is_held]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True, help="Built Docker mode image to accept")
    args = parser.parse_args()
    done, failure, f = {}, None, Checkout("web", args.image)
    try:
        for step in STEPS:
            started = time.monotonic()
            step(f)
            done[step.__name__] = round(time.monotonic() - started, 1)
    except (AssertionError, KeyError, ValueError, OSError, subprocess.TimeoutExpired) as problem:
        failure = f"{step.__name__}: {type(problem).__name__}: {problem}"
    finally:
        f.close()
    print(json.dumps({"result": "fail" if failure else "pass", "image": args.image, "seconds": done, **({"reason": failure} if failure else {})}))
    return 1 if failure else 0


if __name__ == "__main__":
    raise SystemExit(main())
