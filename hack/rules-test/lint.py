#!/usr/bin/env python3
"""Static checks on rendered alerting rules that promtool and vmalert-tool do not make.

Reads `helm template` output (PrometheusRule documents; other documents are skipped) or rules files, and
prints one line per finding: FILE: GROUP/RULE: CHECK: what is wrong. Exit 1 on any finding, 2 when a file
holds no rule groups. Lint the render, not the templates: the defects come from rendered values.

Always:
  subquery-step    every subquery names its step ([5m:30s], not [5m:]): without one vmalert steps at
                   -datasource.queryStep (5m by default), Prometheus at the global evaluation interval
  runbook-url      every alert has a non-empty runbook_url annotation
  changes-resets   no changes() or resets() in any rule: MetricsQL also counts from the last sample
                   before the window, so the engines disagree on the same series
  pair-fallback    no direct pair record fallback under or on (). At 100 nodes in a full mesh,
                   matching 9900 pairs on the empty key caused vmalert to miss group evaluations
  keep-firing-for  no keep_firing_for on any alert: every 3.0 alert is suppressed by `unless` terms (in
                   the expression, or in an upper alert's), and keep_firing_for would keep it firing
                   that long after the fact that suppresses it appears
  query-length     no rule expression longer than --max-query-len bytes (15872): vmselect refuses a
                   query over -search.maxQueryLen, 16384 by default, and the rule never evaluates. The
                   user input that reaches an expression is config.metricsPrefix, the agent fullname
                   (in the job regex) and the timings; render-and-test.sh lints renders with the first
                   two at their maximum (a 44-character prefix, the schema's cap, and a 63-character
                   fullnameOverride without "kconmon") at resolution 20s and at 4m59s/4m59s, the longest
                   resolution/evaluationInterval in whole seconds up to 5m, default for values. Longer
                   timings print longer and are not linted: the 512 bytes below vmselect's limit are
                   their margin
  record-recorded  every kconmon: record an expression or annotation query reads is recorded by a rule of the same render:
                   the engines read a missing record as no series, so a term built on it is silently
                   always empty (a rule gated on fewer toggles than its readers)

3.0 layout only, i.e. when a group named kconmon-verdicts exists (the 2.5 rules have no scope label and
no slow group):
  scope            every alert has a scope label: cluster, zones, nodes, node, pair, target, agent or self
  verdict-read     a kconmon-verdicts record is never read inside kconmon-verdicts (verdicts come from
                   raw series only: Prometheus would see this evaluation's value, vmalert would not), and
                   in kconmon-alerts only as the argument of a *_over_time range of at least two
                   kconmon-verdicts intervals, a subquery stepping at most one ([1m:30s] at 30s): vmalert
                   writes records back through remote write and sees them latencyOffset later. An offset
                   after the range must be a positive whole number of intervals, at most two buckets of
                   max(--resolution, interval), and then one interval of window is enough. A __name__
                   matcher or a quoted name that selects the record counts as a raw read.
                   One exception: a record the state budget approves as a self-reader (its measured
                   self_readers plus the --card's, spec 11 of 15.11) may read itself inside
                   kconmon-verdicts, under the range rule of kconmon-alerts. The approvals come from
                   --budget FILE, else $LINT_BUDGET, else state-budget.yaml beside this file, and the card
                   from --card, else $LINT_CARD (gate step 3 sets both for render-and-test.sh)

  group-record-read a record kconmon-records or kconmon-alerts writes (kconmon:cluster_down:bool, a record
                   of additionalRules) is read inside those two groups only as the argument of a
                   *_over_time range or subquery whose window is at least max(two intervals, --resolution
                   plus one), a subquery stepping at most one interval: the newest evaluation's value may
                   not be written yet (vmalert's write-back; either group may run first in the interval),
                   and deduplication to a resolution coarser than the interval keeps one sample per
                   resolution. Only node_episode_fall may shift its max_over_time subquery on node_down
                   by exactly one bucket (max of resolution and interval), keeping the full window.
                   A __name__ matcher or a quoted name that selects the record counts as a raw
                   read

When a group named kconmon-slow exists (3.0 renders only):
  slow-record      a kconmon-slow record is read outside that group only through the helper
                   last_over_time(<record>[W] [offset O]), W at least twice the kconmon-slow interval plus vmalert's
                   evaluation delay (--eval-delay, the chart's prometheusRule.evalDelay, 30s), so the
                   value survives between two slow evaluations however late vmalert queries; a
                   __name__ matcher or a quoted name that selects the record counts as a read

With --budget FILE (hack/rules-test/state-budget.yaml, Fable R3):
  state-budget     no more records, self-reading records or distinct windows than the budget, and no
                   alert deeper in records (deps.py) or longer in bytes than its budget line; a new alert
                   needs a line. The gate runs it on the alert-sim render (gen.py render), with --card
                   the task's card: the measured section plus that card's approved delta (cards:)
"""
import argparse
import os
import re
import sys
from collections import namedtuple

import yaml

LAYOUT_GROUP = "kconmon-verdicts"
LAYOUT_ALERTS = "kconmon-alerts"
RECORDS_GROUP = "kconmon-records"
SLOW_GROUP = "kconmon-slow"
SCOPES = ("cluster", "zones", "nodes", "node", "pair", "target", "agent", "self")
MAX_QUERY_LEN = 16384 - 512
DEFAULT_BUDGET = os.path.join(os.path.dirname(os.path.abspath(__file__)), "state-budget.yaml")
Finding = namedtuple("Finding", "check group rule message")

DURATION = re.compile(r"(\d+)(ms|s|m|h|d|w|y)")
UNITS = {"ms": 0.001, "s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800, "y": 31536000}


def parse_duration(s):
    s = str(s or "").strip()
    pos, total = 0, 0.0
    for match in DURATION.finditer(s):
        if match.start() != pos:
            break
        total += int(match.group(1)) * UNITS[match.group(2)]
        pos = match.end()
    if pos != len(s):
        raise ValueError(f"not a duration: {s!r}")
    return total


def load_groups(path):
    with open(path) as fh:
        docs = [d for d in yaml.safe_load_all(fh) if isinstance(d, dict)]
    groups = []
    for d in docs:
        if "groups" in d:
            groups += d["groups"] or []
        elif d.get("kind") in ("PrometheusRule", "VMRule"):
            groups += (d.get("spec") or {}).get("groups") or []
    return groups


def is_30_layout(groups):
    return any(g.get("name") == LAYOUT_GROUP for g in groups)


def code_only(expr):
    """expr with string literals' contents and # comments blanked, same length: label values and regexes
    may hold brackets, colons and words the checks look for."""
    out, i, n = list(expr), 0, len(expr)
    while i < n:
        c = expr[i]
        if c in "\"'`":
            j = i + 1
            while j < n and expr[j] != c:
                j += 2 if c != "`" and expr[j] == "\\" else 1
            for k in range(i + 1, min(j, n)):
                out[k] = " "
            i = j + 1
        elif c == "#":
            j = expr.find("\n", i)
            j = n if j < 0 else j
            for k in range(i, j):
                out[k] = " "
            i = j
        else:
            i += 1
    return "".join(out)


def subqueries_without_step(expr):
    """The [range:] brackets of expr."""
    return [m.group(0) for m in re.finditer(r"\[([^\]]*)\]", code_only(expr))
            if ":" in m.group(1) and not m.group(1).split(":", 1)[1].strip()]


def banned_functions(expr):
    return [m.group(1) for m in re.finditer(r"(?<![\w:.])(changes|resets)\s*\(", code_only(expr))]


def pair_fallback(expr):
    """Return the pair record on the right of an empty-key union.

    The fresh arm may itself be a compound expression. The fallback in
    the rendered rules is a selector or a per-series rollup, possibly
    parenthesized. Aggregation and the explicit unless guard are safe.
    """
    match = re.search(r"(?<![\w:])(?i:or\s+on)\s*\(\s*\)\s*"
                      r"(?:\(\s*|\w+_over_time\s*\(\s*)*(kconmon:pair_[\w:]+)", code_only(expr))
    return match.group(1) if match else None


def has_unless(expr):
    # PromQL keywords are case-insensitive, function names are not.
    return re.search(r"(?<![\w:])unless(?![\w:])", code_only(expr), re.IGNORECASE) is not None


STRING = re.compile(r"\"(?:[^\"\\]|\\.)*\"|'(?:[^'\\]|\\.)*'|`[^`]*`")


def unquote(lit):
    return lit[1:-1] if lit[0] == "`" else re.sub(r"\\(.)", r"\1", lit[1:-1])


def name_selectors(expr):
    """(how, op, value) of every selector that names its metric inside the braces: __name__="x",
    __name__=~"x" and Prometheus 3's quoted name {"x"}. Values come from the raw expr, positions from
    code_only, so look-alikes inside label values do not count."""
    code = code_only(expr)
    out = []
    for m in re.finditer(r"(?<![\w:])__name__\s*(=~|=)\s*(?=[\"'`])", code):
        lit = STRING.match(expr, m.end())
        if lit:
            out.append((f"__name__{m.group(1)}{lit.group(0)}", m.group(1), unquote(lit.group(0))))
    for span in re.finditer(r"\{[^}]*\}", code):
        for m in re.finditer(r"[{,]\s*(?=[\"'`])", span.group(0)):
            lit = STRING.match(expr, span.start() + m.end())
            if lit and re.match(r"\s*[,}]", expr[lit.end():]):
                out.append((f"the quoted name {lit.group(0)}", "=", unquote(lit.group(0))))
    return out


def selects(op, value, name):
    if op == "=":
        return value == name
    try:
        return re.fullmatch(value, name) is not None
    except re.error:
        return False


def slow_reads(expr, records, slow_interval, eval_delay):
    """Problems with each read of a kconmon-slow record in expr."""
    code = code_only(expr)
    problems = []
    for name in sorted(records):
        for m in re.finditer(rf"(?<![\w:]){re.escape(name)}(?![\w:])", code):
            helper = re.search(r"(?<![\w:])last_over_time\s*\(\s*$", code[:m.start()])
            arg = re.match(r"\s*(\{[^}]*\})?\s*\[([^\]:]*)\]\s*(?:offset\s+[0-9a-z]+\s*)?\)", code[m.end():])
            if not (helper and arg):
                problems.append(f"{name} read without the last_over_time({name}[W]) helper")
                continue
            try:
                window = parse_duration(arg.group(2))
            except ValueError:
                problems.append(f"{name}: window {arg.group(2).strip()!r} is not a plain duration")
                continue
            if slow_interval and window < 2 * slow_interval + eval_delay:
                problems.append(f"{name}: window {arg.group(2).strip()} is under twice the {SLOW_GROUP} "
                                f"interval ({slow_interval:g}s) plus the evaluation delay ({eval_delay:g}s)")
    for how, op, value in name_selectors(expr):
        for name in sorted(records):
            if selects(op, value, name):
                problems.append(f"{name} selected by {how}: read it by name through last_over_time({name}[W])")
    return problems


def verdict_reads(expr, records, interval, in_verdicts, resolution=0, own=None):
    """Problems with each read of a kconmon-verdicts record in expr. own: the record of the rule being
    read when the budget lets it read itself; inside kconmon-verdicts that one read is held to the
    range rule of kconmon-alerts, since vmalert sees its last value only after the write-back too."""
    code = code_only(expr)
    problems = []
    for name in sorted(records):
        for m in re.finditer(rf"(?<![\w:]){re.escape(name)}(?![\w:])", code):
            if in_verdicts and name != own:
                problems.append(f"{name} read inside {LAYOUT_GROUP}: verdicts come from raw series only")
                continue
            fn = re.search(r"(?<![\w:])\w+_over_time\s*\(\s*(?:[0-9.]+\s*,\s*)?$", code[:m.start()])
            # An offset after the range moves the whole read back by whole evaluations, as an edge test
            # does to compare distinct ones; past the newest evaluation one interval of window is enough.
            arg = re.match(r"\s*(\{[^}]*\})?\s*\[([^\]:]*)(:[^\]]*)?\]\s*(?:offset\s+(-?[0-9a-z]+)\s*)?\)",
                           code[m.end():])
            if not (fn and arg):
                problems.append(f"{name} read without a *_over_time({name}[W:step]) range")
                continue
            try:
                window = parse_duration(arg.group(2))
            except ValueError:
                problems.append(f"{name}: window {arg.group(2).strip()!r} is not a plain duration")
                continue
            offset = arg.group(4)
            if offset is not None:
                try:
                    off_s = parse_duration(offset)
                except ValueError:
                    off_s = -1
                bucket = max(interval, resolution)
                if not interval or off_s <= 0 or off_s % interval or off_s > 2 * bucket:
                    problems.append(f"{name}: offset {offset} is not a whole number of {LAYOUT_GROUP} "
                                    f"intervals ({interval:g}s) up to two buckets of max(resolution, "
                                    f"interval) ({2 * bucket:g}s)")
                    continue
            if interval and window < (interval if offset is not None else 2 * interval):
                problems.append(f"{name}: window {arg.group(2).strip()} is under "
                                f"{'one' if offset is not None else 'two'} {LAYOUT_GROUP} interval"
                                f"{'' if offset is not None else 's'} ({interval:g}s)")
            step = (arg.group(3) or ":")[1:].strip()
            try:
                step_s = parse_duration(step) if step else 0
            except ValueError:
                problems.append(f"{name}: step {step!r} is not a plain duration")
                continue
            if interval and step_s > interval:
                problems.append(f"{name}: step {step} is over one {LAYOUT_GROUP} interval ({interval:g}s)")
    for how, op, value in name_selectors(expr):
        for name in sorted(records):
            if selects(op, value, name):
                problems.append(f"{name} selected by {how}: read it by name through a *_over_time range")
    return problems


def group_reads(expr, records, interval, resolution=0, reader=None):
    """Problems with each read, inside kconmon-alerts or kconmon-records, of a record one of them writes."""
    code = code_only(expr)
    need = max(2 * interval, resolution + interval)
    problems = []
    for name in sorted(records):
        for m in re.finditer(rf"(?<![\w:]){re.escape(name)}(?![\w:])", code):
            fn = re.search(r"(?<![\w:])\w+_over_time\s*\(\s*$", code[:m.start()])
            arg = re.match(r"\s*(\{[^}]*\})?\s*\[([^\]:]*)(?::([^\]]*))?\]\s*(?:offset\s+([0-9a-z]+)\s*)?\)", code[m.end():])
            if not (fn and arg):
                problems.append(f"{name} read without a *_over_time({name}[W]) range or [W:step] subquery")
                continue
            try:
                window = parse_duration(arg.group(2))
                step = parse_duration(arg.group(3)) if arg.group(3) is not None else 0
            except ValueError:
                problems.append(f"{name}: [{arg.group(2)}:{arg.group(3)}] is not plain durations")
                continue
            if arg.group(4) is not None:
                bucket = max(interval, resolution)
                try:
                    offset = parse_duration(arg.group(4))
                except ValueError:
                    offset = None
                if not (reader == "kconmon:node_episode_fall:bool" and name == "kconmon:node_down:bool"
                        and fn.group().split("(")[0].strip() == "max_over_time" and not arg.group(1)
                        and interval > 0 and step == interval and offset == bucket):
                    problems.append(f"{name}: offset only allowed for node_episode_fall reading node_down "
                                    f"one bucket ({bucket:g}s) earlier at the evaluation step")
            if window < need:
                problems.append(f"{name}: window {arg.group(2).strip()} is under max(two intervals, resolution "
                                f"plus one) ({need:g}s)")
            if interval and step > interval:
                problems.append(f"{name}: step {arg.group(3).strip()} is over one {LAYOUT_ALERTS} interval "
                                f"({interval:g}s)")
    for how, op, value in name_selectors(expr):
        for name in sorted(records):
            if selects(op, value, name):
                problems.append(f"{name} selected by {how}: read it by name through a *_over_time range")
    return problems


def unrecorded_reads(expr, records):
    """The kconmon: records expr reads that no rule of the render records."""
    names = set(re.findall(r"(?<![\w:])kconmon:[\w:]+", code_only(expr)))
    for _, op, value in name_selectors(expr):
        # A regex pattern need not identify a particular record.
        if op in ("=", "=~") and re.fullmatch(r"kconmon:[\w:]+", value):
            names.add(value)
    return sorted(names - records)


# The chart builds template queries as literals or printf format strings.
QUERY = re.compile(r"\bquery\s+(?:\(\s*printf\s+)?(" + STRING.pattern + r")")


def lint_records(groups, required_alerts=()):
    """Check all readers against this render. Only callers with values know which alerts are required."""
    rules = [(g.get("name", "?"), r) for g in groups for r in g.get("rules") or []]
    records = {r["record"] for _, r in rules if "record" in r}
    alerts = {r["alert"] for _, r in rules if "alert" in r}
    found = [Finding("alert-rendered", LAYOUT_ALERTS, name, "enabled alert is absent")
             for name in sorted(set(required_alerts) - alerts)]
    for group, rule in rules:
        name = rule.get("alert") or rule.get("record") or "?"
        for rec in unrecorded_reads(str(rule.get("expr", "")), records):
            found.append(Finding("record-recorded", group, name,
                                 f"reads {rec}, which no rule of this render records"))
        for field, text in (rule.get("annotations") or {}).items():
            missing = set()
            for action in re.findall(r"{{(.*?)}}", str(text), re.S):
                for match in QUERY.finditer(action):
                    missing.update(unrecorded_reads(unquote(match[1]), records))
            for rec in sorted(missing):
                found.append(Finding("record-recorded", group, name,
                                     f"annotation {field} reads {rec}, which no rule of this render records"))
    return found


def lint_groups(groups, eval_delay=30, max_query_len=MAX_QUERY_LEN, resolution=0, self_ok=frozenset()):
    """Findings of every check but the budget. self_ok: the records that may read themselves inside
    kconmon-verdicts (approved_self_readers)."""
    found = lint_records(groups)
    layout_30 = is_30_layout(groups)
    slow = [g for g in groups if g.get("name") == SLOW_GROUP]
    slow_records = {r["record"] for g in slow for r in g.get("rules") or [] if "record" in r}
    slow_interval = max((parse_duration(g.get("interval")) for g in slow), default=0)
    verdicts = [g for g in groups if g.get("name") == LAYOUT_GROUP]
    verdict_records = {r["record"] for g in verdicts for r in g.get("rules") or [] if "record" in r}
    verdict_interval = max((parse_duration(g.get("interval")) for g in verdicts), default=0)
    alert_path = (LAYOUT_ALERTS, RECORDS_GROUP)
    alerting = [g for g in groups if g.get("name") in alert_path] if verdicts else []
    alert_records = {r["record"] for g in alerting for r in g.get("rules") or [] if "record" in r}
    alert_interval = max((parse_duration(g.get("interval")) for g in alerting), default=0)
    for g in groups:
        gname = g.get("name", "?")
        for r in g.get("rules") or []:
            name = r.get("alert") or r.get("record") or "?"
            expr = str(r.get("expr", ""))

            def add(check, message):
                found.append(Finding(check, gname, name, message))

            if len(expr.encode()) > max_query_len:
                add("query-length", f"expression is {len(expr.encode())} bytes, over {max_query_len}")
            for bracket in subqueries_without_step(expr):
                add("subquery-step", f"subquery {bracket} has no step")
            for fn in banned_functions(expr):
                add("changes-resets", f"{fn}() in the expression")
            pair = pair_fallback(expr)
            if pair:
                add("pair-fallback", f"or on () matches all {pair} series on one key; guard the fallback with unless")
            if gname != SLOW_GROUP:
                for problem in slow_reads(expr, slow_records, slow_interval, eval_delay):
                    add("slow-record", problem)
                own = r.get("record") if r.get("record") in self_ok else None
                for problem in verdict_reads(expr, verdict_records, verdict_interval, gname == LAYOUT_GROUP,
                                             resolution, own):
                    add("verdict-read", problem)
            if gname in alert_path and alert_records:
                for problem in group_reads(expr, alert_records - {r.get("record")}, alert_interval, resolution, r.get("record")):
                    add("group-record-read", problem)
            if "alert" not in r:
                continue
            if not str((r.get("annotations") or {}).get("runbook_url") or "").strip():
                add("runbook-url", "no runbook_url annotation")
            if r.get("keep_firing_for") and parse_duration(r["keep_firing_for"]):
                add("keep-firing-for", f"keep_firing_for {r['keep_firing_for']}"
                    + (" on an alert with unless" if has_unless(expr) else ""))
            if layout_30:
                scope = (r.get("labels") or {}).get("scope")
                if scope not in SCOPES:
                    add("scope", f"scope label {scope!r}, want one of {', '.join(SCOPES)}" if scope
                        else "no scope label")
    return found


def with_card(budget, card):
    """The budget a task of `card` is held to: the measured section plus the card's approved delta
    (state-budget.yaml `cards:`; its header comment is the format). Raises KeyError for a card the file
    does not list."""
    if card is None:
        return budget
    delta = (budget.get("cards") or {})[card] or {}
    out = {"records": budget.get("records", 0) + int(delta.get("records") or 0),
           "windows": budget.get("windows", 0) + int(delta.get("windows") or 0),
           "self_readers": sorted(set(budget.get("self_readers") or []) | set(delta.get("self_readers") or [])),
           "alerts": {k: dict(v) for k, v in (budget.get("alerts") or {}).items()}}
    for name, line in (delta.get("alerts") or {}).items():
        cur = out["alerts"].setdefault(name, {})
        for k in ("depth", "bytes"):
            if k in line:
                cur[k] = max(cur.get(k, 0), line[k])
    return out


def approved_self_readers(budget, card=None):
    """The records the budget lets read themselves: the measured self_readers plus card's (merged ones
    are measured, since --write-budget moves them there). KeyError for a card the budget does not list."""
    return frozenset(with_card(budget or {}, card).get("self_readers") or [])


def budget_findings(groups, budget, card=None):
    """The state budget (Fable R3): a render may not hold more records, self-reading records or distinct
    windows than the budget, nor an alert deeper in records or longer than its line. With a card, the
    budget is the measured section plus that card's approved delta, so a lane grows by its card and not
    more."""
    import deps  # noqa: PLC0415  (beside this file)
    rules = [deps.Rule(g.get("name"), i, r) for g in groups for i, r in enumerate(g.get("rules") or [])]
    got = deps.state(rules)
    found = []
    what = f" (measured + card {card})" if card else ""

    def add(rule, message):
        found.append(Finding("state-budget", "-", rule, message))

    try:
        budget = with_card(budget, card)
    except KeyError:
        add("-", f"no card {card!r} in the budget's cards: section")
        return found
    if got["records"] > budget.get("records", 0):
        add("-", f"{got['records']} records, budget {budget.get('records', 0)}{what}")
    new_self = sorted(set(got["self_readers"]) - set(budget.get("self_readers") or []))
    if new_self:
        add("-", f"self-reading records not in the budget{what}: {', '.join(new_self)}")
    if got["windows"] > budget.get("windows", 0):
        add("-", f"{got['windows']} distinct windows, budget {budget.get('windows', 0)}{what}")
    lines = budget.get("alerts") or {}
    for name, a in got["alerts"].items():
        line = lines.get(name)
        if line is None:
            add(name, f"no budget line{what} (depth {a['depth']}, {a['bytes']} B)")
            continue
        if a["depth"] > line.get("depth", 0):
            add(name, f"record depth {a['depth']}, budget {line.get('depth', 0)}{what}")
        if a["bytes"] > line.get("bytes", 0):
            add(name, f"{a['bytes']} B, budget {line.get('bytes', 0)} B{what}")
    return found


MEASURED_HEADER = ("# State budget of the rules (Fable R3), checked by lint.py --budget on the alert-sim render\n"
                   "# (gen.py render: every rule block on, resolution 15s).\n")


def write_budget(groups, path, card=None):
    """Rewrites the measured section of path with the render's numbers. The header comment and the
    `cards:` section stay as they are; with a card (after its task merged), that card's records and
    windows lose what the render grew by and its self-readers that are now measured go."""
    import deps  # noqa: PLC0415
    rules = [deps.Rule(g.get("name"), i, r) for g in groups for i, r in enumerate(g.get("rules") or [])]
    got = deps.state(rules)
    header, cards_text, old = MEASURED_HEADER, "", {}
    try:
        with open(path) as f:
            text = f.read()
        old = yaml.safe_load(text) or {}
        lines = text.splitlines(keepends=True)
        n = next((i for i, x in enumerate(lines) if not x.startswith("#")), len(lines))
        header = "".join(lines[:n]) or header
        at = next((i for i, x in enumerate(lines) if x.startswith("cards:")), None)
        if at is not None:
            start = at
            while start > n and lines[start - 1].startswith("#"):
                start -= 1
            cards_text = "".join(lines[start:])
    except FileNotFoundError:
        pass
    if card is not None:
        if card not in (old.get("cards") or {}):
            raise SystemExit(f"no card {card!r} in {path}")
        delta = old["cards"][card] or {}
        cards_text = spend(cards_text, card, {
            "records": max(0, int(delta.get("records") or 0) - max(0, got["records"] - old.get("records", 0))),
            "windows": max(0, int(delta.get("windows") or 0) - max(0, got["windows"] - old.get("windows", 0)))},
            [s for s in delta.get("self_readers") or [] if s in got["self_readers"]])
    with open(path, "w") as f:
        f.write(header)
        yaml.safe_dump(got, f, sort_keys=False)
        if cards_text:
            f.write("\n" + cards_text)


def spend(cards_text, card, counts, spent_self):
    """cards_text with card's records and windows set to counts and spent_self out of its self_readers,
    edited in place so the comments stay."""
    lines = cards_text.splitlines(keepends=True)
    i = next(i for i, x in enumerate(lines) if re.match(rf"  {re.escape(card)}:\s*(#.*)?$", x))
    j = next((k for k in range(i + 1, len(lines)) if re.match(r"  \S", lines[k])), len(lines))
    for k in range(i + 1, j):
        m = re.match(r"(    (records|windows): *)(\d+)(.*\n?)", lines[k])
        if m:
            lines[k] = f"{m.group(1)}{counts[m.group(2)]}{m.group(4)}"
        for s in spent_self:
            if re.match(rf"    - {re.escape(s)}\s*(#.*)?$", lines[k]):
                lines[k] = ""
            elif re.match(r"    self_readers: *\[", lines[k]):
                lines[k] = re.sub(rf"\s*{re.escape(s)},?", "", lines[k]).replace(", ]", "]")
    return "".join(lines)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--budget", metavar="FILE",
                    help="state budget (state-budget.yaml): records, self-readers, windows, per-alert depth and bytes")
    ap.add_argument("--write-budget", metavar="FILE",
                    help="write the first file's state numbers to FILE's measured section and exit (its header "
                         "and cards: stay; with --card, that card's delta loses what the render grew by)")
    ap.add_argument("--card", metavar="NAME",
                    help="the measured section plus this card's delta from the budget's cards: (with --budget), "
                         "and the card's self-readers for verdict-read; default $LINT_CARD")
    ap.add_argument("--eval-delay", default="30s", type=parse_duration,
                    help="vmalert's -rule.evalDelay the rules are rendered for (prometheusRule.evalDelay)")
    ap.add_argument("--resolution", default="0s", type=parse_duration,
                    help="prometheusRule.resolution of the render: a verdict read may look back at most two "
                         "buckets of max(resolution, kconmon-verdicts interval)")
    ap.add_argument("--max-query-len", default=MAX_QUERY_LEN, type=int,
                    help="longest rule expression accepted, in bytes")
    ap.add_argument("files", nargs="+", metavar="FILE")
    a = ap.parse_args(argv)
    if a.write_budget:
        write_budget(load_groups(a.files[0]), a.write_budget, a.card)
        print(f"budget written to {a.write_budget}")
        return 0
    budget = None
    if a.budget:
        with open(a.budget) as f:
            budget = yaml.safe_load(f) or {}
    card = a.card or os.environ.get("LINT_CARD") or None
    approvals, where = budget, a.budget
    if approvals is None:
        where = os.environ.get("LINT_BUDGET") or (DEFAULT_BUDGET if os.path.exists(DEFAULT_BUDGET) else None)
        approvals = {}
        if where:
            with open(where) as f:
                approvals = yaml.safe_load(f) or {}
    total, rules = 0, 0
    try:
        self_ok = approved_self_readers(approvals, card)
    except KeyError:
        self_ok = approved_self_readers(approvals)
        if budget is None:  # with --budget, budget_findings names the missing card
            print(f"{where or 'no budget'}: -/-: verdict-read: no card {card!r} in the budget's cards: section")
            total += 1
    for path in a.files:
        groups = load_groups(path)
        if not groups:
            print(f"{path}: no rule groups", file=sys.stderr)
            return 2
        rules += sum(len(g.get("rules") or []) for g in groups)
        found = lint_groups(groups, a.eval_delay, a.max_query_len, a.resolution, self_ok)
        if budget is not None:
            found += budget_findings(groups, budget, card)
        for f in found:
            print(f"{path}: {f.group}/{f.rule}: {f.check}: {f.message}")
            total += 1
    if total:
        print(f"lint: {total} findings")
        return 1
    print(f"lint: {rules} rules in {len(a.files)} files ok")
    return 0


if __name__ == "__main__":
    sys.exit(main())
