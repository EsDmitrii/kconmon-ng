"""Verify exact P1 episodes in run.sh --oracle episodes --json files."""
import argparse
from collections import Counter
import json
from pathlib import Path

import gen
from sharding import profiles, shard


DOWN = "NodeNetworkDown{namespace=default,node=n5,scope=node,severity=critical}"
FLAP = "NodeNetworkFlapping{namespace=default,node=n5,scope=node,severity=warning}"


def expected():
    """First and last firing evaluations in seconds after the first fault."""
    cases = {}
    for name, profile in [("single-loss-20m", "@60s"), ("rv-p1-p2r-lossy", "@70pct-60s")]:
        cases[name, "prometheus"] = {DOWN: [[420, 1230]]}
        cases[name, "vmalert"] = {DOWN: [[690, 1230]]}
        cases[name + profile, "prometheus"] = {DOWN: [[870, 1230]]}
        cases[name + profile, "vmalert"] = {DOWN: [[960, 1350]]}
    for engine in ("prometheus", "vmalert"):
        cases["rv-p1-p2r-lossy@60pct", engine] = {}
    cases["rv-p1-p2r-lossy@80pct", "prometheus"] = {DOWN: [[420, 1260]]}
    cases["rv-p1-p2r-lossy@80pct", "vmalert"] = {DOWN: [[390, 1260]]}
    cases["flapping-short-outage", "prometheus"] = {FLAP: [[2010, 6600]], DOWN: [[5190, 5760]]}
    cases["flapping-short-outage", "vmalert"] = {FLAP: [[2010, 6600]], DOWN: [[5130, 5760]]}
    cases["flapping-short-outage@60s", "prometheus"] = {FLAP: [[2250, 6600]], DOWN: [[5310, 5850]]}
    cases["flapping-short-outage@60s", "vmalert"] = {FLAP: [[2190, 6600]], DOWN: [[5280, 5850]]}
    return cases


def shard_names(names, part):
    """Mirror an unfiltered --slow run. Split the whole list before selecting P1."""
    root = Path(gen.HERE) / "scenarios"
    specs = gen.scenario_specs([str(root)])
    wanted = {}
    for name in names:
        stem, at, profile = name.partition("@")
        wanted[str(root / "node" / (stem + ".yaml")) + at + profile] = name
    counts = Counter(specs)
    invalid = sorted(name for spec, name in wanted.items() if counts[spec] != 1)
    if invalid:
        raise ValueError(f"missing or duplicate P1 profiles in the full matrix: {invalid}")
    return {wanted[spec] for spec in profiles(specs, part) if spec in wanted}


def check(rows, part=None):
    all_cases = expected()
    names = {name for name, _ in all_cases}
    selected = names if part is None else shard_names(names, part)
    remaining = {key: value for key, value in all_cases.items() if key[0] in selected}
    total = len(remaining)
    for row in rows:
        if row["name"] not in names:
            continue  # The input may be the full scenario matrix.
        key = row["name"], row["engine"]
        if row["name"] not in selected:
            raise ValueError(f"P1 result belongs to another shard: {key}")
        if key not in remaining:
            raise ValueError(f"duplicate result or unexpected engine for {key}")
        want = remaining.pop(key)
        if row["oracle"] != "episodes" or row["status"] != "PASS" or row["episodes"] != want:
            raise ValueError(f"{key} expected PASS with {want}, got {row}")
    if remaining:
        raise ValueError(f"missing results for {sorted(remaining)}")
    return total


def read(paths):
    for path in paths:
        with Path(path).open() as source:
            yield from map(json.loads, source)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--shard", type=shard, metavar="K/N", help="same shard as an unfiltered --slow run")
    parser.add_argument("paths", nargs="+", help="episode results in JSONL format")
    args = parser.parse_args()
    count = check(read(args.paths), args.shard)
    print(f"P1 passed all {count} exact episode checks")
