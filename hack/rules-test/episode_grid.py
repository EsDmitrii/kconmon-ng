"""Exercise every phase of an episode against both rendered edge rules."""
import math
import sys
from pathlib import Path

import yaml

from vmflavour import VMALERT_TOOL_EPOCH


def generate(source, directory, seconds, step):
    doc = yaml.safe_load(Path(source).read_text())
    rules = [r for g in doc.get("spec", doc)["groups"] for r in g["rules"]
             if r.get("record") in ("kconmon:node_episode_rise:bool", "kconmon:node_episode_fall:bool")]
    assert len(rules) == 2
    directory.mkdir(parents=True, exist_ok=True)
    interval = f"{step}s"
    group = dict(name="edges", interval=interval, rules=rules)
    (directory / "rules.yaml").write_text(yaml.safe_dump(dict(groups=[group])))
    period = seconds // math.gcd(seconds, step)
    margin = 5 * math.ceil(seconds / step) + 4
    tests = []
    for first in range(0, period, 5):
        size = min(5, period - first)
        end = first + size + 3 * margin
        series = []
        # Keep the majority exclusion inactive. Use bounded batches so a
        # long phase cycle never relies on raising promtool's sample cap.
        for i in range(2 * size + 1):
            values = [0] * (end + 1)
            if i < size:
                start = margin + first + i
                values[start] = 1
                # A second, sustained episode must still count only once.
                width = 2 * math.ceil(seconds / step)
                values[start + margin:start + margin + width] = [1] * width
            series.append(dict(series=f'kconmon:node_episode:bool{{node="n{i}"}}',
                               values=" ".join(map(str, values))))
        checks = [
            dict(expr=f'sum_over_time({rule["record"]}[{end * step}s]) > 0',
                 eval_time=f"{at * step}s",
                 exp_samples=[dict(labels=f'{{node="n{i}"}}', value=count) for i in range(size)])
            for rule in rules
            for at, count in ((end - margin - size, 1), (end, 2))
        ]
        tests.append((series, checks, first, size))
    # A held Down can outlast the fast episode. Its single recovery must
    # not appear again at the next (shorter) gap between selected ticks.
    if step == 30 and seconds in (40, 45):
        if seconds == 45:
            fast, down, edge = "0x11 1x11 0x11", "0x11 1x14 0x8", "fall"
        else:
            fast, down, edge = "0x7 stale 1 0x25", "0x35", "rise"
        series = [
            dict(series='kconmon:node_episode:bool{node="n1"}', values=fast),
            dict(series='kconmon:node_down:bool{node="n1"}', values=down),
            dict(series='kconmon:node_episode:bool{node="n2"}', values="0x35"),
            dict(series='kconmon:node_episode:bool{node="n3"}', values="0x35"),
        ]
        tests.append((series, [
            dict(expr=f'sum_over_time(kconmon:node_episode_{edge}:bool[18m]) > 0',
                 eval_time="17m30s", exp_samples=[dict(labels='{node="n1"}', value=1)])
        ], 0, 0))
    for engine, key in (("promtool", "promql"), ("vmalert", "metricsql")):
        epoch = VMALERT_TOOL_EPOCH if engine == "vmalert" else 0
        cases = []
        for series, totals, first, size in tests:
            checks = totals.copy()
            # The total alone cannot detect an edge shifted by one tick.
            # A pulse enters the first selected bucket after the read delay
            # and leaves on the next selected tick.
            for i in range(size):
                start = margin + first + i
                selected = (tick for tick in range(start + seconds // step, start + margin)
                            if (epoch + tick * step) % seconds < step)
                for edge in ("rise", "fall"):
                    tick = next(selected)
                    for at, value in ((tick - 1, 0), (tick, 1)):
                        checks.append(dict(
                            expr=f'kconmon:node_episode_{edge}:bool{{node="n{i}"}} + 0',
                            eval_time=f"{at * step}s",
                            exp_samples=[dict(labels=f'{{node="n{i}"}}', value=value)]))
            cases.append({"interval": interval, "input_series": series, f"{key}_expr_test": checks})
        spec = dict(rule_files=["rules.yaml"], evaluation_interval=interval, tests=cases)
        (directory / f"edges.{engine}.yaml").write_text(yaml.safe_dump(spec))


if __name__ == "__main__":
    generate(sys.argv[1], Path(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4]))
