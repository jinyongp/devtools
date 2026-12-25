"""Only jobs that never got a runner are rerun; no Actions token needed."""
import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location('rerun', Path(__file__).with_name('rerun-unassigned.py'))
rerun = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rerun)

NO_RUNNER = ['The job was not acquired by Runner of type hosted even after multiple attempts',
             'Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times.']


def job(name, conclusion='success', messages=(), steps=0, id=1):
    return dict(id=id, name=name, conclusion=conclusion, steps=[{}] * steps, messages=list(messages))


class PlanTests(unittest.TestCase):
    def plan(self, *jobs, **run):
        run = dict(dict(id=7, status='completed', conclusion='failure', run_attempt=1), **run)
        return rerun.plan(run, list(jobs), lambda item: item['messages'])

    def test_unassigned_job_and_the_gate_after_it(self):
        path, reason = self.plan(job('ci-linux', steps=4),
                                 job('ci-unix / macos-26 / cli', 'cancelled', NO_RUNNER),
                                 job('ci-unix / Unix validation', 'failure', steps=3),
                                 job('package', 'skipped'))
        self.assertEqual(path, 'actions/runs/7/rerun-failed-jobs')
        self.assertIn('macos-26 / cli', reason)

    def test_a_failed_check_is_never_rerun(self):
        path, reason = self.plan(job('ci-macos', 'cancelled', NO_RUNNER), job('ci-linux', 'failure', steps=9))
        self.assertIsNone(path)
        self.assertIn('ci-linux', reason)

    def test_user_cancellation_and_timeouts_are_kept(self):
        cancelled = job('ci-macos', 'cancelled', ['The run was canceled by @someone.'])
        self.assertIsNone(self.plan(cancelled)[0])
        self.assertIsNone(self.plan(job('ci-macos', 'cancelled', NO_RUNNER), conclusion='cancelled')[0])
        self.assertIsNone(self.plan(job('ci-macos', 'cancelled', NO_RUNNER, steps=5))[0])
        self.assertIsNone(self.plan(job('ci-macos', 'timed_out', steps=5))[0])

    def test_finished_running_and_exhausted_runs(self):
        waiting = job('ci-macos', 'cancelled', NO_RUNNER)
        self.assertIsNone(self.plan(waiting, conclusion='success')[0])
        self.assertIsNone(self.plan(waiting, status='in_progress', conclusion=None)[0])
        self.assertIsNone(self.plan(waiting, run_attempt=rerun.MAX_ATTEMPTS)[0])
        self.assertIsNone(self.plan(job('ci-unix / Unix validation', 'failure', steps=3))[0])

    def test_homebrew_starts_again_from_the_formula(self):
        waiting = job('homebrew / validate (macos-arm64, macos-latest)', 'cancelled', NO_RUNNER, id=3)
        path, _ = self.plan(job('homebrew / generate', id=2), waiting)
        self.assertEqual(path, 'actions/jobs/2/rerun')
        self.assertIsNone(self.plan(waiting)[0])


if __name__ == '__main__':
    unittest.main()
