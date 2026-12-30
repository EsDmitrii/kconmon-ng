#!/usr/bin/env python3
"""Writes the promtool and vmalert-tool flavours of a 3.0 rule test.

  vmflavour.py --rules RULES --out DIR TEST.yaml...

A test in tests-30/ is written once, in promtool's format, with rule_files: [RULES_FILE]. RULES is a rule
file or a PrometheusRule (then its groups are copied to DIR/rules.promtool.yaml). The promtool flavour
(DIR/<name>.promtool.yaml) only points rule_files at the rules. The vmalert-tool flavour
(DIR/<name>.vmalert.yaml) also:
  - reads a copy of RULES (DIR/rules.vmalert.yaml) without the alert annotations that print $value, and
    asserts the same keys less: MetricsQL's rate and increase do not extrapolate, so the printed numbers
    differ (the split hack/alert-sim/gen.py makes);
  - names its expression tests metricsql_expr_test (vmalert-tool reads the file strictly);
  - moves timestamps (including process_start_time_seconds) by vmalert-tool's epoch: its
    clock starts at 2000-01-01, promtool's at 0, and a rule compares such a value with time();
  - adds a sentinel series and a query on it at the group's last asserted evaluation: vmalert-tool drops
    an input over its 32MB remote-write limit with only a log line, and every exp_alerts: [] would then
    pass on an empty TSDB.
Prints the written test files, the promtool flavour of each first.
"""
import argparse
import copy
import math
import os
import sys

import yaml

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from lint import parse_duration  # noqa: E402

SENTINEL = "rules_test_sentinel"
# vmalert-tool's first evaluation is at this Unix time (hack/alert-sim/gen.py VMALERT_TOOL_EPOCH).
VMALERT_TOOL_EPOCH = 946684800
TIME_VALUED_SUFFIX = "_timestamp_seconds"
SENTINEL_SERIES = SENTINEL + '{source="vmflavour"}'


def prints_value(text):
    return "$value" in str(text) or ".Value" in str(text)


def load(path):
    with open(path) as fh:
        return yaml.safe_load(fh)


def dump(doc, path):
    with open(path, "w") as fh:
        yaml.safe_dump(doc, fh, sort_keys=False, width=1000, allow_unicode=True)


def value_annotations(rules):
    """{alert: annotation keys whose template prints $value}."""
    out = {}
    for g in rules.get("groups") or []:
        for r in g.get("rules") or []:
            if "alert" in r:
                out.setdefault(r["alert"], set()).update(
                    k for k, v in (r.get("annotations") or {}).items() if prints_value(v))
    return out


def vmalert_rules(rules):
    doc = copy.deepcopy(rules)
    for g in doc.get("groups") or []:
        for r in g.get("rules") or []:
            if "alert" not in r:
                continue
            ann = {k: v for k, v in (r.get("annotations") or {}).items() if not prints_value(v)}
            if ann:
                r["annotations"] = ann
            else:
                r.pop("annotations", None)
    return doc


def shift_values(values, by):
    """promtool's input notation with every sample value moved by `by`: a, a+bxN, a-bxN; _xN and stale
    stay."""
    out = []
    for tok in str(values).split():
        if tok.startswith("_") or tok == "stale":
            out.append(tok)
            continue
        head, sep, rest = tok.partition("x")
        sign = max(head.rfind("+"), head.rfind("-"))
        if sign > 0:
            start, delta = head[:sign], head[sign:]
        else:
            start, delta = head, ""
        out.append(f"{float(start) + by:.15g}{delta}{sep}{rest}")
    return " ".join(out)


def vmalert_test(test, rules_copy, dropped, default_interval):
    doc = copy.deepcopy(test)
    doc["rule_files"] = [rules_copy]
    for group in doc.get("tests") or []:
        for inp in group.get("input_series") or []:
            metric = inp["series"].split("{", 1)[0].strip()
            if metric.endswith(TIME_VALUED_SUFFIX) or metric == "process_start_time_seconds":
                inp["values"] = shift_values(inp["values"], VMALERT_TOOL_EPOCH)
        for case in group.get("alert_rule_test") or []:
            drop = dropped.get(case.get("alertname"), set())
            for exp in case.get("exp_alerts") or []:
                if "exp_annotations" in exp:
                    exp["exp_annotations"] = {k: v for k, v in exp["exp_annotations"].items() if k not in drop}
        exprs = group.pop("promql_expr_test", None) or []
        last, last_text = max(((parse_duration(c.get("eval_time", "0s")), str(c.get("eval_time", "0s")))
                               for c in [*(group.get("alert_rule_test") or []), *exprs]), default=(0, "0s"))
        step = parse_duration(group.get("interval") or default_interval)
        group.setdefault("input_series", []).append(
            {"series": SENTINEL_SERIES, "values": f"1x{math.ceil(last / step)}"})
        group["metricsql_expr_test"] = [*exprs, {"expr": SENTINEL, "eval_time": last_text,
                                                 "exp_samples": [{"labels": SENTINEL_SERIES, "value": 1}]}]
    return doc


def write_flavours(test_path, rules_path, out):
    """Writes both flavours of test_path against rules_path into out; returns their paths."""
    os.makedirs(out, exist_ok=True)
    rules_path = os.path.abspath(rules_path)
    rules = load(rules_path)
    if isinstance(rules, dict) and rules.get("kind") == "PrometheusRule":
        # promtool reads rule files only, not the custom resource.
        rules = {"groups": rules["spec"]["groups"]}
        rules_path = os.path.abspath(os.path.join(out, "rules.promtool.yaml"))
        dump(rules, rules_path)
    rules_copy = os.path.abspath(os.path.join(out, "rules.vmalert.yaml"))
    dump(vmalert_rules(rules), rules_copy)
    test = load(test_path)
    if test.get("rule_files") != ["RULES_FILE"]:
        raise SystemExit(f"{test_path}: rule_files must be [RULES_FILE], the placeholder for the render")
    name = os.path.splitext(os.path.basename(test_path))[0]
    prom = os.path.join(out, f"{name}.promtool.yaml")
    dump({**test, "rule_files": [rules_path]}, prom)
    vm = os.path.join(out, f"{name}.vmalert.yaml")
    dump(vmalert_test(test, rules_copy, value_annotations(rules), test.get("evaluation_interval") or "1m"), vm)
    return prom, vm


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--rules", required=True, help="the rendered rule groups (a rule file or a PrometheusRule)")
    ap.add_argument("--out", required=True)
    ap.add_argument("tests", nargs="+", metavar="TEST")
    a = ap.parse_args(argv)
    for path in a.tests:
        for written in write_flavours(path, a.rules, a.out):
            print(written)
    return 0


if __name__ == "__main__":
    sys.exit(main())
