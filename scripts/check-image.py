#!/usr/bin/env python3
"""Accept a built Docker mode image for one platform.

Checks the release identity, pinned Docker CLI and Compose versions, source
labels, the UID 1000 user, writable state paths (including a fresh volume),
the `dvt` alias, and that `devtools docker serve` answers for its project,
guides to the missing control service, and stops cleanly on SIGTERM. Every container and volume it creates is removed.
"""

import argparse
import json
import subprocess
import sys
import time
import uuid

DOCKER_CLI_VERSION = "29.10.2"
COMPOSE_VERSION = "5.8.1"
SOURCE = "https://github.com/jinyongp/devtools"


def docker(*args, check=True, timeout=120):
    result = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=timeout)
    if check and result.returncode != 0:
        raise AssertionError(f"docker {' '.join(args)} failed ({result.returncode}): {result.stderr.strip()}")
    return result


def run(image, platform, *args, entrypoint=None, extra=()):
    argv = ["run", "--rm", "--platform", platform, *extra]
    if entrypoint is not None:
        argv += ["--entrypoint", entrypoint]
    return docker(*argv, image, *args)


def expect(condition, message):
    if not condition:
        raise AssertionError(message)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", required=True)
    parser.add_argument("--platform", required=True, choices=["linux/amd64", "linux/arm64"])
    parser.add_argument("--version", required=True)
    parser.add_argument("--commit", required=True)
    args = parser.parse_args()
    image, platform = args.image, args.platform
    checks = []

    config = json.loads(docker("image", "inspect", image).stdout)[0]
    expect(config["Architecture"] == platform.split("/")[1], f"image architecture is {config['Architecture']}")
    labels = config["Config"].get("Labels") or {}
    expect(labels.get("org.opencontainers.image.version") == args.version, f"version label {labels.get('org.opencontainers.image.version')}")
    expect(labels.get("org.opencontainers.image.revision") == args.commit, f"revision label {labels.get('org.opencontainers.image.revision')}")
    expect(labels.get("org.opencontainers.image.source") == SOURCE, f"source label {labels.get('org.opencontainers.image.source')}")
    expect(config["Config"].get("User") == "1000:1000", f"user {config['Config'].get('User')}")
    expect(config["Config"].get("WorkingDir") == "/workspace", f"working directory {config['Config'].get('WorkingDir')}")
    checks.append("labels_user_workdir")

    for entrypoint in (None, "dvt"):
        identity = json.loads(run(image, platform, "--format", "json", "version", entrypoint=entrypoint).stdout)
        data = identity.get("data", {})
        expect(identity.get("ok") and data.get("version") == args.version and data.get("commit") == args.commit,
               f"{entrypoint or 'devtools'} version reported {data}")
    checks.append("devtools_and_dvt_identity")

    expect(run(image, platform, "-u", entrypoint="id").stdout.strip() == "1000", "process does not run as UID 1000")
    checks.append("uid_1000")

    docker_version = run(image, platform, "--version", entrypoint="docker").stdout
    expect(f"version {DOCKER_CLI_VERSION}," in docker_version, f"Docker CLI {docker_version.strip()}")
    compose_version = run(image, platform, "compose", "version", "--short", entrypoint="docker").stdout.strip()
    expect(compose_version.lstrip("v") == COMPOSE_VERSION, f"Compose {compose_version}")
    checks.append("pinned_docker_cli_and_compose")

    help_text = run(image, platform, "docker", "serve", "--help").stdout
    expect("devtools docker serve" in help_text, "docker serve help is missing")
    checks.append("docker_serve_help")

    # A fresh anonymous volume on the state path must start writable for UID 1000.
    probe = "set -e; for d in \"$XDG_CONFIG_HOME\" \"$XDG_DATA_HOME\" \"$XDG_CACHE_HOME\" \"$DOCKER_CONFIG\"; do touch \"$d/.probe\"; done"
    run(image, platform, "-c", probe, entrypoint="sh", extra=("--volume", "/var/lib/devtools"))
    checks.append("writable_state_on_fresh_volume")

    name = f"devtools-image-check-{uuid.uuid4().hex[:12]}"
    docker("run", "--detach", "--platform", platform, "--name", name, image, "docker", "serve", "--project", "image-check")
    try:
        # Without a docker-control service, serve check stops at the control
        # channel; that answer names the project, so the devtools service
        # itself answered.
        deadline = time.monotonic() + 30
        while True:
            ready = docker("exec", name, "dvt", "--format", "json", "docker", "serve", "check", check=False)
            if ready.returncode == 3:
                failure = json.loads(ready.stdout or ready.stderr)["error"]
                if failure["code"] == "docker_control_unavailable":
                    argv = failure["details"]["remedies"][0]["argv"]
                    expect(argv == ["docker", "compose", "-p", "image-check", "logs", "docker-control"], f"control guidance {argv}")
                    break
            expect(time.monotonic() < deadline, f"docker serve never became ready: {ready.stdout}{ready.stderr}")
            time.sleep(0.5)
        docker("stop", "--time", "10", name)
        state = json.loads(docker("inspect", name).stdout)[0]["State"]
        expect(state["ExitCode"] == 0, f"docker serve exited {state['ExitCode']} on SIGTERM")
        logs = docker("logs", name)
        expect("devtools docker serve: ready" in logs.stderr + logs.stdout, "readiness line missing from logs")
    finally:
        docker("rm", "--force", "--volumes", name, check=False)
    checks.append("serve_ready_and_clean_stop")

    print(json.dumps({"result": "pass", "image": image, "platform": platform, "checks": checks}))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except AssertionError as error:
        print(json.dumps({"result": "fail", "reason": str(error)}))
        sys.exit(1)
