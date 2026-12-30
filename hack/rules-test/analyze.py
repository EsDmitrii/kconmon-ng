#!/usr/bin/env python3
"""Size and shape of every rule of a render, per group: expression bytes, subqueries, unless terms, for,
the records and raw families it reads, whether it reads ALERTS.

  analyze.py RENDER

Started as the Fable architecture review's probe (persist/probes/fable-architecture/analyze.py).
"""
import re
import sys

import yaml


def main(path):
    with open(path) as f:
        docs = [d for d in yaml.safe_load_all(f) if d]
    for d in docs:
        if d.get("kind") != "PrometheusRule":
            if "groups" not in d:
                print("other kind", d.get("kind"), (d.get("metadata") or {}).get("name"))
                continue
            d = {"metadata": {"name": path}, "spec": {"groups": d["groups"]}}
        print("PrometheusRule", d["metadata"]["name"])
        tot = 0
        for g in d["spec"]["groups"]:
            recs = [r for r in g["rules"] if "record" in r]
            als = [r for r in g["rules"] if "alert" in r]
            gl = sum(len(r["expr"]) for r in g["rules"])
            tot += gl
            print(f"\n== group {g['name']} interval={g.get('interval')} records={len(recs)} alerts={len(als)} exprbytes={gl}")
            for r in g["rules"]:
                e = r["expr"]
                name = r.get("record") or r.get("alert")
                kind = "R" if "record" in r else "A"
                sub = len(re.findall(r"\[[0-9a-z]+:[0-9a-z]+\]", e))
                unless = len(re.findall(r"\bunless\b", e))
                recreads = sorted(set(re.findall(r"kconmon:[a-z0-9_:]+", e)))
                raw = sorted(set(re.findall(r"kconmon_ng_[a-z0-9_]+", e)))
                print(f"{kind} {name:42s} len={len(e):6d} subq={sub:3d} unless={unless:3d} for={r.get('for', '-')} "
                      f"kff={r.get('keep_firing_for', '-')} recs={len(recreads)} raw={len(raw)} "
                      f"{'ALERTS!' if 'ALERTS' in e else ''} sev={(r.get('labels') or {}).get('severity', '')}")
        print("total expr bytes", tot)


if __name__ == "__main__":
    main(sys.argv[1])
