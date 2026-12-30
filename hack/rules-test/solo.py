"""Feed records directly to isolate an R60 solo hold from fresh entry and alert timing."""
from pathlib import Path
import sys
import yaml

source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
ratio, = (r["expr"] for g in yaml.safe_load(source.read_text())["groups"] for r in g["rules"]
          if r.get("record") == "kconmon:node_degraded:ratio")
rules = {"groups": [{"name": "check", "interval": "1m",
                     "rules": [{"record": "test:solo", "expr": ratio}]}]}
(out / "rules.yaml").write_text(yaml.safe_dump(rules))
# Hold the last ratio with a high mean and three clean fast samples.
# The ordinary four-sample release is deliberately unavailable.
release = ("clear", "skip")  # A missed recording can be covered by complete raw data.
retain = (
    "six", "gone", "restart", "pause", "gap", "stale", "moved", "replace",
    "new", "cluster", "other", "loss", "missing", "no-input", "outage", "cut",
)
disrupted = {
    "gone": "100+100x8 _ _",
    "restart": "100+100x7 15+100x2",
    "pause": "100+100x7 800+100x2",
    "gap": "100+100x7 _ 1000 1100",
    "stale": "100+100x9 stale",
}


def add(name, labels, values):
    series.append({"series": name + "{" + labels + "}", "values": values})


tests = []
for case in release + retain:
    series = []

    add("kconmon:node_degraded_owner:state", 'node="n5"', "2+0x10" if case == "cluster" else "1+0x10")
    add("kconmon:node_degraded:ratio", 'node="n5"', "0.035+0x10")
    if case == "other":
        add("kconmon:node_degraded:ratio", 'node="n2"', "0.035+0x10")
    for direction in ("source_node", "destination_node"):
        add("kconmon:node_fast_loss:ratio", f'node="n5",{direction}="n5"', "0+0x10")
    for i in range(1, 6):
        add("kconmon:node_explained:bool", f'node="n{i}"', "0+0x10")
    for i in range(1, 5):
        for a, b in ((i, 5), (5, i)):
            pair = f'source_node="n{a}",destination_node="n{b}"'
            labels = pair + ',source_zone="z",destination_zone="z"'
            add("kconmon:pair_loss:median15m", labels, "0.08+0x10")
            fast = "0.08+0x7 0 _ 0" if case == "skip" and a == 1 else "0.08+0x7 0 0 0"
            add("kconmon:pair_udp_loss:ratio_fast", labels, fast)
            if case == "no-input":
                continue
            add("kconmon_ng_probe_intended", pair, "1+0x10")
            if case == "missing" and a == 5:
                continue
            for metric in ("sent", "received"):
                name = "kconmon_ng_udp_packets_" + metric + "_total"
                # Disturb one source, then model a simultaneous inbound outage.
                # A pod change must keep the previous label set in the coverage check.
                values = "100+100x10"
                if a == 1:
                    if case == "replace":
                        add(name, labels + ',pod="old"', "100+100x6 _ _ _ _")
                    if case == "six" and metric == "received":
                        values = "100+100x3 490+100x6"  # last loss at 4m
                    elif case == "loss" and metric == "received":
                        values = "100+100x9 1090"
                    else:
                        values = disrupted.get(case, values)
                if case == "outage" and b == 5 and metric == "received":
                    values = "100+100x9 1000"
                if case == "cut" and b == 5:
                    values = "100+100x9 _"
                data = labels.replace("n1", "n6") if case == "moved" and a == 1 else labels
                add(name, data, values)
    if case == "new":
        add("kconmon_ng_probe_intended", 'source_node="n5",destination_node="n6"', "_x9 1")
    expected = 0 if case in release else 0.035
    tests.append({"name": case, "interval": "1m", "input_series": series,
                  "promql_expr_test": [{"expr": 'max(test:solo{node="n5"})', "eval_time": "10m",
                                        "exp_samples": [{"labels": "{}", "value": expected}]}]})

# Hold the slow median high throughout a recovery and a second onset. The
# earlier loss must not arm a new page until the new fast signal is sustained.
# A missing pair sample or an unbroken loss blocks this shortcut.
# Once the previous hold ended on its own there is no stale page to split.
for case in ("repeat", "pair-gap", "continued", "weak", "already-clear"):
    series = []
    add("kconmon:node_degraded_owner:state", 'node="n5"', "1+0x40")
    held = "0.035+0x23 0+0x5 0.035+0x10" if case == "already-clear" else "0.035+0x40"
    add("kconmon:node_degraded:ratio", 'node="n5"', held)
    for direction in ("source_node", "destination_node"):
        prior = "0.2" if case == "weak" else "1"
        add("kconmon:node_fast_loss:ratio", f'node="n5",{direction}="n5"', prior + "+0x23 0+0x8 1+0x7")
    for i in range(1, 5):
        for a, b in ((i, 5), (5, i)):
            labels = f'source_node="n{a}",destination_node="n{b}",source_zone="z",destination_zone="z"'
            add("kconmon:pair_loss:median15m", labels, "0.08+0x40")
            gap = "0 0 _ 0" if case == "pair-gap" and a == 1 else "0 0 0 0"
            fast = "0.08+0x40" if case == "continued" else f"0.08+0x22 {gap} 0.08+0x13"
            add("kconmon:pair_udp_loss:ratio_fast", labels, fast)
    tests.append({"name": case, "interval": "1m", "input_series": series,
                  "promql_expr_test": [{"expr": 'max(test:solo{node="n5"}) > bool 0', "eval_time": f"{t}m",
                                        "exp_samples": [{"labels": "{}", "value": int(t != 31 or case != "repeat")}]}
                                       for t in (21, 31, 39)]})
(out / "solo.yaml").write_text(yaml.safe_dump({"rule_files": ["RULES_FILE"],
                                               "evaluation_interval": "1m", "tests": tests}))
