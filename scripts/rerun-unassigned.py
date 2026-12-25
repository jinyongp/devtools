"""Rerun the jobs of one workflow run that GitHub cancelled without a runner.

A check that ran and failed is never rerun: any such job stops this script.
"""
import json
import os
import subprocess
import sys
import time

UNASSIGNED = 'The job was not acquired by Runner of type hosted'
# These only report the result of the jobs before them.
GATES = {'Unix validation'}
MAX_ATTEMPTS = 8
POLL_SECONDS = 60


def leaf(job):
    return job['name'].rsplit(' / ', 1)[-1]


def plan(run, jobs, messages):
    """Return (API path to post, or None, and the reason)."""
    if run['status'] != 'completed':
        return None, 'still running'
    if run['conclusion'] != 'failure':
        return None, 'ended with ' + str(run['conclusion'])
    ended = [job for job in jobs if job['conclusion'] not in ('success', 'skipped', 'neutral')
             and leaf(job) not in GATES]
    unassigned = [job for job in ended if job['conclusion'] == 'cancelled' and not job['steps']
                  and any(UNASSIGNED in message for message in messages(job))]
    other = [job['name'] for job in ended if job not in unassigned]
    if other:
        return None, 'other jobs did not pass: ' + ', '.join(other)
    if not unassigned:
        return None, 'no job was left without a runner'
    if run['run_attempt'] >= MAX_ATTEMPTS:
        return None, f'attempt limit {MAX_ATTEMPTS} reached'
    names = ', '.join(job['name'] for job in unassigned)
    if all(job['name'].startswith('homebrew / ') for job in unassigned):
        # The Formula, its native checks and its publication must share an attempt.
        generate = [job for job in jobs if job['name'].startswith('homebrew / ') and leaf(job) == 'generate']
        if len(generate) != 1:
            return None, 'the Homebrew generate job was not found'
        return f'actions/jobs/{generate[0]["id"]}/rerun', names
    return f'actions/runs/{run["id"]}/rerun-failed-jobs', names


def gh(path, *options):
    command = ['gh', 'api', f'repos/{os.environ["GITHUB_REPOSITORY"]}/{path}', *options]
    return subprocess.run(command, check=True, capture_output=True, text=True, timeout=60).stdout


def read(path):
    # Reads are safe to repeat; GitHub answers 502 now and then.
    for delay in (5, 15, 45, None):
        try:
            return json.loads(gh(path))
        except (subprocess.SubprocessError, ValueError):
            if delay is None:
                raise
            time.sleep(delay)


def read_jobs(run_id):
    jobs, page = [], 1
    while True:
        part = read(f'actions/runs/{run_id}/jobs?filter=latest&per_page=100&page={page}')
        jobs += part['jobs']
        if not part['jobs'] or len(jobs) >= part['total_count']:
            return jobs
        page += 1


def main(run_id):
    # A rerun started with the workflow token may not start this workflow again,
    # so follow the run until it ends.
    requested, refused = 0, 0
    while True:
        run = read(f'actions/runs/{run_id}')
        if run['status'] != 'completed' or run['run_attempt'] <= requested:
            time.sleep(POLL_SECONDS)
            continue
        path, reason = plan(run, read_jobs(run_id), lambda job: [
            item['message'] for item in read(f'check-runs/{job["id"]}/annotations')])
        if path is None:
            print(f'Attempt {run["run_attempt"]}: nothing to rerun ({reason})')
            return
        try:
            gh(path, '--method', 'POST')
        except subprocess.SubprocessError:
            # It may have been accepted: decide again from the state of the run.
            refused += 1
            if refused == 5:
                raise
            time.sleep(POLL_SECONDS)
            continue
        requested = run['run_attempt']
        print(f'Attempt {requested}: no runner for {reason}; rerun requested', flush=True)


if __name__ == '__main__':
    main(int(sys.argv[1]))
