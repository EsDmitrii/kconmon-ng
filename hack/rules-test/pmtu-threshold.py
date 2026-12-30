"""Test the zone counters on either side of the PMTU threshold before the alert's for."""
import sys
from pathlib import Path

import yaml
from vmflavour import vmalert_test

source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
groups = yaml.safe_load(source.read_text())["groups"]
expr, = [r["expr"] for g in groups for r in g["rules"] if r.get("alert") == "ZonePathMTUBlackHole"]
# At equality the old order can pass by chance, depending on iteration order.
if "rate(kconmon_ng_zone_pmtu_results_total[10m])*1800)" not in "".join(expr.split()):
    sys.exit("ZonePathMTUBlackHole must scale each zone rate before summing")
# Only zone counters are present. A raw expression avoids a second evaluation's write-back lag.
rules = out / "zone.yaml"
rules.write_text(yaml.safe_dump({"groups": [{"name": "zone", "rules": [{"record": "test:zone", "expr": expr}]}]}))


def case(left, right, sources, delta, young):
    # Four sources with three peers or three with four. Twelve paths at one
    # probe per minute set the 30m floor at 360. Move one result between
    # success and fail on one source, keeping that denominator fixed.
    peers = 12 // sources
    # The young VM input of pmtu-young@zone-only-60s first arrives at
    # 90s. Eight deltas later, at 570s, the computed share is exactly 10%.
    ticks = range(1, 10) if young else range(11)
    first_failure = 7 if young else 8
    inputs = []
    for i in range(sources):
        for result in ("fail", "success"):
            values = []
            for t in ticks:
                probes = t if young or t != 1 else 0
                failed = max(0, t - first_failure + 1) * peers
                if i == 0:
                    # Move the first failure boundary, never reset a counter.
                    if delta > 0 and t >= first_failure - 1:
                        failed += 1
                    if delta < 0 and t >= first_failure:
                        failed -= 1
                values.append(failed if result == "fail" else probes * peers - failed)
            series = (f'kconmon_ng_zone_pmtu_results_total{{source_zone="{left}",destination_zone="{right}",'
                      f'instance="n{i}",result="{result}"}}')
            samples = " _ ".join(map(str, values))
            inputs.append({"series": series, "values": ("_ _ _ " if young else "") + samples})
    sample = {"labels": f'{{source_zone="{left}",destination_zone="{right}"}}', "value": 1}
    at = "570s" if young else "600s"
    check = {"expr": f"group by (source_zone, destination_zone) ({expr})", "eval_time": at,
             "exp_samples": [sample] if delta > 0 else []}
    return {"name": f"{left} to {right} {36 + delta} failures at {at}", "interval": "30s",
            "input_series": inputs, "promql_expr_test": [check]}


def cases(young):
    return [case(*args, delta, young) for args in (("z1", "z2", 4), ("z2", "z1", 3)) for delta in (-1, 0, 1)]


path = str(rules.resolve())
test = {"rule_files": [path], "evaluation_interval": "30s", "tests": cases(False)}
(out / "threshold.promtool.yaml").write_text(yaml.safe_dump(test))
test["tests"].extend(cases(True))
(out / "threshold.vmalert.yaml").write_text(yaml.safe_dump(vmalert_test(test, path, {}, "30s")))
