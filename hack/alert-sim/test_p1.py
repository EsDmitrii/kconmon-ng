"""Keep the P1 scenario assertions and the exact result checker in agreement."""
from pathlib import Path
import unittest
from unittest.mock import patch

import check_p1
from sharding import shard
import sim


NODE = Path(__file__).parent / "scenarios" / "node"


def passing_rows():
    return [dict(name=name, engine=engine, status="PASS", oracle="episodes", episodes=episodes)
            for (name, engine), episodes in check_p1.expected().items()]


class P1Contract(unittest.TestCase):
    def test_loss_and_repeat_controls_keep_their_faults(self):
        for profile, pct, scrape in [("", 70, 15), ("@70pct-60s", 70, 60), ("@60pct", 60, 15), ("@80pct", 80, 15)]:
            sc = sim.Scenario.load(str(NODE / "rv-p1-p2r-lossy.yaml") + profile)
            self.assertEqual(len(sc.cluster.nodes), 7)
            self.assertEqual(sc.cluster.scrape, scrape)
            self.assertEqual(sc.timeline, [{"at": 0, "event": "loss", "node": "n5", "pct": pct,
                                            "seed": 7, "for": "20m"}])
        for profile, duration in [("", "60s"), ("@60s", "150s")]:
            sc = sim.Scenario.load(str(NODE / "flapping-short-outage.yaml") + profile)
            self.assertEqual(sc.timeline[:3], [
                {"at": at, "event": "node_hang", "node": "n5", "for": duration, "recover": "resume"}
                for at in (0, "15m", "30m")])

    def test_scenarios_require_every_series_and_pin_each_boundary(self):
        for (name, engine), episodes in check_p1.expected().items():
            with self.subTest(name=name, engine=engine):
                stem, at, profile = name.partition("@")
                sc = sim.Scenario.load(str(NODE / (stem + ".yaml")) + at + profile)
                self.assertFalse(sc.pending or sc.known or sc.ignore)
                self.assertIn(engine, sc.engines)
                self.assertEqual(sc.cluster.eval, 30)
                self.assertEqual(sc.expect_silent, not episodes)
                actual = {}
                for entry in sc.expect:
                    if entry.get("engine", engine) != engine:
                        continue
                    labels = {"namespace": "default", **entry["labels"]}
                    series = entry["alert"] + "{" + ",".join(f"{k}={labels[k]}" for k in sorted(labels)) + "}"
                    start = sim.dur(entry["from"])
                    end = sim.dur(entry["to"]) if "to" in entry else sc.cluster.duration
                    actual.setdefault(series, []).append([start, end])
                self.assertEqual(actual.keys(), episodes.keys())
                for series, times in episodes.items():
                    self.assertEqual(len(actual[series]), 1)
                    for target, measured in zip(actual[series][0], times[0]):
                        self.assertLessEqual(abs(target - measured), sc.cluster.eval)

    def test_exact_results_require_both_engines_and_reject_extra_or_missing_pages(self):
        rows = passing_rows()
        self.assertEqual(check_p1.check(rows), 16)
        single = next(r for r in rows if r["name"] == "rv-p1-p2r-lossy" and r["engine"] == "prometheus")
        repeated = next(r for r in rows if r["name"] == "flapping-short-outage")
        for bad in [
            rows[1:], rows + [single],
            [dict(r, status="KNOWN") if r is single else r for r in rows],
            [dict(r, episodes={check_p1.DOWN: [[450, 1230]]}) if r is single else r for r in rows],
            [dict(r, episodes={**r["episodes"], check_p1.FLAP: [[660, 1800]]}) if r is single else r for r in rows],
            [dict(r, episodes={check_p1.DOWN: r["episodes"][check_p1.DOWN]}) if r is repeated else r for r in rows],
        ]:
            with self.assertRaises(ValueError):
                check_p1.check(bad)

    @patch.object(check_p1.gen, "scenario_specs")
    def test_shard_uses_full_matrix_order_and_rejects_foreign_results(self, specs):
        names = sorted({row["name"] for row in passing_rows()})
        self.assertEqual(len(names), 8)
        files = []
        for name in names:
            stem, at, profile = name.partition("@")
            files.append(str(NODE / (stem + ".yaml")) + at + profile)
        # Interleave unrelated scenarios. All P1 entries land in the second shard.
        specs.return_value = [f for i, path in enumerate(files) for f in (f"other-{i}.yaml", path)]
        other = [{"name": "unrelated", "engine": "prometheus", "status": "KNOWN"}]
        self.assertEqual(check_p1.check(other, shard("1/2")), 0)
        self.assertEqual(check_p1.check(other + passing_rows(), shard("2/2")), 16)
        with self.assertRaisesRegex(ValueError, "another shard"):
            check_p1.check(other + passing_rows()[:1], shard("1/2"))
        with self.assertRaisesRegex(ValueError, "missing results"):
            check_p1.check(other + passing_rows()[1:], shard("2/2"))
        # Even the shard with no P1 work checks the full list.
        specs.return_value.pop()
        with self.assertRaisesRegex(ValueError, "full matrix"):
            check_p1.check(other, shard("1/2"))
        specs.return_value.extend([files[-1], files[-1]])
        with self.assertRaisesRegex(ValueError, "full matrix"):
            check_p1.check(other, shard("1/2"))


if __name__ == "__main__":
    unittest.main()
