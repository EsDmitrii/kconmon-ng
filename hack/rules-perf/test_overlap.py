"""Regression cases for the 125-node Prometheus phase collision."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timezone

from overlap import INTERVALS, check, settled


class OverlapTest(unittest.TestCase):
    def setUp(self):
        self.rows = [{"event": "start", "at": 1700}, {"event": "end", "at": 2960, "elapsed": 1260},
                     {"query": "raw", "result": [{"value": [123, "19950"]}]},
                     {"query": "loss", "result": [{"value": [123, "0.1"]}]},
                     {"query": "slow", "result": [{"value": [123, "750"]}]}]
        self.metrics = ["go_gc_gogc_percent 75"]
        for name, interval in INTERVALS.items():
            offset = 0 if name == "kconmon-slow" else .034
            for i in range(1260 // interval):
                stamp = (1800 if interval == 300 else 1710) + i * interval + offset
                self.rows.append(dict(group=name, duration=.6, iterations=1, at=stamp + 1,
                                      evaluated=datetime.fromtimestamp(stamp, timezone.utc).isoformat()))
            for metric, value in (("rule_group_interval_seconds", interval),
                                  ("rule_group_last_evaluation_timestamp_seconds", stamp),
                                  ("rule_group_iterations_missed_total", 0),
                                  ("rule_group_iterations_total", 1260 // interval),
                                  ("rule_group_last_duration_seconds", .6),
                                  ("rule_evaluation_failures_total", 0)):
                self.metrics.append(f'prometheus_{metric}{{rule_group="/cfg/a.yaml;{name}"}} {value}')

    def test_history_alone_is_insufficient(self):
        for label in ("raw", "loss", "slow"):
            for bad in ([], [{"value": [123, "0"]}]):
                rows = [dict(r, result=bad) if r.get("query") == label else r for r in self.rows]
                with self.subTest(label=label, bad=bad), self.assertRaisesRegex(ValueError, label):
                    check(rows, self.metrics, 75)

    def test_live_scrapes_required_in_docker(self):
        for result in ([], [{"value": [123, "0"]}]):
            with self.assertRaisesRegex(ValueError, "live"):
                check(self.rows + [dict(query="live", result=result)], self.metrics, 75, live=True)
        check(self.rows + [dict(query="live", result=[{"value": [123, "1"]}])], self.metrics, 75, live=True)

    def test_final_scrape_during_evaluation(self):
        counts = {name: 1260 // interval for name, interval in INTERVALS.items()}
        self.assertTrue(settled(self.metrics, counts))
        counts["kconmon-slow"] -= 1
        self.assertFalse(settled(self.metrics, counts))

    def test_records_and_slow_overlap(self):
        self.assertAlmostEqual(check(self.rows, self.metrics, 75)[0], .034)

    def test_rfc3339_nano(self):
        for r in self.rows:
            if "evaluated" in r:
                r["evaluated"] = r["evaluated"].replace(".034000+00:00", ".034000123Z")
        check(self.rows, self.metrics, 75)

    def test_cli(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            (path / "3.0.jsonl").write_text("\n".join(map(json.dumps, self.rows)))
            (path / "3.0.metrics").write_text("\n".join(self.metrics))
            proc = subprocess.run([sys.executable, Path(__file__).with_name("overlap.py"), path],
                                  text=True, capture_output=True)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("kconmon-slow p95 600.000ms", proc.stdout)

    def test_slow_max_counts_with_four_observations(self):
        next(r for r in self.rows if r.get("group") == "kconmon-slow")["duration"] = .71285
        with self.assertRaisesRegex(ValueError, "kconmon-slow"):
            check(self.rows, self.metrics, 75)

    def test_separated_phases_cannot_pass(self):
        metrics = [m.replace("2700", "2697") for m in self.metrics]
        with self.assertRaisesRegex(ValueError, "phase"):
            check(self.rows, metrics, 75)

    def test_every_slow_start_must_overlap(self):
        next(r for r in self.rows if r.get("group") == "kconmon-slow")["evaluated"] = "1970-01-01T00:30:00.500Z"
        with self.assertRaisesRegex(ValueError, "phase"):
            check(self.rows, self.metrics, 75)

    def test_archived_observations_require_matching_metrics(self):
        for r in self.rows:
            r.pop("evaluated", None)
        with self.assertRaises(ValueError):
            check(self.rows, self.metrics, 75)
        check(self.rows, self.metrics, 75, archived=True)
        other = [m.replace("2700", "2400") for m in self.metrics]
        with self.assertRaisesRegex(ValueError, "metrics"):
            check(self.rows, other, 75, archived=True)

    def test_nearest_rank_for_fast_groups(self):
        alerts = [r for r in self.rows if r.get("group") == "kconmon-alerts"]
        for row in alerts[:2]:
            row["duration"] = .9
        check(self.rows, self.metrics, 75)
        alerts[2]["duration"] = .701
        with self.assertRaisesRegex(ValueError, "kconmon-alerts"):
            check(self.rows, self.metrics, 75)

    def test_fast_outlier_still_has_one_second_cap(self):
        next(r for r in self.rows if r.get("group") == "kconmon-alerts")["duration"] = 1.01
        with self.assertRaisesRegex(ValueError, "peak"):
            check(self.rows, self.metrics, 75)

    def test_nearby_but_disjoint_runs_do_not_collide(self):
        next(r for r in self.rows if r.get("group") == "kconmon-slow")["duration"] = .001
        with self.assertRaisesRegex(ValueError, "phase"):
            check(self.rows, self.metrics, 75)

    def test_incomplete_or_wrong_profile(self):
        for rows, metrics, gc in ((self.rows[:-1], self.metrics, 75),
                                  (self.rows, self.metrics[:-1], 75),
                                  (self.rows, self.metrics, 200),
                                  (self.rows, self.metrics + self.metrics[1:2], 75),
                                  (self.rows + [{"error": "failed"}], self.metrics, 75),
                                  (self.rows, [m.replace("} 0", "} 1") for m in self.metrics], 75)):
            with self.assertRaises(ValueError):
                check(rows, metrics, gc)


if __name__ == "__main__":
    unittest.main()
