"""Run installed-release scenarios with isolated user data and working directories."""

import argparse
import contextlib
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
import uuid

from vault_fixture import retire_home_sessions
from cli_reliability_fixture import build_diagnostic_validator

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
from fixture_paths import temporary_fixture
from cli_json import json_argv, json_environment


TEST_VERSIONS = ("0.0.0-test.1", "0.0.0-test.2")
SCENARIO_TIMEOUT_SECONDS = 180

# Repository-local variables exported by Git hooks must not route fixture Git
# operations into the caller's worktree, object database, refs, or index.
GIT_LOCAL_ENVIRONMENT = (
    "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS",
    "GIT_CONFIG_COUNT", "GIT_OBJECT_DIRECTORY", "GIT_DIR", "GIT_WORK_TREE",
    "GIT_IMPLICIT_WORK_TREE", "GIT_GRAFT_FILE", "GIT_INDEX_FILE",
    "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_PREFIX",
    "GIT_SHALLOW_FILE", "GIT_COMMON_DIR", "GIT_NAMESPACE",
)


def host_target(repository: Path):
    result = subprocess.run(
        ["go", "env", "GOHOSTOS", "GOHOSTARCH"],
        cwd=repository,
        text=True,
        capture_output=True,
        check=True,
    )
    values = result.stdout.splitlines()
    if len(values) != 2:
        raise RuntimeError("Cannot resolve host Go target")
    return values[0], values[1]


def package_test_releases(repository: Path, releases: Path) -> None:
    releases.mkdir(parents=True, exist_ok=True)
    target_os, target_arch = host_target(repository)
    source_commit=subprocess.check_output(['git','rev-parse','HEAD'],cwd=repository,text=True).strip()
    for version in TEST_VERSIONS:
        env = dict(
            os.environ,
            VERSION=version,
            OUTPUT_DIR=str(releases),
            COMMIT=source_commit,
            TARGET_OS=target_os,
            TARGET_ARCH=target_arch,
        )
        subprocess.run(["sh", "scripts/package.sh"], cwd=repository, env=env, check=True)
    env = dict(os.environ, VERSION=TEST_VERSIONS[0], OUTPUT_DIR=str(releases))
    subprocess.run(["sh", "scripts/package-skill.sh"], cwd=repository, env=env, check=True)


def owned_proxies(home: Path):
    """Map each proxy daemon started from this HOME's CLI to its command line."""
    listed = subprocess.run(["ps", "-axww", "-o", "pid=,command="], check=True,
                            text=True, capture_output=True, timeout=10)
    owned = {}
    for line in listed.stdout.splitlines():
        pid, _, command = line.strip().partition(" ")
        command = command.strip()
        if command.startswith(f"{home}{os.sep}") and " __proxy-serve " in command:
            owned[int(pid)] = command
    return owned


def retire_owned_proxies(home: Path) -> bool:
    """End and report daemons a scenario left behind, whichever data root they use."""
    left = owned_proxies(home)
    for pid, command in left.items():
        print(f"Proxy daemon still running: {command}", file=sys.stderr, flush=True)
        with contextlib.suppress(ProcessLookupError):
            os.kill(pid, signal.SIGTERM)
    # A daemon records its end in the data root, so wait before removing the root.
    deadline = time.monotonic() + 10
    while left and owned_proxies(home) and time.monotonic() < deadline:
        time.sleep(.05)
    return not left


def cleanup_managed_processes(home: Path, env) -> bool:
    binary = home / ".local/bin/devtools"
    if not binary.is_file():
        return retire_owned_proxies(home)

    def run(*args):
        try:
            return subprocess.run(
                json_argv(binary, args, environment=env, cwd=home),
                cwd=home,
                env=json_environment(env),
                text=True,
                capture_output=True,
                timeout=10,
            )
        except (OSError, subprocess.TimeoutExpired):
            return None

    clean = True
    run("proxy", "stop", "--all", "--request-id", str(uuid.uuid4()))
    proxy_status = run("proxy", "status", "--all")
    if proxy_status is None or proxy_status.returncode != 0:
        clean = False
    else:
        try:
            if any(item["running"] for item in json.loads(proxy_status.stdout)["data"]["items"]):
                clean = False
        except (KeyError, TypeError, json.JSONDecodeError):
            clean = False
    clean = retire_owned_proxies(home) and clean

    profiles = set()
    listed = run("profile", "list")
    if listed is not None and listed.returncode == 0:
        try:
            profiles.update(
                item["profile"]
                for item in json.loads(listed.stdout)["data"]["items"]
                if isinstance(item.get("profile"), str)
            )
        except (KeyError, TypeError, json.JSONDecodeError):
            pass

    for config in home.rglob("devtools.toml"):
        inspected = run("project", "inspect", "--dir", str(config.parent))
        if inspected is None or inspected.returncode != 0:
            continue
        try:
            profile = json.loads(inspected.stdout)["data"]["item"]["profile"]
        except (KeyError, TypeError, json.JSONDecodeError):
            continue
        if isinstance(profile, str):
            profiles.add(profile)

    for profile in sorted(profiles):
        run("dashboard", "stop", "--profile", profile)
        dashboard_status = run("dashboard", "status", "--profile", profile)
        if dashboard_status is None or dashboard_status.returncode != 0:
            clean = False
        else:
            try:
                if json.loads(dashboard_status.stdout)["data"]["item"]["running"]:
                    clean = False
            except (KeyError, TypeError, json.JSONDecodeError):
                clean = False

        processes = run("process", "list", "--profile", profile, "--view", "history", "--state", "running", "--state", "starting", "--state", "stopping", "--state", "unknown", "--state", "interrupted", "--limit", "200")
        if processes is None or processes.returncode != 0:
            clean = False
            continue
        try:
            items = json.loads(processes.stdout)["data"]["items"]
        except (KeyError, TypeError, json.JSONDecodeError):
            clean = False
            continue
        for item in items:
            if item.get("ended_at") is not None:
                continue
            run(
                "process",
                "stop",
                item["id"],
                "--request-id",
                str(uuid.uuid4()),
            )

        remaining = run("process", "list", "--profile", profile, "--view", "history", "--state", "running", "--state", "starting", "--state", "stopping", "--state", "unknown", "--state", "interrupted", "--limit", "200")
        if remaining is None or remaining.returncode != 0:
            clean = False
            continue
        try:
            if any(
                item.get("ended_at") is None
                for item in json.loads(remaining.stdout)["data"]["items"]
            ):
                clean = False
        except (KeyError, TypeError, json.JSONDecodeError):
            clean = False
    return retire_home_sessions(home) and clean


def run_scenarios(selected, scenarios, repository: Path, releases: Path) -> int:
    installer = repository / "scripts/install.sh"
    readme = repository / "README.md"
    install_doc = repository / "docs/install.md"
    canonical_skill = repository / "skills/devtools/SKILL.md"
    # Resolve before replacing HOME so fixture Go helpers and baseline builds
    # reuse the caller's caches instead of rebuilding inside every scenario.
    go_caches = json.loads(subprocess.check_output(
        ["go", "env", "-json", "GOCACHE", "GOMODCACHE"], cwd=repository, text=True
    ))

    for name in selected:
        started = time.monotonic()
        with temporary_fixture(prefix=f"devtools-{name}-") as temporary:
            validator = None
            if name == 'cli_reliability':
                # Build with the caller's Go cache before replacing HOME.
                validator = build_diagnostic_validator(temporary / 'diagnostic-validator')
            home = temporary / "home"
            home.mkdir(mode=0o700)
            env = dict(
                os.environ,
                HOME=str(home),
                XDG_CONFIG_HOME=str(home / ".config"),
                XDG_DATA_HOME=str(home / ".local/share"),
                XDG_CACHE_HOME=str(home / ".cache"),
                GIT_CONFIG_GLOBAL="/dev/null",
                GIT_CONFIG_NOSYSTEM="1",
                DEVTOOLS_TEST_INSTALLER=str(installer),
                DEVTOOLS_TEST_RELEASES=str(releases),
                DEVTOOLS_TEST_README=str(readme),
                DEVTOOLS_TEST_INSTALL_DOC=str(install_doc),
                DEVTOOLS_TEST_CANONICAL_SKILL=str(canonical_skill),
                DEVTOOLS_FORMAT="json",
                **go_caches,
            )
            for key in GIT_LOCAL_ENVIRONMENT:
                env.pop(key, None)
            if validator:
                env['DEVTOOLS_TEST_DIAGNOSTIC_VALIDATOR'] = str(validator)
            for key in ("DEVTOOLS_ISOLATED_ROOT", "DEVTOOLS_TASK_CONTEXT"):
                env.pop(key, None)
            print(f"Running scenario: {name}", flush=True)
            try:
                result = subprocess.run(
                    [sys.executable, "-B", "-u", str(scenarios[name])],
                    cwd=home,
                    env=env,
                    timeout=SCENARIO_TIMEOUT_SECONDS,
                )
            except subprocess.TimeoutExpired:
                print(f"Scenario timed out after {SCENARIO_TIMEOUT_SECONDS}s: {name}", file=sys.stderr, flush=True)
                return 124
            finally:
                cleaned = cleanup_managed_processes(home, env)
                print(f"Scenario duration (including cleanup): {name}: {time.monotonic() - started:.3f}s", flush=True)
            if result.returncode:
                return result.returncode if result.returncode > 0 else 128 - result.returncode
            if not cleaned:
                print(f"Scenario left managed processes running: {name}", file=sys.stderr)
                return 1
    return 0


def main():
    root = Path(__file__).resolve().parent
    repository = root.parent
    scenarios = {
        path.stem: path for path in sorted((root / "scenarios").glob("*.py"))
    }

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scenarios", nargs="*", help="Scenario names, or all (default)")
    parser.add_argument("--list", action="store_true", help="List available scenarios")
    parser.add_argument(
        "--releases",
        type=Path,
        help="Use an existing directory of packaged test releases instead of building fixtures",
    )
    args = parser.parse_args()

    if args.list:
        print("\n".join(scenarios))
        return 0

    selected = args.scenarios or ["all"]
    if selected == ["all"]:
        selected = list(scenarios)
    if not selected or any(name not in scenarios for name in selected):
        parser.error("Choose all or named scenarios from --list")

    if args.releases is not None:
        releases = args.releases.resolve()
        if not releases.is_dir():
            parser.error("--releases must name an existing directory")
        return run_scenarios(selected, scenarios, repository, releases)

    with temporary_fixture(prefix="devtools-verify-releases-") as temporary:
        releases = temporary / "releases"
        started = time.monotonic()
        package_test_releases(repository, releases)
        print(f"Test release preparation: {time.monotonic() - started:.3f}s", flush=True)
        return run_scenarios(selected, scenarios, repository, releases)


if __name__ == "__main__":
    sys.exit(main())
