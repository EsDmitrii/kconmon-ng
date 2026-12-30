"""Check both directions at R60 with conflicting labels on counters and records."""
from pathlib import Path
import sys

import yaml


source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
records = {r["record"]: r for g in yaml.safe_load(source.read_text())["groups"]
           for r in g["rules"] if "record" in r}
# The aggregator strips raw labels, but external labels can put them back
# on the recorded series. Include the old direction tag and its inbound value.
records["kconmon:pair_loss:median15m"]["labels"] = {"cluster": "test", "dir": "d", "d": "d"}
# Keep the previous verdict at zero to test admission without a prior incident.
rules = [records["kconmon:pair_udp_loss:ratio_fast"], records["kconmon:pair_loss:median15m"],
         {"record": "test:loss", "expr": records["kconmon:node_degraded:ratio"]["expr"]}]
(out / "rules.yaml").write_text(yaml.safe_dump({
    "groups": [{"name": "loss", "interval": "30s", "rules": rules}],
}))

tests = []
# n1 needs a majority among five peers in one direction. Two in each cannot combine.
for name, outbound, inbound, expected in (
    ("outbound", 4, 0, 0.125),
    ("inbound", 0, 4, 0.25),
    ("both", 4, 4, 0.25),
    ("mixed", 2, 2, 0),
):
    inputs, checks = [], []
    for i in range(1, 7):
        for metric in ("node_explained:bool", "node_new:bool", "node_down:bool", "node_degraded:ratio"):
            inputs.append({"series": f'kconmon:{metric}{{node="n{i}",cluster="test"}}', "values": "0+0x40"})
        checks.append({"expr": f'max(test:loss{{node="n{i}"}})', "eval_time": "20m",
                       "exp_samples": [{"labels": "{}", "value": expected if i == 1 else 0}]})
        for j in range(1, 7):
            if i == j:
                continue
            labels = (f'source_node="n{i}",destination_node="n{j}",source_zone="a",destination_zone="b",'
                      'd="d",dir="d",node="x",p="p"')
            received = 1000
            if i == 1 and j <= outbound + 1:
                received = 875
            if j == 1 and i <= inbound + 1:
                received = 750
            for kind, step in (("sent", 1000), ("received", received)):
                inputs.append({"series": f'kconmon_ng_udp_packets_{kind}_total{{{labels}}}',
                               "values": f"0+{step}x40"})
    for rule in rules:
        for label in ("__d", "p"):
            checks.append({"expr": f'{rule["record"]}{{{label}!=""}}', "eval_time": "20m", "exp_samples": []})
    tests.append({"name": name, "interval": "30s", "input_series": inputs, "promql_expr_test": checks})
(out / "loss.yaml").write_text(yaml.safe_dump({
    "rule_files": ["RULES_FILE"], "evaluation_interval": "30s", "tests": tests,
}))
