"""Tests for the Grafana dashboards in dashboards/ and the chart's copy of them.

Run: python3 hack/rules-test/test_dashboards.py  (stdlib unittest + PyYAML; helm, promtool and vmalert-tool
from PATH, VMALERT_TOOL overrides the last; a test whose tool is missing is skipped).

- The chart copy is byte-identical, every panel and query reads the ${datasource} variable, panel ids are
  unique and no two panels overlap.
- Every query of every dashboard loads in both engines: as a recording rule, with the Grafana variables
  replaced, through `promtool check rules` and vmalert-tool (MetricsQL), so a query that only one of
  Prometheus and VictoriaMetrics parses fails here.
- The alert list names every alert the chart renders with all its rules on.
- The node-state and alert panels return the same rows in promtool and vmalert-tool on fixed series:
  ALERTS and ALERTS_FOR_STATE as both engines write them, the controller's one-hot node gauges exported
  twice for a leader handover, kconmon:node_down:bool, and an alert of another chart that must not show.
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

import yaml

ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
DASHBOARDS = os.path.join(ROOT, "dashboards")
CHART = os.path.join(ROOT, "charts", "kconmon-ng")
CHART_COPY = os.path.join(CHART, "dashboards")
VMALERT_TOOL = os.environ.get("VMALERT_TOOL") or shutil.which("vmalert-tool")

# What each Grafana macro stands for when a query runs as a rule.
MACROS = {"$__range": "1h", "$__rate_interval": "1m", "$__interval": "1m"}
NODE = "n4"


def load(name):
    with open(os.path.join(DASHBOARDS, name)) as fh:
        return json.load(fh)


def all_dashboards():
    return sorted(f for f in os.listdir(DASHBOARDS) if f.endswith(".json"))


def panels(dash):
    for p in dash["panels"]:
        yield p
        yield from p.get("panels") or []


def panel(dash, title):
    found = [p for p in panels(dash) if p.get("title") == title]
    if len(found) != 1:
        raise AssertionError(f"{dash['title']}: {len(found)} panels titled {title!r}")
    return found[0]


def alert_names(dash):
    """The alert list's regex, from the hidden constant variable `alerts`."""
    for v in dash["templating"]["list"]:
        if v["name"] == "alerts":
            return v["query"]
    return None


def substitute(expr, dash, node=NODE):
    out = expr
    names = alert_names(dash)
    if names is not None:
        out = out.replace("${alerts}", names)
    out = out.replace("$node", node)
    for k, v in MACROS.items():
        out = out.replace(k, v)
    left = re.findall(r"\$\{?[A-Za-z_]\w*", out)
    if left:
        raise AssertionError(f"{dash['title']}: unknown variables {left} in {expr}")
    return out


def query(dash, title, ref, node=NODE):
    for t in panel(dash, title)["targets"]:
        if t["refId"] == ref:
            return substitute(t["expr"], dash, node)
    raise AssertionError(f"{dash['title']}: panel {title!r} has no query {ref}")


def run(cmd):
    return subprocess.run(cmd, cwd=ROOT, capture_output=True, text=True)


def dump(doc, path):
    with open(path, "w") as fh:
        yaml.safe_dump(doc, fh, sort_keys=False, width=1000)


def run_both(test, case):
    """Runs one test group in promtool and vmalert-tool; the queries read the inputs only (vmalert-tool
    refuses a rule file without a group, so it holds one that writes a series no query reads)."""
    with tempfile.TemporaryDirectory() as tmp:
        rules = os.path.join(tmp, "rules.yaml")
        dump({"groups": [{"name": "noop", "rules": [{"record": "dashboard_test:noop", "expr": "vector(1)"}]}]},
             rules)
        prom = os.path.join(tmp, "prom.yaml")
        dump({"rule_files": [rules], "evaluation_interval": "30s", "tests": [case]}, prom)
        vm_case = dict(case)
        vm_case["metricsql_expr_test"] = vm_case.pop("promql_expr_test")
        vm = os.path.join(tmp, "vm.yaml")
        dump({"rule_files": [rules], "evaluation_interval": "30s", "tests": [vm_case]}, vm)
        # Both run even when one fails, so one run shows a divergence between the engines.
        failed = []
        for engine, cmd in (("promtool", ["promtool", "test", "rules", prom]),
                            ("vmalert-tool", [VMALERT_TOOL, "unittest", "--files", vm])):
            r = run(cmd)
            if r.returncode:
                failed.append(f"{engine}:\n{r.stdout}{r.stderr}")
        if failed:
            test.fail("\n".join(failed))


class Static(unittest.TestCase):
    def test_chart_copy_is_identical(self):
        self.assertEqual(sorted(f for f in os.listdir(CHART_COPY) if f.endswith(".json")), all_dashboards())
        for name in all_dashboards():
            with open(os.path.join(DASHBOARDS, name), "rb") as a, open(os.path.join(CHART_COPY, name), "rb") as b:
                self.assertEqual(a.read(), b.read(), f"charts/kconmon-ng/dashboards/{name} differs from dashboards/")

    def test_every_panel_reads_the_datasource_variable(self):
        for name in all_dashboards():
            dash = load(name)
            for p in panels(dash):
                if p["type"] == "row":
                    continue
                with self.subTest(dashboard=name, panel=p.get("title")):
                    self.assertEqual(p.get("datasource"), {"type": "prometheus", "uid": "${datasource}"})
                    for t in p.get("targets") or []:
                        self.assertEqual(t.get("datasource"), {"type": "prometheus", "uid": "${datasource}"})

    def test_panels_do_not_overlap(self):
        # Grafana reflows overlapping panels on load, so a panel added without moving the ones below it
        # lands somewhere else than its gridPos says.
        for name in all_dashboards():
            cells = {}
            for p in panels(load(name)):
                g = p["gridPos"]
                self.assertLessEqual(g["x"] + g["w"], 24, f"{name}: {p.get('title')}")
                for x in range(g["x"], g["x"] + g["w"]):
                    for y in range(g["y"], g["y"] + g["h"]):
                        if (x, y) in cells:
                            self.fail(f"{name}: {p.get('title')} overlaps {cells[(x, y)]} at x={x} y={y}")
                        cells[(x, y)] = p.get("title")

    def test_node_state_stats_are_instant(self):
        # A range query gives the agent stat one tile per state the range saw, a stale one among them.
        d = load("node-detail.json")
        for title in ("Down condition", "Ready", "Schedulable", "Agent", "Agent pod", "Alerts firing on $node"):
            for t in panel(d, title)["targets"]:
                self.assertEqual((t["instant"], t["range"]), (True, False), title)

    def test_panel_ids_are_unique(self):
        for name in all_dashboards():
            ids = [p["id"] for p in panels(load(name))]
            self.assertEqual(len(ids), len(set(ids)), name)

    def test_alert_list_is_the_same_everywhere(self):
        found = {n: alert_names(load(n)) for n in all_dashboards() if alert_names(load(n)) is not None}
        self.assertEqual(sorted(found), ["node-detail.json", "overview.json"])
        self.assertEqual(len(set(found.values())), 1, found)
        names = next(iter(found.values())).split("|")
        self.assertTrue(all(re.fullmatch(r"[A-Z][A-Za-z]+", n) for n in names), names)
        self.assertEqual(len(names), len(set(names)))

    @unittest.skipUnless(shutil.which("helm"), "helm not on PATH")
    def test_alert_list_covers_every_chart_alert(self):
        with open(os.path.join(CHART, "values.yaml")) as fh:
            pr = yaml.safe_load(fh)["prometheusRule"]
        flags = ["--set", "prometheusRule.enabled=true", "--set", "prometheusRule.resolution=15s",
                 "--set", "controller.externalGateway.enabled=true",
                 "--set", "controller.externalGateway.tls.secretName=gw-tls",
                 "--set", "controller.externalGateway.bootstrapToken.secretName=gw-token",
                 "--set", "scrapeConfig.externalAgents.enabled=true"]
        for k, block in pr.items():
            if isinstance(block, dict) and "enabled" in block:
                flags += ["--set", f"prometheusRule.{k}.enabled=true"]
        r = run(["helm", "template", CHART, *flags])
        self.assertEqual(r.returncode, 0, r.stderr)
        rendered = {rule["alert"] for d in yaml.safe_load_all(r.stdout) if d and d.get("kind") == "PrometheusRule"
                    for g in d["spec"]["groups"] for rule in g["rules"] if "alert" in rule}
        self.assertTrue(rendered)
        listed = set(alert_names(load("overview.json")).split("|"))
        self.assertEqual(rendered - listed, set(), "alerts the chart renders that the dashboards do not list")


@unittest.skipUnless(shutil.which("promtool") and VMALERT_TOOL, "promtool or vmalert-tool missing")
class EveryQueryLoads(unittest.TestCase):
    def test_every_query_parses_in_both_engines(self):
        rules = []
        for name in all_dashboards():
            dash = load(name)
            for p in panels(dash):
                for t in p.get("targets") or []:
                    rec = "dashboard_query:%s_%d_%s" % (re.sub(r"\W", "_", name[:-5]), p["id"], t["refId"])
                    rules.append({"record": rec, "expr": substitute(t["expr"], dash)})
        self.assertGreater(len(rules), 100)
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "queries.yaml")
            dump({"groups": [{"name": "dashboards", "rules": rules}]}, path)
            r = run(["promtool", "check", "rules", path])
            self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
            test = os.path.join(tmp, "load.yaml")
            dump({"rule_files": [path], "evaluation_interval": "1m", "tests": [{
                "interval": "1m", "input_series": [{"series": "sentinel", "values": "1x2"}],
                "metricsql_expr_test": [{"expr": "sentinel", "eval_time": "1m",
                                         "exp_samples": [{"labels": "sentinel", "value": 1}]}]}]}, test)
            r = run([VMALERT_TOOL, "unittest", "--files", test])
            self.assertEqual(r.returncode, 0, r.stdout + r.stderr)


# ── fixtures: the controller's gauges for four nodes and one external agent, exported by two replicas
#    (a leader handover: both report for a moment), kconmon:node_down:bool, and the alerts of an incident
#    n2 lost, n4 network down (pending), pair alerts into and out of n4 (two series of one alert), the group
#    alert, and a foreign alert. ──
NODES = {
    #       zone  ready sched agent         pod          down
    "n1": ("z1", 1, 1, "registered", "ready", 0),
    "n2": ("z1", 0, 1, "lost", "not_ready", 1),
    "n3": ("z2", 1, 0, "departed", "none", 0),
    "n4": ("z2", 1, 1, "registered", "ready", 1),
}
AGENT_STATES = ["registered", "lost", "departed", "absent", "not_expected"]
POD_STATES = ["ready", "not_ready", "crashloop", "pending", "none"]
SCRAPE = 'namespace="kconmon",job="kconmon-ng-controller"'
ALERT_BASE = 'namespace="kconmon"'
ALERTS = [
    # (labels without alertstate, state, activeAt seconds)
    ('alertname="NodeLost",node="n2",scope="node",severity="warning"', "firing", 120),
    ('alertname="NodeNetworkDown",node="n4",scope="node",severity="critical"', "pending", 240),
    ('alertname="TCPChecksFailing",source_node="n1",destination_node="n4",scope="pair",severity="warning"',
     "firing", 60),
    ('alertname="TCPChecksFailing",source_node="n4",destination_node="n1",scope="pair",severity="warning"',
     "firing", 90),
    ('alertname="NodesUnreachable",scope="nodes",severity="critical"', "firing", 180),
    ('alertname="KubeNodeNotReady",node="n2",severity="warning"', "firing", 30),
    # No ALERTS_FOR_STATE: an engine that writes only ALERTS (vmalert wrote it only for a for > 0 once).
    ('alertname="KconmonControllerDown",scope="self",severity="warning"', "firing", None),
]


def fixture_series():
    out = []
    for pod in ("controller-0", "controller-1"):
        src = f'{SCRAPE},pod="{pod}"'
        for node, (zone, ready, sched, agent, podstate, _) in NODES.items():
            out.append((f'kconmon_ng_node_ready{{{src},node="{node}",zone="{zone}"}}', ready))
            out.append((f'kconmon_ng_node_schedulable{{{src},node="{node}",zone="{zone}"}}', sched))
            for s in AGENT_STATES:
                out.append((f'kconmon_ng_node_agent{{{src},node="{node}",zone="{zone}",state="{s}",external="false"}}',
                            int(s == agent)))
            for s in POD_STATES:
                out.append((f'kconmon_ng_node_agent_pod{{{src},node="{node}",state="{s}"}}', int(s == podstate)))
        for s in AGENT_STATES:
            out.append((f'kconmon_ng_node_agent{{{src},node="ext1",zone="",state="{s}",external="true"}}',
                        int(s == "registered")))
    for node, spec in NODES.items():
        out.append((f'kconmon:node_down:bool{{node="{node}"}}', spec[5]))
    for labels, state, active in ALERTS:
        out.append((f'ALERTS{{{ALERT_BASE},{labels},alertstate="{state}"}}', 1))
        if active is not None:
            out.append((f'ALERTS_FOR_STATE{{{ALERT_BASE},{labels}}}', active))
    return [{"series": s, "values": f"{v}x20"} for s, v in out]


def alert_row(labels, state, active):
    return {"labels": f"{{{ALERT_BASE},{labels},alertstate=\"{state}\"}}", "value": (active or 0) * 1000}


OURS = [a for a in ALERTS if "KubeNodeNotReady" not in a[0]]


@unittest.skipUnless(shutil.which("promtool") and VMALERT_TOOL, "promtool or vmalert-tool missing")
class NewPanels(unittest.TestCase):
    def check(self, cases):
        # 30s and the 60s scrape of the VictoriaMetrics profile: the panels read the newest sample.
        for interval in ("30s", "60s"):
            with self.subTest(interval=interval):
                run_both(self, {"interval": interval, "input_series": fixture_series(),
                                "promql_expr_test": [{"eval_time": "5m", **c} for c in cases]})

    def test_overview_alert_list(self):
        d = load("overview.json")
        self.check([
            {"expr": query(d, "kconmon-ng alerts", "A"), "exp_samples": [alert_row(*a) for a in OURS]},
            {"expr": query(d, "Critical alerts firing", "A"), "exp_samples": [{"labels": "{}", "value": 1}]},
            {"expr": query(d, "Warning alerts firing", "A"), "exp_samples": [{"labels": "{}", "value": 4}]},
        ])

    def test_disabled_node_alerts_still_count_whole_nodes(self):
        overview = load("overview.json")
        detail = load("node-detail.json")
        series = [{'series': f'kconmon:node_down:bool{{node="{n}"}}', 'values': f'{v}x20'}
                  for n, v in (("n1", 0), ("n2", 0.5), ("n3", 0.5), ("n4", 1))]
        cases = [{"expr": query(overview, title, "A"), "exp_samples": [{"labels": "{}", "value": 3}]}
                 for title in ("Nodes down", "Node conditions over time")]
        cases.append({"expr": query(overview, "Node state", "E"), "exp_samples": [
            {"labels": f'{{node="{n}"}}', "value": int(n != "n1")} for n in ("n1", "n2", "n3", "n4")]})
        cases.append({"expr": query(detail, "Down condition", "A", "n2"),
                      "exp_samples": [{"labels": "{}", "value": 1}]})
        for interval in ("30s", "60s"):
            with self.subTest(interval=interval):
                run_both(self, {"interval": interval, "input_series": series,
                                "promql_expr_test": [{"eval_time": "5m", **c} for c in cases]})

    def test_overview_node_counts(self):
        d = load("overview.json")
        self.check([
            {"expr": query(d, "Nodes down", "A"), "exp_samples": [{"labels": "{}", "value": 2}]},
            {"expr": query(d, "Nodes NotReady", "A"), "exp_samples": [{"labels": "{}", "value": 1}]},
            {"expr": query(d, "Nodes cordoned", "A"), "exp_samples": [{"labels": "{}", "value": 1}]},
            {"expr": query(d, "Agents lost", "A"), "exp_samples": [{"labels": "{}", "value": 1}]},
        ])

    def test_overview_node_state_table(self):
        d = load("overview.json")
        t = "Node state"
        self.check([
            {"expr": query(d, t, "A"), "exp_samples": [
                {"labels": f'{{node="{n}",zone="{s[0]}"}}', "value": s[1]} for n, s in NODES.items()]},
            {"expr": query(d, t, "B"), "exp_samples": [
                {"labels": f'{{node="{n}"}}', "value": s[2]} for n, s in NODES.items()]},
            {"expr": query(d, t, "C"), "exp_samples": [
                {"labels": f'{{node="{n}",agent="{s[3]}"}}', "value": 1} for n, s in NODES.items()] + [
                {"labels": '{node="ext1",agent="registered"}', "value": 1}]},
            {"expr": query(d, t, "D"), "exp_samples": [
                {"labels": f'{{node="{n}",agent_pod="{s[4]}"}}', "value": 1} for n, s in NODES.items()]},
            {"expr": query(d, t, "E"), "exp_samples": [
                {"labels": f'{{node="{n}"}}', "value": s[5]} for n, s in NODES.items()]},
            # n1 and n4 through both ends of the two pair alerts, n2 through NodeLost; the pending
            # NodeNetworkDown and the other chart's KubeNodeNotReady do not count.
            {"expr": query(d, t, "F"), "exp_samples": [
                {"labels": '{node="n1"}', "value": 2}, {"labels": '{node="n2"}', "value": 1},
                {"labels": '{node="n4"}', "value": 2}]},
        ])

    def test_overview_node_conditions_over_time(self):
        d = load("overview.json")
        t = "Node conditions over time"
        self.check([
            {"expr": query(d, t, "A"), "exp_samples": [{"labels": "{}", "value": 2}]},
            {"expr": query(d, t, "B"), "exp_samples": [{"labels": "{}", "value": 1}]},
            {"expr": query(d, t, "C"), "exp_samples": [{"labels": "{}", "value": 1}]},
            {"expr": query(d, t, "D"), "exp_samples": [
                {"labels": '{state="lost"}', "value": 1}, {"labels": '{state="departed"}', "value": 1},
                {"labels": '{state="absent"}', "value": 0}]},
            {"expr": query(d, t, "E"), "exp_samples": [
                {"labels": '{state="not_ready"}', "value": 1}, {"labels": '{state="crashloop"}', "value": 0},
                {"labels": '{state="pending"}', "value": 0}]},
        ])

    def test_node_detail_state(self):
        d = load("node-detail.json")
        # n4: TCPChecksFailing into and out of it, NodeNetworkDown still pending; n2: NodeLost, not the
        # other chart's KubeNodeNotReady; n3: cordoned and departed, nothing firing.
        firing = {"n2": 1, "n3": 0, "n4": 2}
        cases = []
        for n in ("n2", "n3", "n4"):
            _, ready, sched, agent, pod, down = NODES[n]
            cases += [
                {"expr": query(d, "Down condition", "A", n), "exp_samples": [{"labels": "{}", "value": down}]},
                {"expr": query(d, "Ready", "A", n), "exp_samples": [{"labels": "{}", "value": ready}]},
                {"expr": query(d, "Schedulable", "A", n), "exp_samples": [{"labels": "{}", "value": sched}]},
                {"expr": query(d, "Agent", "A", n), "exp_samples": [{"labels": f'{{state="{agent}"}}', "value": 1}]},
                {"expr": query(d, "Agent pod", "A", n), "exp_samples": [{"labels": f'{{state="{pod}"}}', "value": 1}]},
                {"expr": query(d, "Alerts firing on $node", "A", n),
                 "exp_samples": [{"labels": "{}", "value": firing[n]}]},
            ]
        self.check(cases)

    def test_node_detail_alert_list(self):
        d = load("node-detail.json")
        want = [a for a in OURS if 'node="n4"' in a[0] or 'scope="nodes"' in a[0]]
        self.assertEqual(len(want), 4)
        self.check([
            {"expr": query(d, "Alerts on $node and the group alerts", "A"),
             "exp_samples": [alert_row(*a) for a in want]},
        ])


if __name__ == "__main__":
    unittest.main()
