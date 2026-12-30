"""The server executor is opt-in. Only an unambiguous exhausted stock run reaches it."""
from concurrent.futures import Future
import json
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import gen
import server_gate as gate


HEADER = "Processing test file: fixture.yaml\n  FAILED:\n"
OBS = """    alertname: NodeLost, time: 30s,
        exp:[],
        got:[
            0:
              Labels:{alertname="NodeLost", node="n1"}
              Annotations:{}
            ]
"""
ERROR = "    rule: kconmon:pair_loss:median15m, time: 1h2m30s, " + gate.CAP
LOG = HEADER + OBS + ERROR
COVERAGE = """Evaluated 20 rule vectors (12 nonempty)
Evaluated 3 template vectors (2 nonempty)
Evaluated 2 assertion vectors
Shadow 21 matched, 4 limited map[PairNetworkDown:1 kconmon:pair_loss:median15m:3]
"""


class ServerGateTest(unittest.TestCase):
    def test_large_replays_finish_before_other_workers_start(self):
        names = ["small", "01-rollout-sparse125-pull-60s", "planned-reboots-13-cordoned@60s",
                 "long-warmup", "long-incident", "other"]
        events = []

        def scenario(name):
            warmup = 26 * 3600 if name == "long-warmup" else 3600
            duration = 26 * 3600 if name == "long-incident" else 1800
            return SimpleNamespace(name=name, model="3.0", t0=warmup, cluster=SimpleNamespace(duration=duration))

        class Job(Future):
            def result(self):
                row, seconds = super().result()
                events.append(("finish", row[1]))
                return row, seconds

        def submit(fn, name, rules, engines, out, oracle):
            events.append(("start", name))
            job = Job()
            status = "ERROR" if name == names[1] else "PASS"
            row = (name, name, "3.0", False, "", {e: gen.EngineResult(e, status) for e in engines})
            job.set_result((row, 2.5))
            return job

        with tempfile.TemporaryDirectory() as work, patch.dict(os.environ, ALERT_SIM_SERVER_TEST=work), \
                patch.object(gen, "find_vmalert_tool", return_value="vmalert-tool"), \
                patch.object(gen, "scenario_specs", return_value=names), \
                patch.object(gen, "select_profiles", return_value=names), \
                patch.object(gen.sim.Scenario, "load", side_effect=scenario), \
                patch.object(gen.concurrent.futures, "ProcessPoolExecutor") as pool, patch("builtins.print"):
            pool.return_value.__enter__.return_value.submit.side_effect = submit
            report = Path(work) / "evidence" / "episodes.jsonl"
            report.parent.mkdir()
            args = SimpleNamespace(engines="prometheus,vmalert", scenarios=[], k="", exclude=[], slow=True,
                                   shard=slice(None), rules_for=[], rules="rules", chart=None, out=work,
                                   jobs=4, oracle="episodes", json=report, verbose=False)
            with patch("gen.time.perf_counter", side_effect=[10, 25, 30]):
                self.assertEqual(gen.cmd_run(args), 1)
            rows = [json.loads(line) for line in report.read_text().splitlines()]
            timings = json.loads((report.parent / "timings.json").read_text())
            self.assertEqual(timings["serial_seconds"], 15)
            self.assertEqual(timings["parallel_seconds"], 5)
            self.assertEqual(timings["profiles"], {
                os.path.relpath(n, Path(gen.HERE) / "scenarios"): {"seconds": 2.5, "serial": n in names[1:-1]}
                for n in names})
            self.assertTrue(all("seconds" not in row for row in rows))
        self.assertCountEqual([(r["name"], r["engine"]) for r in rows],
                              [(n, e) for n in names for e in ("prometheus", "vmalert")])
        self.assertEqual(events[:-4], [(event, name) for name in names[1:-1] for event in ("start", "finish")])
        self.assertEqual([event for event, _ in events[-4:]], ["start", "start", "finish", "finish"])

    def test_worker_times_the_whole_profile(self):
        path = "slow.yaml@60s"
        sc = SimpleNamespace(name="slow", model="3.0", pending=False)
        with patch.object(gen.sim.Scenario, "load", return_value=sc), patch.object(gen.RuleSet, "load"), \
                patch.object(gen, "run_scenario", return_value={}), patch.object(gen, "expected_summary", return_value=""), \
                patch("gen.time.perf_counter", side_effect=[7, 9.5]):
            row, seconds = gen._job(path, "rules", ["prometheus", "vmalert"], "out", "episodes")
        self.assertEqual(row, (path, "slow", "3.0", False, "", {}))
        self.assertEqual(seconds, 2.5)

    def test_exact_cap_only(self):
        second = OBS.replace('Annotations:{}', 'Annotations:{},\n            1:\n'
                             '              Labels:{alertname="NodeLost", node="n2"}\n              Annotations:{}')
        for log in (LOG, HEADER + ERROR, HEADER + second + ERROR):
            self.assertEqual(gate.boundary(1, log)[1], "1h2m30s")
        self.assertIsNone(gate.boundary(0, LOG))
        for log in (LOG + "\n" + ERROR, LOG + "\nmore errors", LOG.replace("median15m", "other"),
                    LOG.replace("exp:[]", "exp:[1]"), HEADER + "expr: failure\n" + ERROR, LOG + " changed"):
            self.assertIsNone(gate.boundary(1, log), log)

    def test_tcp_cap_requires_exact_pair_at_first_minute(self):
        scenario = "segment-isolated-three-nodes@60s"
        lines = [ERROR.replace("kconmon:pair_loss:median15m", name).replace("1h2m30s", "1m0s")
                 for name in gate.TCP]
        log = HEADER + "\n".join(reversed(lines))
        hit = gate.boundary(1, log, scenario)
        self.assertEqual(hit[2], gate.TCP)
        self.assertIsNone(gate.boundary(1, log, "other"))
        for bad in (log.replace("1m0s", "2m0s"), HEADER + lines[0], HEADER + lines[1],
                    log + "\n" + ERROR, log.replace("TCPChecksFailing", "NodeLost")):
            self.assertIsNone(gate.boundary(1, bad, scenario))
        with self.assertRaises(ValueError):
            gate.coverage(COVERAGE, 20, 2, hit[2])

    def test_shadow_counts_must_be_unique_and_positive(self):
        for entries in ("PairNetworkDown:1 PairNetworkDown:1", "PairNetworkDown:1 Extra:0",
                        "PairNetworkDown:2 Extra:-1", ":1"):
            with self.subTest(entries=entries), self.assertRaises(ValueError):
                gate.coverage(COVERAGE.replace("PairNetworkDown:1", entries), 20, 2)

    def test_large_fixture_needs_exact_stock_failure_and_shadow_counts(self):
        for scenario, at in (("cluster-partial-3m30s@60s", "5m0s"),
                             ("planned-reboots-13-cordoned@60s", "7m30s")):
            lines = [ERROR.replace("kconmon:pair_loss:median15m", name).replace("1h2m30s", at)
                     for name in gate.LOSS]
            log = HEADER + lines[0]
            hit = gate.boundary(1, log, scenario)
            self.assertIsNotNone(hit)
            self.assertEqual(hit[1:], (at, gate.LOSS))
            self.assertIsNone(gate.boundary(1, log))
            self.assertIsNone(gate.boundary(1, log, "sparse-dead-targets@60s"))
            for bad in (lines[1:], lines[:2], lines, lines[:1] * 2, [lines[0], "panic"],
                        [lines[0].replace(at, "1h3m0s")], [ERROR], lines[1:2],
                        [lines[0].replace(gate.CAP, "err: other failure")]):
                self.assertIsNone(gate.boundary(1, HEADER + "\n".join(bad), scenario))
        with self.assertRaises(ValueError):
            gate.coverage(COVERAGE, 20, 2, hit[2])
        counts = "NodeNetworkDegraded:2 TCPChecksFailing:1 UDPLossHigh:1"
        output = COVERAGE.replace("PairNetworkDown:1 kconmon:pair_loss:median15m:3", counts)
        self.assertEqual(gate.coverage(output, 20, 2, hit[2])["matched"], 21)

    def test_mutations_of_same_fixture_keep_independent_evidence(self):
        with tempfile.TemporaryDirectory() as d, patch.dict(
                os.environ, ALERT_SIM_SERVER_TEST=d, ALERT_SIM_ISOLATE_REPLAYS="1"):
            for label in ("head", "mutant"):
                gate.rejected("example.yaml", label, label)
            logs = (Path(d) / "evidence").glob("example-*/stock.log")
            self.assertEqual(sorted(p.read_text() for p in logs), ["head", "mutant"])

    def test_stock_limit_needs_the_entire_diagnostic(self):
        self.assertEqual(gate.sample_limit(1, LOG), {"time": "1h2m30s", "rules": ["kconmon:pair_loss:median15m"]})
        self.assertIsNone(gate.sample_limit(1, LOG + "\n" + ERROR.replace("1h2m30s", "2m")))
        self.assertIsNone(gate.sample_limit(1, LOG + "\n    rule: x, time: 1h2m30s, err: independent failure"))
        self.assertIsNone(gate.sample_limit(0, LOG))

    def test_keep_second_error(self):
        log = LOG + "\n    rule: x, time: 1h2m30s, err: independent failure"
        with tempfile.TemporaryDirectory() as d, patch.dict(os.environ, ALERT_SIM_SERVER_TEST=d):
            text = gate.rejected("example.yaml", log, "first")
            self.assertIn(gate.CAP, text)
            self.assertIn("independent failure", text)
            self.assertEqual((Path(d) / "evidence/example/stock.log").read_text(), log)
        row, called = self.scenario(log=log)
        self.assertFalse(called)
        self.assertEqual(row.status, "ERROR")
        self.assertIn("independent failure", row.summary())

    def test_full_accounting(self):
        self.assertEqual(gate.coverage(COVERAGE, 20, 2)["matched"], 21)
        for log in (COVERAGE * 2, COVERAGE.replace("20 rule", "19 rule"), COVERAGE.replace("3 template", "2 template"),
                    COVERAGE.replace("2 assertion", "0 assertion"), COVERAGE.replace("21 matched", "22 matched"),
                    COVERAGE.replace("median15m:3", "median15m:2"), COVERAGE.replace("median15m", "other")):
            with self.assertRaises(ValueError):
                gate.coverage(log, 20, 2)

    def test_wrong_driver_is_fatal(self):
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / "server-test").write_text("wrong")
            with self.assertRaisesRegex(ValueError, "unverified"):
                gate.executable(Path(d))

    def scenario(self, engine="prometheus", enabled=True, oracle="episodes", log=LOG, pending=False, result=None):
        sc = SimpleNamespace(engines=[engine], pending=pending, model="3.0", name="probe",
                             vm_external_labels={}, t0=0)
        with tempfile.TemporaryDirectory() as work, patch.dict(os.environ, ALERT_SIM_SERVER_TEST=work if enabled else ""), \
                patch.object(gen, "unmodelled", return_value=[]), \
                patch.object(gen, "write_test", return_value=("case.test.yaml", 3)), \
                patch.object(gen, "run_tool", return_value=(1, log)), \
                patch.object(gate, "fixture", return_value={}), \
                patch.object(gate, "replay", side_effect=[result or ValueError("unavailable")]) as replay:
            return gen.run_scenario(sc, None, [engine], work, world=True, oracle=oracle)[engine], replay.called

    def test_scope_and_failures(self):
        for kw in (dict(engine="vmalert"), dict(enabled=False), dict(pending=True), dict(oracle="tolerance"),
                   dict(log=LOG + "\n    rule: x, time: 1m, err: broken")):
            row, called = self.scenario(**kw)
            self.assertFalse(called)
            self.assertEqual(row.status, "ERROR")
        row, called = self.scenario()
        self.assertTrue(called)
        self.assertEqual(row.status, "ERROR")
        self.assertEqual(row.server_test["stock"], "ERROR")
        for status in ("FAIL", "PASS"):
            row, called = self.scenario(result=((status, [], "", [], {}), "diagnostic",
                                                {"stock": "ERROR", "server": status}))
            self.assertTrue(called)
            self.assertEqual(row.status, status)
            self.assertEqual(row.server_test["stock"], "ERROR")
