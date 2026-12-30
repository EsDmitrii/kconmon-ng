"""Exercise the actual Helm Lint shell gate with synthetic Actions results."""
from pathlib import Path
import re
import subprocess
import unittest

import yaml

import alert_reuse


WORKFLOW = Path(__file__).resolve().parents[2] / ".github/workflows/ci.yaml"
JOBS = yaml.safe_load(WORKFLOW.read_text())["jobs"]
REPO = "owner/project"
TAG = "refs/tags/v3.0.0"
RELEASE = f"{REPO}/.github/workflows/release.yaml@{TAG}"


class AlertGateTest(unittest.TestCase):
    def test_verifier_matches_real_matrix(self):
        job = JOBS["alert-scenarios"]
        names = {job["name"].replace("${{ matrix.shard }}", str(i))
                 for i in job["strategy"]["matrix"]["shard"]}
        self.assertEqual(names, alert_reuse.SCENARIO_JOBS)
        self.assertEqual([s.get("name") for s in job["steps"]].count(alert_reuse.SCENARIO_STEP), 1)
        self.assertEqual(JOBS["helm-lint"]["if"], "always()")
        depth = JOBS["alert-plan"]["steps"][0]["with"]["fetch-depth"]
        self.assertGreaterEqual(depth, alert_reuse.MAX_PARENTS + 2)
        self.assertEqual(set(JOBS["helm-lint"]["needs"]), {"chart-checks", "alert-plan", "alert-scenarios"})

    def gate(self, event="push", ref=TAG, caller=RELEASE, base="", chart="success",
             plan="success", proof="true", matrix="skipped"):
        values = {
            "needs.chart-checks.result": chart,
            "needs.alert-plan.result": plan,
            "needs.alert-plan.outputs.verified": proof,
            "needs.alert-scenarios.result": matrix,
        }
        source = JOBS["helm-lint"]["steps"][0]["run"]
        script = re.sub(r"\$\{\{ (.*?) \}\}", lambda m: values[m[1]], source)
        env = dict(GITHUB_EVENT_NAME=event, GITHUB_REF=ref, GITHUB_BASE_REF=base,
                   GITHUB_WORKFLOW_REF=caller, GITHUB_REPOSITORY=REPO)
        return subprocess.run(["bash", "-eo", "pipefail", "-c", script], env=env).returncode == 0

    def test_skipped_matrix_requires_verified_release_main_or_pr(self):
        self.assertTrue(self.gate())
        self.assertTrue(self.gate(event="pull_request", base="main"))
        self.assertTrue(self.gate(ref="refs/heads/main", caller=f"{REPO}/.github/workflows/ci.yaml@refs/heads/main"))
        for fields in (dict(event="workflow_dispatch"), dict(event="pull_request", base="other"),
                       dict(ref="refs/heads/main"), dict(caller=RELEASE + "-other"),
                       dict(chart="failure"), dict(plan="failure"), dict(proof="false"), dict(proof="")):
            with self.subTest(fields=fields):
                self.assertFalse(self.gate(**fields))

    def test_real_matrix_result_takes_precedence(self):
        self.assertTrue(self.gate(matrix="success", plan="skipped", proof=""))
        self.assertTrue(self.gate(matrix="success", plan="failure", proof=""))
        self.assertFalse(self.gate(matrix="success", chart="failure"))
        for result in ("cancelled", "failure", ""):
            self.assertFalse(self.gate(matrix=result))
