"""Check the direction code before the node alert adds its controller and group conditions."""
from itertools import product
from pathlib import Path
import sys

import yaml


source, out = map(Path, sys.argv[1:])
out.mkdir(exist_ok=True)
alert, = (r["expr"] for g in yaml.safe_load(source.read_text())["groups"] for r in g["rules"]
          if r.get("alert") == "NodeNetworkDown")
def direction(start):
    start = alert.index("(sum by(node)(4 +", start)
    end = alert.index("% 4 > 0", start) + len("% 4 > 0")
    return alert[start:end], end


strict, cursor = direction(0)
band, _ = direction(cursor)
rules = {"groups": [{"name": "directions", "interval": "30s",
                     "rules": [{"record": "test:direction", "expr": strict},
                               {"record": "test:band", "expr": band}]}]}
(out / "rules.yaml").write_text(yaml.safe_dump(rules))
tests = {"direction": [], "direction-vm": []}
# None means no observations in that direction. A recent roster fills one
# missing direction with zero. Without a roster both directions must exist.
# vmalert adds its external label to recorded series. Directional shares
# drop it during aggregation, so the roster must still provide a single zero fill.
counts = (None, 0, 2, 3, 4)
# An external d may both differ from and coincide with the outgoing marker.
labels = (("", ""), ("-extlabel", ',cluster="alert-sim"'), ("-ext-d", ',d="site"'), ("-ext-o", ',d="o"'))
for incoming, outgoing, current, (suffix, extra) in product(counts, counts, (False, True, None), labels):
    series = [{"series": f'kconmon:node_episode:bool{{node="n0"{extra}}}', "values": "0+0x20"}]
    for n in range(5):
        if not n and current is None:
            continue
        series.append({"series": f'kconmon:node_explained:bool{{node="n{n}"{extra}}}',
                       "values": "0+0x20" if n or current else "0+0x12 _x7"})
    for n in range(1, 5):
        for count, a, b in ((incoming, n, 0), (outgoing, 0, n)):
            if count is None:
                continue
            series.append({"series": f'kconmon:pair_down:bool{{source_node="n{a}",destination_node="n{b}"{extra}}}',
                           "values": f"{int(n <= count)}+0x20"})
    code = int((incoming or 0) > 2) + 2 * int((outgoing or 0) > 2)
    if not current and None in (incoming, outgoing):
        code = 0
    expected = [{"labels": "{}", "value": code}] if code else []
    held = int((incoming or 0) >= 2) + 2 * int((outgoing or 0) >= 2)
    for engine, cases in tests.items():
        # The strict raw reader cannot see the four-minute-old row. The
        # band's instant selector inside a subquery can still see it in
        # Prometheus' five-minute lookback, but not in vmalert-tool.
        has_row = current is True or (current is False and engine == "direction")
        band_code = held if has_row or None not in (incoming, outgoing) else 0
        checks = [{"expr": 'max(test:direction{node="n0"})', "eval_time": "10m", "exp_samples": expected},
                  {"expr": 'max(test:band{node="n0"})', "eval_time": "10m",
                   "exp_samples": [{"labels": "{}", "value": band_code}] if band_code else []}]
        cases.append({"name": f"in-{incoming}-out-{outgoing}-roster-{current}{suffix}", "interval": "30s",
                      "input_series": series, "promql_expr_test": checks})

mixed = []
# At 20m the plain pair verdict has returned to zero. Earlier down and
# healthy samples plus sustained UDP loss qualify the mixed-pair path.
# Live counters must agree on both zones; in a gap only the previously
# held node can borrow the history. Give the records conflicting
# external role labels to check that neither direction inherits them.
for sides, support, expected in (
        (1, "live", 1), (2, "live", 2), (3, "live", 3),
        (1, "wrong-tcp-zone", 0), (2, "wrong-icmp-zone", 0),
        (3, "wrong-loss-zone", 0), (1, "missing-icmp", 0),
        (2, "missing-tcp", 0), (3, "stale-live", 0),
        (1, "gap", 1), (2, "gap", 2), (3, "gap", 3),
        (1, "other-owner", 0), (2, "other-owner", 0), (3, "scraped", 0)):
    series = []

    def add(metric, labels, values):
        series.append({"series": f"{metric}{{{labels}}}", "values": values})

    extra = ',cluster="test",p="other",d="o"'
    add("kconmon:node_episode:bool", 'node="n0"' + extra, "0+0x40")
    for n in range(5):
        add("kconmon:node_explained:bool", f'node="n{n}"' + extra, "0+0x40")
        if (n == 0 and support in ("gap", "scraped")) or (n and support == "other-owner"):
            add("kconmon:node_network_down:bool", f'node="n{n}"' + extra, "1+0x40")
    if support == "scraped":
        add("up", 'node="n0",job="kconmon-agent"', "1+0x40")
    for n in range(1, 5):
        for side, a, b in ((1, n, 0), (2, 0, n)):
            if not (sides & side):
                continue
            pair = f'source_node="n{a}",destination_node="n{b}",source_zone="a",destination_zone="b"'
            history = "1+0x29 0+0x10" if support not in ("gap", "other-owner", "scraped", "stale-live") else "1+0x29 0+0x4 _x5"
            add("kconmon:pair_down:bool", pair + extra, history)
            loss = pair.replace('zone="b"', 'zone="x"') if support == "wrong-loss-zone" else pair
            add("kconmon:pair_udp_loss:ratio_fast", loss + extra, "0.9+0x40")
            if support in ("gap", "other-owner", "scraped"):
                continue
            if support != "missing-tcp":
                tcp = pair.replace('zone="a"', 'zone="x"') if support == "wrong-tcp-zone" else pair
                add("kconmon_ng_tcp_failures_total", tcp + ',reason="timeout"', "0+10x40")
            if support != "missing-icmp":
                icmp = pair.replace('zone="b"', 'zone="x"') if support == "wrong-icmp-zone" else pair
                add("kconmon_ng_icmp_results_total", icmp + ',result="fail"', "0+10x40")
    mixed.append({"name": f"mixed-{sides}-{support}", "interval": "30s", "input_series": series,
                   "promql_expr_test": [{"expr": 'max(test:direction{node="n0"})', "eval_time": "20m",
                                         "exp_samples": [{"labels": "{}", "value": expected}] if expected else []}]})

for engine, cases in tests.items():
    (out / f"{engine}.yaml").write_text(yaml.safe_dump({"rule_files": ["RULES_FILE"],
                                                        "evaluation_interval": "30s", "tests": cases + mixed}))
