"""Tests for text_lint.py: each check against a one-alert rule file carrying exactly its defect.

Run: python3 hack/rules-test/test_text_lint.py  (stdlib unittest + PyYAML + Helm).
"""
import os
import runpy
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import text_lint  # noqa: E402

GOOD = {
    "alert": "NodeNetworkDown",
    "annotations": {
        "summary": "{{ $labels.node }}: network down, ingress, {{ $value }}/7 peers",
        "description": "Node Ready, pod network fails TCP and ping. Check CNI agent, routes, firewall.",
        "runbook_url": "https://esdmitrii.github.io/kconmon-ng/reference/alerts/#nodenetworkdown",
    },
}

LIST = {
    "alert": "NodesUnreachable",
    "annotations": {
        "summary": '{{ $n := query `x` | sortByLabel "node" }}{{ len $n }} nodes unreachable'
                   '{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}'
                   '{{ end }}{{ end }}',
        "nodes": '{{ range $i, $s := query `x` }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}',
        "description": "Several nodes dead or cut off at once. Check what they share first.",
        "runbook_url": "https://esdmitrii.github.io/kconmon-ng/reference/alerts/#nodesunreachable",
    },
}


def findings(rule):
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
        yaml.safe_dump({"groups": [{"name": "kconmon-alerts", "rules": [rule]}]}, f)
    try:
        return [c for _, c, _ in text_lint.lint_file(f.name)]
    finally:
        os.unlink(f.name)


def with_annotations(rule, **ann):
    out = {"alert": rule["alert"], "annotations": dict(rule["annotations"])}
    for k, v in ann.items():
        if v is None:
            out["annotations"].pop(k, None)
        else:
            out["annotations"][k] = v
    return out


class TextLint(unittest.TestCase):
    def test_the_owner_examples_pass(self):
        self.assertEqual(findings(GOOD), [])
        self.assertEqual(findings(LIST), [])

    def test_a_description_past_110_characters(self):
        self.assertEqual(findings(with_annotations(GOOD, description="x" * 116)), ["description-length"])
        self.assertEqual(findings(with_annotations(GOOD, description="x" * 115)), [])

    def test_a_description_on_two_lines(self):
        self.assertEqual(findings(with_annotations(GOOD, description="Line one.\nLine two.")),
                         ["description-one-line"])

    def test_a_description_naming_a_label(self):
        got = findings(with_annotations(GOOD, description="Check {{ $labels.node }} first."))
        self.assertEqual(got, ["description-labels"])

    def test_a_long_summary(self):
        got = findings(with_annotations(GOOD, summary="{{ $labels.node }}: " + "network down " * 6))
        self.assertEqual(got, ["summary-length"])

    def test_a_summary_with_a_linking_verb(self):
        got = findings(with_annotations(GOOD, summary="{{ $labels.node }}: node is up, network down"))
        self.assertEqual(got, ["summary-linking-verb"])

    def test_a_summary_without_the_object(self):
        self.assertEqual(findings(with_annotations(GOOD, summary="Network down somewhere")), ["summary-object"])

    def test_a_direction_annotation(self):
        self.assertEqual(findings(with_annotations(GOOD, direction="ingress")), ["extra-annotation"])

    def test_a_per_node_or_cluster_summary_counts_one_branch(self):
        # Either "<node>: agent not scraped 10m" or "<n> agents not scraped 10m: <names>", never both.
        both = ('{{ if $labels.node }}{{ $labels.node }}: agent not scraped 10m{{ else }}{{ $n := query `x` }}'
                '{{ len $n }} agents not scraped 10m{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, '
                '{{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}{{ end }}')
        self.assertEqual(findings(with_annotations(LIST, summary=both)), [])
        self.assertEqual(text_lint.estimate(both), len(": agent not scraped 10m") + 12)

    def test_a_query_loop_over_reasons_is_no_list(self):
        reasons = ('controller degraded: {{ range $i, $s := query `x` }}{{ if $i }}, {{ end }}'
                   '{{ $s.Labels.reason }}{{ end }}')
        self.assertEqual(findings(with_annotations(GOOD, summary=reasons)), [])

    def test_a_count_of_nodes_without_their_names(self):
        count = "{{ $labels.host }} via {{ $labels.resolver }}: DNS failing on {{ $value }} nodes"
        self.assertEqual(findings(with_annotations(GOOD, summary=count)), ["summary-count-names"])
        self.assertEqual(findings(with_annotations(GOOD, summary="{{ $labels.target }}: down from {{ $value }} sources")),
                         ["summary-count-names"])
        # A count beside a measured population ("3 of 7 sources") is a scale, not a list.
        self.assertEqual(findings(with_annotations(GOOD, summary="Cluster: lossy, {{ $value }} of 7 sources")), [])

    def test_a_list_without_a_cap(self):
        got = findings(with_annotations(LIST, summary=LIST["annotations"]["summary"].replace("le (len $n) 5", "$n")))
        self.assertEqual(got, ["summary-list-cap"])

    def test_a_list_without_the_full_list_annotation(self):
        self.assertEqual(findings(with_annotations(LIST, nodes=None)), ["summary-list-annotation"])

    def test_a_missing_summary(self):
        self.assertEqual(findings(with_annotations(GOOD, summary=None)), ["summary-missing"])

    def test_a_summary_on_two_lines(self):
        got = findings(with_annotations(GOOD, summary="{{ $labels.node }}: network down\ningress"))
        self.assertEqual(got, ["summary-one-line"])

    def test_a_missing_description(self):
        self.assertEqual(findings(with_annotations(GOOD, description=None)), ["description-missing"])


class DegradedSummary(unittest.TestCase):
    def test_reject_broken_held_by_branch(self):
        script = os.path.join(HERE, "..", "chart-render-check.py")
        chart = os.path.join(HERE, "..", "..", "charts", "kconmon-ng")
        with patch.object(sys, "argv", [script, chart]), patch.object(sys, "path", sys.path.copy()):
            checks = runpy.run_path(script)
        validate = checks["degraded_summary_errors"]
        for resolution, window, wrong in (("15s", "1m", "1m30s"), ("1m", "1m30s", "1m")):
            result = checks["helm"]([*checks["RULES"], "--set", f"prometheusRule.resolution={resolution}"])
            self.assertEqual(result.returncode, 0, result.stderr)
            ann, = [r["annotations"] for g in checks["rendered_groups"](result.stdout) for r in g["rules"]
                    if r.get("alert") == "ClusterNetworkDegraded"]
            self.assertEqual(validate(ann, window), [])
            self.assertTrue(validate(dict(ann, nodes=""), window))
            for old, new in (("node_degraded_owner:state", "node_degraded:ratio"),
                             (f"[{window}]", f"[{wrong}]"), ("== 2 unless", "== 1 unless"),
                             ("unless on ()", "and on ()"), ("cluster_degraded:bool == 1", "cluster_degraded:bool == 0"),
                             ("held by", "held"), ("lt $i 5", "lt $i 6"), ("$s.Labels.node", "$s.Labels.instance")):
                with self.subTest(resolution=resolution, mutation=old):
                    summary = ann["summary"].replace(old, new, 1)
                    self.assertNotEqual(summary, ann["summary"])
                    self.assertTrue(validate(dict(ann, summary=summary), window))


if __name__ == "__main__":
    unittest.main()
