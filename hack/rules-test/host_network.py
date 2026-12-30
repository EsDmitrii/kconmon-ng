"""Check the host-network branch of NodeNetworkDown, including its value code."""
from pathlib import Path
import re
import sys

import yaml


def generate(source, out):
    out.mkdir(exist_ok=True)
    doc = yaml.safe_load(source.read_text())
    alert, = (r["expr"] for g in doc.get("spec", doc)["groups"] for r in g["rules"]
              if r.get("alert") == "NodeNetworkDown")
    # Keep the actual reachability test and its controller and scrape gates together.
    start = alert.index("(8 *")
    end = alert.index(")or(2 *(max_over_time(kconmon:node_down_restart:bool", start)
    expr = alert[start:end]
    prefix = re.search(r'(\w+)_node_agent\{', expr).group(1)
    # The strict gate must never grant the extra three points to a node
    # without a previous page. Missing and zero lost gauges are distinct
    # inputs and both have to preserve a kept node with value zero.
    start = alert.index("3 *((sum by(node)(label_replace(2 *")
    gate = alert[start:alert.index("or 0 *", start)]
    group = {"name": "host", "interval": "30s", "rules": [
        {"record": "test:pod_network", "expr": expr},
        {"record": "test:kept", "expr": gate},
    ]}
    (out / "rules.yaml").write_text(yaml.safe_dump({"groups": [group]}))
    tests = []
    for peers, down, tcp, state in (
        (4, 0, 0, "lost"), (4, 1, 1, "lost"), (4, 1, 2, "lost"),
        (4, 3, 0, "lost"), (4, 0, 3, "lost"), (3, 0, 0, "lost"),
        (2, 0, 0, "lost"), (4, 0, 0, "up"), (4, 0, 0, "pending"),
        (4, 0, 0, "unready"), (4, 0, 0, "registered"), (3, 0, 0, "missing-tcp"),
    ):
        series = []

        def add(metric, value):
            series.append({"series": metric, "values": f"{int(value)}+0x10"})

        for n in range(5):
            add(f'kconmon:node_explained:bool{{node="n{n}"}}', 0)
        for n in range(1, peers + 1):
            labels = f'{{source_node="n{n}",destination_node="n0"}}'
            add("kconmon:pair_down:bool" + labels, n <= down)
            if n != peers or state != "missing-tcp":
                add("kconmon:pair_tcp_only_down:bool" + labels, down < n <= down + tcp)
        add(prefix + '_node_agent{node="n0",state="lost",external="false"}', state != "registered")
        add(prefix + '_node_ready{node="n0"}', state != "unready")
        add(prefix + '_node_agent_pod{node="n0",state="pending"}', state == "pending")
        add('up{job="kconmon-agent",node="n0"}', 0)
        if state == "up":
            add('up{job="kconmon-agent",node="n0",instance="replacement"}', 1)
        active = state == "lost" and peers >= 3 and down + tcp <= peers / 2
        expected = [{"labels": '{node="n0"}', "value": 8}] if active else []
        check = {"expr": "test:pod_network + 0", "eval_time": "5m", "exp_samples": expected}
        tests.append({"name": f"{peers}-{down}-{tcp}-{state}", "interval": "30s",
                      "input_series": series, "promql_expr_test": [check]})
    series, expected = [], []
    for kept in (0, 1):
        for ready in (0, 1):
            for lost in (None, 0, 1):
                node = f"n{kept}{ready}{lost}"
                labels = f'node="{node}"'
                series.append({"series": f'kconmon:node_network_down:bool{{{labels},cluster="a"}}',
                               "values": f"{kept}+0x10"})
                series.append({"series": f'{prefix}_node_ready{{{labels}}}', "values": f"{ready}+0x10"})
                if lost is not None:
                    series.append({"series": f'{prefix}_node_agent{{{labels},state="lost",external="false"}}',
                                   "values": f"{lost}+0x10"})
                if kept and ready:
                    expected.append({"labels": "{" + labels + "}", "value": 3 if lost else 0})
    tests.append({"name": "kept", "interval": "30s", "input_series": series,
                  "promql_expr_test": [{"expr": "test:kept + 0", "eval_time": "5m", "exp_samples": expected}]})
    spec = {"rule_files": ["RULES_FILE"], "evaluation_interval": "30s", "tests": tests}
    (out / "host.yaml").write_text(yaml.safe_dump(spec))


if __name__ == "__main__":
    generate(Path(sys.argv[1]), Path(sys.argv[2]))
