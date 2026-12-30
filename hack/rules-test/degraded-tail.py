"""Distinguish a recovered TCP policy from concurrent cluster degradation."""
from pathlib import Path
import sys

import yaml


source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
groups = yaml.safe_load(source.read_text())["groups"]
record = next(r for g in groups for r in g["rules"] if r.get("record") == "kconmon:cluster_degraded:bool")
(out / "rules.yaml").write_text(yaml.safe_dump({
    "groups": [{"name": "tail", "interval": "30s", "rules": [record]}],
}))

tests = []
# The policy clears at 6m. Leave a positive combined ratio for the old
# errors. Only a proven TCP recovery without any other loss explains it.
for case in ("recovered", "icmp", "udp", "tcp", "no-success", "no-policy", "other-pairs", "healthy"):
    inputs = []
    def add(name, values):
        inputs.append({"series": name, "values": values})

    add("kconmon:tcp_wide:bool", "0+0x20" if case == "no-policy" else "1+0x11 0+0x8")
    for a in range(1, 4):
        for b in range(1, 4):
            if a == b:
                continue
            pair = f'source_node="n{a}",destination_node="n{b}"'
            # Keep recovered zeroes in the median. Otherwise a single
            # 15% failure per source would cross the 10% cluster bar.
            healthy = case == "healthy" and b == a % 3 + 1
            ratio = 0 if healthy else 0.15 if case == "healthy" else 0.2
            add(f'kconmon:pair_fail:ratio_fast{{{pair}}}', f"{ratio}+0x20")
            add(f'kconmon:pair_tcp_only_down:bool{{{pair}}}',
                "0+0x20" if case == "other-pairs" or (case == "healthy" and not healthy) else "1+0x11 0+0x8")
            for proto in ("tcp", "icmp", "udp"):
                add(f'kconmon_ng_{proto}_results_total{{{pair},result="fail"}}',
                    "0+1x20" if proto == case else "0+1x11 11+0x8" if proto == "tcp" else "0+0x20")
            add(f'kconmon_ng_tcp_results_total{{{pair},result="success"}}',
                "0+0x20" if case == "no-success" else "0+0x11 1+1x8")
    tests.append({"name": case, "interval": "30s", "input_series": inputs,
                  "promql_expr_test": [{"expr": "max(kconmon:cluster_degraded:bool)", "eval_time": "9m",
                                        "exp_samples": [{"labels": "{}", "value": int(case not in ("recovered", "healthy"))}]}]})
(out / "tail.yaml").write_text(yaml.safe_dump({
    "rule_files": ["RULES_FILE"], "evaluation_interval": "30s", "tests": tests,
}))
