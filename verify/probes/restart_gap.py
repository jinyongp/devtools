"""Measure how long real development servers refuse connections while restarting.

The proxy retries a refused dial for 2s, so this window decides whether that
budget covers a restart. Uses the frozen proxy-compat fixtures (install them
first) on an owned copy, loopback only. It reports numbers and does not judge.

    python3 -B verify/probes/restart_gap.py --output restart-gap.json
"""

import argparse
import json
import os
from pathlib import Path
import platform
import shutil
import socket
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from proxy_compat import CASES, FIXTURES, free_port, owned_scratch, ready, stop_owned

# The config file whose change restarts each server, and the log line it prints.
SERVERS = {
    "vite-react": ("vite.config.mjs", "server restarted"),
    "vite-vue": ("vite.config.mjs", "server restarted"),
    "nuxt": ("nuxt.config.ts", "reloading nuxt"),
}


def accepts(port):
    with socket.socket() as connection:
        # Windows reports a refusal only after about 2s; an unanswered loopback
        # dial counts as one, which limits the resolution there to 50ms.
        connection.settimeout(0.05)
        return connection.connect_ex(("127.0.0.1", port)) == 0


class Refusals:
    """The longest stretch of polls during which nothing accepted."""

    def __init__(self, started=None):
        self.since = started
        self.longest = 0.0
        self.count = 0

    def poll(self, port):
        attempted = time.monotonic()
        if accepts(port):
            if self.since is not None:
                self.longest = max(self.longest, time.monotonic() - self.since)
                self.since = None
            return True
        self.count += 1
        if self.since is None:
            self.since = attempted
        return False


def milliseconds(seconds):
    return round(seconds * 1000, 1)


def measure(name, runs, result):
    config, marker = SERVERS[name]
    with owned_scratch(result) as scratch:
        work = scratch / "fixtures"
        shutil.copytree(FIXTURES, work, ignore=shutil.ignore_patterns("node_modules", "pnpm-lock.yaml"))
        os.symlink(FIXTURES / "node_modules", work / "node_modules", target_is_directory=True)
        home = scratch / "home"
        home.mkdir()
        port = free_port()
        host = f"app.localhost:{port}"
        environment = dict(os.environ, HOME=str(home), USERPROFILE=str(home), XDG_CONFIG_HOME=str(home / "config"),
                           NUXT_TELEMETRY_DISABLED="1", PROXY_COMPAT_PORT=str(port), PROXY_COMPAT_ORIGIN=f"http://{host}")
        entry, arguments, _ = CASES[name]
        argv = ["node", str(work / "node_modules" / entry), *arguments, "--port", str(port)]
        log = scratch / "server.log"

        def start(stream):
            return subprocess.Popen(argv, cwd=work / name, env=environment, stdout=stream, stderr=subprocess.STDOUT,
                                    start_new_session=os.name != "nt")

        server = None
        try:
            with log.open("w", encoding="utf8") as stream:
                server = start(stream)
                ready(server, port, host, log)
                result["config_change"] = []
                original = (work / name / config).read_text(encoding="utf8")
                for run in range(runs):
                    time.sleep(2)
                    seen = log.read_text(encoding="utf8", errors="replace").lower().count(marker)
                    # Nuxt ignores a save that leaves the loaded config unchanged.
                    if name == "nuxt":
                        opening = "defineNuxtConfig({"
                        changed = original.replace(opening, f"{opening}\n  runtimeConfig: {{ measureRestart: '{run}' }},")
                    else:
                        changed = original + f"// restart {run}\n"
                    (work / name / config).write_text(changed, encoding="utf8")
                    refusals = Refusals()
                    deadline, settled = time.monotonic() + 60, None
                    while time.monotonic() < deadline:
                        accepting = refusals.poll(port)
                        if settled is None:
                            if log.read_text(encoding="utf8", errors="replace").lower().count(marker) > seen:
                                settled = time.monotonic() + 5
                        elif accepting and time.monotonic() > settled:
                            break
                        time.sleep(0.005)
                    if settled is None:
                        # No restart was seen, so there is no gap to report.
                        result["config_change"].append({"restart_observed": False,
                                                        "log_tail": log.read_text(encoding="utf8", errors="replace")[-2000:]})
                        break
                    ready(server, port, host, log)
                    result["config_change"].append({"restart_observed": True, "refused_ms": milliseconds(refusals.longest),
                                                    "refused_polls": refusals.count, "accepting": refusals.since is None})
                result["process_restart"] = []
                for _ in range(runs):
                    stopped = time.monotonic()
                    stop_owned(server)
                    server = start(stream)
                    refusals = Refusals(stopped)
                    while not refusals.poll(port):
                        if server.poll() is not None or time.monotonic() - stopped > 120:
                            raise RuntimeError("development server did not accept again")
                        time.sleep(0.005)
                    result["process_restart"].append({"refused_ms": milliseconds(refusals.longest)})
                    ready(server, port, host, log)
        finally:
            stop_owned(server)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--runs", type=int, default=5)
    parser.add_argument("--server", action="append", choices=SERVERS)
    options = parser.parse_args()
    node = subprocess.run(["node", "--version"], capture_output=True, text=True, check=True).stdout.strip()
    report = {"schema_version": 1, "os": sys.platform, "arch": platform.machine(), "node": node, "servers": {}}
    failed = False
    for name in options.server or SERVERS:
        result = report["servers"][name] = {}
        package = "nuxt" if name == "nuxt" else "vite"
        try:
            result["version"] = json.loads((FIXTURES / "node_modules" / package / "package.json").read_text(encoding="utf8"))["version"]
            measure(name, options.runs, result)
        except Exception as error:
            failed = True
            result["error"] = str(error)[-2000:]
        print(f"restart-gap {name}: {json.dumps(result)}", flush=True)
    options.output.write_text(json.dumps(report, indent=2) + "\n", encoding="utf8")
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
