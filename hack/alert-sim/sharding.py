"""Round-robin selection shared by scenario and mutation runs."""
import argparse


def shard(value):
    """Parse a one-based K/N into a stride over the ordered inputs."""
    try:
        k, n = map(int, value.split("/"))
        if 1 <= k <= n:
            return slice(k - 1, None, n)
    except ValueError:
        pass
    raise argparse.ArgumentTypeError("expected K/N with 1 <= K <= N")
