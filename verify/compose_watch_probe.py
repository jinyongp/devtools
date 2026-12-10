"""Probe whether Compose Watch syncs into a container that Devtools created.

Creates one container with the Compose labels the Docker mode plan assigns,
runs `compose watch --no-up` for its service and observes add, change and
delete on the host. Removes only its owned container. Writes JSON evidence.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

IMAGE = 'python:3.13-alpine'
COMPOSE_FILE = """services:
  api:
    image: python:3.13-alpine
    profiles: [managed]
    command: ["sleep", "600"]
    develop:
      watch:
        - action: sync
          path: ./src
          target: /app/src
"""


def run(command, timeout=120, check=False):
    result = subprocess.run(command, capture_output=True, text=True, timeout=timeout)
    if check and result.returncode != 0:
        raise RuntimeError(f'{command[:3]} failed ({result.returncode}): {result.stderr.strip()[-600:]}')
    return result


def write_exact(path, text):
    path.write_bytes(text.encode('utf-8'))


def wait_for(docker, container, script, seconds=20, retrigger=None):
    start = time.monotonic()
    last = start
    while time.monotonic() - start < seconds:
        if run([docker, 'exec', container, 'sh', '-c', script]).returncode == 0:
            return round((time.monotonic() - start) * 1000)
        if retrigger and time.monotonic() - last >= 5:
            # Watch may still be starting on slow hosts; repeat the event instead of failing.
            retrigger()
            last = time.monotonic()
        time.sleep(0.2)
    return None


def stop(process):
    if process.poll() is not None:
        return
    if os.name == 'nt':
        # `docker compose` runs the Compose plugin as a child process that a plain terminate leaves running.
        run(['taskkill', '/T', '/F', '/PID', str(process.pid)], timeout=30)
    else:
        process.terminate()
    try:
        process.wait(timeout=20)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=20)


def observe(docker, compose, project, root, container, global_args, services):
    source = root / 'src'
    log_path = root / f'watch-{uuid.uuid4().hex}.log'
    # A file instead of a pipe: a surviving plugin process cannot block reading the output.
    with open(log_path, 'wb') as log:
        watch = subprocess.Popen([*compose, '-p', project, '-f', str(root / 'compose.yaml'),
                                  '--project-directory', str(root), *global_args, 'watch', '--no-up', *services],
                                 stdout=log, stderr=subprocess.STDOUT)
    result = {'status': 'fail', 'arguments': [*global_args, 'watch', '--no-up', *services]}
    try:
        time.sleep(5)
        if watch.poll() is not None:
            result['exit'] = watch.returncode
            return result
        write_exact(source / 'a.txt', 'one\n')
        added = wait_for(docker, container, '[ "$(cat /app/src/a.txt)" = one ]', seconds=40,
                         retrigger=lambda: write_exact(source / 'a.txt', 'one\n'))
        write_exact(source / 'a.txt', 'two\n')
        changed = wait_for(docker, container, '[ "$(cat /app/src/a.txt)" = two ]')
        (source / 'a.txt').unlink()
        deleted = wait_for(docker, container, '[ ! -e /app/src/a.txt ]') if added is not None else None
        result['sync'] = {'added_ms': added, 'changed_ms': changed, 'deleted_ms': deleted}
        result['status'] = 'pass' if None not in (added, changed, deleted) else 'fail'
        return result
    finally:
        stop(watch)
        output = log_path.read_text(encoding='utf-8', errors='replace')
        result['output_tail'] = output.strip().splitlines()[-8:]
        if (source / 'a.txt').exists():
            (source / 'a.txt').unlink()
        run([docker, 'exec', container, 'rm', '-rf', '/app/src'])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--docker', default='docker', help='Docker CLI executable')
    parser.add_argument('--compose', help='Standalone Compose executable; defaults to `docker compose`')
    parser.add_argument('--evidence', type=Path, required=True)
    args = parser.parse_args()
    compose = [args.compose] if args.compose else [args.docker, 'compose']
    project = f'dvtw-{uuid.uuid4().hex[:12]}'
    owned = f'dev.devtools.watch-probe={project}'
    report = {'result': 'fail', 'project': project, 'variants': {}}
    try:
        report['compose_version'] = run([*compose, 'version', '--short'], check=True).stdout.strip()
        report['server_version'] = run([args.docker, 'version', '--format', '{{.Server.Version}}'], check=True).stdout.strip()
        run([args.docker, 'pull', '-q', IMAGE], timeout=600, check=True)
        with tempfile.TemporaryDirectory(prefix='dvtw-', dir=os.environ.get('RUNNER_TEMP')) as directory:
            root = Path(directory)
            (root / 'src').mkdir()
            write_exact(root / 'compose.yaml', COMPOSE_FILE)
            labels = [f'com.docker.compose.project={project}', 'com.docker.compose.service=api',
                      'com.docker.compose.oneoff=False', 'com.docker.compose.container-number=1',
                      'com.docker.compose.config-hash=devtools-managed', owned]
            label_args = [item for label in labels for item in ('--label', label)]
            container = run([args.docker, 'run', '-d', '--name', f'{project}-api-devtools', *label_args,
                             IMAGE, 'sleep', '600'], check=True).stdout.strip()
            profile = ['--profile', 'managed']
            variants = {'service_name_only': ([], ['api']),
                        'service_with_profile': (profile, ['api']),
                        'all_services_without_profile': ([], []),
                        'all_services_with_profile': (profile, [])}
            for name, (global_args, services) in variants.items():
                report['variants'][name] = observe(args.docker, compose, project, root, container,
                                                   global_args, services)
            # The plan's example watches every service with the managed profile and no service argument.
            report['result'] = report['variants']['all_services_with_profile']['status']
    except Exception as caught:
        report['error'] = str(caught)[-600:]
    finally:
        try:
            ids = run([args.docker, 'ps', '-aq', '--filter', f'label={owned}']).stdout.split()
            if ids:
                run([args.docker, 'rm', '-f', '-v', *ids])
            report['remaining'] = len(run([args.docker, 'ps', '-aq', '--filter', f'label={owned}']).stdout.split())
        except Exception as caught:
            report['cleanup_error'] = str(caught)[-300:]
            report['result'] = 'fail'
        if report.get('remaining'):
            report['result'] = 'fail'
    args.evidence.parent.mkdir(parents=True, exist_ok=True)
    args.evidence.write_text(json.dumps(report, indent=2) + '\n', encoding='utf-8')
    print(json.dumps(report, indent=2))
    return 0 if report['result'] == 'pass' else 1


if __name__ == '__main__':
    sys.exit(main())
