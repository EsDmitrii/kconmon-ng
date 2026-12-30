#!/usr/bin/env python3
"""The render guard of render-and-test.sh: the chart rendered with every prometheusRule block turned off
alone, and with NodeLost + NodeNetworkDown, NodeNetworkDown + NodesUnreachable and NodeLost +
NodesUnreachable off together, at the 15s and the 1m resolution.

  1. promtool check rules on each render: an expression the rule files of a disabled block leave behind
     in its readers (a term that only parses with the block on) is a render refusal here.
  2. A smoke run of each render in promtool and in vmalert-tool through the alert simulator: one hung
     node, one node cut at its ingress and one cut at its egress. What it asserts is that both engines
     evaluate every rule of the render (a duplicate labelset or a type error is an engine ERROR); which
     alerts it pages is the scenarios' business.

Exits 1 and prints every render that failed.

  offmatrix.py [--chart charts/kconmon-ng] [--jobs N]
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))

SMOKE = """name: {name}
description: render guard smoke run, no expectation
source: P7, render guard
model: "3.0"
cluster: {{nodes: 7, warmup: 6m, duration: 8m{cluster}}}
values: {values}
timeline:
  - {{at: 0, event: node_hang, node: n4, for: 8m}}
  - {{at: 0, event: iptables, node: n5, direction: ingress, scope: probes, for: 8m}}
  - {{at: 2m, event: iptables, node: n6, direction: egress, scope: all, for: 5m}}
expect_silent: true
"""


def combos(blocks):
    out = [(b,) for b in blocks]
    out += [("nodeLost", "nodeNetworkDown"), ("nodeNetworkDown", "nodesUnreachable"), ("nodeLost", "nodesUnreachable")]
    return [c for c in out if all(b in blocks for b in c)]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--chart", default=os.path.join(ROOT, "charts", "kconmon-ng"))
    ap.add_argument("--jobs", type=int, default=int(os.environ.get("GATE_JOBS", "4")))
    a = ap.parse_args()
    values = yaml.safe_load(open(os.path.join(a.chart, "values.yaml")))
    blocks = [k for k, v in (values.get("prometheusRule") or {}).items() if isinstance(v, dict) and "enabled" in v]
    failed = []
    with tempfile.TemporaryDirectory(prefix="offmatrix-") as tmp:
        scen = os.path.join(tmp, "scenarios")
        os.makedirs(scen)
        n = 0
        for res, cluster in (("15s", ""), ("1m", ", scrape: 60s, dedup: 60s")):
            for off in combos(blocks):
                tag = "+".join(off) + "@" + res
                sets = ["prometheusRule.enabled=true", f"prometheusRule.resolution={res}"]
                sets += [f"prometheusRule.{b}.enabled=false" for b in off]
                cmd = ["helm", "template", "kconmon-ng", a.chart, "--show-only", "templates/observability/prometheusrule.yaml"]
                for s in sets:
                    cmd += ["--set", s]
                p = subprocess.run(cmd, capture_output=True, text=True)
                if p.returncode:
                    failed.append(f"{tag}: helm template: {p.stderr.strip().splitlines()[-1][:300]}")
                    continue
                f = os.path.join(tmp, f"{len(off)}-{n}.yaml")
                doc = yaml.safe_load(p.stdout)
                yaml.safe_dump({"groups": doc["spec"]["groups"]}, open(f, "w"), sort_keys=False, width=1 << 20)
                c = subprocess.run(["promtool", "check", "rules", f], capture_output=True, text=True)
                if c.returncode:
                    failed.append(f"{tag}: promtool check rules: " + (c.stdout + c.stderr).strip().splitlines()[-1][:300])
                    continue
                vals = json.dumps({f"prometheusRule.{b}.enabled": False for b in off})
                name = f"off{n}"
                open(os.path.join(scen, name + ".yaml"), "w").write(
                    SMOKE.format(name=name, cluster=cluster, values=vals))
                n += 1
        res_json = os.path.join(tmp, "res.jsonl")
        py = os.environ.get("PYTHON", sys.executable)
        r = subprocess.run([py, os.path.join(ROOT, "hack", "alert-sim", "gen.py"), "run", "--chart", a.chart,
                            "--out", os.path.join(tmp, "out"), "--oracle", "episodes", "--json", res_json,
                            "-j", str(a.jobs), scen], capture_output=True, text=True)
        rows = []
        if os.path.exists(res_json):
            rows = [json.loads(l) for l in open(res_json) if l.strip()]
        errors = [x for x in rows if str(x.get("status")) == "ERROR"]
        for x in errors:
            failed.append(f"smoke run {x.get('name')} ({x.get('spec')}) {x.get('engine')}: {str(x.get('summary'))[:300]}")
        if not rows:
            failed.append("smoke run produced no result: " + (r.stdout + r.stderr).strip()[-300:])
        print(f"off matrix: {n} renders parsed by promtool, {len(rows)} smoke runs, {len(errors)} engine errors")
    for f in failed:
        print("off matrix FAIL " + f, file=sys.stderr)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
