"""Generate checks of NodeLost after a gap, with raw controller data still arriving."""
from pathlib import Path
import sys
import yaml

source, out, minimum = sys.argv[1:]
minimum = int(minimum)  # 0 when NodesUnreachable is disabled
rules = [g for d in yaml.safe_load_all(Path(source).read_text()) if d
         for g in d.get("spec", d).get("groups", [])]
lost, = [r for g in rules for r in g["rules"] if r.get("alert") == "NodeLost"]
assert bool(minimum) == any(r.get("alert") == "NodesUnreachable" for g in rules for r in g["rules"])
out = Path(out)
out.mkdir(exist_ok=True)
predicate = {"record": "test:node_lost", "expr": lost["expr"]}
network, = [r for g in rules for r in g["rules"] if r.get("record") == "kconmon:node_network_down:bool"]
heavy = {"record": "test:node_network_down", "expr": network["expr"]}
(out / "rules.yaml").write_text(yaml.safe_dump({"groups": [{"name": "node-gap", "rules": [predicate, heavy]}]}))
tests = []
cases = [("one", 1), ("two", 2), ("three", 3), ("cold", 2), ("maintenance", 2),
         ("unknown", 2), ("paging", 2), ("new", 2), ("answering", 2), ("stalled", 2), ("join-during-hole", 2)]
for case, nodes in cases:
    series = []
    for i in range(1, nodes + 1):
        label = f'node="n{i}"'
        recent = i == 2 and case in ("new", "join-during-hole")

        def add(metric, values, extra=""):
            # Give established nodes 15 minutes of history before the fault.
            values = ("_x29 " if recent else values[0] + "x29 ") + values
            series.append({"series": metric + "{" + label + extra + "}", "values": values})
        add("kconmon_ng_node_agent", "0x3 1x24", ',state="lost",external="false"')
        add("kconmon_ng_node_ready", "1x3 0x24")
        add("up", "1x28" if i == 2 and case == "answering" else "1x3 0x24", ',job="kconmon-ng-agent"')
        if not (i == 2 and case == "unknown"):
            add("kconmon_ng_node_maintenance", "1x28" if i == 2 and case == "maintenance" else "0x28")
        if case != "cold":
            down = "0x7" if case == "stalled" else "0x7 _x3 0x16"
            if case == "join-during-hole":
                down = "0x7 _x7 0x12"
            add("kconmon:node_down:bool", down)
            new = "1" if recent else "0"
            add("kconmon:node_new:bool", f"{new}x7 _x7 {new}x12" if case == "join-during-hole" else new + "x28")
            add("kconmon:node_owner:state", "1x28" if i == 1 and case == "paging" else "0x28")
    # Keep every other suppression input off to isolate the new guard.
    # An absent count must release the node even if the group never comes up.
    checks = []
    for at in ("21m30s", "28m"):
        suppress = minimum and nodes >= minimum and case in ("two", "three", "stalled") and at == "21m30s"
        expected = [] if suppress else [{"labels": 'test:node_lost{node="n1"}', "value": 1}]
        checks.append({"expr": 'test:node_lost{node="n1"}', "eval_time": at, "exp_samples": expected})
    tests.append({"name": case, "interval": "30s", "input_series": series, "promql_expr_test": checks})
# Only the default render needs the pair attribution cases. The fast verdicts
# are supplied directly, including an earlier strict TCP+ICMP failure at 1m.
if minimum == 2:
    for case in ("sustained", "sparse-failures", "below", "new-zone", "missing", "no-history",
                 "first-zero", "old-zero", "expired", "ext-up", "ext-only", "ext-not-ready"):
        series = [{"series": 'up{node="n1",job="kconmon-ng-agent"}', "values": "1x12"}]
        # Only the previous verdict has the external label here. It must
        # coexist with up, cover a gap on its own and yield to NotReady.
        if case.startswith("ext-"):
            if case != "ext-up":
                series = []
            series.append({"series": 'kconmon:node_network_down:bool{node="n1",cluster="alert-sim"}',
                           "values": "1x11 _"})
            if case == "ext-not-ready":
                series.append({"series": 'kconmon_ng_node_ready{node="n1"}', "values": "0x12"})
        series.append({"series": 'kconmon:node_episode:bool{node="n1"}', "values": "0x12"})
        for i in range(1, 5):
            series.append({"series": f'kconmon:node_explained:bool{{node="n{i}"}}', "values": "0x12"})
        for peer in ("n2", "n3", "n4"):
            labels = f'source_node="n1",destination_node="{peer}",source_zone="a",destination_zone='
            prior = labels + '"b"'
            current = labels + ('"c"' if case == "new-zone" else '"b"')
            down = "1x1 0x10 _"
            if case == "missing":
                down = "1x1 0x8 _x2"
            elif case == "no-history":
                down = "0x11 _"
            elif case == "first-zero":
                down = "1x11 0"  # Recovery after a continuous cut.
            elif case == "old-zero":
                down = "0x1 1x9 0"  # Earlier health preceded the continuous cut.
            elif case == "expired":
                down = "1 0x11"  # Only the point beyond the original 12m range was down.
            loss = "0.60" if case == "below" else "0.70"
            failures = "_x8 0+1x3" if case == "sparse-failures" else "_x8 0+6x3"
            series.extend([
                {"series": f'kconmon:pair_down:bool{{{prior}}}', "values": down},
                {"series": f'kconmon:pair_udp_loss:ratio_fast{{{prior}}}', "values": loss + "x11 _"},
                {"series": f'kconmon_ng_tcp_failures_total{{{current},reason="timeout"}}', "values": failures},
                {"series": f'kconmon_ng_icmp_results_total{{{current},result="fail"}}', "values": failures},
            ])
        check = {"expr": 'test:node_network_down{node="n1"} == 1', "eval_time": "12m", "exp_samples": []}
        if case in ("first-zero", "old-zero", "expired"):
            check["eval_time"] = "12m30s"
        if case in ("sustained", "ext-up", "ext-only"):
            check["exp_samples"] = [{"labels": 'test:node_network_down{node="n1"}', "value": 1}]
        tests.append({"name": "heavy-" + case, "interval": "1m",
                      "input_series": series, "promql_expr_test": [check]})
(out / "node-gap.yaml").write_text(yaml.safe_dump({"rule_files": ["RULES_FILE"],
                                                  "evaluation_interval": "30s", "tests": tests}))
