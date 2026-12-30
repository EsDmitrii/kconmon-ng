"""Probe the rendered fleet verdict at the boundary of the group read window."""
import sys
from pathlib import Path

import yaml


def main(render, out):
    if render.is_dir():
        sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "alert-sim"))
        import gen
        chart = gen.render_rules(str(render), str(out / "render.yaml"), "1m")
        groups = yaml.safe_load(Path(chart).read_text())["spec"]["groups"]
    else:
        groups = yaml.safe_load(render.read_text())["groups"]
    name = "kconmon:tcp_wide:bool"
    rule, = (r for g in groups for r in g["rules"] if r.get("record") == name)
    out.mkdir(parents=True, exist_ok=True)
    rules = out / "fallback-rules.yaml"
    rules.write_text(yaml.safe_dump({"groups": [{"name": "fallback", "rules": [rule]}]}))
    tests = []
    # One failed route alone cannot establish fleet loss. If the verdict
    # group is still writing, a second route marked stale must stay gone.
    # With one visible group sample, the wider range must bridge the gap.
    for title, probe, second, want in [
        ("vanished source", "0 0 0", "1 stale _", 0),
        ("delayed group", "0 _ _", "1 stale _", 1),
        ("two active sources", "0 0 0", "1 1 1", 1),
    ]:
        pairs = "kconmon:pair_tcp_only_down:bool"
        tests.append({
            "name": title, "interval": "30s",
            "input_series": [
                {"series": 'kconmon:node_new:bool{node="a"}', "values": probe},
                {"series": pairs + '{source_node="a",destination_node="b"}', "values": "1 1 1"},
                {"series": pairs + '{source_node="b",destination_node="a"}', "values": second},
            ],
            "promql_expr_test": [{"expr": name, "eval_time": "1m",
                                  "exp_samples": [{"labels": name + "{}", "value": want}]}],
        })
    (out / "fallback.yaml").write_text(yaml.safe_dump({
        "rule_files": [str(rules.resolve())], "evaluation_interval": "30s", "tests": tests,
    }))


if __name__ == "__main__":
    main(*map(Path, sys.argv[1:]))
