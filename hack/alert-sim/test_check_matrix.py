from pathlib import Path
from types import SimpleNamespace
import unittest

import check_matrix as gate


class MatrixTest(unittest.TestCase):
    def setUp(self):
        self.sc = SimpleNamespace(name="sample@slow", engines=["prometheus", "vmalert"],
                                  pending=False, known=None, ignore=[], alerts_asserted=True,
                                  expect=[], expect_silent=True)
        self.spec = Path(gate.gen.HERE) / "scenarios/node/sample.yaml@slow"
        self.rows = [dict(name=self.sc.name, engine=e, oracle="episodes", status="PASS",
                          spec="/worker/scenarios/node/sample.yaml@slow", episodes={})
                     for e in self.sc.engines]

    def errors(self, rows):
        return gate.check([(self.spec, self.sc)], rows)[1]

    def test_malformed_evidence_cannot_be_green(self):
        row, other = self.rows
        self.sc.expect_silent = False
        self.sc.expect = [{"alert": "Alert", "engine": "prometheus"}]
        valid = {"Alert{}": [[-60, -30], [0, 0]]}
        self.assertFalse(self.errors([dict(row, episodes=valid), other]))
        for malformed in ("Alert", "Alert{", "Alert{}extra", "{}"):
            self.assertTrue(self.errors([dict(row, episodes={malformed: [[0, 0]]}), other]))
        for spans in ([], 1, [None], [[1]], [[True, 1]], [[2, 1]], [[0, 1], [1, 2]], [[3, 4], [1, 2]]):
            self.assertTrue(self.errors([dict(row, episodes={"Alert{}": spans}), other]), spans)
        self.assertTrue(self.errors([dict(row, episodes=valid, sample_limit={"time": "1m"}), other]))

    def test_silence_rejects_an_extra_page(self):
        row, other = self.rows
        self.assertTrue(self.errors([dict(row, episodes={"Alert{}": [[0, 0]]}), other]))

    def test_names_follow_the_engine_and_survive_direction_merging(self):
        self.sc.model = "3.0"
        self.sc.expect_silent = False
        self.sc.expect = [{"alert": "PairNetworkDown", "direction": "both"},
                          {"alert": "PairNetworkDown", "direction": "both"},
                          {"alert": "NodeNetworkDown", "engine": "prometheus"},
                          {"alert": "NodeLost", "engine": "vmalert"}]
        pair = {"PairNetworkDown{source_node=a,destination_node=b}": [[0, 90]]}
        prom = dict(self.rows[0], episodes={**pair, "NodeNetworkDown{node=a}": [[0, 30]]})
        vm = dict(self.rows[1], episodes={**pair, "NodeLost{node=b}": [[30, 60]]})
        self.assertFalse(self.errors([prom, vm]))
        for episodes in ({}, pair, vm["episodes"], {**prom["episodes"], "Other{}": [[0, 0]]}):
            self.assertTrue(self.errors([dict(prom, episodes=episodes), vm]))

    def test_baseline_requires_the_declared_name(self):
        self.sc.model = "2.5.2"
        self.sc.expect_silent = False
        self.sc.expect = [{"alert": "LegacyAlert"}]
        self.assertTrue(self.errors(self.rows))
        self.assertFalse(self.errors([dict(r, episodes={"LegacyAlert{}": [[0, 0]]}) for r in self.rows]))

    def test_exact_coverage(self):
        self.assertFalse(self.errors(self.rows))
        self.assertTrue(self.errors(self.rows[:1]))
        self.assertTrue(self.errors(self.rows * 2))
        self.assertTrue(gate.check([], [])[1])
        for change in (dict(oracle="tolerance"), dict(name="foreign"), dict(engine="other"),
                       dict(spec="node/sample.yaml"), dict(episodes=None), dict(server_test={"server": "FAIL"})):
            with self.subTest(change=change):
                self.assertTrue(self.errors([{**self.rows[0], **change}, self.rows[1]]))

    def test_replay_needs_complete_shadow_evidence(self):
        rule, = gate.server_gate.MEDIAN
        report = dict(stock="ERROR", server="PASS", rules=3, assertions=1, templates=0, matched=3,
                      reason=f"rule: {rule}, time: 1h0m0s, {gate.server_gate.CAP}", limited={rule: 1},
                      hashes={f"{self.sc.name}.prometheus.episodes.{kind}.yaml": "a" * 64
                              for kind in ("test", "rules")})
        self.assertTrue(gate.valid_replay(self.sc.name, report))
        for change in (dict(matched=2), dict(hashes={}), dict(stock="PASS"), dict(limited={"other": 1}),
                       dict(reason="timeout"), dict(reason=None), dict(rules=True), dict(server="FAIL")):
            with self.subTest(change=change):
                self.assertFalse(gate.valid_replay(self.sc.name, {**report, **change}))
        self.assertTrue(self.errors([dict(row, server_test=report) for row in self.rows]))

    def test_no_nonpassing_status(self):
        for status in ("KNOWN", "XFAIL", "XPASS", "SKIP", "FAIL", "ERROR", "UNKNOWN"):
            with self.subTest(status=status):
                self.assertTrue(self.errors([dict(self.rows[0], status=status), self.rows[1]]))

    def test_green_rows_do_not_hide_exceptions(self):
        for attr, value in (("pending", True), ("known", "P1"), ("engines", ["prometheus"]),
                            ("ignore", ["NodeNetworkDown"]), ("alerts_asserted", False)):
            with self.subTest(attr=attr):
                original = getattr(self.sc, attr)
                setattr(self.sc, attr, value)
                self.assertTrue(self.errors(self.rows))
                setattr(self.sc, attr, original)
