"""Shard syntax shared by scenarios and mutations, plus scenario scheduling."""
import argparse
import heapq
import json
import os
from pathlib import Path


def shard(value):
    """Parse a one-based K/N into a stride over the ordered inputs."""
    try:
        k, n = map(int, value.split("/"))
        if 1 <= k <= n:
            return slice(k - 1, None, n)
    except ValueError:
        pass
    raise argparse.ArgumentTypeError("expected K/N with 1 <= K <= N")


def profiles(specs, part):
    """Pack expensive profiles first. Only the order and assignment may change."""
    if part.step == 1 or len(specs) <= part.step:
        return specs[part]
    here = Path(__file__).resolve().parent
    costs = json.loads((here / "profile-costs.json").read_text())

    def weight(spec):
        key = Path(os.path.relpath(spec, here / "scenarios")).as_posix()
        return costs.get(key, 1)

    # Break ties by profile count and shard index. A new suite with no
    # measurements therefore starts out round-robin. Both engines stay together.
    loads = [(0, 0, index) for index in range(part.step)]
    selected = []
    for spec in sorted(specs, key=weight, reverse=True):
        load, count, index = loads[0]
        if index == part.start:
            selected.append(spec)
        heapq.heapreplace(loads, (load + weight(spec), count + 1, index))
    return selected
