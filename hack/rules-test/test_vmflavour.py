"""Tests for vmflavour.py: the promtool and vmalert-tool flavours of one tests-30 file.

Run: python3 hack/rules-test/test_vmflavour.py  (stdlib unittest + PyYAML). The last test runs both tools
on the flavours of a small rule file and is skipped where a tool is missing (CI installs both).
"""
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import vmflavour  # noqa: E402

RULES = {"groups": [
    {"name": "kconmon-verdicts", "interval": "30s", "rules": [
        {"record": "kconmon:pair_x:bool", "expr": "max by (source_node) (x) > bool 0"}]},
    {"name": "kconmon-alerts", "interval": "30s", "rules": [
        {"alert": "PairX", "expr": "max_over_time(kconmon:pair_x:bool[1m:30s]) == 1",
         "labels": {"severity": "warning", "scope": "pair"},
         "annotations": {"summary": "Pair {{ $labels.source_node }} at {{ $value | humanize }}",
                         "description": "Value {{ .Value }} printed the other way.",
                         "runbook_url": "https://example.com/#pairx"}}]},
    {"name": "kconmon-slow", "interval": "5m", "rules": []},
]}
TEST = {
    "rule_files": ["RULES_FILE"],
    "evaluation_interval": "30s",
    "tests": [{
        "interval": "15s",
        "input_series": [{"series": 'x{source_node="n1"}', "values": "1x40"}],
        "alert_rule_test": [{
            "eval_time": "5m", "alertname": "PairX",
            "exp_alerts": [{"exp_labels": {"severity": "warning", "scope": "pair", "source_node": "n1"},
                            "exp_annotations": {"summary": "Pair n1 at 1", "description": "Value 1 printed the other way.",
                                                "runbook_url": "https://example.com/#pairx"}}]}],
        "promql_expr_test": [{"expr": "kconmon:pair_x:bool", "eval_time": "4m",
                              "exp_samples": [{"labels": 'kconmon:pair_x:bool{source_node="n1"}', "value": 1}]}],
    }],
}


class Flavours(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="vmflavour-test-")
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self.rules = os.path.join(self.tmp, "rules.yaml")
        self.test = os.path.join(self.tmp, "smoke.yaml")
        with open(self.rules, "w") as fh:
            yaml.safe_dump(RULES, fh, sort_keys=False)
        with open(self.test, "w") as fh:
            yaml.safe_dump(TEST, fh, sort_keys=False)
        self.out = os.path.join(self.tmp, "out")
        self.prom, self.vm = vmflavour.write_flavours(self.test, self.rules, self.out)

    def load(self, path):
        with open(path) as fh:
            return yaml.safe_load(fh)

    def test_promtool_flavour_only_points_at_the_rules(self):
        got = self.load(self.prom)
        self.assertEqual(got["rule_files"], [os.path.abspath(self.rules)])
        self.assertEqual({**got, "rule_files": TEST["rule_files"]}, TEST)

    def test_vmalert_flavour_drops_value_annotations(self):
        got = self.load(self.vm)
        (rules_copy,) = got["rule_files"]
        alert = self.load(rules_copy)["groups"][1]["rules"][0]
        self.assertEqual(alert["annotations"], {"runbook_url": "https://example.com/#pairx"})
        exp = got["tests"][0]["alert_rule_test"][0]["exp_alerts"][0]
        self.assertEqual(exp["exp_annotations"], {"runbook_url": "https://example.com/#pairx"})
        self.assertEqual(exp["exp_labels"], TEST["tests"][0]["alert_rule_test"][0]["exp_alerts"][0]["exp_labels"])
        self.assertEqual(self.load(rules_copy)["groups"][0], RULES["groups"][0])
        self.assertEqual(self.load(self.rules), RULES, "the rendered rules themselves stay untouched")

    def test_vmalert_flavour_renames_expression_tests_and_adds_the_sentinel(self):
        group = self.load(self.vm)["tests"][0]
        self.assertNotIn("promql_expr_test", group)
        exprs = group["metricsql_expr_test"]
        self.assertEqual(exprs[0], TEST["tests"][0]["promql_expr_test"][0])
        sentinel = exprs[-1]
        self.assertEqual(sentinel["expr"], vmflavour.SENTINEL)
        self.assertEqual(sentinel["eval_time"], "5m", "the last evaluation any test of the group asserts")
        series = group["input_series"][-1]
        self.assertTrue(series["series"].startswith(vmflavour.SENTINEL + "{"))
        self.assertEqual(series["values"], "1x20", "5m at 15s")

    def test_vmalert_flavour_moves_time_valued_inputs_to_its_clock(self):
        self.assertEqual(vmflavour.shift_values("_x40 600+0x59 stale 1500x3 -5+1x2", 946684800),
                         "_x40 946685400+0x59 stale 946686300x3 946684795+1x2")
        test = {**TEST, "tests": [{**TEST["tests"][0], "input_series": [
            *TEST["tests"][0]["input_series"],
            {"series": 'last_delivery_timestamp_seconds{endpoint="e1"}', "values": "600x3"},
            {"series": 'process_start_time_seconds{node="a"}', "values": "0x79 stale 1210x39"},
            {"series": "process_cpu_seconds_total", "values": "10+5x2"}]}]}
        got = vmflavour.vmalert_test(test, "rules.yaml", {}, "30s")["tests"][0]["input_series"]
        self.assertEqual(got[0]["values"], "1x40", "a series that is not a time stays as written")
        self.assertEqual(got[1]["values"], "946685400x3")
        self.assertEqual(got[2]["values"], "946684800x79 stale 946686010x39")
        self.assertEqual(got[3]["values"], "10+5x2")

    def test_a_prometheusrule_is_read_as_its_groups(self):
        cr = os.path.join(self.tmp, "cr.yaml")
        with open(cr, "w") as fh:
            yaml.safe_dump({"apiVersion": "monitoring.coreos.com/v1", "kind": "PrometheusRule",
                            "metadata": {"name": "x"}, "spec": RULES}, fh, sort_keys=False)
        prom, vm = vmflavour.write_flavours(self.test, cr, os.path.join(self.tmp, "cr"))
        (rules_file,) = self.load(prom)["rule_files"]
        self.assertEqual(self.load(rules_file), RULES)
        self.assertEqual(self.load(self.load(vm)["rule_files"][0])["groups"][0], RULES["groups"][0])

    def test_cli_prints_both_flavours(self):
        res = subprocess.run([sys.executable, os.path.join(HERE, "vmflavour.py"), "--rules", self.rules,
                              "--out", os.path.join(self.tmp, "cli"), self.test], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, res.stderr)
        lines = res.stdout.split()
        self.assertEqual([os.path.basename(p) for p in lines], ["smoke.promtool.yaml", "smoke.vmalert.yaml"])

    def test_both_tools_accept_their_flavour(self):
        promtool = shutil.which("promtool")
        vmalert_tool = shutil.which(os.environ.get("VMALERT_TOOL", "vmalert-tool"))
        if not (promtool and vmalert_tool):
            self.skipTest("promtool or vmalert-tool not installed")
        res = subprocess.run([promtool, "test", "rules", self.prom], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        res = subprocess.run([vmalert_tool, "unittest", "--disableAlertgroupLabel", f"--files={self.vm}"],
                             capture_output=True, text=True, cwd=self.tmp)
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)


if __name__ == "__main__":
    unittest.main()
