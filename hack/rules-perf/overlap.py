"""Check the Prometheus 125-node sparse stress case, including group phasing."""
import argparse
from datetime import datetime
import json
import math
from pathlib import Path
import re

INTERVALS = {"kconmon-verdicts": 30, "kconmon-alerts": 30, "kconmon-records": 30, "kconmon-slow": 300}
# Prometheus hashes the rule file path and group name to schedule each group.
# Verify the observed phase below in case that implementation changes.
RULE_FILE = "/cfg/overlap-5580.yaml"


def settled(metrics, observed):
    counters = {}
    for line in metrics:
        match = re.fullmatch(r'prometheus_rule_group_iterations_total\{rule_group="[^"]*;([^"]+)"\}\s+(\S+)', line)
        if match:
            counters[match[1]] = float(match[2])
    return counters == observed


def check(rows, metrics, gogc, *, archived=False, live=False):
    def metric(name, group=None):
        key = re.escape(name) if group is None else (
            'prometheus_' + name + r'\{rule_group="[^"]*;' + re.escape(group) + r'"\}')
        values = [float(m[1]) for line in metrics if (m := re.fullmatch(key + r"\s+(\S+)", line))]
        if len(values) != 1 or not math.isfinite(values[0]):
            raise ValueError(f"missing, invalid or duplicate {name} for {group}")
        return values[0]

    if metric("go_gc_gogc_percent") != gogc:
        raise ValueError("unexpected Prometheus GOGC")
    start, = (r["at"] for r in rows if r.get("event") == "start")
    end, = (r for r in rows if r.get("event") == "end")
    elapsed = end["elapsed"]
    if not (elapsed >= 1200 and abs(end["at"] - start - elapsed) < 2):
        raise ValueError("need a complete run of at least 20 minutes")
    if any(r.get("error") or r.get("diagnostic_error") for r in rows):
        raise ValueError("rule or diagnostic error")
    expected_values = {"raw": 19950, "loss": .1, "slow": 750}
    if live:
        expected_values["live"] = 1
    for label, expected in expected_values.items():
        result, = (r["result"] for r in rows if r.get("query") == label)
        values = [float(v["value"][1]) for v in result]
        if values != [expected]:
            raise ValueError(f"expected {label}={expected}, got {values}")
    samples = {name: [] for name in INTERVALS}
    evaluated = {name: [] for name in INTERVALS}
    seen = {}
    for r in rows:
        if "group" in r:
            if (r["group"] not in samples or r["iterations"] != 1
                    or not math.isfinite(r["duration"]) or r["duration"] <= 0):
                raise ValueError(f"bad observation for {r['group']}")
            samples[r["group"]].append(r["duration"])
            seen[r["group"]] = r["at"]
            if not start <= r["at"] <= end["at"]:
                raise ValueError("sample outside measurement window")
            if "evaluated" in r:
                # Go emits RFC3339Nano. Python 3.10 needs 3 or 6 fractional digits.
                iso = re.sub(r"\.(\d{1,9})(?=Z|[+-])", lambda m: "." + m[1][:6].ljust(6, "0"), r["evaluated"])
                stamp = datetime.fromisoformat(iso.replace("Z", "+00:00"))
                if stamp.tzinfo is None:
                    raise ValueError("missing evaluation timezone")
                evaluated[r["group"]].append(stamp.timestamp())
    stamps, p95 = {}, {}
    for group, interval in INTERVALS.items():
        if metric("rule_group_interval_seconds", group) != interval:
            raise ValueError(f"{group} has the wrong interval")
        if metric("rule_group_iterations_missed_total", group) or metric("rule_evaluation_failures_total", group):
            raise ValueError(f"{group} missed or failed an evaluation")
        stamps[group] = metric("rule_group_last_evaluation_timestamp_seconds", group)
        times = sorted(samples[group])
        if stamps[group] <= 0 or len(times) < max(1200 // interval, int(elapsed / interval) - 1):
            raise ValueError(f"insufficient observations for {group}")
        if (metric("rule_group_iterations_total", group) != len(times)
                or metric("rule_group_last_duration_seconds", group) != samples[group][-1]
                or not 0 <= seen[group] - stamps[group] <= 6):
            raise ValueError(f"{group} metrics do not match the observed run")
        if times[-1] > 1:
            raise ValueError(f"{group} peak exceeds one second")
        p95[group] = times[math.ceil(.95 * len(times)) - 1]
    delta = math.remainder(stamps["kconmon-records"] - stamps["kconmon-slow"], 30)
    if abs(delta) > .050:
        raise ValueError(f"phase separation {delta:.3f}s exceeds 50ms")
    # New runs have actual starts. Archived runs only have the final metrics snapshot.
    if not archived or any(evaluated.values()):
        for group, starts in evaluated.items():
            if (len(starts) != len(samples[group]) or abs(starts[-1] - stamps[group]) > .01
                    or any(abs(b - a - INTERVALS[group]) > 1 for a, b in zip(starts, starts[1:]))):
                raise ValueError(f"incomplete or unordered timestamps for {group}")
        records = list(zip(evaluated["kconmon-records"], samples["kconmon-records"]))
        for slow, duration in zip(evaluated["kconmon-slow"], samples["kconmon-slow"]):
            if not any(abs(t - slow) <= .050 and t < slow + duration and slow < t + d for t, d in records):
                raise ValueError("observed a slow evaluation outside the collision phase")
    for group, value in p95.items():
        if value > .700:
            raise ValueError(f"{group} p95 {value * 1000:.3f}ms exceeds 700ms")
    return delta, p95


def verify(folder, gogc, *, archived=False):
    rows = [json.loads(line) for line in (folder / "3.0.jsonl").read_text().splitlines()]
    delta, p95 = check(rows, (folder / "3.0.metrics").read_text().splitlines(), gogc,
                       archived=archived, live=(folder / "overlap.json").exists())
    print(f"records minus slow {delta * 1000:.2f}ms, GOGC {gogc}")
    for group, value in p95.items():
        print(f"{group} p95 {value * 1000:.3f}ms")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path)
    parser.add_argument("--gogc", type=int, default=75)
    parser.add_argument("--archived", action="store_true", help="allow old logs without per-tick start timestamps")
    args = parser.parse_args()
    verify(args.folder, args.gogc, archived=args.archived)
