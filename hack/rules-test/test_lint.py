"""Tests for lint.py: each check against a fixture rule file carrying exactly its defect.

Run: python3 hack/rules-test/test_lint.py  (stdlib unittest + PyYAML). Every file in lint-fixtures/ passes
`promtool check rules`; the defects are the ones promtool lets through.
"""
import copy
import os
import subprocess
import sys
import tempfile
import unittest

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import lint  # noqa: E402

FIXTURES = os.path.join(HERE, "lint-fixtures")
BASELINE_252 = os.path.join(HERE, "..", "alert-sim", "baseline", "rules-2.5.2.yaml")

# fixture -> (check, rule) of its one finding
DEFECTS = {
    "pair-fallback.yaml": ("pair-fallback", "test:pair_fallback"),
    "subquery-no-step.yaml": ("subquery-step", "TCPChecksFailing"),
    "no-runbook-url.yaml": ("runbook-url", "UDPLossHigh"),
    "changes.yaml": ("changes-resets", "KconmonAgentRestarts"),
    "resets.yaml": ("changes-resets", "KconmonCounterResets"),
    "keep-firing-unless.yaml": ("keep-firing-for", "PairWentSilent"),
    "keep-firing-unless-upper.yaml": ("keep-firing-for", "PairWentSilent"),
    "keep-firing-no-unless.yaml": ("keep-firing-for", "KconmonControllerDown"),
    "no-scope.yaml": ("scope", "PairNetworkDown"),
    "bad-scope.yaml": ("scope", "PairNetworkDown"),
    "slow-record-raw.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-subquery.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-other-function.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-name-matcher.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-name-regex.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-quoted-name.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-short-window.yaml": ("slow-record", "NodeNetworkFlapping"),
    "slow-record-no-delay.yaml": ("slow-record", "NodeNetworkFlapping"),
    "verdict-read-raw.yaml": ("verdict-read", "PairNetworkDown"),
    "verdict-read-short.yaml": ("verdict-read", "PairNetworkDown"),
    "verdict-read-chain.yaml": ("verdict-read", "kconmon:node_episode:bool"),
    "verdict-read-name-matcher.yaml": ("verdict-read", "PairNetworkDown"),
    "verdict-read-step.yaml": ("verdict-read", "PairNetworkDown"),
    "verdict-read-chain-ranged.yaml": ("verdict-read", "kconmon:node_episode:bool"),
    "query-too-long.yaml": ("query-length", "NodeNetworkDown"),
    "group-record-read-short.yaml": ("group-record-read", "ClusterNetworkDown"),
    "annotation-unrecorded.yaml": ("record-recorded", "ZonePathMTUBlackHole"),
    "record-unrecorded.yaml": ("record-recorded", "KconmonAgentsMissing"),
}


def fixture(name):
    return os.path.join(FIXTURES, name)


def findings(groups):
    return [(f.check, f.rule) for f in lint.lint_groups(groups)]


class EachCheckCatchesItsDefect(unittest.TestCase):
    def test_every_fixture_is_listed(self):
        self.assertEqual(set(os.listdir(FIXTURES)), set(DEFECTS) | {"good-3.0.yaml"})

    def test_defects(self):
        for name, want in DEFECTS.items():
            with self.subTest(name):
                self.assertEqual(findings(lint.load_groups(fixture(name))), [want])

    def test_annotation_reads(self):
        groups = lint.load_groups(fixture("annotation-unrecorded.yaml"))
        missing = "kconmon:pmtu_zone_blackhole:ratio"
        issue, = lint.lint_groups(groups)
        self.assertIn("summary", issue.message)
        self.assertIn(missing, issue.message)
        groups.append({"name": "other", "rules": [{"record": missing, "expr": "vector(0)"}]})
        annotations = groups[0]["rules"][0]["annotations"]
        annotations["description"] = 'See kconmon:example:bool. {{ range query `up{job="kconmon:literal"}` }}ok{{ end }}'
        self.assertEqual(findings(groups), [])
        annotations["description"] = '{{ range query `kconmon:other:bool` }}ok{{ end }}'
        self.assertEqual(findings(groups), [("record-recorded", "ZonePathMTUBlackHole")])

    def test_record_selector_reads(self):
        groups = [{"name": "a", "rules": [{"record": "kconmon:result", "expr": '{__name__="kconmon:missing"}'}]}]
        self.assertEqual(findings(groups), [("record-recorded", "kconmon:result")])

    def test_clean_30_layout(self):
        groups = lint.load_groups(fixture("good-3.0.yaml"))
        self.assertTrue(lint.is_30_layout(groups))
        self.assertEqual(findings(groups), [])

    def test_released_252_rules(self):
        groups = lint.load_groups(BASELINE_252)
        self.assertFalse(lint.is_30_layout(groups))
        self.assertEqual(findings(groups), [])


class LayoutGate(unittest.TestCase):
    def without_verdicts(self, name):
        return [g for g in lint.load_groups(fixture(name)) if g["name"] != lint.LAYOUT_GROUP]

    def test_scope_only_in_30_layout(self):
        # Without its verdict group the alert reads a record nothing records, and only that is found.
        self.assertEqual(findings(self.without_verdicts("no-scope.yaml")), [("record-recorded", "PairNetworkDown")])

    def test_slow_record_check_follows_the_slow_group(self):
        groups = lint.load_groups(fixture("slow-record-raw.yaml"))
        self.assertEqual(findings([g for g in groups if g["name"] != lint.SLOW_GROUP]),
                         [("record-recorded", "NodeNetworkFlapping")])

    def test_slow_group_reads_verdicts_over_its_own_windows(self):
        # sum_over_time(kconmon:node_episode:bool[7d]) in kconmon-slow is no verdict-read finding,
        # while the same raw read on the fast path is.
        groups = lint.load_groups(fixture("verdict-read-chain.yaml"))
        groups[0]["rules"][1]["expr"] = "sum_over_time(kconmon:pair_down:bool[7d])"
        slow = {"name": lint.SLOW_GROUP, "interval": "5m", "rules": [groups[0]["rules"].pop()]}
        self.assertEqual(findings(groups + [slow]), [])
        slow["rules"][0]["expr"] = "max by (destination_node) (kconmon:pair_down:bool)"
        self.assertEqual(findings(groups + [slow]), [])
        groups[0]["rules"].append(dict(slow["rules"][0], record="kconmon:x"))
        self.assertEqual(findings(groups + [slow]), [("verdict-read", "kconmon:x")])

    def test_verdict_window_and_step_follow_the_verdict_interval(self):
        groups = lint.load_groups(fixture("verdict-read-short.yaml"))
        groups[1]["rules"][0]["expr"] = "max_over_time(kconmon:pair_down:bool[30s:15s]) == 1"
        groups[0]["interval"] = "15s"
        self.assertEqual(findings(groups), [])
        groups[0]["interval"] = "20s"
        self.assertEqual(findings(groups), [("verdict-read", "PairNetworkDown")], "window under two intervals")
        groups[0]["interval"] = "10s"
        self.assertEqual(findings(groups), [("verdict-read", "PairNetworkDown")], "step over one interval")

    def test_verdict_read_may_look_whole_evaluations_back(self):
        # An offset after the range moves the whole read back past the newest evaluation, so one interval
        # of window is enough then; the offset must be a positive whole number of verdict intervals.
        groups = lint.load_groups(fixture("verdict-read-short.yaml"))
        rule = groups[1]["rules"][0]
        for expr, want in (("max_over_time(kconmon:pair_down:bool[1m:30s] offset 30s) == 1", []),
                           ("max_over_time(kconmon:pair_down:bool[30s:30s] offset 1m) == 1", []),
                           ("max_over_time(kconmon:pair_down:bool[30s:30s]) == 1", ["window"]),
                           ("max_over_time(kconmon:pair_down:bool[1m:30s] offset -30s) == 1", ["offset"]),
                           ("max_over_time(kconmon:pair_down:bool[1m:30s] offset 45s) == 1", ["offset"]),
                           ("max_over_time(kconmon:pair_down:bool[1m:30s] offset 0s) == 1", ["offset"]),
                           ("max_over_time(kconmon:pair_down:bool offset 30s [1m:30s]) == 1", ["raw"])):
            with self.subTest(expr=expr):
                rule["expr"] = expr
                self.assertEqual(findings(groups), [("verdict-read", "PairNetworkDown")] * len(want))

    def test_only_node_fall_may_read_node_down_one_bucket_earlier(self):
        reader = "kconmon:node_episode_fall:bool"
        record = "kconmon:node_down:bool"
        expr = "max_over_time(kconmon:node_down:bool[1m30s:30s] offset 30s)"
        for resolution in (0, 15, 60):
            valid = expr.replace("offset 30s", "offset 1m") if resolution == 60 else expr
            self.assertEqual(lint.group_reads(valid, {record}, 30, resolution, reader), [])
            self.assertTrue(lint.group_reads(valid, {record}, 30, resolution, "other"))
            self.assertTrue(lint.group_reads(valid.replace(record, "other"), {"other"}, 30, resolution, reader))
        for bad in ("0s", "-30s", "15s", "45s", "60s", "invalid"):
            with self.subTest(offset=bad):
                self.assertTrue(lint.group_reads(expr.replace("offset 30s", "offset " + bad),
                                                {record}, 30, 15, reader))
        for bad in ("30s:30s", "1m30s:15s", "1m30s:60s", "1m30s"):
            with self.subTest(window=bad):
                self.assertTrue(lint.group_reads(expr.replace("1m30s:30s", bad), {record}, 30, 15, reader))
        self.assertTrue(lint.group_reads(expr.replace("max_", "min_"), {record}, 30, 15, reader))
        self.assertTrue(lint.group_reads(expr, {record}, 30, 60, reader))

    def test_group_record_window_follows_the_resolution(self):
        # A record kconmon-alerts writes for itself: two evaluations of window, or a resolution and one
        # where deduplication keeps one sample per resolution, as a range or a subquery stepping one
        # evaluation at most.
        groups = lint.load_groups(fixture("group-record-read-short.yaml"))
        rule = groups[1]["rules"][1]
        for expr, resolution, ok in (("max_over_time(kconmon:cluster_down:bool[1m:30s]) == 1", 0, True),
                                     ("max_over_time(kconmon:cluster_down:bool[1m:30s]) == 1", 60, False),
                                     ("max_over_time(kconmon:cluster_down:bool[1m30s:30s]) == 1", 60, True),
                                     ("max_over_time(kconmon:cluster_down:bool[2m:1m]) == 1", 0, False),
                                     ("max_over_time(kconmon:cluster_down:bool[1m]) == 1", 0, True),
                                     ("min_over_time(kconmon:cluster_down:bool[1m]) == 1", 60, False),
                                     ("min_over_time(kconmon:cluster_down:bool[1m30s]) == 1", 60, True),
                                     ("max_over_time(kconmon:cluster_down:bool[30s]) == 1", 0, False),
                                     ("kconmon:cluster_down:bool == 1", 0, False),
                                     ('max_over_time({__name__="kconmon:cluster_down:bool"}[1m:30s]) == 1', 0, False)):
            with self.subTest(expr=expr, resolution=resolution):
                rule["expr"] = expr
                got = [(f.check, f.rule) for f in lint.lint_groups(groups, resolution=resolution)]
                self.assertEqual(got, [] if ok else [("group-record-read", "ClusterNetworkDown")])

    def test_group_record_window_holds_across_records_and_alerts(self):
        # The same window for a record kconmon-records writes, read by kconmon-alerts (either group may run
        # first in the interval) and by a later record of kconmon-records itself.
        groups = lint.load_groups(fixture("group-record-read-short.yaml"))
        record, alert = groups[1]["rules"]
        record_hold = {"record": "kconmon:cluster_down_hold:bool", "expr": ""}
        groups[1:2] = [dict(groups[1], rules=[alert]),
                       {"name": "kconmon-records", "interval": "30s", "rules": [record, record_hold]}]
        for expr, resolution, ok in (("max_over_time(kconmon:cluster_down:bool[1m:30s]) == 1", 0, True),
                                     ("max_over_time(kconmon:cluster_down:bool[1m:30s]) == 1", 60, False),
                                     ("last_over_time(kconmon:cluster_down:bool[1m30s]) == 1", 60, True),
                                     ("max_over_time(kconmon:cluster_down:bool[30s:30s]) == 1", 0, False)):
            for who, rule in (("ClusterNetworkDown", alert), ("kconmon:cluster_down_hold:bool", record_hold)):
                with self.subTest(expr=expr, resolution=resolution, reader=who):
                    alert["expr"] = record_hold["expr"] = "vector(0)"
                    rule["expr"] = expr
                    got = [(f.check, f.group, f.rule) for f in lint.lint_groups(groups, resolution=resolution)]
                    want = [("group-record-read", "kconmon-alerts" if rule is alert else "kconmon-records", who)]
                    self.assertEqual(got, [] if ok else want)

    def test_verdict_offset_is_at_most_two_buckets(self):
        # The edge test compares one bucket back and two buckets back, W = max(resolution, interval);
        # nothing reads a verdict further back.
        groups = lint.load_groups(fixture("verdict-read-short.yaml"))
        rule = groups[1]["rules"][0]
        for offset, resolution, ok in (("1m", 0, True), ("90s", 0, False), ("1h", 0, False),
                                       ("2m", 60, True), ("150s", 60, False), ("1h", 60, False)):
            with self.subTest(offset=offset, resolution=resolution):
                rule["expr"] = f"max_over_time(kconmon:pair_down:bool[1m:30s] offset {offset}) == 1"
                got = [(f.check, f.rule) for f in lint.lint_groups(groups, resolution=resolution)]
                self.assertEqual(got, [] if ok else [("verdict-read", "PairNetworkDown")])

    def test_slow_read_may_take_an_offset(self):
        groups = lint.load_groups(fixture("good-3.0.yaml"))
        alert = next(r for g in groups for r in g["rules"] if r.get("alert") == "NodeNetworkFlapping")
        alert["expr"] = alert["expr"].replace("[11m])", "[11m] offset 10m)")
        self.assertIn("offset 10m", alert["expr"])
        self.assertEqual(findings(groups), [])

    def test_slow_window_follows_the_eval_delay(self):
        groups = lint.load_groups(fixture("slow-record-no-delay.yaml"))
        self.assertEqual([(f.check, f.rule) for f in lint.lint_groups(groups, eval_delay=0)], [])
        groups = lint.load_groups(fixture("good-3.0.yaml"))
        self.assertEqual([(f.check, f.rule) for f in lint.lint_groups(groups, eval_delay=61)],
                         [("slow-record", "NodeNetworkFlapping")], "[11m] is under 2 x 5m + 61s")

    def test_always_on_checks_in_30_layout(self):
        # The 2.5-layout defects stay defects next to a kconmon-verdicts group.
        verdicts = lint.load_groups(fixture("no-scope.yaml"))[0]
        for name in ("subquery-no-step.yaml", "no-runbook-url.yaml", "changes.yaml", "keep-firing-unless.yaml"):
            with self.subTest(name):
                groups = [verdicts] + copy.deepcopy(lint.load_groups(fixture(name)))
                for g in groups[1:]:
                    for r in g["rules"]:
                        r.setdefault("labels", {})["scope"] = "pair"
                self.assertEqual(findings(groups), [DEFECTS[name]])


class QueryLength(unittest.TestCase):
    def test_limit_is_on_the_rendered_bytes(self):
        groups = lint.load_groups(fixture("query-too-long.yaml"))
        size = len(groups[0]["rules"][0]["expr"].encode())
        self.assertGreater(size, 16384 - 512)
        self.assertLess(size, 16384)
        self.assertEqual([(f.check, f.rule) for f in lint.lint_groups(groups, max_query_len=size)], [])
        self.assertEqual([(f.check, f.rule) for f in lint.lint_groups(groups, max_query_len=size - 1)],
                         [("query-length", "NodeNetworkDown")])

    def test_records_count_too(self):
        groups = lint.load_groups(fixture("good-3.0.yaml"))
        rec = groups[0]["rules"][0]
        self.assertEqual([(f.check, f.rule) for f in lint.lint_groups(groups, max_query_len=len(rec["expr"]) - 1)
                          if f.rule == rec["record"]], [("query-length", rec["record"])])


class Matching(unittest.TestCase):
    def test_pair_fallback(self):
        pair = 'kconmon:pair_down:bool{source_zone!="",destination_zone!=""}'
        fresh = f"(max_over_time({pair}[1m:30s]) unless on() count_over_time(kconmon:node_new:bool[2m]) > 1)"
        prior = f"last_over_time({pair}[7m])"
        for expr, name in [
            (f"{fresh}or on(){prior}", "kconmon:pair_down:bool"),
            (f"{fresh} OR ON ( ) # fallback\n (( {prior} ))", "kconmon:pair_down:bool"),
            ("max_over_time(kconmon:pair_pmtu_blackhole:ratio[1m:30s])"
             "or on()last_over_time(kconmon:pair_pmtu_blackhole:ratio[90s])", "kconmon:pair_pmtu_blackhole:ratio"),
            (f"{pair} or on () {pair}", "kconmon:pair_down:bool"),
        ]:
            with self.subTest(expr=expr):
                self.assertEqual(lint.pair_fallback(expr), name)
        for expr in [
            f"{fresh} or ({prior} unless on () {fresh})",
            f"{fresh} or on (source_node,destination_node) {prior}",
            f"{fresh} or on () count({prior})",
            f"{fresh} or on () last_over_time(kconmon:node_new:bool[2m])",
            'up{job="or on () kconmon:pair_down:bool"} # or on() kconmon:pair_down:bool',
        ]:
            with self.subTest(expr=expr):
                self.assertIsNone(lint.pair_fallback(expr))

    def test_code_only_blanks_strings_and_comments(self):
        expr = 'a{x="[5m:]", y=\'unless\', z=`changes(`} # resets(\n+ b'
        got = lint.code_only(expr)
        self.assertEqual(len(got), len(expr))
        for word in ("[5m:]", "unless", "changes(", "resets("):
            self.assertNotIn(word, got)
        self.assertTrue(got.startswith("a{x=") and got.endswith("\n+ b"))

    def test_escaped_quote_inside_a_string(self):
        self.assertNotIn("unless", lint.code_only(r'a{x="q\"unless"} > 0'))

    def test_subquery_steps(self):
        bad = ["x[5m:]", "x[5m: ]", "max_over_time(x[ 1h :])", "rate(x[1m])[10m:] offset 1m"]
        good = ["x[5m:30s]", "x[5m]", "rate(x[5m])", 'x{a="[5m:]"}[5m]']
        for expr in bad:
            self.assertTrue(lint.subqueries_without_step(expr), expr)
        for expr in good:
            self.assertFalse(lint.subqueries_without_step(expr), expr)

    def test_function_names_not_metric_names(self):
        self.assertFalse(lint.banned_functions("kconmon_changes_total > 0 and sum by (resets) (x) > 0"))
        self.assertEqual(lint.banned_functions("changes (x[5m]) + resets(y[5m])"), ["changes", "resets"])


class Cli(unittest.TestCase):
    def run_lint(self, *paths):
        return subprocess.run([sys.executable, os.path.join(HERE, "lint.py"), *paths],
                              capture_output=True, text=True)

    def test_exit_codes(self):
        ok = self.run_lint(fixture("good-3.0.yaml"), BASELINE_252)
        self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)
        bad = self.run_lint(fixture("good-3.0.yaml"), fixture("slow-record-raw.yaml"), fixture("changes.yaml"))
        self.assertEqual(bad.returncode, 1)
        lines = bad.stdout.splitlines()
        self.assertEqual(len([ln for ln in lines if ": slow-record: " in ln or ": changes-resets: " in ln]), 2,
                         bad.stdout)
        self.assertIn("slow-record-raw.yaml: kconmon-alerts/NodeNetworkFlapping: slow-record: ", bad.stdout)

    def test_eval_delay_flag(self):
        out = self.run_lint("--eval-delay", "1m30s", fixture("good-3.0.yaml"))
        self.assertEqual(out.returncode, 1, out.stdout + out.stderr)
        self.assertIn("NodeNetworkFlapping: slow-record: ", out.stdout)
        self.assertEqual(self.run_lint("--eval-delay", "1m", fixture("good-3.0.yaml")).returncode, 0)

    def test_resolution_flag(self):
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as fh:
            groups = lint.load_groups(fixture("verdict-read-short.yaml"))
            groups[1]["rules"][0]["expr"] = "max_over_time(kconmon:pair_down:bool[1m:30s] offset 2m) == 1"
            yaml.safe_dump({"groups": groups}, fh)
        self.addCleanup(os.unlink, fh.name)
        self.assertEqual(self.run_lint(fh.name).returncode, 1)
        out = self.run_lint("--resolution", "1m", fh.name)
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)

    def test_default_limit_is_vmselects_less_a_margin(self):
        self.assertEqual(lint.MAX_QUERY_LEN, 16384 - 512)

    def test_max_query_len_flag(self):
        out = self.run_lint("--max-query-len", "20000", fixture("query-too-long.yaml"))
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)
        out = self.run_lint(fixture("query-too-long.yaml"))
        self.assertEqual(out.returncode, 1)
        self.assertIn("NodeNetworkDown: query-length: ", out.stdout)

    def test_no_groups_is_an_error(self):
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as fh:
            yaml.safe_dump({"kind": "ConfigMap", "data": {}}, fh)
        self.addCleanup(os.unlink, fh.name)
        out = self.run_lint(fh.name)
        self.assertEqual(out.returncode, 2)
        self.assertIn("no rule groups", out.stderr)

    def test_help_says_which_checks_need_the_30_layout(self):
        out = self.run_lint("--help")
        self.assertEqual(out.returncode, 0)
        for word in ("kconmon-verdicts", "scope", "slow-record", "subquery-step", "runbook-url",
                     "changes-resets", "keep-firing-for", "verdict-read", "query-length"):
            self.assertIn(word, out.stdout)


PMTU = "kconmon:pair_pmtu_blackhole:ratio"
REAL_BUDGET = os.path.join(HERE, "state-budget.yaml")


def self_read_groups(expr=None, record=PMTU):
    """kconmon-verdicts with the pmtu card's latch: the pair record remembers a full hole over 10m."""
    return [{"name": lint.LAYOUT_GROUP, "interval": "30s", "rules": [
        {"record": "kconmon:pair_down:bool", "expr": "max_over_time(kconmon_ng_tcp_up[1m:30s]) == bool 0"},
        {"record": record, "expr": expr or f"max_over_time({record}[10m:30s]) == 1 or "
                                           "avg_over_time(kconmon_ng_pmtu_failed[5m])"}]}]


def state_of(groups):
    import deps  # noqa: PLC0415
    return deps.state([deps.Rule(g["name"], i, r) for g in groups for i, r in enumerate(g["rules"])])


def write_yaml(test, data, text=None):
    fd, path = tempfile.mkstemp(suffix=".yaml")
    with os.fdopen(fd, "w") as fh:
        fh.write(text) if text is not None else yaml.safe_dump(data, fh, sort_keys=False)
    test.addCleanup(os.unlink, path)
    return path


class VerdictSelfRead(unittest.TestCase):
    """verdict-read lets a record read itself inside kconmon-verdicts only where the budget approves it
    (measured self_readers plus the card's), and then under the range rule of kconmon-alerts."""

    def lint(self, groups, self_ok=()):
        return [(f.check, f.rule) for f in lint.lint_groups(groups, self_ok=frozenset(self_ok))]

    def test_not_approved(self):
        self.assertEqual(self.lint(self_read_groups()), [("verdict-read", PMTU)])

    def test_approved(self):
        self.assertEqual(self.lint(self_read_groups(), {PMTU}), [])

    def test_approved_read_keeps_the_range_rule(self):
        for expr in (f"{PMTU} == 1 or kconmon_ng_x", f"max_over_time({PMTU}[30s:30s])",
                     f"max_over_time({PMTU}[10m:1m])", f'max_over_time({{__name__="{PMTU}"}}[10m:30s])'):
            with self.subTest(expr=expr):
                self.assertEqual(self.lint(self_read_groups(expr), {PMTU}), [("verdict-read", PMTU)])

    def test_only_the_record_itself(self):
        groups = self_read_groups()
        groups[0]["rules"][1]["expr"] += " or max_over_time(kconmon:pair_down:bool[1m:30s])"
        self.assertEqual(self.lint(groups, {PMTU}), [("verdict-read", PMTU)], "another verdict record")
        groups = self_read_groups()
        groups[0]["rules"].append({"record": "kconmon:node_pmtu:ratio",
                                   "expr": f"max by (node) (max_over_time({PMTU}[10m:30s]))"})
        self.assertEqual(self.lint(groups, {PMTU}), [("verdict-read", "kconmon:node_pmtu:ratio")],
                         "a reader of the approved record")
        groups = self_read_groups()
        groups[0]["rules"][0]["expr"] = "max_over_time(kconmon:pair_down:bool[1m:30s]) or kconmon_ng_tcp_up == bool 0"
        self.assertEqual(self.lint(groups, {PMTU}), [("verdict-read", "kconmon:pair_down:bool")],
                         "a self-read the budget does not name")

    def test_approvals_are_the_measured_list_plus_the_card(self):
        budget = {"self_readers": ["kconmon:a:bool"],
                  "cards": {"pmtu": {"self_readers": [PMTU]}, "levels": {"self_readers": ["kconmon:b:bool"]},
                            "presence": None}}
        self.assertEqual(lint.approved_self_readers(budget), {"kconmon:a:bool"})
        self.assertEqual(lint.approved_self_readers(budget, "pmtu"), {"kconmon:a:bool", PMTU})
        self.assertEqual(lint.approved_self_readers(budget, "levels"), {"kconmon:a:bool", "kconmon:b:bool"})
        self.assertEqual(lint.approved_self_readers(budget, "presence"), {"kconmon:a:bool"})
        self.assertEqual(lint.approved_self_readers(None), frozenset())
        with self.assertRaises(KeyError):
            lint.approved_self_readers(budget, "nosuch")

    def test_the_budget_file_approves_the_pmtu_latch_for_its_card(self):
        with open(REAL_BUDGET) as f:
            budget = yaml.safe_load(f)
        self.assertIn(PMTU, lint.approved_self_readers(budget, "pmtu"))
        for card in budget["cards"]:
            with self.subTest(card=card):
                self.assertIsInstance(budget["cards"][card]["self_readers"], list)
                if card != "pmtu" and PMTU not in budget["self_readers"]:
                    self.assertNotIn(PMTU, lint.approved_self_readers(budget, card))


class SelfReadCli(unittest.TestCase):
    def run_lint(self, *args, **env):
        e = {k: v for k, v in os.environ.items() if not k.startswith("LINT_")}
        e.update(env)
        return subprocess.run([sys.executable, os.path.join(HERE, "lint.py"), *args],
                              capture_output=True, text=True, env=e)

    def setUp(self):
        groups = self_read_groups()
        self.render = write_yaml(self, {"groups": groups})
        cards = {"pmtu": {"tasks": ["P19"], "records": 0, "windows": 0, "self_readers": [PMTU], "alerts": {}},
                 "levels": {"tasks": ["L1"], "records": 0, "windows": 0, "self_readers": ["kconmon:node_owner:state"],
                            "alerts": {}}}
        self.budget = write_yaml(self, dict(state_of(groups), self_readers=[], cards=cards))

    def test_allowed(self):
        out = self.run_lint("--card", "pmtu", self.render, LINT_BUDGET=self.budget)
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)
        out = self.run_lint("--budget", self.budget, "--card", "pmtu", self.render)
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)

    def test_not_allowed(self):
        out = self.run_lint(self.render, LINT_BUDGET=self.budget)
        self.assertEqual(out.returncode, 1)
        self.assertIn(f"kconmon-verdicts/{PMTU}: verdict-read: {PMTU} read inside kconmon-verdicts", out.stdout)

    def test_wrong_card(self):
        out = self.run_lint("--card", "levels", self.render, LINT_BUDGET=self.budget)
        self.assertEqual(out.returncode, 1)
        self.assertIn(f"{PMTU}: verdict-read: ", out.stdout)
        out = self.run_lint("--budget", self.budget, "--card", "levels", self.render)
        self.assertEqual(out.returncode, 1)
        self.assertIn(f"{PMTU}: verdict-read: ", out.stdout)
        self.assertIn(f"state-budget: self-reading records not in the budget (measured + card levels): {PMTU}", out.stdout)

    def test_card_from_the_environment(self):
        out = self.run_lint(self.render, LINT_BUDGET=self.budget, LINT_CARD="pmtu")
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)
        out = self.run_lint("--card", "pmtu", self.render, LINT_BUDGET=self.budget, LINT_CARD="levels")
        self.assertEqual(out.returncode, 0, "the flag wins: " + out.stdout)
        out = self.run_lint(self.render, LINT_BUDGET=self.budget, LINT_CARD="levels")
        self.assertEqual(out.returncode, 1)

    def test_unknown_card_is_one_finding(self):
        out = self.run_lint(self.render, LINT_BUDGET=self.budget, LINT_CARD="nosuch")
        self.assertEqual(out.returncode, 1)
        self.assertEqual(out.stdout.count("no card 'nosuch'"), 1, out.stdout)
        out = self.run_lint("--budget", self.budget, "--card", "nosuch", self.render)
        self.assertEqual(out.returncode, 1)
        self.assertEqual(out.stdout.count("no card 'nosuch'"), 1, out.stdout)

    def test_default_is_the_budget_beside_lint(self):
        # A measured self-reader (merged, so approved for good) passes a plain run, as render-and-test.sh's.
        with open(REAL_BUDGET) as f:
            merged = yaml.safe_load(f)["self_readers"][0]
        render = write_yaml(self, {"groups": self_read_groups(record=merged)})
        out = self.run_lint(render)
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)
        self.assertEqual(self.run_lint(render, LINT_BUDGET=self.budget).returncode, 1)


class CardBudget(unittest.TestCase):
    """with_card, budget_findings with a card, and the spend of --write-budget --card."""
    MEASURED = {"records": 10, "self_readers": ["kconmon:a:bool"], "windows": 5,
                "alerts": {"A": {"depth": 2, "bytes": 1000}, "B": {"depth": 3, "bytes": 2000}}}
    CARDS = {"c": {"tasks": ["P1"], "records": 2, "windows": 1, "self_readers": ["kconmon:b:bool"],
                   "alerts": {"A": {"depth": 4, "bytes": 900}, "B": {"bytes": 2500}, "N": {"depth": 1, "bytes": 300}}},
             "none": None}

    def test_with_card_adds_the_delta(self):
        budget = copy.deepcopy(dict(self.MEASURED, cards=self.CARDS))
        self.assertIs(lint.with_card(budget, None), budget)
        got = lint.with_card(budget, "c")
        self.assertEqual((got["records"], got["windows"]), (12, 6))
        self.assertEqual(got["self_readers"], ["kconmon:a:bool", "kconmon:b:bool"])
        # A card line below the measured one is not enforced; a partial line keeps the measured rest.
        self.assertEqual(got["alerts"], {"A": {"depth": 4, "bytes": 1000}, "B": {"depth": 3, "bytes": 2500},
                                         "N": {"depth": 1, "bytes": 300}})
        self.assertEqual(budget["alerts"]["A"], {"depth": 2, "bytes": 1000}, "the measured section is not touched")
        none = lint.with_card(budget, "none")
        self.assertEqual((none["records"], none["windows"], none["self_readers"]), (10, 5, ["kconmon:a:bool"]))
        with self.assertRaises(KeyError):
            lint.with_card(budget, "nosuch")

    def grown(self):
        """A render one record, one window and one self-reader over its measured budget."""
        groups = self_read_groups(record="kconmon:b:bool")
        groups.append({"name": lint.LAYOUT_ALERTS, "interval": "30s", "rules": [
            {"alert": "A", "expr": "max_over_time(kconmon:b:bool[2m:30s]) == 1",
             "labels": {"scope": "pair"}, "annotations": {"runbook_url": "x"}}]})
        got = state_of(groups)
        measured = {"records": got["records"] - 1, "self_readers": [], "windows": got["windows"] - 1,
                    "alerts": {"A": dict(got["alerts"]["A"])}}
        return groups, got, measured

    def test_budget_findings_hold_a_task_to_its_card(self):
        groups, got, measured = self.grown()
        card = {"tasks": ["P1"], "records": 1, "windows": 1, "self_readers": ["kconmon:b:bool"], "alerts": {}}
        budget = dict(measured, cards={"c": card, "small": dict(card, records=0), "other": dict(card, self_readers=[])})
        msgs = [f.message for f in lint.budget_findings(groups, budget)]
        self.assertEqual(len(msgs), 3, msgs)
        self.assertEqual(lint.budget_findings(groups, budget, "c"), [])
        self.assertEqual([f.message for f in lint.budget_findings(groups, budget, "small")],
                         [f"{got['records']} records, budget {measured['records']} (measured + card small)"])
        self.assertEqual([f.message for f in lint.budget_findings(groups, budget, "other")],
                         ["self-reading records not in the budget (measured + card other): kconmon:b:bool"])
        self.assertEqual([f.message for f in lint.budget_findings(groups, budget, "nosuch")],
                         ["no card 'nosuch' in the budget's cards: section"])
        budget["alerts"]["A"]["bytes"] -= 1
        self.assertEqual(len(lint.budget_findings(groups, budget, "c")), 1, "an alert over its line")
        card["alerts"] = {"A": {"bytes": got["alerts"]["A"]["bytes"]}}
        self.assertEqual(lint.budget_findings(groups, budget, "c"), [], "the card's line lifts it")

    def test_write_budget_spends_the_card_after_its_merge(self):
        groups, got, measured = self.grown()
        text = ("# header\n#\n" + yaml.safe_dump(measured, sort_keys=False) + "\n# cards comment\n"
                "cards:\n"
                "  c:                     # the card\n"
                "    tasks: [P1]\n"
                "    records: 2           # two records\n"
                "    windows: 1\n"
                "    self_readers: [kconmon:b:bool, kconmon:y:bool]\n"
                "    alerts: {}\n"
                "  d:\n"
                "    tasks: [P2]\n"
                "    records: 0\n"
                "    windows: 3\n"
                "    self_readers:\n"
                "    - kconmon:b:bool\n"
                "    - kconmon:z:bool\n"
                "    alerts: {}\n")
        path = write_yaml(self, None, text)
        lint.write_budget(groups, path, "c")
        with open(path) as f:
            after = f.read()
        new = yaml.safe_load(after)
        self.assertTrue(after.startswith("# header\n#\n"), after)
        for kept in ("# cards comment\n", "# the card\n", "# two records\n"):
            self.assertIn(kept, after)
        self.assertEqual({k: new[k] for k in got}, got, "the measured section follows the render")
        self.assertEqual(new["cards"]["c"], {"tasks": ["P1"], "records": 1, "windows": 0,
                                             "self_readers": ["kconmon:y:bool"], "alerts": {}})
        self.assertEqual(new["cards"]["d"]["self_readers"], ["kconmon:b:bool", "kconmon:z:bool"], "d is not spent")
        # Merged, the latch is measured: a plain lint (render-and-test.sh's) lets it read itself.
        self.assertIn("kconmon:b:bool", lint.approved_self_readers(new))
        self.assertEqual(lint.lint_groups(groups, self_ok=lint.approved_self_readers(new)), [])
        self.assertEqual(lint.budget_findings(groups, new), [])

        path = write_yaml(self, None, text)
        lint.write_budget(groups, path, "d")
        with open(path) as f:
            d = yaml.safe_load(f)["cards"]["d"]
        self.assertEqual((d["records"], d["windows"], d["self_readers"]), (0, 2, ["kconmon:z:bool"]),
                         "a spend stops at 0; block lists lose the line")
        with self.assertRaises(SystemExit):
            lint.write_budget(groups, write_yaml(self, None, text), "nosuch")


class RecordDepth(unittest.TestCase):
    """deps.Graph.depth on records that read each other: the longest chain that passes no record twice,
    whichever record is asked first (UT6b: the budget lint gave ClusterNetworkDegraded and
    NodeNetworkDegraded depth 8 or 9 by PYTHONHASHSEED)."""

    def graph(self):
        import deps  # noqa: PLC0415
        rules = [{"record": "kconmon:a", "expr": "kconmon:b"}, {"record": "kconmon:b", "expr": "kconmon:a + kconmon:c"},
                 {"record": "kconmon:c", "expr": "up"}, {"alert": "X", "expr": "kconmon:a"},
                 {"alert": "Y", "expr": "kconmon:b"}]
        return deps.Graph([deps.Rule("g", i, r) for i, r in enumerate(rules)])

    def test_order_does_not_decide(self):
        # a -> b -> c is three records; asked from b first, a sits under b with b on the stack (depth 1),
        # which a cache would then hand to a and X.
        for order in (["kconmon:b", "kconmon:a"], ["kconmon:a", "kconmon:b"]):
            g = self.graph()
            got = {n: g.depth(n) for n in order}
            self.assertEqual(got["kconmon:a"], 3, order)
            self.assertEqual(got["kconmon:b"], 2, order)
            self.assertEqual(g.depth("X"), 3, order)
            self.assertEqual(g.depth("Y"), 2, order)


if __name__ == "__main__":
    unittest.main()
