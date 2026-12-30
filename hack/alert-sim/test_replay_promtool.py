"""Run with python hack/alert-sim/test_replay_promtool.py."""

import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import call, patch

import replay_promtool as replay


class ReplayPromtool(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.scenario_file = self.root / "example.yaml"
        self.scenario_file.write_text("name: example\n")
        self.spec = str(self.scenario_file) + "@profile"
        self.test = self.root / "example@profile.prometheus.episodes.test.yaml"
        self.rules = self.root / "example@profile.prometheus.episodes.rules.yaml"
        self.rules.write_text("groups: []\n")
        self.control = self.root / "promtool-control"
        self.diagnostic = self.root / "promtool-diagnostic"
        self.control.write_bytes(b"control binary")
        self.diagnostic.write_bytes(b"diagnostic binary")
        (self.root / "SHA256SUMS").write_text("".join(
            f"{replay.digest(binary)}  {binary.name}\n" for binary in (self.control, self.diagnostic)))
        self.saved = {"rule_files": [str(self.rules)], "evaluation_interval": "30s",
                      "tests": [{"input_series": []}]}
        self.test.write_text(json.dumps(self.saved))
        fixture = self.root / "generated.yaml"
        fixture.write_text(json.dumps(self.saved))
        self.enterContext(patch.object(replay.gen, "write_test", return_value=(str(fixture), 0)))
        self.out = self.root / "results"

        self.enterContext(patch.dict(os.environ))
        self.enterContext(contextlib.redirect_stdout(io.StringIO()))
        scenario_load = self.enterContext(patch.object(replay.sim.Scenario, "load"))
        self.scenario = scenario_load.return_value
        self.scenario.name = "example@profile"
        ruleset_load = self.enterContext(patch.object(replay.gen.RuleSet, "load"))
        self.ruleset = ruleset_load.return_value
        simulate = self.enterContext(patch.object(replay.sim, "simulate"))
        self.world = simulate.return_value
        self.run_tool = self.enterContext(patch.object(replay.gen, "run_tool"))
        self.verdict = self.enterContext(patch.object(replay.gen, "episode_verdict"))

    def test_build_rejects_replaced_binary_before_execution(self):
        self.diagnostic.write_bytes(b"replaced")
        with self.assertRaisesRegex(ValueError, "SHA256SUMS"):
            replay.replay(self.root, self.test, self.spec, self.out)
        self.run_tool.assert_not_called()

    def test_rejects_binary_changed_by_run(self):
        def replace(*_):
            self.control.write_bytes(b"not the binary that ran")
            return 1, "control output"

        self.run_tool.side_effect = replace
        with self.assertRaisesRegex(RuntimeError, "binary changed"):
            replay.replay(self.root, self.test, self.spec, self.out)
        self.verdict.assert_not_called()

    def test_rejects_same_name_with_different_configuration(self):
        self.test.write_text(json.dumps(dict(self.saved, evaluation_interval="60s")))
        with self.assertRaisesRegex(ValueError, "scenario"):
            replay.replay(self.root, self.test, self.spec, self.out)
        self.run_tool.assert_not_called()

    def test_rejects_replaced_series_under_same_scenario_name(self):
        changed = dict(self.saved, tests=[{"input_series": [{"series": "other", "values": "5"}]}])
        self.test.write_text(json.dumps(changed))
        with self.assertRaisesRegex(ValueError, "input series"):
            replay.replay(self.root, self.test, self.spec, self.out)
        self.run_tool.assert_not_called()

    def test_abnormal_exit_cannot_pass(self):
        self.run_tool.side_effect = [(1, "control"), (2, "partial output")]
        self.verdict.side_effect = [("ERROR", [], replay.CAP, [], {}), ("PASS", [], "", [], {})]
        with self.assertRaisesRegex(SystemExit, "diagnostic failed"):
            replay.replay(self.root, self.test, self.spec, self.out)
        self.assertEqual(self.read_report()["diagnostic"]["status"], "ERROR")

    def test_control_error_restores_the_original_tool(self):
        self.run_tool.side_effect = OSError("control unavailable")
        for original in (None, "/usr/local/bin/promtool"):
            with self.subTest(original=original):
                if original is None:
                    os.environ.pop("PROMTOOL", None)
                else:
                    os.environ["PROMTOOL"] = original
                with self.assertRaisesRegex(OSError, "control unavailable"):
                    replay.replay(self.root, self.test, self.spec, self.root / f"case-{bool(original)}")
                self.assertEqual(os.environ.get("PROMTOOL"), original)

    def read_report(self):
        return json.loads((self.out / "report.json").read_text())

    def test_control_must_reproduce_the_sample_limit(self):
        cases = [
            (1, "ERROR", "unexpected error"),
            (1, "FAIL", ""),
            (0, "PASS", ""),
            (2, "ERROR", replay.CAP),
        ]
        for index, (rc, status, note) in enumerate(cases):
            with self.subTest(rc=rc, status=status, note=note):
                out = self.root / f"result-{index}"
                self.run_tool.reset_mock()
                self.run_tool.return_value = (rc, "control output\n")
                self.verdict.return_value = (status, [], note, [], {})

                with self.assertRaisesRegex(SystemExit, "control did not reproduce the sample limit"):
                    replay.replay(self.root, self.test, self.spec, out)

                self.run_tool.assert_called_once_with("prometheus", str(self.test))
                self.assertFalse((out / "diagnostic.log").exists())
                report = json.loads((out / "report.json").read_text())
                self.assertEqual(report["control"]["status"], status)
                self.assertEqual((out / "control.log").read_text(), "control output\n")
                self.assertNotIn("diagnostic", report)

    def test_diagnostic_failure_keeps_raw_log_and_verdict(self):
        problem = "LinkDown missing"
        raw = "  FAIL\n    LinkDown missing\n"
        self.run_tool.side_effect = [(1, "control output\n"), (1, raw)]
        self.verdict.side_effect = [
            ("ERROR", [], replay.CAP, [], {}),
            ("FAIL", [], "", [problem], {}),
        ]

        with self.assertRaisesRegex(SystemExit, "diagnostic failed"):
            replay.replay(self.root, self.test, self.spec, self.out)

        self.assertEqual((self.out / "diagnostic.log").read_bytes(), raw.encode())
        report = self.read_report()
        self.assertEqual(report["control"]["status"], "ERROR")
        self.assertEqual(report["diagnostic"]["rc"], 1)
        self.assertEqual(report["diagnostic"]["status"], "FAIL")
        self.assertEqual(report["diagnostic"]["problems"], [problem])

    def test_replay_rejects_changes_to_either_input(self):
        for path in (self.test, self.rules, self.scenario_file):
            with self.subTest(path=path.name):
                original = path.read_bytes()
                out = self.root / f"changed-{path.name}"

                def change_input(_engine, _test):
                    path.write_bytes(original + b"\n")
                    return 1, "control output\n"

                self.run_tool.reset_mock()
                self.run_tool.side_effect = change_input
                try:
                    with self.assertRaisesRegex(RuntimeError, "input changed during replay"):
                        replay.replay(self.root, self.test, self.spec, out)
                finally:
                    path.write_bytes(original)

                self.run_tool.assert_called_once_with("prometheus", str(self.test))
                self.verdict.assert_not_called()
                self.assertFalse((out / "diagnostic.log").exists())

    def test_success_reports_both_runs_and_original_input_hashes(self):
        binaries = []

        def run(_engine, _test):
            binary = os.environ["PROMTOOL"]
            binaries.append(binary)
            if binary == str(self.control):
                return 1, "control output\n"
            return 0, "diagnostic output\n"

        inputs = {path: path.read_bytes() for path in (self.test, self.rules)}
        episodes = {"LinkDown{node=n1}": [[60, 120]]}
        self.run_tool.side_effect = run
        self.verdict.side_effect = [
            ("ERROR", [], replay.CAP, [], {}),
            ("PASS", [], "", [], episodes),
        ]

        replay.replay(self.root, self.test, self.spec, self.out)

        self.assertEqual(binaries, [str(self.control), str(self.diagnostic)])
        self.assertEqual(self.run_tool.call_args_list, [call("prometheus", str(self.test))] * 2)
        self.assertEqual(self.verdict.call_args_list, [
            call(1, "control output\n", self.scenario, self.ruleset, "prometheus", self.world),
            call(0, "diagnostic output\n", self.scenario, self.ruleset, "prometheus", self.world),
        ])
        self.assertEqual((self.out / "control.log").read_text(), "control output\n")
        self.assertEqual((self.out / "diagnostic.log").read_text(), "diagnostic output\n")
        report = self.read_report()
        self.assertEqual(report["spec"], self.spec)
        self.assertEqual(report["inputs"], {
            str(path): hashlib.sha256(data).hexdigest() for path, data in inputs.items()
        })
        self.assertEqual({path: path.read_bytes() for path in inputs}, inputs)
        self.assertEqual(report["control"]["status"], "ERROR")
        self.assertEqual(report["control"]["note"], replay.CAP)
        self.assertEqual(report["diagnostic"]["status"], "PASS")
        self.assertEqual(report["diagnostic"]["episodes"], episodes)
        for kind, binary in (("control", self.control), ("diagnostic", self.diagnostic)):
            self.assertEqual(report[kind]["sha256"], hashlib.sha256(binary.read_bytes()).hexdigest())


if __name__ == "__main__":
    unittest.main()
