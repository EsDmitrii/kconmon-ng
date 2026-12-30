"""Require a complete, passing, two-engine episode report for a release."""
import argparse
import re
from collections import Counter
from pathlib import Path

import gen
import server_gate
import sim
from check_p1 import read
from sharding import profiles, shard


def inventory(part):
    specs = gen.scenario_specs([str(Path(gen.HERE) / "scenarios")])
    for spec in profiles(specs, part):
        yield spec, sim.Scenario.load(spec)


def valid_replay(name, report):
    """Check that the server verdict includes the original cap and complete shadow counts."""
    if not isinstance(report, dict) or report.get("stock") != "ERROR" or report.get("server") != "PASS":
        return False
    reason = report.get("reason")
    hit = isinstance(reason, str) and server_gate.limit_reason(reason, name)
    limited = report.get("limited")
    if not hit or not isinstance(limited, dict) or not set(hit[2]).issubset(limited):
        return False
    counts = [report.get(k) for k in ("rules", "templates", "assertions", "matched")]
    if not all(type(n) is int and n >= 0 for n in counts) or not counts[0]:
        return False
    if not all(type(n) is int and n > 0 for n in limited.values()):
        return False
    if sum(counts[:3]) != counts[3] + sum(limited.values()):
        return False
    hashes = report.get("hashes")
    files = {f"{name}.prometheus.episodes.{kind}.yaml" for kind in ("rules", "test")}
    return (isinstance(hashes, dict) and set(hashes) == files and
            all(isinstance(h, str) and re.fullmatch(r"[a-f0-9]{64}", h) for h in hashes.values()))


def valid_episodes(episodes):
    if not isinstance(episodes, dict):
        return False
    for series, spans in episodes.items():
        if not isinstance(series, str) or not re.fullmatch(r"[^{}]+\{.*\}", series):
            return False
        if not isinstance(spans, list) or not spans:
            return False
        last = None
        for span in spans:
            if not isinstance(span, list) or len(span) != 2 or any(type(t) is not int for t in span):
                return False
            start, end = span
            if start > end or (last is not None and start <= last):
                return False
            last = end
    return True


def check(scenarios, rows):
    expected = {}
    problems = []
    coverage = Counter()
    for spec, sc in scenarios:
        if sc.pending or sc.known or set(sc.engines) != set(gen.ENGINES):
            problems.append(f"{sc.name}: pending={sc.pending} known={sc.known} engines={sc.engines}")
        if sc.ignore:
            problems.append(f"{sc.name}: ignored alerts {sc.ignore}")
        if not sc.alerts_asserted:
            problems.append(f"{sc.name}: no alert assertion")
        for engine in gen.ENGINES:
            key = sc.name, engine
            if key in expected:
                problems.append(f"{key}: duplicate input")
            # Compare names independently of PASS. Both models retain the
            # declared name when labels expand or pair directions merge.
            # A silent profile (or one with only other-engine entries) has none.
            names = {str(e["alert"]) for e in sc.expect if e.get("engine") in (None, engine)}
            expected[key] = Path(spec).relative_to(Path(gen.HERE) / "scenarios").as_posix(), names
            if sc.ignore:
                coverage["filtered alerts"] += 1
            if not sc.alerts_asserted:
                coverage["records only"] += 1
    if not expected:
        problems.append("empty scenario selection")
    for row in rows:
        key = row["name"], row["engine"]
        entry = expected.pop(key, None)
        if entry is None:
            problems.append(f"{key}: duplicate or unexpected result")
            continue
        spec, names = entry
        if not Path(row["spec"]).as_posix().endswith("/scenarios/" + spec):
            problems.append(f"{key}: wrong profile {row['spec']}")
        coverage[row["status"]] += 1
        if row["oracle"] != "episodes" or row["status"] != "PASS" or not valid_episodes(row.get("episodes")):
            problems.append(f"{key}: {row['oracle']} {row['status']}")
        else:
            reported = {series.partition("{")[0] for series in row["episodes"]}
            if reported != names:
                problems.append(f"{key}: missing alerts {sorted(names - reported)}, "
                                f"unexpected alerts {sorted(reported - names)}")
        if "sample_limit" in row:
            problems.append(f"{key}: unresolved sample limit")
        if "server_test" in row and (key[1] != "prometheus" or not valid_replay(key[0], row["server_test"])):
            problems.append(f"{key}: invalid server verdict")
    problems.extend(f"{key}: missing result" for key in sorted(expected))
    return coverage, problems


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--shard", type=shard, default="1/1", metavar="K/N")
    parser.add_argument("paths", nargs="+", help="JSONL from an unfiltered --slow run")
    args = parser.parse_args()
    totals, failures = check(inventory(args.shard), read(args.paths))
    print(dict(totals))
    if failures:
        print(*failures, sep="\n")
        raise SystemExit(1)
