"""Check a segment recovery and relapse on minute samples with 30s evaluations."""
from pathlib import Path
import sys

import yaml


source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
groups = yaml.safe_load(source.read_text())["groups"]
expr = next(r["expr"] for g in groups for r in g["rules"] if r.get("alert") == "NodeNetworkDegraded")
(out / "rules.yaml").write_text(yaml.safe_dump({
    "groups": [{"name": "repeat", "interval": "30s",
                "rules": [{"record": "test:repeat", "expr": expr}]}],
}))

tests = []
for case in ("out", "in", "stray", "hole", "churn", "duplicate", "solo", "low", "dense", "handoff", "short"):
    inputs, checks = [], []
    def add(name, values):
        inputs.append({"series": name, "values": " ".join(map(str, values))})

    # n1 and n2 own old incidents. The slow verdict covers the clean pause,
    # then drops out while new loss is still present.
    for i in range(1, 8):
        owner = i <= (1 if case == "solo" else 2)
        for metric, value in (("node_degraded:ratio", .05), ("node_degraded_owner:state", 1)):
            add(f'kconmon:{metric}{{node="n{i}"}}',
                ["_" if t % 2 and case != "dense" else value if owner and t <= 18 else 0
                 for t in range(27)])
    if case == "handoff":
        add('kconmon:node_degraded_owner:state{node="n8"}', [2 if t == 20 else 0 for t in range(27)])
    for p in (3, 4, 5, 6):
        a, b = (p, 1) if case == "in" else (1, p if case != "duplicate" else p % 2 + 3)
        labels = f'source_node="n{a}",destination_node="n{b}",pod="p{p}"'
        for counter in ("sent", "received"):
            v = [0]
            for t in range(1, 14):
                loss = t <= (3 if case == "short" else 2) or t == 9 or (t >= 10 and case != "stray")
                missing = (1 if case == "low" else 5) if loss and counter == "received" else 0
                v.extend(["_", v[-1] + 100 - missing])
            if case == "hole":
                v[10] = "_"
            if case == "churn":
                v[10:] = ["_" if x == "_" else x - v[10] for x in v[10:]]
            add(f'kconmon_ng_udp_packets_{counter}_total{{{labels}}}', v)
    for minute, active in ((8, True), (9, case not in ("out", "in", "stray", "handoff")),
                           (12, case in ("out", "in"))):
        checks.append({"expr": 'count(test:repeat{node="n1"}) or vector(0)', "eval_time": f"{minute}m",
                       "exp_samples": [{"labels": "{}", "value": int(active)}]})
    tests.append({"name": case, "interval": "30s", "input_series": inputs, "promql_expr_test": checks})
# An unowned node cannot reuse a recent cluster median when loss resumes
# on the same majority of peers after three observed quiet fast windows.
# Missing data or partial evidence must leave the live UDP verdict alone.
for case in ("out", "in", "gap", "one-pair", "prior-loss", "fresh-zero", "expired", "owner", "split"):
    inputs, checks = [], []

    def minute_samples(name, values):
        samples = ["_" if t % 2 else str(values[t // 2]) for t in range(37)]
        inputs.append({"series": name, "values": " ".join(samples)})

    held = 1 if case == "expired" else 6
    minute_samples("kconmon:cluster_degraded_hold:bool", [2 if t == held else 0 for t in range(19)])
    for i in range(1, 8):
        minute_samples(f'kconmon:node_degraded:ratio{{node="n{i}"}}',
                       [.05 if i == 1 and t >= 12 else 0 for t in range(19)])
        minute_samples(f'kconmon:node_degraded_owner:state{{node="n{i}"}}',
                       [int(i == 1 and case == "owner")] * 19)
    for peer in (2, 3, 4):
        if case == "one-pair" and peer != 2:
            continue
        inbound = case == "in" or (case == "split" and peer == 4)
        src, dst = (peer, 1) if inbound else (1, peer)
        fast = [0 if t < 12 else .05 for t in range(19)]
        if peer == 2:
            if case == "gap":
                fast[10] = "_"
            if case == "prior-loss":
                fast[10] = .01
            if case == "fresh-zero":
                fast[12:] = [0] * 7
        minute_samples(f'kconmon:pair_udp_loss:ratio_fast{{source_node="n{src}",destination_node="n{dst}"}}',
                       fast)
    for minute in (13, 16, 18):
        active = minute == 18 or case not in ("out", "in")
        checks.append({"expr": 'count(test:repeat{node="n1"}) or vector(0)', "eval_time": f"{minute}m",
                       "exp_samples": [{"labels": "{}", "value": int(active)}]})
    tests.append({"name": "renewed-" + case, "interval": "30s", "input_series": inputs,
                  "promql_expr_test": checks})
# An old drain can outlive the ordinary maintenance mask only on a
# deleted node. A controller gap, a known node, or a discovered target
# (including a failing scrape) must leave the live verdict alone.
for case in ("drained", "gap", "ready", "scraped", "failed", "cleared"):
    inputs, checks = [], []
    for node in ("n1", "n2"):
        for metric, value in (("node_degraded:ratio", .05), ("node_degraded_owner:state", 1)):
            inputs.append({"series": f'kconmon:{metric}{{node="{node}"}}', "values": f"{value}x40"})
    inputs.append({"series": 'kconmon_ng_node_maintenance{node="n1"}',
                   "values": "1 0" if case == "cleared" else "1"})
    if case != "gap":
        inputs.append({"series": 'kconmon_ng_node_ready{node="n2"}', "values": "1x40"})
    if case == "ready":
        inputs.append({"series": 'kconmon_ng_node_ready{node="n1"}', "values": "1x40"})
    if case in ("scraped", "failed"):
        inputs.append({"series": 'up{node="n1",job="kconmon-ng-agent"}',
                       "values": "1x40" if case == "scraped" else "0x40"})
    for minute, node, active in ((5, "n1", False), (10, "n1", case != "drained"),
                                 (10, "n2", True), (20, "n1", True)):
        checks.append({"expr": f'count(test:repeat{{node="{node}"}}) or vector(0)',
                       "eval_time": f"{minute}m", "exp_samples": [{"labels": "{}", "value": int(active)}]})
    tests.append({"name": case, "interval": "30s", "input_series": inputs, "promql_expr_test": checks})
(out / "repeat.yaml").write_text(yaml.safe_dump({
    "rule_files": ["RULES_FILE"], "evaluation_interval": "30s", "tests": tests,
}))
