"""Check the slow median at one evaluation per scrape, with both intervals set to one minute."""
from pathlib import Path
import sys

import yaml


source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
ratio, = (r["expr"] for g in yaml.safe_load(source.read_text())["groups"] for r in g["rules"]
          if r.get("record") == "kconmon:node_degraded:ratio")
rules = {"groups": [{"name": "check", "interval": "1m",
                     "rules": [{"record": "test:minute", "expr": ratio}]}]}
(out / "rules.yaml").write_text(yaml.safe_dump(rules))
tests = []


clean = "0.08+0x22 0+0x3 0.08+0x13"


def check(name, held, fast, at_31, *, rx_fast=None, tx_loss=clean, rx_loss=clean):
    series = []

    def add(metric, labels, values):
        series.append({"series": metric + "{" + labels + "}", "values": values})

    add("kconmon:node_degraded_owner:state", 'node="n5"', "1+0x40")
    add("kconmon:node_degraded:ratio", 'node="n5"', held)
    for direction, values in (("source_node", fast), ("destination_node", rx_fast or fast)):
        add("kconmon:node_fast_loss:ratio", f'node="n5",{direction}="n5"', values)
    for i in range(1, 5):
        for a, b in ((i, 5), (5, i)):
            labels = f'source_node="n{a}",destination_node="n{b}",source_zone="z",destination_zone="z"'
            add("kconmon:pair_loss:median15m", labels, "0.08+0x40")
            add("kconmon:pair_udp_loss:ratio_fast", labels, tx_loss if a == 5 else rx_loss)
    tests.append({"name": name, "interval": "1m", "input_series": series,
                  "promql_expr_test": [{"expr": 'max(test:minute{node="n5"}) > bool 0', "eval_time": f"{t}m",
                                        "exp_samples": [{"labels": "{}", "value": expected}]}
                                       for t, expected in ((21, 1), (31, at_31), (39, 1))]})


# At 31m only five or six consecutive quiet fast samples distinguish these holds.
five = "1+0x26 0+0x4 1+0x8"
six = "1+0x25 0+0x5 1+0x8"
check("five quiet samples keep one burst", "0.035+0x40", five, 1)
check("six quiet samples separate two bursts", "0.035+0x40", six, 0)
# The previous page ended naturally. A high loss median can still page on a stray probe.
check("a weak loss can re-enter", "0.035+0x23 0+0x5 0.035+0x10", six, 1)
check("a strong loss needs fresh evidence", "0.35+0x23 0+0x5 0.35+0x10", six, 0)

# Fast verdicts alone cannot split a hold. Check for a shared clean interval
# in the underlying pairs, including one lost sample inside that interval.
hold = "0.035+0x40"
spike = "1+0x25 0+0x4 1+0x9"
check("five quiet samples in only one direction", hold, six, 1, rx_fast=five)
check("the latest sample is hot again", hold, six, 1, rx_fast=spike)
check("the latest fast verdict is missing", hold, six, 1, rx_fast="1+0x25 0+0x4 _ 1+0x8")
check("disjoint clean intervals", hold, six, 1, rx_loss="0.08+0x26 0+0x3 0.08+0x9")
check("only one shared clean tick", hold, six, 1, rx_loss="0.08+0x25 0+0x3 0.08+0x10")
check("a hole inside the clean interval", hold, six, 1, rx_loss="0.08+0x22 0 _ 0 0 0.08+0x13")

# At t=26..28 only the middle tick is clean both ways. A one-tick
# collection skew can explain small residual loss but not a large burst.
tx = "0.08+0x25 0 0 0.005 0.08+0x11"
small = "0.08+0x25 0.019 0 0 0.08+0x11"
large = "0.08+0x25 0.65 0 0 0.08+0x11"
check("slightly staggered recovery", hold, six, 0, rx_fast=five, tx_loss=tx, rx_loss=small)
check("large loss before the shared tick", hold, six, 1, rx_fast=five, tx_loss=tx, rx_loss=large)
check("large loss in the opposite direction", hold, five, 1, rx_fast=six, tx_loss=large, rx_loss=tx)
check("large loss with a fresh spike", hold, six, 1, rx_fast=spike, tx_loss=tx, rx_loss=large)

# The sixth fast verdict can already reflect the next burst. The preceding
# three pair samples must still confirm a low-loss interval in both directions.
clear = "0.08+0x25 0 0 0 0.08+0x11"
check("a single early verdict after recovery", hold, spike, 0, rx_fast=six,
      tx_loss="0.08+0x25 0 0 0.039 0.08+0x11", rx_loss=clear)
check("both latest verdicts are hot", hold, spike, 1, tx_loss=clear, rx_loss=clear)
check("substantial loss before an early verdict", hold, spike, 1, rx_fast=six,
      tx_loss="0.08+0x25 0 0 0.08 0.08+0x11", rx_loss=clear)

(out / "minute.yaml").write_text(yaml.safe_dump({"rule_files": ["RULES_FILE"],
                                                 "evaluation_interval": "1m", "tests": tests}))
