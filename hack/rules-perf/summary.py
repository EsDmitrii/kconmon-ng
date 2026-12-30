"""Print Markdown tables from the raw per-iteration observations. No Docker required."""
from collections import defaultdict
from datetime import datetime, timezone, timedelta
import json
import math
import os
import re
from pathlib import Path
from statistics import median, mean

import overlap

ROOT = Path(os.environ.get("PERF_DIR", "/tmp/perf1"))
MSK = timezone(timedelta(hours=3))


def stats(xs):
    xs = sorted(xs)
    return median(xs), xs[math.ceil(.95*len(xs))-1], xs[-1]


def fmt(xs, factor=1):
    return " / ".join(f"{x*factor:.2f}" for x in xs)


def loads(rows):
    a = [r["load"][0] for r in rows]
    return f"{median(a):.1f} ({min(a):.1f}–{max(a):.1f})"


def table(header, rows):
    print("| " + " | ".join(header.split("|")) + " |")
    print("|" + "---|"*(header.count("|")+1))
    for row in rows:
        print("| " + " | ".join(map(str, row)) + " |")
    print()


def read(path):
    return [json.loads(s) for s in path.read_text().splitlines()]


def key(path):
    _, n, mode, *_ = path.name.split("-")
    return mode == "full", int(n), path.name


def summarize(engine):
    results, usage, costs, budget, restarts = [], [], [], [], []
    for path in sorted(ROOT.glob(engine+"-*-*"), key=key):
        if not (path/"3.0.metrics").exists():
            continue
        _, ns, mode, *rep = path.name.split("-")
        case = f"{ns} {mode}" + (" " + "-".join(rep) if rep else "")
        profile = path / "overlap.json"
        if profile.exists():
            gogc = json.loads(profile.read_text())["gogc"]
            try:
                phase, _ = overlap.check(read(path / "3.0.jsonl"), (path / "3.0.metrics").read_text().splitlines(),
                                         gogc, live=True)
                status = f"pass {phase * 1000:.2f}ms"
            except ValueError as exc:
                status = f"FAIL {exc}"
            case += f" (3.0 GOGC={gogc}, overlap {status})"
        if (path/"restart.json").exists():
            restart = json.loads((path/"restart.json").read_text())
            g = restart["group"]
            samples = restart["samples"]
            restarts.append([case, f'{restart["restart"]:.2f}',
                             *(f'{g.get(group, float("nan")):.2f}' for group in
                               ("kconmon-verdicts", "kconmon-alerts", "kconmon-records", "kconmon-slow")),
                             round(max(x[1] for x in samples)/2**20, 1),
                             f'{restart["load"][0]:.1f}', f'{median(x[2] for x in samples):.1f}'])
        for v in ("2.5.2", "3.0"):
            rows = read(path/(v+".jsonl"))
            groups, rules = defaultdict(list), defaultdict(list)
            metrics = (path/(v+".metrics")).read_text()
            misses = {}
            for line in metrics.splitlines():
                if line.startswith("prometheus_rule_group_iterations_missed_total{"):
                    misses[line.split(";")[1].split('"')[0]] = int(float(line.split()[-1]))
                if line.startswith("vmalert_iteration_missed_total{"):
                    misses[re.search(r'group="([^"]+)"', line)[1]] = int(float(line.split()[-1]))
            errors = set()
            for r in rows:
                if "group" in r:
                    assert r["iterations"] == 1, (path, r)
                    groups[r["group"]].append(r)
                if "rule" in r:
                    rules[(r["parent"], r["rule"])].append(r)
                    if r["error"]:
                        errors.add(r["rule"])
            # 3.0 had three groups until kconmon-records was split out of kconmon-alerts.
            assert len(groups) == 1 if v == "2.5.2" else len(groups) in (3, 4), path
            bygroup = {}
            for g, items in sorted(groups.items()):
                s = stats([x["duration"] for x in items])
                bygroup[g] = mean(x["duration"] for x in items)
                if v == "2.5.2":
                    base = s
                verdict = "error" if any(r["rule"] in errors and r["parent"] == g for r in rows if "rule" in r) else (
                    "pass" if s[2] <= 1 else "over")
                ratio = "—" if v == "2.5.2" else fmt([a/b for a, b in zip(s, base)])
                if misses.get(g, 0):
                    verdict = "missed"
                target = "—"
                if v == "3.0" and ns == "125" and mode == "sparse":
                    if g not in misses:
                        target = "incomplete"
                    elif verdict in ("missed", "error"):
                        target = verdict
                    else:
                        target = "pass" if s[1] <= .700 else "over"
                results.append([case, v, g, len(items), fmt(s, 1000), ratio, verdict, target,
                                misses.get(g, "—"), loads(items)])
            wall = sum(d/(10 if k == "kconmon-slow" else 1) for k, d in bygroup.items())
            if v == "2.5.2":
                old, old_load = wall, loads(rows)
            else:
                budget.append([case, f"{1000*old:.1f}", f"{1000*wall:.1f}", f"{wall/old:.2f}", old_load, loads(rows)])
            rss = [r["rss"]+r["alert_rss"] for r in rows if "rss" in r]
            q = {r["query"]:r["result"][0]["value"][1] if r["result"] else "—" for r in rows if "query" in r}
            # Instant VM queries can fall between 5m slow iterations at the end of a run.
            if engine == "vm" and v == "3.0":
                samples = re.search(r'^vmalert_recording_rules_last_evaluation_samples\{recording="kconmon:pair_loss:ratio_24h"[^}]*\} (\d+)', metrics, re.M)
                if samples:
                    q["slow"] = samples[1]
            elapsed = next(r["elapsed"] for r in rows if "elapsed" in r)
            assert elapsed >= 1200
            start = datetime.fromtimestamp(rows[0]["at"], MSK).strftime("%d %H:%M")
            fired = sorted(set(r["rule"] for r in rows if r.get("state") == "firing"))
            usage.append([case, v, start, round(elapsed), f"{median(rss)/2**20:.0f} / {max(rss)/2**20:.0f}",
                          q["active"], q["raw"], q["loss"], q["slow"], loads(rows),
                          ", ".join(sorted(errors)) or "—", ", ".join(fired) or "—"])
            if (ns == "125" or mode == "full") and not rep:
                ordered = sorted(rules.items(), key=lambda p: -median(t["duration"] for t in p[1]))
                for (g, rule), sample in ordered[:10]:
                    costs.append([case, v, g, "`"+rule+"`", len(sample),
                                  fmt(stats([r["duration"] for r in sample]), 1000), loads(sample)])
    print("## "+("Prometheus" if engine == "prom" else "VictoriaMetrics and vmalert")+"\n")
    table("Nodes and plan|Rules|Group|Runs|p50 / p95 / max ms|Ratios to 2.5.2|1 s|700 ms p95 (125 sparse)|Missed|Host load", results)
    print("### Mean group wall time per 30 s, ms\n")
    table("Nodes and plan|2.5.2|3.0|Ratio|2.5.2 load|3.0 load", budget)
    print("### Resource and continuity checks\n")
    table("Nodes and plan|Rules|Start MSK|Seconds|RSS MiB median / peak|Active|Raw|Loss|24h pairs|Host load|Errors|Fired", usage)
    if restarts:
        print("### 3.0 restart, seconds after Docker restart request\n")
        table("Case|Docker return|Verdicts|Alerts|Records|Slow|Peak MiB|Load at start|Median load", restarts)
    print("### Ten most expensive rules by median for each 125-node or full-mesh run\n")
    table("Nodes and plan|Rules|Group|Rule|Runs|p50 / p95 / max ms|Host load", costs)


if __name__ == "__main__":
    for e in ("prom", "vm"):
        summarize(e)
