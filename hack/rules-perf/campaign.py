"""Resume a serial campaign. A deadline gates additional runs after the main matrix."""
import argparse
from datetime import datetime
import json
import os
import signal
import sys
import time

from run import D, execute, log
from prepare import prepare


def done(engine, n, mode, label=""):
    path = D/f"{engine}-{n}-{mode}{label}"
    for v in ("2.5.2", "3.0"):
        if not (path/(v+".metrics")).exists():
            return False
        rows = [json.loads(s) for s in (path/(v+".jsonl")).read_text().splitlines()]
        assert any(r.get("elapsed", 0) >= 1200 for r in rows)
        assert any("group" in r for r in rows)
    return True


def campaign(deadline):
    sequence = [("vm", 125), ("vm", 25), ("prom", 125), ("prom", 25),
                ("vm", 75), ("prom", 75), ("vm", 150), ("prom", 150)]
    main = [(e, n, "sparse") for e, n in sequence] + [("prom", 125, "full"), ("vm", 125, "full")]
    for engine, n, mode in main:
        if not done(engine, n, mode):
            if engine == "prom" and mode == "full" and not (D/"prom-125-full/history.json").exists():
                prepare(n, mode, 3)
            execute(engine, n, mode, "", 1210)
    while time.time() < deadline:
        load = os.getloadavg()[0]
        log("extra window", round(deadline-time.time()), "load", load)
        pending = [(e, 125, mode, "-quiet") for mode in ("sparse", "full")
                   for e in ("vm", "prom") if not done(e, 125, mode, "-quiet")]
        # Recreating the full Prometheus TSDB takes longer than a short repeat window.
        pending = [r for r in pending if r[0] == "vm" or r[2] == "sparse"]
        if load < 8 and pending and deadline-time.time() > (4600 if pending[0][2] == "full" else 3700):
            execute(*pending[0], 1210)
        elif deadline-time.time() > 4250 and not done("vm", 150, "full"):
            execute("vm", 150, "full", "", 1210)
        else:
            time.sleep(min(60, max(0, deadline-time.time())))


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    parser = argparse.ArgumentParser()
    parser.add_argument("--until", type=datetime.fromisoformat, required=True,
                        help="local deadline for repeats, ISO date and time")
    campaign(parser.parse_args().until.timestamp())
