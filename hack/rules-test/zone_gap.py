"""Feed measured verdicts across a zone partition without regenerating the missing samples."""
from pathlib import Path
import sys

import yaml


def check(name, series, metric, expected):
    return {"name": name, "interval": "1m",
            "input_series": [{"series": key, "values": value} for key, value in series.items()],
            "promql_expr_test": [{"expr": f"sum({metric})", "eval_time": "8m",
                                  "exp_samples": [{"labels": "{}", "value": expected}]}]}


def reverse(case):
    series = {}
    for src, dst in (("a", "b"), ("b", "a")):
        for i in (1, 2):
            for j in (1, 2):
                key = (f'kconmon:pair_down:bool{{source_node="{src}{i}",destination_node="{dst}{j}",'
                       f'source_zone="{src}",destination_zone="{dst}"}}')
                if src == "a":
                    series[key] = "1x8"
                else:
                    series[key] = "0x4 stale _ _ 0" if case == "recovered" else "0x8"
    # The last pre-cut zeros cannot veto the split after three failed scrapes.
    # A single returning observer with a new zero must restore the veto.
    for i in (1, 2):
        up = "1x4 0x3"
        if i == 1:
            up = {"recovered": "1x4 0x2 1", "one-live": "1x8", "one-gap": "1x4 0 _ 0 0"}.get(case, up)
        series[f'up{{job="kconmon-ng-agent",node="b{i}"}}'] = up
    return check(case, series, "test:zone_split", 2 if case == "unscraped" else 0)


def tail(case):
    series = {'kconmon:node_owner:state{node="a1"}': "4x8"}
    for src, dst in (("a", "b"), ("b", "a")):
        labels = (f'source_node="{src}1",destination_node="{dst}1",'
                  f'source_zone="{src}",destination_zone="{dst}"')
        if case == "owner-absent":
            labels = labels.replace("a1", "c1")
        if case == "same-zone":
            labels = labels.replace('_zone="b"', '_zone="a"')
        series[f'kconmon:pair_down:bool{{{labels}}}'] = "1x8"
        series[f'up{{job="kconmon-ng-agent",node="{src}1"}}'] = "1x8"
        if case == "owner-absent":
            series['up{job="kconmon-ng-agent",node="c1"}'] = "1x8"
        if case == "missing" and src == "b":
            continue
        for proto in ("tcp", "icmp"):
            good, bad = "0+10x8", "0x8"
            if src == "b" and proto == "icmp":
                if case == "stalled":
                    good = "0+10x6 60x1"
                elif case == "failing":
                    bad = "0x7 1"
                elif case == "reset":
                    good, bad = "0+10x5 1+10x2", "5x5 1x2"
                elif case == "one-point":
                    bad = "_x8 1"
                elif case == "flat":
                    bad = "1x8"
            for result, values in (("success", good), ("fail", bad)):
                series[f'kconmon_ng_{proto}_results_total{{{labels},result="{result}"}}'] = values
    if case == "new-source":
        # Neither an up sample nor a verdict has arrived for this new pair.
        labels = 'source_node="c1",destination_node="a1",source_zone="c",destination_zone="a"'
        for proto in ("tcp", "icmp"):
            series[f'kconmon_ng_{proto}_results_total{{{labels},result="success"}}'] = "_x6 0+10x2"
            series[f'kconmon_ng_{proto}_results_total{{{labels},result="fail"}}'] = "_x6 0 0 1"
    return check(case, series, "test:zone_tail", int(case not in ("healthy", "flat")))


source, directory = map(Path, sys.argv[1:])
rules = yaml.safe_load(source.read_text())
expr = {r.get("record") or r["alert"]: r["expr"] for g in rules["groups"] for r in g["rules"]}
# A zero-valued alert vector still pages. Count its elements without a value filter.
checks = [{"record": "test:zone_split", "expr": f"count(({expr['kconmon:zone_split:bool']}) > 0) or vector(0)"},
          {"record": "test:zone_tail", "expr": f"count({expr['ZonePartition']}) or vector(0)"}]
tests = [reverse(case) for case in ("unscraped", "one-live", "one-gap", "recovered")]
tests += [tail(case) for case in ("healthy", "flat", "missing", "stalled", "failing", "reset",
                                  "one-point", "same-zone", "owner-absent", "new-source")]
directory.mkdir(exist_ok=True)
(directory / "rules.yaml").write_text(yaml.safe_dump({"groups": [{"name": "zone-gap", "rules": checks}]}))
(directory / "zone-gap.yaml").write_text(yaml.safe_dump({"rule_files": ["RULES_FILE"],
                                                        "evaluation_interval": "30s", "tests": tests}))
