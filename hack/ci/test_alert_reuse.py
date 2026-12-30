import contextlib
from datetime import datetime, timedelta, timezone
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
        self.payload = dict(pull_request=self.pr)
        self.checkout = f"{BASE}\n".encode()
        self.diff = change("web/src/App.tsx")
        self.tree = b"100644 blob " + b"a"*40 + b"\tcmd/main.go\0"
        self.run = dict(id=45, run_attempt=2, created_at=datetime.now(timezone.utc).isoformat(),
                        path=".github/workflows/ci.yaml", event="push",
                        head_branch="main", head_sha=BASE, repository=repo, head_repository=repo, **SUCCESS)
        self.runs = dict(total_count=1, workflow_runs=[self.run])
        step = dict(name="Alert scenarios in promtool and vmalert-tool", **SUCCESS)
        self.jobs = [dict(id=i, name=f"Alert scenarios ({i})", head_sha=BASE, run_id=45,
                          run_attempt=2, steps=[step], **SUCCESS) for i in range(1, 19)]
        self.jobs.append(dict(id=19, name="Helm Lint", head_sha=BASE, run_id=45, run_attempt=2, **SUCCESS))
        self.page = dict(total_count=19, jobs=self.jobs)

    def check(self, expected=False, calls=None, api_error=None):
        self.event.write_text(json.dumps(self.payload))
        self.output.write_text("")
        stdout, stderr = io.StringIO(), io.StringIO()
        responses = [self.parents, self.diff, self.tree] if "pull_request" in self.payload else [self.checkout]
        if self.env["GITHUB_REF"] == "refs/heads/main":
            responses = [self.checkout, self.parents, self.diff, self.tree]
        responses += [json.dumps(self.runs), api_error or json.dumps(self.page)]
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

    def release(self):
        ref = "refs/tags/v3.0.0-rc.1"
        self.env.update(GITHUB_EVENT_NAME="push", GITHUB_REF=ref, GITHUB_SHA=BASE,
                        GITHUB_WORKFLOW_REF=f"{REPO}/.github/workflows/release.yaml@{ref}")
        self.payload = dict(ref=ref, after=BASE, created=True, deleted=False, forced=False,
                            repository=dict(full_name=REPO))

    def test_release_uses_only_exact_main_commit(self):
        self.release()
        checkout, runs, jobs = self.check(True, calls=3)
        self.assertEqual(checkout, ["git", "rev-parse", "HEAD"])
        self.assertEqual(runs[-1], f"repos/{REPO}/actions/workflows/ci.yaml/runs?event=push&branch=main&head_sha={BASE}")
        self.assertEqual(jobs[-1], f"repos/{REPO}/actions/runs/45/attempts/2/jobs?per_page=100")
        self.checkout = f"{HEAD}\n".encode()
        self.check(calls=1)

    def test_annotated_tag_uses_target_commit(self):
        self.release()
        self.payload.update(after=HEAD, head_commit={"id": BASE})
        _, runs, _ = self.check(True, calls=3)
        self.assertIn(f"head_sha={BASE}", runs[-1])
        self.payload.update(after=BASE, head_commit={"id": HEAD})
        self.check(calls=0)
        self.payload.update(after="invalid", head_commit={"id": BASE})
        self.check(calls=0)

    def test_release_context_must_match(self):
        self.release()
        for fields in (dict(GITHUB_EVENT_NAME="workflow_dispatch"), dict(GITHUB_REF="refs/heads/main"),
                       dict(GITHUB_SHA=HEAD), dict(GITHUB_WORKFLOW_REF=f"{REPO}/.github/workflows/other.yaml@"
                                                                    + self.payload["ref"])):
            with self.subTest(fields=fields), patch.dict(self.env, fields):
                self.check(calls=0)
        for fields in (dict(created=False), dict(deleted=True), dict(forced=True), dict(after=HEAD),
                       dict(ref="refs/tags/vother"), dict(repository=dict(full_name="another/repo"))):
            with self.subTest(fields=fields), patch.dict(self.payload, fields):
                self.check(calls=0)

    def test_release_rejects_stale_untrusted_or_unavailable_proof(self):
        self.release()
        now = datetime.now(timezone.utc)
        for fields in (dict(created_at=(now - timedelta(days=8)).isoformat()),
                       dict(created_at=(now + timedelta(hours=1)).isoformat()), dict(created_at="bad"),
                       dict(head_sha=HEAD), dict(event="workflow_dispatch"), dict(head_branch="release/3.0.0"),
                       dict(status="in_progress"), dict(conclusion="cancelled")):
            with self.subTest(fields=fields), patch.dict(self.run, fields):
                self.check(calls=2)
        for page in ([], [self.run, self.run]):
            with patch.dict(self.runs, total_count=len(page), workflow_runs=page):
                self.check(calls=2)
        self.check(calls=3, api_error=subprocess.CalledProcessError(1, ["gh", "sensitive"]))

    def test_release_requires_one_real_execution_per_shard_in_the_same_attempt(self):
        self.release()
        step = self.jobs[0]["steps"][0]
        for fields in (dict(id=self.jobs[1]["id"]), dict(steps=[step, step]), dict(run_attempt=1),
                       dict(steps=[dict(step, conclusion="skipped")]), dict(head_sha=HEAD)):
            with self.subTest(fields=fields), patch.dict(self.jobs[0], fields):
                self.check(calls=3)
        with patch.dict(self.jobs[-1], conclusion="failure"):
            self.check(calls=3)

    def test_exact_push_and_attempt(self):
        self.diff += change("README.md") + change("web/public/logo.svg", "000000 100644", "A")
        _, diff, tree, runs, jobs = self.check(True)
        self.assertIn("ls-tree", tree)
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
        self.check(calls=5, api_error=subprocess.CalledProcessError(1, ["gh", "sensitive"]))
        self.check(calls=5, api_error=subprocess.TimeoutExpired("sensitive", 20))
        self.check(calls=5, api_error=b"sensitive invalid JSON")
        self.diff = subprocess.TimeoutExpired("sensitive", 15)
        self.check(calls=2)
        self.diff = change("README.md")
        self.runs = {"message": "sensitive"}
        self.check(calls=4)

    def test_no_pr_status_or_untrusted_push(self):
        for fields in (dict(event="pull_request"), dict(head_branch="feature"), dict(head_sha=HEAD),
                       dict(path=".github/workflows/other.yaml"), dict(head_repository={"full_name": "fork/p"}),
                       dict(repository={"full_name": "fork/p"}), dict(status="in_progress"),
                       dict(conclusion="failure"), dict(id="sensitive")):
            with self.subTest(fields=fields), patch.dict(self.run, fields):
                self.check(calls=4)
        for self.runs in (dict(total_count=0, workflow_runs=[]), dict(total_count=2, workflow_runs=[self.run])):
            self.check(calls=4)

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

    def test_application_changes_and_links(self):
        for path in ("api/agent.pb.go", "cmd/agent/main.go", "internal/agent/probe_test.go"):
            self.diff = change(path)
            self.check(True)
        for mode in ("120000 blob", "160000 commit"):
            self.tree = f"{mode} {HEAD}\tcharts/file\0".encode()
            self.check(calls=3)

    def test_indirect_inputs_require_full_matrix(self):
        for path in ("e2e/testdata/prometheus.yaml", "e2e/stand/kube-prometheus-stack.yaml",
                     "charts/kconmon-ng/Chart.yaml", "hack/alert-sim/profile-costs.json",
                     ".github/requirements-ci.txt", ".gitattributes", "sitecustomize.py", "internal/x.yaml"):
            with self.subTest(path=path):
                self.diff = change("cmd/main.go") + change(path)
                self.check(calls=2)

    def test_main_push_checks_parent_and_direct_diff(self):
        ref = "refs/heads/main"
        self.env.update(GITHUB_EVENT_NAME="push", GITHUB_REF=ref, GITHUB_SHA=HEAD,
                        GITHUB_WORKFLOW_REF=f"{REPO}/.github/workflows/ci.yaml@{ref}")
        self.payload = dict(ref=ref, before=BASE, after=HEAD, created=False, deleted=False,
                            forced=False, repository=dict(full_name=REPO))
        self.checkout = f"{HEAD}\n".encode()
        self.parents = f"{BASE}\n".encode()
        self.diff = change("internal/service.go")
        _, parent, diff, _, runs, _ = self.check(True)
        self.assertEqual(parent[-1], HEAD + "^1")
        self.assertEqual(diff[-3:], [BASE, HEAD, "--"])
        self.assertIn(f"head_sha={BASE}", runs[-1])
        self.diff = change("charts/kconmon-ng/values.yaml")
        self.check(calls=3)
        with patch.dict(self.payload, forced=True):
            self.check(calls=0)
        self.parents = f"{MERGE}\n".encode()
        self.check(calls=2)

    def test_skipped_main_is_never_the_proof(self):
        self.release()
        skipped = [dict(self.jobs[0], name="Alert scenarios", conclusion="skipped", steps=[]),
                   dict(self.jobs[1], name="Verify previous alert results",
                        steps=[dict(name="Link the verified base run", **SUCCESS)]), self.jobs[-1]]
        first = dict(total_count=len(skipped), jobs=skipped)
        prior = dict(self.run, head_sha=HEAD, id=44)
        source = [dict(job, head_sha=HEAD, run_id=44) for job in self.jobs]
        responses = [self.checkout, json.dumps(self.runs), json.dumps(first), f"{HEAD}\n".encode(),
                     change("cmd/agent/main.go"), self.tree,
                     json.dumps(dict(total_count=1, workflow_runs=[prior])),
                     json.dumps(dict(total_count=len(source), jobs=source))]
        self.event.write_text(json.dumps(self.payload))
        with patch.object(subprocess, "check_output", side_effect=responses) as commands:
            self.assertEqual(alert_reuse.decide(self.env), 44)
        self.assertEqual(commands.call_args_list[4].args[0][-3:], [HEAD, BASE, "--"])
        for index, value in [(4, change("go.mod")), (2, json.dumps(dict(total_count=0, jobs=[]))),
                             (6, json.dumps(dict(total_count=1, workflow_runs=[dict(prior, conclusion="failure")])))]:
            invalid = responses.copy()
            invalid[index] = value
            with patch.object(subprocess, "check_output", side_effect=invalid), self.assertRaises(alert_reuse.FullMatrix):
                alert_reuse.decide(self.env)
        for job, fields in [(0, dict(run_attempt=1)), (0, dict(id=19)), (1, dict(steps=[]))]:
            with patch.dict(skipped[job], fields):
                invalid = responses.copy()
                invalid[2] = json.dumps(first)
                with patch.object(subprocess, "check_output", side_effect=invalid), self.assertRaises(alert_reuse.FullMatrix):
                    alert_reuse.decide(self.env)

    def test_skip_search_is_bounded(self):
        with patch.object(alert_reuse, "confirmed_run", return_value=None) as lookup, \
                patch.object(alert_reuse, "safe_diff", return_value=True), \
                patch.object(alert_reuse, "parent", return_value=HEAD) as parent:
            with self.assertRaises(alert_reuse.FullMatrix):
                alert_reuse.find_source(REPO, BASE, BASE)
            self.assertEqual(parent.call_count, alert_reuse.MAX_PARENTS)
            self.assertEqual(lookup.call_count, alert_reuse.MAX_PARENTS + 1)
            lookup.reset_mock()
            parent.reset_mock()
            with self.assertRaises(alert_reuse.FullMatrix):
                alert_reuse.find_source(REPO, BASE, HEAD)
            self.assertEqual(lookup.call_count, alert_reuse.MAX_PARENTS)
            self.assertEqual(parent.call_count, alert_reuse.MAX_PARENTS - 1)
