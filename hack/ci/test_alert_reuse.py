import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import alert_reuse


REPO = "owner/project"
BASE, HEAD, MERGE = ("a" * 40, "b" * 40, "c" * 40)
SUCCESS = dict(status="completed", conclusion="success")


def change(path, modes="100644 100644", status="M"):
    return f":{modes} 7654321 1234567 {status}\0{path}\0".encode()


class ReuseTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.event = Path(work.name) / "event.json"
        self.output = Path(work.name) / "output"
        self.env = dict(GITHUB_REPOSITORY=REPO, GITHUB_EVENT_NAME="pull_request",
                        GITHUB_EVENT_PATH=str(self.event), GITHUB_SHA=MERGE, GITHUB_OUTPUT=str(self.output),
                        GITHUB_REF="refs/pull/42/merge",
                        GITHUB_WORKFLOW_REF=f"{REPO}/.github/workflows/ci.yaml@refs/pull/42/merge")
        repo = {"full_name": REPO}
        self.pr = dict(base=dict(ref="main", sha=BASE, repo=repo), head=dict(sha=HEAD))
        self.parents = f"{MERGE} {BASE} {HEAD}\n".encode()
        self.diff = change("web/src/App.tsx")
        self.run = dict(id=45, run_attempt=2, path=".github/workflows/ci.yaml", event="push",
                        head_branch="main", head_sha=BASE, repository=repo, head_repository=repo, **SUCCESS)
        self.runs = dict(total_count=1, workflow_runs=[self.run])
        step = dict(name="Alert scenarios in promtool and vmalert-tool", **SUCCESS)
        self.jobs = [dict(name=f"Alert scenarios ({i})", head_sha=BASE, run_id=45,
                          run_attempt=2, steps=[step], **SUCCESS) for i in range(1, 19)]
        self.jobs.append(dict(name="Helm Lint", head_sha=BASE, run_id=45, run_attempt=2, **SUCCESS))
        self.page = dict(total_count=19, jobs=self.jobs)

    def check(self, expected=False, calls=None, api_error=None):
        self.event.write_text(json.dumps(dict(pull_request=self.pr)))
        self.output.write_text("")
        stdout, stderr = io.StringIO(), io.StringIO()
        responses = [self.parents, self.diff, json.dumps(self.runs), api_error or json.dumps(self.page)]
        with patch.dict(os.environ, self.env, clear=True), patch.object(
            subprocess, "check_output", side_effect=responses
        ) as command, contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            alert_reuse.main()
        self.assertEqual(stdout.getvalue(), "true\n" if expected else "false\n", stderr.getvalue())
        self.assertEqual(self.output.read_text(), "run_id=45\n" if expected else "")
        self.assertNotIn("sensitive", stderr.getvalue())
        if calls is not None:
            self.assertEqual(command.call_count, calls)
        return [call.args[0] for call in command.call_args_list]

    def test_exact_push_and_attempt(self):
        self.diff += change("README.md") + change("web/public/logo.svg", "000000 100644", "A")
        _, diff, runs, jobs = self.check(True)
        self.assertIn("--no-renames", diff)
        self.assertEqual(diff[-3:], [BASE, MERGE, "--"])
        self.assertIn("GET", runs)
        self.assertIn("GET", jobs)
        self.assertEqual(runs[-1], f"repos/{REPO}/actions/workflows/ci.yaml/runs?event=push&branch=main&head_sha={BASE}")
        self.assertEqual(jobs[-1], f"repos/{REPO}/actions/runs/45/attempts/2/jobs?per_page=100")

    def test_untrusted_event_or_checkout(self):
        self.env["GITHUB_EVENT_NAME"] = "push"
        self.check(calls=0)
        self.env["GITHUB_EVENT_NAME"] = "pull_request"
        with patch.dict(self.env, GITHUB_WORKFLOW_REF=f"{REPO}/.github/workflows/caller.yaml@refs/pull/42/merge"):
            self.check(calls=0)
        with patch.dict(self.pr["base"], ref="feature"):
            self.check(calls=0)
        with patch.dict(self.pr["base"], sha=""):
            self.check(calls=0)
        for self.parents in [b"", f"{MERGE} {HEAD} {BASE}".encode(), f"{HEAD} {BASE} {HEAD}".encode()]:
            self.check(calls=1)

    def test_changes_default_to_full(self):
        for path in ("go.mod", "hack/ci/alert_reuse.py", "hack/alert-sim/README.md", "web/script.go",
                     "charts/x.yaml", ".github/workflows/ci.yaml", ".github/actions/x", "web/package.json"):
            with self.subTest(path=path):
                self.diff = change("web/src/x.ts") + change(path, "100644 000000", "D")
                self.check(calls=2)
        for self.diff in (b"", b"bad", change("web/src/x.ts", "100644 120000"),
                          change("web/src/evil\nname.ts"), change("web/src/x.ts", "100644 100755")):
            self.check(calls=2)

    def test_api_unavailable(self):
        self.check(calls=4, api_error=subprocess.CalledProcessError(1, ["gh", "sensitive"]))
        self.check(calls=4, api_error=subprocess.TimeoutExpired("sensitive", 20))
        self.check(calls=4, api_error=b"sensitive invalid JSON")
        self.diff = subprocess.TimeoutExpired("sensitive", 15)
        self.check(calls=2)
        self.diff = change("README.md")
        self.runs = {"message": "sensitive"}
        self.check(calls=3)

    def test_no_pr_status_or_untrusted_push(self):
        for fields in (dict(event="pull_request"), dict(head_branch="feature"), dict(head_sha=HEAD),
                       dict(path=".github/workflows/other.yaml"), dict(head_repository={"full_name": "fork/p"}),
                       dict(repository={"full_name": "fork/p"}), dict(status="in_progress"),
                       dict(conclusion="failure"), dict(id="sensitive")):
            with self.subTest(fields=fields), patch.dict(self.run, fields):
                self.check(calls=3)
        for self.runs in (dict(total_count=0, workflow_runs=[]), dict(total_count=2, workflow_runs=[self.run])):
            self.check(calls=3)

    def test_incomplete_or_skipped_jobs(self):
        for fields in (dict(name="Alert scenarios (2)"), dict(conclusion="skipped"), dict(run_id=46),
                       dict(run_attempt=1), dict(head_sha=HEAD), dict(steps=[]),
                       dict(steps=[dict(self.jobs[0]["steps"][0], conclusion="skipped")])):
            with self.subTest(fields=fields), patch.dict(self.jobs[0], fields):
                self.check()
        with patch.dict(self.jobs[-1], conclusion="failure"):
            self.check()
        for self.page in (dict(total_count=20, jobs=self.jobs), dict(total_count=18, jobs=self.jobs[1:]),
                          dict(total_count=18, jobs=self.jobs[:-1])):
            self.check()

    def test_unexpected_shard_forces_full_run(self):
        extra = dict(self.jobs[0], name="Alert scenarios (19)", conclusion="skipped")
        self.page = dict(total_count=20, jobs=self.jobs + [extra])
        self.check()
