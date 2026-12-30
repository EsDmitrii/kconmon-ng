"""Exercise the minute-deduplicated transition without feeding the owner back into the alert."""
from pathlib import Path
import sys

import yaml


source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
groups = yaml.safe_load(source.read_text())["groups"]
expr = {r.get("record", r.get("alert")): r["expr"] for g in groups for r in g["rules"]}
rules = [{"record": "test:owner", "expr": expr["kconmon:node_degraded_owner:state"]},
         {"record": "test:cluster", "expr": expr["ClusterNetworkDegraded"]}]
(out / "rules.yaml").write_text(yaml.safe_dump({
    "groups": [{"name": "transfer", "interval": "30s", "rules": rules}],
}))


def add(name, values):
    inputs.append({"series": name, "values": " _ ".join(map(str, values)) + " _"})


tests = []
# At 12m30s the ordinary 90s read has lost the armed tick at 11m.
# The strict cluster condition is gone. One fresh n7 cannot make a majority.
for case in ("continuous", "late", "missing-fast", "incoming-only", "previous",
             "missing-node", "expired", "missing-hold", "interrupted", "no-entry"):
    inputs = []

    hold = [2] * 12 + [0]
    if case == "expired":
        hold[11] = 0
    if case == "missing-hold":
        hold[6] = "_"
    if case == "interrupted":
        hold[6] = 1
    add("kconmon:cluster_degraded_hold:bool", hold)
    for i in range(1, 8):
        values = [0] * 13
        if i == 7:
            if case != "no-entry":
                values[12] = 0.1
            if case == "previous":
                values[6] = 0.1
            if case == "missing-node":
                values[6] = "_"
        add(f'kconmon:node_degraded:ratio{{node="n{i}"}}', values)
    for direction in ("source_node", "destination_node"):
        fast = [1] * 13
        if case == "late":
            fast[:10] = [0] * 10
        if case == "missing-fast":
            fast[6] = "_"
        if case == "incoming-only" and direction == "source_node":
            fast[6] = 0
        add(f'kconmon:node_fast_loss:ratio{{node="n7",{direction}="n7"}}', fast)
    checks = []
    for query in ('count(test:owner{node="n7"} == 2)', 'count(test:cluster)'):
        checks.append({"expr": query + " or vector(0)", "eval_time": "12m30s",
                       "exp_samples": [{"labels": "{}", "value": int(case == "continuous")}]})
    tests.append({"name": case, "interval": "30s", "input_series": inputs, "promql_expr_test": checks})
# At 12m the TCP recovery has outpaced the node medians. Only the
# already active cluster page may bridge this gap. Feed minute records
# directly, including two surviving sources out of a seven-node fleet.
for case in ("all", "two-recent", "two-only", "three-only", "four-of-125", "one-way",
             "other-source", "other-target", "other-agent", "no-agents", "old-agent",
             "replicas", "duplicate", "no-tcp", "pending",
             "expired", "one-armed", "missing-counter", "recovered", "gone",
             "partial", "too-small", "reset", "outage", "floor", "last-clean"):
    inputs = []
    hold = [2] * 11 + [0, 0]
    if case == "pending":
        hold = [1] * 13
    elif case == "expired":
        hold = [2] * 6 + [0] * 7
    elif case == "one-armed":
        hold = [0] * 10 + [2, 0, 0]
    add("kconmon:cluster_degraded_hold:bool", hold)
    add("kconmon:tcp_wide:bool", [int(case != "no-tcp")] * 13)
    sources = {"two-recent": 2, "two-only": 2, "three-only": 3}.get(case)
    size = 7 if sources or case == "one-way" else (3 if case == "too-small" else 4)
    for i in range(125 if case == "four-of-125" else size):
        add(f'kconmon:node_degraded:ratio{{node="n{i}"}}', [0] * 13)
        agent = "other" if case == "other-agent" and i == 0 else f"n{i}"
        if case != "no-agents":
            add(f'up{{job="kconmon-ng",node="{agent}"}}', [1] * 13)
        if case == "replicas":
            add(f'up{{job="kconmon-ng",node="{agent}",instance="new"}}', [1] * 13)
    if case == "old-agent":
        add('up{job="kconmon-ng",node="old"}', [1] * 7 + ["_"] * 6)
    for i in range(size):
        for j in range(size):
            if i == j:
                continue
            if case == "one-way" and (i >= 4 or j < 4):
                continue
            src = "other" if case == "other-source" and i == 0 else f"n{i}"
            dst = "other" if case == "other-target" and j == 0 else f"n{j}"
            key = f'source_node="{src}",destination_node="{dst}"'
            pair = f'kconmon:pair_udp_loss:ratio_fast{{{key}}}'
            if sources and i >= sources:
                end = 7 if case == "two-recent" else 1
                add(pair, [0.08] * end + ["_"] * (13 - end))
                continue
            local = case if (i, j) == (0, 1) else "all"
            values = [0.08] * 13
            if local == "gone":
                values[8:] = ["_"] * 5
            elif local == "partial":
                values[10] = "_"
            elif local == "outage":
                values[10] = 0.5
            elif local == "floor":
                values[10] = 0.02
            add(pair, values)
            if local in ("missing-counter", "duplicate"):
                continue
            jobs = 2 if case == "duplicate" and (i, j) == (1, 0) else 1
            for job in range(jobs):
                labels = f'{{{key},job="j{job}"}}'
                add("kconmon_ng_udp_packets_sent_total" + labels, [100 * t for t in range(13)])
                received = [90 * t for t in range(13)]
                if local == "recovered":
                    received = [100 * t for t in range(13)]
                elif local == "reset":
                    received[-1] = 0
                elif local == "last-clean":
                    received[-1] = received[-2] + 100
                add("kconmon_ng_udp_packets_received_total" + labels, received)
    checks = [
        {"expr": "count(test:cluster) or vector(0)", "eval_time": "12m",
         "exp_samples": [{"labels": "{}", "value": int(case in ("all", "replicas"))}]},
        {"expr": "count(test:owner == 2) or vector(0)", "eval_time": "12m",
         "exp_samples": [{"labels": "{}", "value": 0}]},
    ]
    tests.append({"name": "mixed-" + case, "interval": "30s",
                  "input_series": inputs, "promql_expr_test": checks})
(out / "transfer.yaml").write_text(yaml.safe_dump({
    "rule_files": ["RULES_FILE"], "evaluation_interval": "30s", "tests": tests,
}))
