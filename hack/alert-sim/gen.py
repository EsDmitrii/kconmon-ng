"""Turns alert-sim scenarios into promtool and vmalert-tool rule tests, runs them and prints a table.

  gen.py render  --chart charts/kconmon-ng --out OUT/prometheusrule.yaml [--resolution 15s | --for SCENARIO]
  gen.py run     [--chart charts/kconmon-ng] [--rules OUT/prometheusrule.yaml] --out OUT [-j N]
                 [--engines prometheus,vmalert] [--rules-for 2.5.2=baseline/rules-2.5.2.yaml]
                 [-k SUBSTR] [--slow] [--shard K/N] [SCENARIO|DIR ...]
  gen.py observe --rules OUT/prometheusrule.yaml --out OUT [--engines prometheus,vmalert] SCENARIO
  gen.py trace   --rules OUT/prometheusrule.yaml --out OUT --expr EXPR [--engines ...] SCENARIO
  gen.py emit    --rules OUT/prometheusrule.yaml --out OUT SCENARIO ...

With --chart, every 3.0 scenario runs against a render of its own resolution (max(scrape, dedup)),
evaluation interval and checker set; --rules is the file for the scenarios no render covers.

A scenario's expectations become alert_rule_test entries at every evaluation in its assert range:
each expected window [from, to] must be firing from from+1 eval to to-1 eval and silent before
from-1 eval and after to+1 eval; evaluations in between are not asserted for that alert name. Every
other alert of the rule file is asserted silent. promtool compares annotations in full, so the
rule copy each test reads keeps only the annotation keys the scenario asserts; vmalert-tool also
drops the ones that print $value (MetricsQL rate does not extrapolate, the numbers differ).
expect_records become expression tests on the recorded series at every evaluation, with the same
boundary tolerance, plus for each :bool record the complete set of its series at 1.
"""
from __future__ import annotations

import argparse
import concurrent.futures
import copy
import itertools
import hashlib
import json
import math
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from collections import defaultdict

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import sim  # noqa: E402
from sharding import profiles, shard  # noqa: E402

ENGINES = ("prometheus", "vmalert")
ENTRY_KEYS = {"alert", "labels", "from", "to", "annotations", "engine", "row", "direction",
              "summary_steps", "locus_steps", "nodes_steps", "strict_bounds"}
RECORD_KEYS = {"record", "labels", "value", "else", "from", "to", "max_over", "engine", "row"}
HANDOVER_KEYS = {"from", "to", "labels", "from_labels", "to_labels", "max_gap", "max_overlap", "after"}
ORACLES = ("tolerance", "episodes")
SENTINEL = "alert_sim_sentinel"
README = os.path.join(HERE, "README.md")
# Scenarios of a frozen model run against the rules that model was calibrated on, not the live chart.
BASELINE_RULES = {"2.5.2": os.path.join(HERE, "baseline", "rules-2.5.2.yaml")}
ENGINE_SERIES = {"ALERTS", "ALERTS_FOR_STATE"}
# Model 3.0 pages these once per unordered pair (card pair-identity, spec 11 of 14.11): the labels in byte
# order, the direction at the start of the summary. An entry's labels still name the broken directions.
PAIR_CANON = {"PairNetworkDown": "node", "TCPChecksFailing": "node", "UDPLossHigh": "node",
              "PathMTUBlackHole": "node", "ZonePathMTUBlackHole": "zone"}
# A scenario's console rules (its `console` key) run as the console's own group, as its bundle does in a
# cluster. The template expressions are internal/console/alerting's renders, which its Go test pins.
CONSOLE_GROUP = "console"
CONSOLE_TEMPLATES = os.path.join(HERE, "testdata", "console")
_KEYWORDS = {"and", "or", "unless", "by", "without", "on", "ignoring", "group_left", "group_right", "offset",
             "bool", "inf", "nan", "start", "end", "atan2"}
_AGGREGATIONS = {"sum", "min", "max", "avg", "group", "stddev", "stdvar", "count", "count_values", "bottomk",
                 "topk", "quantile", "limitk", "limit_ratio"}


# ---------------------------------------------------------------------------------------------
# Rules
# ---------------------------------------------------------------------------------------------

def _prints_value(text):
    return "$value" in str(text) or ".Value" in str(text)


SLOW_GROUP = "kconmon-slow"


class RuleSet:
    def __init__(self, doc, path=None):
        if isinstance(doc, dict) and doc.get("kind") == "PrometheusRule":
            doc = {"groups": doc["spec"]["groups"]}
        self.doc = doc or {"groups": []}
        self.path = path
        self.alerts = []
        self.labels = {}
        self.annotations = {}
        for g in self.doc.get("groups") or []:
            for r in g.get("rules") or []:
                name = r.get("alert")
                if not name or name in self.labels:
                    continue
                self.alerts.append(name)
                self.labels[name] = {k: str(v) for k, v in (r.get("labels") or {}).items() if "{{" not in str(v)}
                self.annotations[name] = {k: str(v) for k, v in (r.get("annotations") or {}).items()}

    def metric_reads(self, groups=None):
        """Metric names the rule expressions select, without the names the rule file records and
        the series the engine writes itself (ALERTS); groups: only the reads of these group names."""
        reads, recorded = set(), set()
        for g in self.doc.get("groups") or []:
            for r in g.get("rules") or []:
                if r.get("record"):
                    recorded.add(r["record"])
                if groups is not None and g.get("name") not in groups:
                    continue
                expr = re.sub(r'"(?:[^"\\]|\\.)*"|\'(?:[^\'\\]|\\.)*\'|`[^`]*`', " ", str(r.get("expr", "")))
                expr = re.sub(r"\{[^}]*\}", " ", expr)
                expr = re.sub(r"\[[^\]]*\]", " ", expr)
                expr = re.sub(r"\b(by|without|on|ignoring|group_left|group_right)\s*\([^)]*\)", " ", expr)
                for m in re.finditer(r"[A-Za-z_:][A-Za-z0-9_:]*", expr):
                    word, before, after = m.group(0), expr[:m.start()], expr[m.end():]
                    if before[-1:].isdigit() or before[-1:] == "." or re.match(r"\s*\(", after):
                        continue
                    if word.lower() in _KEYWORDS or word.lower() in _AGGREGATIONS:
                        continue
                    reads.add(word)
        return reads - recorded - ENGINE_SERIES

    def metric_names(self):
        """Every identifier the rule expressions mention, or None when a selector could match a
        series without naming it (then nothing may be dropped from the input)."""
        names = set()
        for g in self.doc.get("groups") or []:
            for r in g.get("rules") or []:
                expr = str(r.get("expr", ""))
                if "__name__" in expr or re.search(r"(^|[^a-zA-Z0-9_:])\{", expr):
                    return None
                names |= set(re.findall(r"[a-zA-Z_:][a-zA-Z0-9_:]*", expr))
                # Annotation templates query series of their own (the locus reads the gateway's info series).
                for text in (r.get("annotations") or {}).values():
                    names |= set(re.findall(r"[a-zA-Z_:][a-zA-Z0-9_:]*", str(text)))
        return names

    @classmethod
    def load(cls, path):
        with open(path) as f:
            docs = [d for d in yaml.safe_load_all(f) if d]
        if len(docs) != 1:
            raise ValueError(f"{path}: expected one YAML document, got {len(docs)}")
        return cls(docs[0], path)

    def write(self, path, keep, drop_value, record_dedup=None, slow_lag=0, phase=0, holes=(), order_phase=None,
              held=None):
        """The rules copy a test runs against: alert annotations not asserted dropped (and the ones that
        print $value too, for vmalert). record_dedup=(D, E): VictoriaMetrics' -dedup.minScrapeInterval D
        applied to the recorded series as well; with records written every E seconds a sample survives
        only where it is the newest of its (kD-D, kD] interval, which the copy keeps by writing no other.
        slow_lag: kconmon-slow records read their inputs that many seconds late, the cadence and delay of
        a real slow group that the test engines, evaluating every group every E, do not have.
        phase: how many seconds into its interval each group evaluates (Prometheus, see phase_shift), one
        number or {group: seconds, "default": seconds}.
        holes: groups with a rule_hole (rule_hole_marker reads 1 stall, 2 restart, 0 outside the hole).
        held: {reader group: writer groups} whose records the reader does not bridge (held_readers).
        order_phase: vmalert's group phases; the copy lists the groups in that order (stable), which is the
        order vmalert-tool evaluates them in at one timestamp."""
        doc = copy.deepcopy(self.doc)
        if order_phase:
            gs = doc.get("groups") or []
            doc["groups"] = [g for _, g in sorted(enumerate(gs), key=lambda x: (
                group_phase(order_phase, x[1].get("name")), x[0]))]
        writer = {r["record"]: g.get("name") for g in doc.get("groups") or [] for r in g.get("rules") or []
                  if "record" in r}
        holed = {rec: w for rec, w in writer.items() if w in holes}
        for g in doc.get("groups") or []:
            gp = group_phase(phase, g.get("name"))
            later = {n for n, w in writer.items() if group_phase(phase, w) > gp}
            in_hole = g.get("name") in holes
            for r in g.get("rules") or []:
                if gp or later:
                    r["expr"] = phase_shift(str(r["expr"]), gp, later, phase_step(g))
                if "record" in r and slow_lag and g.get("name") == SLOW_GROUP:
                    step = sim.fmt(record_dedup[1] if record_dedup else 30)
                    r["expr"] = f"last_over_time(({r['expr']})[{step}:{step}] offset {sim.fmt(slow_lag)})"
                if "record" in r and record_dedup:
                    d, e = record_dedup
                    r["expr"] = (f"({r['expr']})\nand on () (ceil(vector(time() + {e}) / {d}) > "
                                 f"ceil(vector(time()) / {d}))")
                bridge = {rec: w for rec, w in holed.items()
                          if w != g.get("name") and w not in (held or {}).get(g.get("name"), ())}
                if bridge:
                    r["expr"] = hole_bridge(str(r["expr"]), bridge)
                if in_hole:
                    mark = rule_hole_marker(g.get("name"))
                    if "record" in r:
                        r["expr"] = f"({r['expr']})\nunless on () ({mark} > 0)"
                    else:
                        # stall: the alert keeps its instances, so `for` runs on and nothing resolves until
                        # the group evaluates again; restart: they go, and `for` starts over after the hole.
                        # records: the group's records evaluate empty and its alerts go on (a record whose
                        # query fails, vmalert without -remoteWrite.url).
                        r["expr"] = (f"({r['expr']})\nunless on () ({mark} > 0 < 3)\nor (max without (alertgroup) "
                                     f"(ALERTS_FOR_STATE{{alertname={json.dumps(r['alert'])}}}) "
                                     f"and on () ({mark} == 1))")
                if "alert" not in r:
                    continue
                ks = keep.get(r["alert"], set())
                ann = {k: v for k, v in (r.get("annotations") or {}).items()
                       if k in ks and not (drop_value and _prints_value(v))}
                if ann:
                    r["annotations"] = ann
                else:
                    r.pop("annotations", None)
        with open(path, "w") as f:
            yaml.safe_dump(doc, f, sort_keys=False)


def phase_step(group):
    try:
        return sim.dur(group.get("interval") or "30s")
    except ValueError:
        return 30


def group_phase(phase, name):
    if isinstance(phase, dict):
        return phase.get(name, phase.get("default", 0))
    return phase or 0


_PQ_TOKEN = re.compile(r'''
    (?P<ws>\s+)
  | (?P<str>"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|`[^`]*`)
  | (?P<brace>\{(?:[^}"']|"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')*\})
  | (?P<bracket>\[[^\]]*\])
  | (?P<dur>(?:[0-9]+(?:ms|s|m|h|d|w|y))+(?![A-Za-z0-9_:]))
  | (?P<num>(?:[0-9]*\.)?[0-9]+(?:[eE][+-]?[0-9]+)?)
  | (?P<ident>[A-Za-z_:][A-Za-z0-9_:]*)
  | (?P<punct>[(),])
  | (?P<op>==|!=|>=|<=|=~|!~|[-+*/%^<>=@])
''', re.X)
_LABEL_LISTS = {"by", "without", "on", "ignoring", "group_left", "group_right"}


def _pq_tokens(expr):
    out, i = [], 0
    while i < len(expr):
        m = _PQ_TOKEN.match(expr, i)
        if not m:
            raise ValueError(f"cannot tokenize PromQL at {expr[i:i + 40]!r}")
        out.append([m.lastgroup, m.group(0)])
        i = m.end()
    return out


def phase_shift(expr, phase, later=(), step=30):
    """expr as a Prometheus group that evaluates `phase` seconds into its interval sees it, for an engine
    whose evaluations sit on whole multiples of the interval (promtool). Prometheus aligns subquery steps
    to multiples of the step since the epoch, so at an evaluation T = kE + phase a subquery's newest point
    is kE = T - phase: inside a subquery raw series are read phase seconds back, and a record stamped at
    this evaluation (or at any later point than kE) is not visible, only the one before. Every vector and
    range selector inside a subquery gets `offset phase` (added to an offset it has), which moves the
    points' view back while the points stay aligned; selectors outside subqueries read at T as before.
    time() inside a subquery is not moved: no rule reads it there.
    later: records of groups that evaluate after this one in the interval. The test engine stamps them at
    the evaluation time, so a range outside a subquery would hold one sample fewer of them at its old end
    than Prometheus, where they carry the later phase: those ranges get one step more."""
    if not phase and not later:
        return expr
    toks = _pq_tokens(expr)
    sig = [i for i, t in enumerate(toks) if t[0] != "ws"]
    pos = {i: j for j, i in enumerate(sig)}

    def prev_sig(i):
        j = pos[i]
        return sig[j - 1] if j else None

    def next_sig(i):
        j = pos[i]
        return sig[j + 1] if j + 1 < len(sig) else None

    match, stack = {}, []
    for i in sig:
        if toks[i][1] == "(":
            stack.append(i)
        elif toks[i][1] == ")":
            o = stack.pop()
            match[i], match[o] = o, i
    labels = set()
    for i in sig:
        if toks[i][0] == "ident" and toks[i][1] in _LABEL_LISTS:
            o = next_sig(i)
            if o is not None and toks[o][1] == "(":
                labels.update(range(o, match[o] + 1))
    inside = set()
    for i in sig:
        if toks[i][0] != "bracket" or ":" not in toks[i][1]:
            continue
        p = prev_sig(i)
        if toks[p][1] == ")":
            start = match[p]
            q = prev_sig(start)
            if q is not None and toks[q][0] == "ident" and toks[q][1] not in _KEYWORDS:
                start = q
        elif toks[p][0] == "brace":
            q = prev_sig(p)
            start = q if q is not None and toks[q][0] == "ident" else p
        else:
            start = p
        inside.update(range(start, i))
    edits = {}
    for i in sig:
        kind, text = toks[i]
        if later and i not in inside and i not in labels and kind == "ident" and text in later:
            nx = next_sig(i)
            if nx is not None and toks[nx][0] == "brace":
                nx = next_sig(nx)
            if nx is not None and toks[nx][0] == "bracket" and ":" not in toks[nx][1]:
                toks[nx][1] = f"[{sim.fmt(sim.dur(toks[nx][1][1:-1]) + step)}]"
            continue
        if not phase or i not in inside or i in labels or kind not in ("ident", "brace"):
            continue
        if kind == "ident":
            nx = next_sig(i)
            if text in _KEYWORDS or text in _AGGREGATIONS or (nx is not None and toks[nx][1] == "("):
                continue
            p = prev_sig(i)
            if p is not None and toks[p][1] == "offset":
                continue
        else:
            p = prev_sig(i)
            if p is not None and toks[p][0] == "ident" and p in inside and p not in labels:
                continue
        end = i
        nx = next_sig(end)
        if kind == "ident" and nx is not None and toks[nx][0] == "brace":
            end, nx = nx, next_sig(nx)
        subq = False
        if nx is not None and toks[nx][0] == "bracket":
            if ":" in toks[nx][1]:
                subq = True
            else:
                end, nx = nx, next_sig(nx)
        if nx is not None and toks[nx][1] == "offset":
            d = next_sig(nx)
            toks[d][1] = sim.fmt(sim.dur(toks[d][1]) + phase)
            continue
        edits[i] = ("(" if subq else "", "")
        edits[end] = (edits[i][0] if end == i else "", f" offset {sim.fmt(phase)}" + (")" if subq else ""))
    out = []
    for i, (kind, text) in enumerate(toks):
        pre, post = edits.get(i, ("", ""))
        out.append(pre + text + post)
    return "".join(out)


RULE_HOLE = "ah_"
# How long an instant selector looks back for a sample in both engines' defaults (Prometheus'
# lookback-delta; vmalert's queries read the raw TSDB with the same window here).
LOOKBACK = "5m"


def rule_hole_marker(group):
    # A label-free short name per group: every bridged read repeats it, and the hole copy of the longest
    # rules must stay under vmselect's 16384-byte query limit (D2).
    return RULE_HOLE + hashlib.md5(str(group).encode()).hexdigest()[:4]


def rule_holes(world, ruleset):
    """{group: f(t) -> 0 | 1 stall | 2 restart | 3 records} for every rule group a rule_hole names (all: each)."""
    names = [g.get("name") for g in ruleset.doc.get("groups") or [] if g.get("name")]
    spans = defaultdict(list)
    for groups, mode, a, b in world.tl.rule_holes:
        for g in names if groups == "all" else groups:
            if g not in names:
                raise sim.SpecError(f"rule_hole: no rule group {g!r} (groups: {names})")
            spans[g].append((a, b, {"stall": 1, "restart": 2, "records": 3}[mode]))
    return {g: (lambda t, s=s: max([v for a, b, v in s if a <= t < b], default=0)) for g, s in spans.items()}


def held_readers(holes, times):
    """{reader group: writer groups} where the reader stalls or restarts at every time the writer's hole
    lasts: its own hole replaces its result then, so a bridged read of the writer's records never counts
    and only lengthens the copy (vmselect refuses a query over 16384 bytes; with kconmon-records split
    out of kconmon-alerts, NodesUnreachable's 60s copy bridged every record it reads)."""
    out = {}
    for r, fr in holes.items():
        for w, fw in holes.items():
            if w != r and all(fr(t) in (1, 2) for t in times if fw(t)):
                out.setdefault(r, set()).add(w)
    return out


def hole_bridge(expr, records):
    """expr as a rule outside a rule hole reads the records of the groups in it ({record: group}). A
    group that does not evaluate writes nothing, and an instant selector still finds its last sample
    for LOOKBACK; the copy, whose holed records evaluate empty, writes staleness markers instead. So
    every instant selector of such a record also takes its newest sample over LOOKBACK while the
    writer's hole lasts. Range selectors read the gap as it is."""
    toks = _pq_tokens(expr)
    sig = [i for i, t in enumerate(toks) if t[0] != "ws"]
    pos = {i: j for j, i in enumerate(sig)}

    def nxt(i):
        j = pos[i] + 1
        return sig[j] if j < len(sig) else None

    def prv(i):
        j = pos[i] - 1
        return sig[j] if j >= 0 else None

    labels = set()
    for i in sig:
        if toks[i][0] == "ident" and toks[i][1] in _LABEL_LISTS:
            o = nxt(i)
            if o is not None and toks[o][1] == "(":
                depth, k = 0, o
                while k is not None:
                    labels.add(k)
                    depth += {"(": 1, ")": -1}.get(toks[k][1], 0)
                    if depth == 0:
                        break
                    k = nxt(k)
    edits = {}
    for i in sig:
        kind, text = toks[i]
        if kind != "ident" or text not in records or i in labels:
            continue
        p = prv(i)
        if p is not None and toks[p][1] == "offset":
            continue
        end = i
        n = nxt(end)
        if n is not None and toks[n][0] == "brace":
            end, n = n, nxt(n)
        if n is not None and toks[n][1] == "(":
            continue
        if n is not None and toks[n][0] == "bracket" and ":" not in toks[n][1]:
            continue
        base = "".join(toks[k][1] for k in range(i, end + 1))
        off = ""
        if n is not None and toks[n][1] == "offset":
            d = nxt(n)
            off, end = f" offset {toks[d][1]}", d
        edits[i] = ("(", "")
        # Compact: a bridge per instant read of a holed record lengthens the copy, and vmalert-tool's
        # vmselect refuses a query over 16384 bytes (D2: NodesUnreachable at 60s).
        bridged = f" or(last_over_time({base}[{LOOKBACK}]{off})and on()({rule_hole_marker(records[text])}>0)))"
        edits[end] = (edits[i][0] if end == i else "", bridged)
    out = []
    for i, (kind, text) in enumerate(toks):
        pre, post = edits.get(i, ("", ""))
        out.append(pre + text + post)
    return "".join(out)


def render_rules(chart, out, resolution="15s", evaluation=None, extra=(), console=()):
    """helm template --show-only the PrometheusRule with prometheusRule.enabled and every rule block on.
    The rule windows follow prometheusRule.resolution: a render serves the scenarios of that scrape
    (and dedup) interval. extra: more --set assignments (the scenario's checkers and metrics detail).
    console: (alert, template, for) rules added as the console's group."""
    with open(os.path.join(chart, "values.yaml")) as f:
        values = yaml.safe_load(f)
    sets = render_sets(values, resolution, evaluation, extra)
    cmd = ["helm", "template", "kconmon-ng", chart, "--show-only",
           "templates/observability/prometheusrule.yaml"]
    for s in sets:
        cmd += ["--set", s]
    p = subprocess.run(cmd, capture_output=True, text=True)
    if p.returncode != 0:
        raise RuntimeError(f"helm template failed:\n{p.stderr}")
    text = p.stdout
    if console:
        text = with_console_group(text, console)
    os.makedirs(os.path.dirname(os.path.abspath(out)), exist_ok=True)
    with open(out, "w") as f:
        f.write(text)
    return out


def console_expr(template):
    path = os.path.join(CONSOLE_TEMPLATES, template + ".promql")
    if not os.path.exists(path):
        raise sim.SpecError(f"console template {template!r}: no {os.path.relpath(path, HERE)}")
    with open(path) as f:
        return f.read().strip()


def with_console_group(text, console):
    """The rendered PrometheusRule with the console rules as one more group. It runs at the chart's
    evaluation interval, after the chart's groups, so it reads the records of the same evaluation."""
    doc = yaml.safe_load(text)
    groups = doc["spec"]["groups"]
    interval = next((g["interval"] for g in groups if g.get("name") == "kconmon-alerts"), None)
    rules = [{"alert": a, "expr": console_expr(t), "for": f} for a, t, f in console]
    groups.append({"name": CONSOLE_GROUP, **({"interval": interval} if interval else {}), "rules": rules})
    return yaml.safe_dump(doc, sort_keys=False, width=1 << 20)


def render_sets(values, resolution, evaluation, extra):
    """The --set assignments of a render: every rule block on, except the ones extra turns off, and
    extra last so a scenario's own values win."""
    sets = ["prometheusRule.enabled=true", f"prometheusRule.resolution={resolution}"]
    if evaluation:
        sets.append(f"prometheusRule.evaluationInterval={evaluation}")
    for k, v in (values.get("prometheusRule") or {}).items():
        if isinstance(v, dict) and "enabled" in v and f"prometheusRule.{k}.enabled=false" not in extra:
            sets.append(f"prometheusRule.{k}.enabled=true")
    return sets + list(extra)


def render_settings(sc):
    """(resolution, evaluation interval, extra --set assignments) of the render a 3.0 scenario runs
    against: the resolution is max(scrape, dedup), as prometheusRule.resolution asks; disabled
    checkers, the metrics detail mode and hostNetwork agents reach the chart as the same values an
    operator would set, then the scenario's own values."""
    c = sc.cluster
    extra = [f"config.checkers.{k}.enabled=false" for k in sim.CHECKERS + sim.LOCAL_CHECKERS if not c.checkers[k]]
    if c.detail != "full":
        extra.append(f"agent.metrics.detail={c.detail}")
    if c.host_network:
        extra.append("agent.hostNetwork=true")
    extra += sc.values
    return sim.fmt(max(c.scrape, c.dedup)), sim.fmt(c.eval), tuple(extra)


def render_for(chart, outdir, settings, cache, console=()):
    """The rule file for one render_settings tuple and console rule set, rendered once per run into
    outdir."""
    key = (settings, tuple(console))
    if key not in cache:
        res, ev, extra = settings
        tag = "".join("-" + re.sub(r"[^a-z0-9]+", "-", x.lower()).strip("-") for x in extra)
        tag += "".join(f"-console-{a.lower()}-{t}-{f}" for a, t, f in console)
        name = f"prometheusrule-r{res}-e{ev}{tag}.yaml"
        if len(os.fsencode(name)) > 255:
            # Hash the unmodified settings. Slug conversion loses case and punctuation.
            digest = hashlib.sha256(json.dumps(key, separators=(",", ":")).encode()).hexdigest()
            name = f"prometheusrule-r{res}-e{ev}-{digest}.yaml"
        cache[key] = render_rules(chart, os.path.join(outdir, name), res, ev, extra, console)
    return cache[key]


def not_modelled_allow_list(path=README):
    """Families a rule may read although the model never emits them: the list between the
    not-modelled markers in README.md, one line per family: a dash, the name in backticks, a reason."""
    with open(path) as f:
        text = f.read()
    m = re.search(r"<!-- not-modelled:begin -->(.*?)<!-- not-modelled:end -->", text, re.S)
    if not m:
        raise RuntimeError(f"{path}: the not-modelled allow-list markers are missing")
    return set(re.findall(r"^- `([A-Za-z_:][A-Za-z0-9_:]*)`", m.group(1), re.M))


def unmodelled(ruleset, model, allow=None):
    """Families the rules read that the model cannot emit: a test on them would pass on silence."""
    allow = not_modelled_allow_list() if allow is None else allow
    missing = ruleset.metric_reads() - sim.families(model) - allow
    # A console template reads the chart's records where the chart writes them and works without them
    # elsewhere, so a record no rule of this render writes is what such a scenario tests, not a gap.
    others = {g.get("name") for g in ruleset.doc.get("groups") or []} - {CONSOLE_GROUP}
    console_only = ruleset.metric_reads({CONSOLE_GROUP}) - ruleset.metric_reads(others)
    return sorted(m for m in missing if not (m in console_only and m.startswith("kconmon:")))


# ---------------------------------------------------------------------------------------------
# Expectations
# ---------------------------------------------------------------------------------------------

class Expect:
    """One expected firing window. frm/to are absolute seconds; frm_hi/to_hi widen a boundary into
    a range (spec timings such as "in 2-4 minutes"); to None means still firing at the end. dirs: the
    directions as written ((source, destination)) a pair alert's series folds; direction: the expected
    start of its summary, [text] or [text, [lo, hi], text, ...] (absolute seconds)."""
    __slots__ = ("alert", "labels", "frm", "to", "annotations", "frm_hi", "to_hi", "dirs", "direction",
                 "parts", "annotation_steps", "strict_bounds")

    def __init__(self, alert, labels, frm, to, annotations=None, frm_hi=None, to_hi=None):
        self.alert, self.labels, self.frm, self.to = alert, dict(labels), frm, to
        self.annotations = dict(annotations or {})
        self.frm_hi = frm if frm_hi is None else frm_hi
        self.to_hi = to if to_hi is None else to_hi
        self.dirs = set()
        self.direction = None
        self.parts = []
        self.annotation_steps = {}
        self.strict_bounds = False

    def annotations_at(self, t):
        if not self.annotation_steps:
            return self.annotations
        result = dict(self.annotations)
        for key, steps in self.annotation_steps.items():
            for start, text in reversed(steps):
                if t >= start:
                    result[key] = text
                    break
        return result

    @property
    def key(self):
        return tuple(sorted(self.labels.items()))

    def __repr__(self):
        return f"Expect({self.alert}, {self.labels}, {self.frm}, {self.to})"


def expand_labels(labels, cluster):
    keys = list(labels)
    lists = [[str(x) for x in v] if isinstance(v, list) else [str(v)] for v in labels.values()]
    for combo in itertools.product(*lists):
        d = dict(zip(keys, combo))
        if "source_node" in d and d.get("source_node") == d.get("destination_node"):
            continue
        for k in list(d):
            if d[k] == "auto" and k.endswith("zone"):
                node = d.get(k[:-4] + "node") if k != "zone" else d.get("node")
                z = cluster.zone.get(node, "") if node else ""
                if z:
                    d[k] = z
                else:
                    del d[k]
        yield d


def _annotation_steps(sc, entry, where, key, alerts):
    """Validate once per entry, including entries whose labels expand to no series."""
    if key + "_steps" not in entry:
        return []
    annotations = entry.get("annotations")
    initial = annotations.get(key) if isinstance(annotations, dict) else None
    if entry["alert"] not in alerts or not isinstance(initial, str) or not initial.strip():
        raise sim.SpecError(f"{where}: requires {' or '.join(alerts)} and initial annotations.{key} text")
    steps = entry[key + "_steps"]
    if not isinstance(steps, list) or not steps:
        raise sim.SpecError(f"{where}: expected a nonempty list of [time, text] pairs")
    result = []
    for i, step in enumerate(steps):
        if not isinstance(step, list) or len(step) != 2:
            raise sim.SpecError(f"{where}[{i}]: expected [time, text]")
        when, text = step
        try:
            start = sc.t0 + sim.dur(when)
        except (ValueError, OverflowError):
            raise sim.SpecError(f"{where}[{i}]: invalid time {when!r}") from None
        if result and start <= result[-1][0]:
            raise sim.SpecError(f"{where}[{i}]: times must increase strictly")
        # The last node can recover before the group's hold expires.
        # An explicit empty list must still match a present annotation.
        if key == "nodes" and text == "" and i == len(steps) - 1:
            result.append((start, text))
            continue
        if not isinstance(text, str) or not text.strip():
            raise sim.SpecError(f"{where}[{i}]: expected nonempty {key} text")
        result.append((start, text))
    return result


def expectations(sc, ruleset, engine):
    out = []
    for i, ent in enumerate(sc.expect):
        sim._check_keys(ent, ENTRY_KEYS, f"{sc.name}: expect[{i}]")
        if not isinstance(ent.get("strict_bounds", False), bool):
            raise sim.SpecError(f"{sc.name}: expect[{i}].strict_bounds must be a boolean")
        if "alert" not in ent or "from" not in ent:
            raise sim.SpecError(f"{sc.name}: expect[{i}] needs alert and from")
        if ent.get("engine") not in (None, *ENGINES):
            raise sim.SpecError(f"{sc.name}: expect[{i}]: engine {ent['engine']!r}")
        steps = {key: _annotation_steps(sc, ent, f"{sc.name}: expect[{i}].{key}_steps", key, owner)
                 for key, owner in (("summary", ("NodePathMTUBlackHole", "ZonePartition")),
                                    ("locus", ("NodeNetworkDegraded",)),
                                    ("nodes", ("ClusterNetworkDown",)))
                 if key + "_steps" in ent}
        if ent.get("engine") not in (None, engine):
            continue
        alert = str(ent["alert"])
        frm, frm_hi = _bounds(sc, ent["from"], f"{sc.name}: expect[{i}].from")
        to, to_hi = (None, None) if ent.get("to", "end") == "end" else _bounds(sc, ent["to"], f"{sc.name}: expect[{i}].to")
        if to is not None and to < frm_hi:
            raise sim.SpecError(f"{sc.name}: expect[{i}]: to before from")
        ann = {str(k): str(v) for k, v in (ent.get("annotations") or {}).items()}
        if engine == "vmalert":
            tmpl = ruleset.annotations.get(alert, {})
            ann = {k: v for k, v in ann.items() if not _prints_value(tmpl.get(k, ""))}
        direction = _direction(sc, ent.get("direction"), f"{sc.name}: expect[{i}].direction")
        if direction and (sc.model != "3.0" or alert not in PAIR_CANON):
            raise sim.SpecError(f"{sc.name}: expect[{i}]: direction is for the model 3.0 pair alerts")
        for combo in expand_labels(ent.get("labels") or {}, sc.cluster):
            e = Expect(alert, {**ruleset.labels.get(alert, {}), **combo}, frm, to, ann, frm_hi, to_hi)
            e.annotation_steps = {k: v for k, v in steps.items() if k in ann}
            e.strict_bounds = ent.get("strict_bounds", False)
            e.direction = direction
            out.append((i, e))
    if sc.model != "3.0":
        return [e for _, e in out]
    return canon_merge(sc, out)


def _direction(sc, v, where):
    """An entry's direction: key, [text, [lo, hi], text, ...]: the summary starts with the first text, then
    with the next one from inside the range on."""
    if v is None:
        return None
    v = [v] if isinstance(v, str) else v
    if not isinstance(v, list) or len(v) % 2 == 0 or not all(isinstance(x, str) for x in v[::2]):
        raise sim.SpecError(f"{where}: a text, or [text, [earliest, latest], text, ...]")
    return [x if j % 2 == 0 else _bounds(sc, x, where) for j, x in enumerate(v)]


def canon_labels(alert, labels, cluster):
    """(labels, (source, destination) as written or None): a model 3.0 pair alert's series in canonical
    order, the name that sorts first in byte order (Python compares str by code point, UTF-8 byte order)
    as source, its zone label with it. A source whose agent exports no pair_order (cluster.no_pair_order,
    an agent older than 3.0) keeps its direction, as the rules do."""
    kind = PAIR_CANON.get(alert)
    if not kind:
        return labels, None
    s, d = f"source_{kind}", f"destination_{kind}"
    if s not in labels or d not in labels:
        return labels, None
    a, b = labels[s], labels[d]
    out = dict(labels)
    if a > b and not (kind == "node" and a in cluster.no_pair_order):
        out[s], out[d] = b, a
        if kind == "node":
            sz, dz = labels.get("source_zone"), labels.get("destination_zone")
            out.pop("source_zone", None)
            out.pop("destination_zone", None)
            if dz is not None:
                out["source_zone"] = dz
            if sz is not None:
                out["destination_zone"] = sz
    return out, (a, b)


def canon_merge(sc, indexed):
    """Model 3.0 expectations with the pair alerts folded: each onto its canonical series, and entries of one
    alert from different directions that land on one series with overlapping windows merged into one
    episode, from = [the smaller lower bound, the smaller upper bound], to = [the larger lower bound, the
    larger upper bound]. Two entries of one direction stay two episodes. The start of the summary is
    checked where an entry's direction: says what it is: the rules read it from the verdicts, which a
    pair at its threshold raises one direction at a time, so the listed directions do not fix it."""
    ev = sc.cluster.eval
    out, groups = [], defaultdict(list)
    for i, e in indexed:
        labels, d = canon_labels(e.alert, e.labels, sc.cluster)
        if d is None:
            out.append(e)
            continue
        e.labels = labels
        e.dirs = {d}
        e.parts = [(d, e.frm, e.frm_hi, e.to, e.to_hi)]
        groups[(e.alert, e.key)].append((i, e))
    end = float("inf")
    for items in groups.values():
        merged = []
        for i, e in sorted(items, key=lambda x: (x[1].frm, x[0])):
            cur = merged[-1] if merged else None
            if cur and (cur[0] == {i} and cur[1].frm == e.frm and cur[1].to == e.to
                        or not (e.dirs & cur[1].dirs) and e.frm <= (end if cur[1].to_hi is None else cur[1].to_hi) + ev):
                c = cur[1]
                if c.strict_bounds != e.strict_bounds:
                    raise sim.SpecError(f"{sc.name}: merged directions must agree on strict_bounds")
                c.frm, c.frm_hi = min(c.frm, e.frm), min(c.frm_hi, e.frm_hi)
                if c.to is None or e.to is None:
                    c.to = c.to_hi = None
                else:
                    c.to, c.to_hi = max(c.to, e.to), max(c.to_hi, e.to_hi)
                c.dirs |= e.dirs
                c.parts += e.parts
                c.annotations.update(e.annotations)
                c.direction = c.direction or e.direction
                cur[0].add(i)
                continue
            merged.append(({i}, e))
        out += [e for _, e in merged]
    return out


def canon_differs(sc, engine="prometheus"):
    """[(alert, labels, [(direction, from, to)])]: the series of a model 3.0 scenario merged from directions
    written with different windows (gen.py canon-report)."""
    if sc.model != "3.0":
        return []
    rel = lambda lo, hi: "end" if lo is None else sim.fmt(lo - sc.t0) if lo == hi else \
        f"[{sim.fmt(lo - sc.t0)}, {sim.fmt(hi - sc.t0)}]"  # noqa: E731
    out = []
    for e in expectations(sc, RuleSet({"groups": []}), engine):
        if len(e.dirs) > 1 and len({p[1:] for p in e.parts}) > 1:
            out.append((e.alert, e.labels, [(f"{d[0]}->{d[1]}", rel(f, fh), rel(t, th)) for d, f, fh, t, th in e.parts]))
    return out


def _bounds(sc, v, where):
    if isinstance(v, list):
        if len(v) != 2:
            raise sim.SpecError(f"{where}: a range is [earliest, latest]")
        lo, hi = sc.t0 + sim.dur(v[0]), sc.t0 + sim.dur(v[1])
        if hi < lo:
            raise sim.SpecError(f"{where}: range upside down")
        return lo, hi
    t = sc.t0 + sim.dur(v)
    return t, t


def _status(e, t, ev):
    if t < e.frm - ev:
        return "absent"
    if t < e.frm_hi + ev:
        return "tolerant"
    if e.to is None or t <= e.to - ev:
        return "required"
    if t <= e.to_hi + ev:
        return "tolerant"
    return "absent"


def plan_assertions(expects, alertnames, ev, t_from, t_to):
    """[(eval_time, alertname, [Expect required to fire])]; an alert name is left out at an
    evaluation where any of its expected series is inside its one-evaluation tolerance."""
    by_alert = defaultdict(lambda: defaultdict(list))
    for e in expects:
        by_alert[e.alert][e.key].append(e)
    out = []
    t = -(-t_from // ev) * ev
    while t <= t_to:
        for name in alertnames:
            req, skip = [], False
            for es in by_alert.get(name, {}).values():
                sts = [_status(e, t, 0 if e.strict_bounds else ev) for e in es]
                if "required" in sts:
                    req.append(es[sts.index("required")])
                elif "tolerant" in sts:
                    skip = True
                    break
            if not skip:
                out.append((t, name, req))
        t += ev
    return out


class RecExpect:
    """One expected value of one recording-rule series: value inside [frm, to] (boundaries widened as
    for alerts), other outside it. A value is a number, a [lo, hi] range, "absent" or (for other
    only) "any"."""
    __slots__ = ("record", "labels", "value", "other", "frm", "frm_hi", "to", "to_hi", "max_over")

    def __init__(self, record, labels, value, other, frm, frm_hi, to, to_hi, max_over=None):
        self.record, self.labels, self.value, self.other = record, dict(labels), value, other
        self.frm, self.frm_hi, self.to, self.to_hi = frm, frm_hi, to, to_hi
        self.max_over = max_over

    @property
    def key(self):
        return self.record, tuple(sorted(self.labels.items()))


def _rec_value(v, where, allow_any=False):
    if v == "absent" or (allow_any and v == "any"):
        return v
    if isinstance(v, bool):
        raise sim.SpecError(f"{where}: {v!r} is not a number")
    if isinstance(v, (int, float)):
        return float(v)
    if isinstance(v, list) and len(v) == 2 and all(isinstance(x, (int, float)) for x in v) and v[0] <= v[1]:
        return (float(v[0]), float(v[1]))
    raise sim.SpecError(f"{where}: {v!r} is not a number, [lo, hi], absent" + (" or any" if allow_any else ""))


def _record_labels(labels, cluster):
    """expand_labels plus "all" for every node, and the zones of pair records filled in: every pair
    record carries source_zone and destination_zone where the cluster has zones."""
    labels = {k: (list(cluster.nodes) if v == "all" and k.endswith("node") else v) for k, v in labels.items()}
    for d in expand_labels(labels, cluster):
        for nk, zk in (("source_node", "source_zone"), ("destination_node", "destination_zone")):
            if nk in d and zk not in d and cluster.zone.get(d[nk]):
                d[zk] = cluster.zone[d[nk]]
        yield d


def record_expectations(sc, engine):
    out = []
    for i, ent in enumerate(sc.expect_records):
        where = f"{sc.name}: expect_records[{i}]"
        sim._check_keys(ent, RECORD_KEYS, where)
        if "record" not in ent or "value" not in ent:
            raise sim.SpecError(f"{where} needs record and value")
        if ent.get("engine") not in (None, *ENGINES):
            raise sim.SpecError(f"{where}: engine {ent['engine']!r}")
        if ent.get("engine") not in (None, engine):
            continue
        rec = str(ent["record"])
        value = _rec_value(ent["value"], f"{where}.value")
        if "max_over" in ent:
            # The largest value over the evaluations in [a, b]: a verdict that holds for one
            # evaluation somewhere in there, or never.
            mo = ent["max_over"]
            if {"from", "to", "else"} & set(ent) or not (isinstance(mo, list) and len(mo) == 2):
                raise sim.SpecError(f"{where}: max_over is [from, to] and excludes from, to and else")
            a, b = sc.t0 + sim.dur(mo[0]), sc.t0 + sim.dur(mo[1])
            if b < a or value == "absent":
                raise sim.SpecError(f"{where}: max_over upside down or asserting absent")
            for labels in _record_labels(ent.get("labels") or {}, sc.cluster):
                out.append(RecExpect(rec, labels, value, None, a, a, b, b, max_over=True))
            continue
        other = _rec_value(ent.get("else", 0.0 if rec.endswith(":bool") else "any"), f"{where}.else", True)
        if "from" in ent:
            frm, frm_hi = _bounds(sc, ent["from"], f"{where}.from")
        else:
            frm = frm_hi = -sim.FOREVER
        to, to_hi = (None, None) if ent.get("to", "end") == "end" else _bounds(sc, ent["to"], f"{where}.to")
        # Overlapping from and to ranges are allowed: "1 for a while somewhere in here, 0 outside";
        # max_over proves the while.
        if to is not None and to_hi < frm:
            raise sim.SpecError(f"{where}: to before from")
        for labels in _record_labels(ent.get("labels") or {}, sc.cluster):
            out.append(RecExpect(rec, labels, value, other, frm, frm_hi, to, to_hi))
    return out


def plan_record_assertions(rexps, ev, t_from, t_to):
    """[(eval_time, record, labels or None, value)]: the value each named series must have, and for
    every :bool record (labels None) the complete set of its series at 1, at evaluations where every
    named series of it has a definite value. A series is not asserted inside a boundary's tolerance."""
    by_series = defaultdict(list)
    peaks = []
    for e in rexps:
        if e.max_over:
            peaks.append(e)
        else:
            by_series[e.key].append(e)
    for key, es in by_series.items():
        if len({repr(e.other) for e in es}) > 1:
            raise sim.SpecError(f"{key[0]}{dict(key[1])}: every entry of one series must give the same else")
    out = []
    t = -(-t_from // ev) * ev
    while t <= t_to:
        per_record = defaultdict(list)
        for (rec, lab), es in sorted(by_series.items()):
            sts = [_status(e, t, ev) for e in es]
            if "required" in sts:
                v = es[sts.index("required")].value
            elif "tolerant" in sts:
                v = None
            else:
                v = es[0].other
            if v not in (None, "any"):
                out.append((t, rec, dict(lab), v))
            per_record[rec].append((dict(lab), v))
        for rec, vals in sorted(per_record.items()):
            if rec.endswith(":bool") and all(v in (0.0, 1.0, "absent") for _, v in vals):
                out.append((t, rec, None, [lab for lab, v in vals if v == 1.0]))
        t += ev
    for e in peaks:
        a = -(-e.frm // ev) * ev
        b = e.to // ev * ev
        out.append((b, f"max_over_time({_selector(e.record, e.labels)}[{sim.fmt(b - a + ev)}:{sim.fmt(ev)}]) * 1",
                    e.labels, e.value))
    return out


def _selector(rec, labels):
    return rec + "{" + ",".join(f'{k}={json.dumps(str(v))}' for k, v in sorted(labels.items())) + "}"


def record_tests(plan, lookback=None):
    """promtool expression tests for plan_record_assertions output, as YAML lines. A range is two
    tests: the series exists, and nothing of it lies outside the range (that one prints the value).
    lookback: the vmalert flavour under record dedup reads a record as last_over_time(<record>[D]), what
    an instant read returns on VictoriaMetrics, where dedup leaves the newest sample of the interval and
    no staleness marker in between (MetricsQL keeps the name on last_over_time)."""
    lines = []

    def read(rec, labels=None):
        sel = rec if labels is None else _selector(rec, labels)
        return f"last_over_time({sel}[{lookback}])" if lookback else sel

    def case(expr, t, samples):
        lines.extend([f"      - expr: {json.dumps(expr)}", f"        eval_time: {t}s"])
        if not samples:
            lines.append("        exp_samples: []")
            return
        lines.append("        exp_samples:")
        for lab, v in samples:
            lines.extend([f"          - labels: {json.dumps(lab)}", f"            value: {_num(v)}"])

    for t, rec, labels, v in plan:
        if labels is None:
            case(f"{read(rec)} == 1", t, [(_selector(rec, lab), 1.0) for lab in sorted(v, key=lambda d: sorted(d.items()))])
            continue
        if rec.startswith("max_over_time("):
            # `* 1` in the expression dropped the metric name (MetricsQL keeps it on max_over_time).
            sel, want = rec, _selector("", labels)
        else:
            sel, want = read(rec, labels), _selector(rec, labels)
        if v == "absent":
            case(sel, t, [])
        elif isinstance(v, tuple):
            case(f"count({sel})", t, [("{}", 1.0)])
            case(f"({sel}) < {_num(v[0])} or ({sel}) > {_num(v[1])} or ({sel}) != ({sel})", t, [])
        else:
            case(sel, t, [(want, v)])
    return lines


# ---------------------------------------------------------------------------------------------
# Test files
# ---------------------------------------------------------------------------------------------

def _num(v):
    if isinstance(v, float) and v.is_integer():
        return str(int(v))
    return format(v, ".12g")


def encode(values):
    """promtool expanding notation: '_xN' is N blanks, 'a+bxN' is N+1 values."""
    out = []
    i, n = 0, len(values)
    while i < n:
        v = values[i]
        if v is None:
            j = i
            while j + 1 < n and values[j + 1] is None:
                j += 1
            out.append("_" if j == i else f"_x{j - i + 1}")
            i = j + 1
            continue
        if v == sim.STALE:
            out.append("stale")
            i += 1
            continue
        j, d = i, None
        while j + 1 < n and values[j + 1] is not None and values[j + 1] != sim.STALE:
            nd = values[j + 1] - values[j]
            if d is None:
                d = nd
            elif abs(nd - d) > 1e-9:
                break
            j += 1
        if j == i:
            out.append(_num(v))
        else:
            d = round(d, 9)
            if d == 0:
                out.append(f"{_num(v)}x{j - i}")
            else:
                out.append(f"{_num(v)}{'+' if d > 0 else '-'}{_num(abs(d))}x{j - i}")
        i = j + 1
    return " ".join(out)


def _alertnames(sc, ruleset, exps):
    names = [a for a in ruleset.alerts if a not in sc.ignore]
    for e in exps:
        if e.alert not in names and e.alert not in sc.ignore:
            names.append(e.alert)
    return names


# Families whose sample values are Unix times, and the time vmalert-tool's tests start at.
TIME_VALUED = {"process_start_time_seconds", f"{sim.PREFIX}_agent_container_started_seconds",
               f"{sim.PREFIX}_node_agent_departed_since_seconds"}
VMALERT_TOOL_EPOCH = 946684800


def write_test(sc, world, ruleset, engine, outdir, observe=False, episodes=False):
    """episodes: assert the records as usual, but ask for no alert at every evaluation of every asserted
    alert name, so the tool prints every firing series and episode_verdict judges them."""
    c = sc.cluster
    shift = sc.vm_eval_delay if engine == "vmalert" else 0
    view = sim.engine_view(world.series, engine, c.scrape, c.dedup if engine == "vmalert" else 0, shift)
    holes = rule_holes(world, ruleset)
    # Targets scraped off the grid need a finer input step; a rule hole needs every evaluation on it.
    step = math.gcd(c.scrape, shift, *c.scrape_phase.values(), *([c.eval] if holes else []))
    exps = [] if observe else expectations(sc, ruleset, engine)
    ext = sc.vm_external_labels if engine == "vmalert" else {}
    names = _alertnames(sc, ruleset, exps) if observe or sc.alerts_asserted else []
    keep = defaultdict(set)
    for e in exps:
        keep[e.alert] |= set(e.annotations)
    for e in exps:
        if set(e.annotations) != keep[e.alert]:
            raise sim.SpecError(f"{sc.name}: every expectation of {e.alert} must assert the same "
                                f"annotation keys ({sorted(keep[e.alert])})")
    if episodes:
        # The episode oracle reads the start of a pair alert's summary for its direction.
        for e in exps:
            if e.direction:
                keep[e.alert].add("summary")
    suffix = ".observe" if observe else ".episodes" if episodes else ""
    base = os.path.abspath(os.path.join(outdir, f"{sc.name}.{engine}" + suffix))
    rules_path = os.path.abspath(base + ".rules.yaml")
    ruleset.write(rules_path, keep, drop_value=engine == "vmalert",
                  record_dedup=(c.dedup, c.eval) if engine == "vmalert" and c.dedup else None,
                  slow_lag=sc.slow_lag, phase=c.eval_phase if engine == "prometheus" else 0,
                  holes=set(holes), order_phase=c.vmalert_phase if engine == "vmalert" else None,
                  held=held_readers(holes, [ts * step for ts in range((sc.end + shift) // step + 1)]))
    lines = [f"# Generated by hack/alert-sim/gen.py from {sc.path or sc.name} ({engine}); do not edit.",
             f"# Rules: {ruleset.path or 'in-memory rule set'} (annotations filtered into the copy below).",
             "rule_files:", f"  - {json.dumps(rules_path)}", f"evaluation_interval: {c.eval}s"]
    # promtool evaluates the groups of one timestamp in map order unless told otherwise, so a result one
    # evaluation from a boundary (a lower alert handing over as the upper one's record has held for D)
    # flipped between runs. The order of the file, as vmalert-tool evaluates them.
    order = [g.get("name") for g in ruleset.doc.get("groups") or [] if g.get("name")]
    if engine == "prometheus":
        # Groups at a phase evaluate in phase order within their interval.
        order.sort(key=lambda n: group_phase(c.eval_phase, n))
    if engine == "prometheus" and len(order) > 1:
        lines.append(f"group_eval_order: {json.dumps(order)}")
    lines += ["tests:", f"  - interval: {step}s", "    input_series:"]
    # Series no rule names cannot change a result; leaving them out keeps vmalert-tool under its
    # 32MB remote-write request limit (it drops a bigger input with only a log line).
    used = ruleset.metric_names()
    last = (sc.end + shift) // step
    lines.append(f"      - series: {json.dumps(SENTINEL + '{source=' + chr(34) + 'alert-sim' + chr(34) + '}')}")
    lines.append(f"        values: {json.dumps(f'1x{last}')}")
    # The hole markers are about wall time, which no engine delay moves.
    for g in sorted(holes):
        vals = [holes[g](ts * step) for ts in range(last + 1)]
        lines.append(f"      - series: {json.dumps(rule_hole_marker(g))}")
        lines.append(f"        values: {json.dumps(encode(vals))}")
    for k in sorted(view):
        pts = view[k]
        if not pts or (used is not None and sim.parse_key(k)[0] not in used):
            continue
        # A sample whose value is a time must agree with time() in the rules: vmalert-tool's clock starts
        # at 2000-01-01 instead of 0, and the vmalert view runs evalDelay late.
        at = (shift + (VMALERT_TOOL_EPOCH if engine == "vmalert" else 0)) if sim.parse_key(k)[0] in TIME_VALUED else 0
        vals = [None] * (max(pts) // step + 1)
        for ts, v in pts.items():
            if ts % step:
                raise AssertionError(f"sample at {ts}s is off the {step}s grid")
            vals[ts // step] = v + at if at and v not in (None, sim.STALE) else v
        lines.append(f"      - series: {json.dumps(k)}")
        lines.append(f"        values: {json.dumps(encode(vals))}")
    if observe or episodes:
        t0 = -(-sc.assert_from // c.eval) * c.eval
        plan = [(t, name, []) for t in range(t0, sc.assert_to + 1, c.eval) for name in names]
    else:
        plan = plan_assertions(exps, names, c.eval, sc.assert_from, sc.assert_to)
    rplan = [] if observe else plan_record_assertions(record_expectations(sc, engine), c.eval,
                                                      sc.assert_from, sc.assert_to)
    lines.append("    alert_rule_test:" + ("" if plan else " []"))
    for t, name, req in plan:
        lines.append(f"      - eval_time: {t}s")
        lines.append(f"        alertname: {json.dumps(name)}")
        if not req:
            lines.append("        exp_alerts: []")
            continue
        lines.append("        exp_alerts:")
        for e in sorted(req, key=lambda x: x.key):
            lines.append(f"          - exp_labels: {json.dumps({**e.labels, **ext}, sort_keys=True)}")
            if e.annotations:
                lines.append(f"            exp_annotations: {json.dumps(e.annotations_at(t), sort_keys=True)}")
    # The sentinel rides in the same input as every other series: if the engine never stored the
    # input, this query finds nothing and the run is an ERROR, whatever the tool logs.
    lines.append(f"    {'promql_expr_test' if engine == 'prometheus' else 'metricsql_expr_test'}:")
    lines += record_tests(rplan, sim.fmt(c.dedup) if engine == "vmalert" and c.dedup else None)
    t_lo = -(-sc.assert_from // c.eval) * c.eval
    for t in sorted({max(t_lo, 0), sc.assert_to}):
        lines += [f"      - expr: {SENTINEL}", f"        eval_time: {t}s", "        exp_samples:",
                  f"          - labels: {json.dumps(SENTINEL + '{source=' + chr(34) + 'alert-sim' + chr(34) + '}')}",
                  "            value: 1"]
    path = base + ".test.yaml"
    with open(path, "w") as f:
        f.write("\n".join(lines) + "\n")
    return path, len(plan) + len(rplan)


# ---------------------------------------------------------------------------------------------
# Running the engines
# ---------------------------------------------------------------------------------------------

def find_vmalert_tool():
    p = os.environ.get("VMALERT_TOOL")
    if p:
        p = shutil.which(p) or p
        return os.path.abspath(p) if os.access(p, os.X_OK) else None
    return shutil.which("vmalert-tool")


def run_tool(engine, path, timeout=1800, external_labels=None):
    with tempfile.TemporaryDirectory(prefix="alert-sim-") as tmp:
        if engine == "prometheus":
            promtool = os.environ.get("PROMTOOL", "promtool")
            cmd = [os.path.abspath(promtool) if os.sep in promtool else promtool, "test", "rules", path]
        else:
            tool = find_vmalert_tool()
            if not tool:
                return 127, "vmalert-tool not found: set VMALERT_TOOL or put it on PATH"
            cmd = [tool, "unittest", "--disableAlertgroupLabel", f"--files={path}"]
            cmd += [f"--external.label={k}={v}" for k, v in sorted((external_labels or {}).items())]
        env = dict(os.environ, TMPDIR=tmp)
        try:
            p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout, cwd=tmp, env=env)
        except subprocess.TimeoutExpired:
            return 124, f"{engine} timed out after {timeout}s"
        except FileNotFoundError as e:
            return 127, str(e)
    return p.returncode, p.stdout + p.stderr


def input_lost(out):
    """The reason vmalert-tool logs when it rejects the input (a hint for the message only)."""
    if "cannot read prometheus remote_write data" not in out:
        return ""
    m = re.search(r"too big data size \d+ exceeding \d+ bytes", out)
    return m.group(0) if m else "remote write rejected"


def verdict(rc, out):
    """(status, failed records, note) of one tool run."""
    if re.search(r"expr:\s*\"?" + SENTINEL + r"\b", out):
        hint = input_lost(out)
        return ("ERROR", [], "input series missing: the sentinel query found nothing" +
                (f" (vmalert-tool: {hint}; shrink the scenario: fewer nodes, scrape 60s, shorter warmup)" if hint else ""))
    # promtool may print alert mismatches from earlier steps before aborting a rule evaluation.
    error = re.search(r"^\s*((?:rule|expr): .*?, time: [^,]+, err: .+)$", out, re.MULTILINE)
    if error:
        return "ERROR", [], error[1][:300]
    if rc == 0 and "SUCCESS" in out:
        return "PASS", [], ""
    # vmalert appends a timestamp and "unittest failed" after the
    # diagnostic. Preserve the reason even when earlier ticks also
    # printed expected differences from the empty episode oracle.
    if rc and "unittest failed" in out:
        for marker in ("result contains metrics with the same labelset during evaluation",
                       "duplicate time series on the left side of + on()",
                       "mustn't exceed `-search.maxQueryLen=16384` bytes"):
            if marker in out:
                return "ERROR", [], marker
    recs = parse_output(out) + parse_expr_failures(out)
    if recs and "FAILED" in out:
        return "FAIL", recs, ""
    return "ERROR", [], (out.strip().splitlines() or ["no output"])[-1][:300]


_REC = re.compile(r"alertname: (\S+?), time: ([0-9dhms.]+),")
_LAB = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"')


def _labels(text, tag):
    i = text.index(tag) + len(tag)
    return dict(_LAB.findall(text[i:]))


def parse_output(text):
    """Failed alert_rule_test entries of promtool or vmalert-tool: [{alert, t, exp, got}], where
    exp and got are [(labels, annotations)] and labels exclude alertname."""
    recs, cur, mode = [], None, None
    for line in text.splitlines():
        m = _REC.search(line)
        if m:
            cur = {"alert": m.group(1), "t": sim.dur(m.group(2)), "exp": [], "got": []}
            recs.append(cur)
            mode = None
            continue
        if cur is None:
            continue
        s = line.strip()
        if s.startswith("exp:"):
            mode = "exp"
        elif s.startswith("got:"):
            mode = "got"
        if mode and "Labels:{" in s:
            lab = _labels(s, "Labels:{")
            lab.pop("alertname", None)
            cur[mode].append((lab, {}))
        elif mode and "Annotations:{" in s and cur[mode]:
            cur[mode][-1] = (cur[mode][-1][0], _labels(s, "Annotations:{"))
    return recs


_EXPR = re.compile(r'expr: "((?:[^"\\]|\\.)*)", time: ([0-9dhms.]+),')


def parse_expr_failures(text):
    """Failed expression tests of either tool: [{expr, t, exp, got}], exp and got as printed."""
    out, cur = [], None
    for line in text.splitlines():
        m = _EXPR.search(line)
        if m:
            cur = {"expr": json.loads('"' + m.group(1) + '"'), "t": sim.dur(m.group(2)), "exp": "", "got": ""}
            out.append(cur)
            continue
        s = line.strip()
        if cur is not None and s[:4] in ("exp:", "got:"):
            # vmalert-tool closes its list and logs on the line of the last failure.
            cur[s[:3]] = re.sub(r"\]\d{4}/\d\d/\d\d .*$", "", s[4:]).strip().rstrip("]").strip()
    return out


def _short(labels):
    keep = ("node", "source_node", "destination_node", "source_zone", "destination_zone", "host", "target", "zone")
    s = ",".join(f"{k}={labels[k]}" for k in keep if k in labels)
    return s or "-"


class EngineResult:
    def __init__(self, engine, status, records=(), raw="", path=None, assertions=0, t0=0, note="", problems=()):
        self.engine, self.status, self.records, self.raw = engine, status, list(records), raw
        self.path, self.assertions, self.t0, self.note = path, assertions, t0, note
        # Episode oracle findings, already worded relative to the event time.
        self.problems = list(problems)
        self.episodes = {}

    def mismatches(self):
        agg = defaultdict(lambda: [set(), []])
        for r in self.records:
            if "expr" in r:
                continue
            exp = {tuple(sorted(lab.items())): ann for lab, ann in r["exp"]}
            got = {tuple(sorted(lab.items())): ann for lab, ann in r["got"]}
            for k in exp.keys() - got.keys():
                agg[(r["alert"], "missing")][0].add(k)
                agg[(r["alert"], "missing")][1].append(r["t"])
            for k in got.keys() - exp.keys():
                agg[(r["alert"], "unexpected")][0].add(k)
                agg[(r["alert"], "unexpected")][1].append(r["t"])
            for k in exp.keys() & got.keys():
                if exp[k] != got[k]:
                    agg[(r["alert"], "annotations differ")][0].add(k)
                    agg[(r["alert"], "annotations differ")][1].append(r["t"])
        return agg

    def summary(self, limit=6):
        if self.status == "XPASS":
            return "pending scenario already passes: drop pending: true to keep it as a guard"
        if self.status in ("ERROR", "SKIP"):
            text = self.note or self.raw.strip().splitlines()[-1:] or ["?"]
            return text if isinstance(text, str) else " ".join(text)
        out = list(self.problems)
        exprs = defaultdict(list)
        for r in self.records:
            if "expr" in r:
                exprs[r["expr"]].append(r)
        for expr, rs in sorted(exprs.items(), key=lambda kv: min(r["t"] for r in kv[1])):
            ts = [r["t"] for r in rs]
            first = min(rs, key=lambda r: r["t"])
            out.append(f"{expr} x{len(rs)} at {sim.fmt(min(ts) - self.t0)}..{sim.fmt(max(ts) - self.t0)} "
                       f"(first: exp {first['exp'] or 'nothing'}, got {first['got'] or 'nothing'})")
        if not self.problems:
            for (alert, kind), (keys, ts) in sorted(self.mismatches().items()):
                ex = " ".join(_short(dict(k)) for k in sorted(keys)[:3]) + (" ..." if len(keys) > 3 else "")
                out.append(f"{alert} {kind} x{len(keys)} at {sim.fmt(min(ts) - self.t0)}..{sim.fmt(max(ts) - self.t0)} [{ex}]")
        return "; ".join(out[:limit]) + (f"; +{len(out) - limit} more" if len(out) > limit else "")


def runs(ts, ev):
    """[(first, last)]: the times grouped into episodes, an episode ending where an evaluation is missing."""
    ts = sorted(set(ts))
    if not ts:
        return []
    eps, s, p = [], ts[0], ts[0]
    for x in ts[1:]:
        if x - p > ev:
            eps.append((s, p))
            s = x
        p = x
    eps.append((s, p))
    return eps


def _evals(v, ev, engine, where):
    """A number of evaluations: N, "Ne", or a duration rounded up to whole evaluations; a mapping gives
    one per engine (an engine it leaves out gets 1)."""
    if isinstance(v, dict):
        bad = set(v) - set(ENGINES)
        if bad:
            raise sim.SpecError(f"{where}: engines {sorted(bad)}")
        v = v.get(engine, 1)
    if isinstance(v, bool) or not isinstance(v, (int, str)):
        raise sim.SpecError(f"{where}: {v!r} is not N, 'Ne' or a duration")
    if isinstance(v, int):
        n = v
    elif v.endswith("e") and v[:-1].isdigit():
        n = int(v[:-1])
    else:
        try:
            n = -(-sim.dur(v) // ev)
        except ValueError as e:
            raise sim.SpecError(f"{where}: {e}") from None
    if n < 0:
        raise sim.SpecError(f"{where}: {v!r} is negative")
    return n


def handovers(sc):
    """The scenario's handover entries, checked: [{from, to, labels/from_labels/to_labels, max_gap,
    max_overlap}]. `from` is the alert that pages first and `to` the one that takes the page over, so a
    downward hand-over names the upper alert in `from`."""
    out = []
    for i, h in enumerate(sc.handover):
        where = f"{sc.name}: handover[{i}]"
        if not isinstance(h, dict):
            raise sim.SpecError(f"{where}: a mapping {{from: ALERT, to: ALERT, ...}}")
        sim._check_keys(h, HANDOVER_KEYS, where)
        if "after" in h:
            try:
                start = sc.t0 + sim.dur(h["after"])
            except (ValueError, OverflowError) as err:
                raise sim.SpecError(f"{where}.after needs a duration") from err
            if not sc.assert_from <= start < sc.assert_to:
                raise sim.SpecError(f"{where}.after must be inside the asserted range")
        if not h.get("from") or not h.get("to"):
            raise sim.SpecError(f"{where}: needs from and to (alert names)")
        for k in ("from", "to"):
            if str(h[k]) in sc.ignore:
                raise sim.SpecError(f"{where}: {k} {h[k]} is under ignore, so no oracle sees it")
        for k in ("labels", "from_labels", "to_labels"):
            if not isinstance(h.get(k) or {}, dict):
                raise sim.SpecError(f"{where}: {k} is a mapping of label matchers")
        for k in ("max_gap", "max_overlap"):
            for e in ENGINES:
                _evals(h.get(k, "1e"), sc.cluster.eval, e, f"{where}.{k}")
        out.append(h)
    return out


def _matches(key, want):
    labs = dict(key)
    return all(labs.get(k) in ([str(x) for x in v] if isinstance(v, list) else [str(v)]) for k, v in want.items())


def handover_problems(sc, ruleset, engine, fired, exps):
    """The cross-alert check of the episode oracle. For each entry, every episode of `from` (its series
    matching the labels, taken together) that ends before the asserted range does is followed by the
    episode of `to` that contains its last firing or comes next: at most max_gap evaluations from the
    last firing of `from` to the first of `to` (1e: the next evaluation, nothing empty between), or at
    most max_overlap evaluations at which both fire. An entry whose two alerts are both expected must
    see a hand-over; one whose alerts this profile or engine does not expect is left alone."""
    ev = sc.cluster.eval
    t_hi = sc.assert_to - sc.assert_to % ev
    rel = lambda t: sim.fmt(t - sc.t0)  # noqa: E731
    expected = {e.alert for e in exps}
    out = []
    for i, h in enumerate(handovers(sc)):
        a, b = str(h["from"]), str(h["to"])
        tag = f"handover {a} -> {b}"
        unknown = [x for x in (a, b) if x not in ruleset.alerts]
        if unknown:
            out.append(f"{tag}: {', '.join(unknown)} not in the render")
            continue
        if a not in expected or b not in expected:
            continue
        where = f"{sc.name}: handover[{i}]"
        gap_max = _evals(h.get("max_gap", "1e"), ev, engine, f"{where}.max_gap")
        ov_max = _evals(h.get("max_overlap", "1e"), ev, engine, f"{where}.max_overlap")
        a_lab = {**(h.get("labels") or {}), **(h.get("from_labels") or {})}
        b_lab = {**(h.get("labels") or {}), **(h.get("to_labels") or {})}
        ta = [t for (al, k), ts in fired.items() if al == a and _matches(k, a_lab) for t in ts]
        tb = [t for (al, k), ts in fired.items() if al == b and _matches(k, b_lab) for t in ts]
        start = sc.t0 + sim.dur(h["after"]) if "after" in h else None
        b_eps = [(b0, b1) for b0, b1 in runs(tb, ev) if start is None or b0 >= start]
        seen = 0
        for a0, a1 in runs(ta, ev):
            if start is not None and a0 < start:
                if a1 >= start:
                    out.append(f"{tag}: {a} spans the hand-over boundary at {rel(start)}")
                continue
            if a1 >= t_hi:
                continue
            nxt = next(((b0, b1) for b0, b1 in b_eps if b1 >= a1), None)
            if nxt is None:
                if "after" in h:
                    out.append(f"{tag}: no successor to {a} ending at {rel(a1)}")
                continue
            seen += 1
            b0 = nxt[0]
            if b0 > a1:
                gap = (b0 - a1) // ev
                if gap > gap_max:
                    out.append(f"{tag}: {gap} evaluations from {rel(a1)} to {rel(b0)}, max {gap_max}")
            else:
                both = (a1 - max(a0, b0)) // ev + 1
                if both > ov_max:
                    out.append(f"{tag}: both fire {both} evaluations, {rel(max(a0, b0))}..{rel(a1)}, max {ov_max}")
        if not seen:
            out.append(f"{tag}: no hand-over (no episode of {a} ends before {b} fires)")
    return out


def episode_problems(sc, ruleset, engine, fired, annotations):
    """The episode oracle (Fable evidence D2). fired: {(alert, labelkey): [eval times]}, annotations:
    {(alert, labelkey, t): {key: text}}. Per expected series as many firing episodes as it has entries,
    each inside its window (widened by one evaluation unless strict_bounds is set); any other series of an
    asserted alert name fails at any time, the tolerance zone included."""
    ev = sc.cluster.eval
    t_lo = -(-sc.assert_from // ev) * ev
    t_hi = sc.assert_to - sc.assert_to % ev
    exps = expectations(sc, ruleset, engine) if sc.alerts_asserted else []
    names = set(_alertnames(sc, ruleset, exps)) if sc.alerts_asserted else set()
    want = defaultdict(list)
    for e in exps:
        want[(e.alert, e.key)].append(e)
    rel = lambda t: sim.fmt(t - sc.t0)  # noqa: E731
    show = lambda eps: " ".join(f"{rel(a)}..{rel(b)}" for a, b in eps)  # noqa: E731
    out = []
    for (alert, key), ts in sorted(fired.items()):
        if alert not in names:
            continue
        eps = runs(ts, ev)
        ents = sorted(want.get((alert, key), []), key=lambda e: e.frm)
        lab = _short(dict(key))
        if not ents:
            out.append(f"{alert} unexpected [{lab}] {show(eps)}")
            continue
        if len(eps) != len(ents):
            out.append(f"{alert} {len(eps)} episodes, want {len(ents)} [{lab}] {show(eps)}")
            continue
        for e, (a, b) in zip(ents, eps):
            # An episode already firing when the asserted range opens starts there.
            margin = 0 if e.strict_bounds else ev
            start_ok = e.frm - margin <= a <= e.frm_hi + margin or (a == t_lo and e.frm - margin <= t_lo)
            end_ok = b >= t_hi if e.to is None else e.to - margin <= b <= e.to_hi + margin
            if not start_ok:
                out.append(f"{alert} starts at {rel(a)}, want {rel(e.frm)}..{rel(e.frm_hi)} [{lab}]")
            if not end_ok:
                want_end = "the end" if e.to is None else f"{rel(e.to)}..{rel(e.to_hi)}"
                out.append(f"{alert} ends at {rel(b)}, want {want_end} [{lab}]")
            # Shifted windows can begin between evaluations. Anchor the first required
            # sample to the firing grid so annotations and directions read actual samples.
            req_from = max(a, e.frm_hi + margin)
            req_from += (a - req_from) % ev
            req_to = b if e.to is None else min(b, e.to - margin)
            required = range(req_from, req_to + 1, ev)
            if e.annotations:
                # The uplink card also requires locus on the first page and
                # one evaluation before recovery. The inner window can be
                # empty when widening makes the onset and end bounds touch.
                checks = {t: e.annotations_at(t) for t in required}
                # During recovery the live cross-zone share changes even after
                # the earliest possible end. Check through the last firing tick.
                if alert == "ZonePartition" and "summary" in e.annotation_steps:
                    checks = {t: e.annotations_at(t) for t in range(a, b + 1, ev)}
                if "locus" in e.annotations:
                    for t in (a, max(a, b - ev)):
                        checks.setdefault(t, {"locus": e.annotations_at(t)["locus"]})
                    for start, _ in e.annotation_steps.get("locus", []):
                        for t in (start - ev, start):
                            if a <= t <= b and (t - a) % ev == 0:
                                checks.setdefault(t, {"locus": e.annotations_at(t)["locus"]})
                for t, expected in sorted(checks.items()):
                    got = annotations.get((alert, key, t), {})
                    bad = {k for k, v in expected.items() if got.get(k) != v}
                    if bad:
                        out.append(f"{alert} annotations {sorted(bad)} differ at {rel(t)} [{lab}]")
                        break
            # vmalert's copy drops a summary that prints $value, so only Prometheus reads its direction.
            if e.direction and not (engine == "vmalert" and _prints_value(ruleset.annotations.get(alert, {}).get("summary", ""))):
                for t in required:
                    got = annotations.get((alert, key, t), {}).get("summary", "")
                    ok = _directions_at(e.direction, t, ev)
                    if not any(got.startswith(w + ":") for w in ok):
                        out.append(f"{alert} summary {got[:40]!r} at {rel(t)}, want {' or '.join(map(repr, ok))} [{lab}]")
                        break
    for (alert, key), ents in sorted(want.items()):
        if (alert, key) not in fired:
            out.append(f"{alert} missing [{_short(dict(key))}]")
    # Each series inside its own window still lets a gap or a double page between two levels through
    # (a window's width): the hand-over entries bound that.
    out += handover_problems(sc, ruleset, engine, fired, exps)
    return out


def _directions_at(direction, t, ev):
    """The summary starts an entry's direction allows at t: each text from one evaluation before its range
    opens to one evaluation after the next range closes."""
    texts, cuts = direction[0::2], direction[1::2]
    return [x for j, x in enumerate(texts)
            if (j == 0 or t >= cuts[j - 1][0] - ev) and (j == len(cuts) or t <= cuts[j][1] + ev)]


def visible_firings(fired, sc, ruleset, world, annotations=None):
    """A stalled group cannot emit a new page until its first real evaluation.

    ALERTS_FOR_STATE preserves pending timers in the test engines, which keep
    ticking inside a simulated stall. Keep an existing page visible. Leave
    the first observed evaluation alone if its previous state is unknown.
    """
    if world is None or not world.tl.rule_holes:
        return fired
    holes = rule_holes(world, ruleset)
    writers = defaultdict(set)
    for group in ruleset.doc.get("groups", []):
        for rule in group.get("rules", []):
            if "alert" in rule:
                writers[rule["alert"]].add(group.get("name"))
    ev = sc.cluster.eval
    result = {}
    for key, times in fired.items():
        groups = writers[key[0]]
        if not groups or not groups.issubset(holes):
            result[key] = times
            continue
        visible = []
        for t in sorted(set(times)):
            if t - ev >= sc.assert_from and all(holes[g](t) == 1 for g in groups):
                if not visible or visible[-1] != t - ev:
                    continue
                # The test engines expand templates even during a simulated
                # stall. The actual group publishes no update until it runs.
                if annotations is not None and (*key, t - ev) in annotations:
                    annotations[(*key, t)] = annotations[(*key, t - ev)]
            visible.append(t)
        if visible:
            result[key] = visible
    return result


def episode_verdict(rc, out, sc, ruleset, engine, world=None):
    """(status, record failures, note, problems, episodes) of one episodes-mode tool run; episodes:
    {"Alert{labels}": [[first, last]]} in seconds after the event, every firing series of the run."""
    status, recs, note = verdict(rc, out)
    if status == "ERROR":
        return status, [], note, [], {}
    alerts = parse_output(out)
    exprs = parse_expr_failures(out)
    if status != "PASS" and not alerts and not exprs:
        return "ERROR", [], note, [], {}
    # A clean tool run means nothing fired at any evaluation. That is a pass only for a scenario that
    # expects no page: the expected series still have to be looked for, or a page that never fires passes.
    fired, ann = defaultdict(list), {}
    # vmalert's -external.label rides on every alert it writes; the expectations name the rule's own labels.
    ext = sc.vm_external_labels if engine == "vmalert" else {}
    for r in alerts:
        for lab, a in r["got"]:
            k = tuple(sorted((n, v) for n, v in lab.items() if ext.get(n) != v))
            fired[(r["alert"], k)].append(r["t"])
            ann[(r["alert"], k, r["t"])] = a
    fired = visible_firings(fired, sc, ruleset, world, ann)
    problems = episode_problems(sc, ruleset, engine, fired, ann)
    eps = {f"{al}{{{','.join(f'{k}={v}' for k, v in key)}}}": [[a - sc.t0, b - sc.t0] for a, b in runs(ts, sc.cluster.eval)]
           for (al, key), ts in sorted(fired.items())}
    if problems or exprs:
        return "FAIL", exprs, "", problems, eps
    return "PASS", [], "", [], eps


def run_scenario(sc, ruleset, engines, outdir, world=None, oracle="tolerance"):
    os.makedirs(outdir, exist_ok=True)
    res = {}
    missing = unmodelled(ruleset, sc.model)
    if missing:
        note = (f"the rules read {', '.join(missing)}, which the {sc.model} model never emits: model them in "
                f"sim.py or list them under 'Families not modelled' in README.md")
        return {e: EngineResult(e, "ERROR", note=note, t0=sc.t0) for e in engines}
    world = world or sim.simulate(sc)
    for engine in engines:
        if engine not in sc.engines:
            res[engine] = EngineResult(engine, "SKIP", note="not run for this scenario", t0=sc.t0)
            continue
        episodes = oracle == "episodes"
        path, n = write_test(sc, world, ruleset, engine, outdir, episodes=episodes)
        server = (episodes and engine == "prometheus" and not sc.pending and
                  os.environ.get("ALERT_SIM_SERVER_TEST"))
        if server:
            import server_gate
            original = server_gate.fixture(path)
        report = None
        rc, out = run_tool(engine, path, external_labels=sc.vm_external_labels)
        problems, eps = [], {}
        if episodes:
            status, recs, note, problems, eps = episode_verdict(rc, out, sc, ruleset, engine, world)
            if server and status == "ERROR" and (hit := server_gate.boundary(rc, out, sc.name)):
                report = {"stock": "ERROR", "reason": hit[0], "server": "ERROR"}
                try:
                    result, out, report = server_gate.replay(path, out, hit, sc, world, ruleset,
                                                             sys.modules[__name__], original)
                    status, recs, note, problems, eps = result
                except Exception as exc:
                    note = f"{hit[0]}; server test failed: {exc}"
                print(f"{sc.name}: promtool ERROR ({hit[0]}); server {report['server']}", flush=True)
            elif server and status == "ERROR" and server_gate.CAP in out:
                note = server_gate.rejected(path, out, note)
        else:
            status, recs, note = verdict(rc, out)
        if sc.pending and status in ("PASS", "FAIL"):
            status = {"PASS": "XPASS", "FAIL": "KNOWN" if sc.known else "XFAIL"}[status]
        res[engine] = EngineResult(engine, status, recs, out, path, n, sc.t0, note, problems)
        res[engine].episodes = eps
        res[engine].server_test = report
        if engine == "prometheus" and status == "ERROR" and not report and "too many samples" in out:
            import server_gate
            res[engine].sample_limit = server_gate.sample_limit(rc, out)
    return res


def observe(sc, ruleset, engine, outdir, world=None):
    """Every firing alert at every evaluation of the assert range: {(alert, labels): [times]}."""
    os.makedirs(outdir, exist_ok=True)
    missing = unmodelled(ruleset, sc.model)
    if missing:
        raise RuntimeError(f"the rules read {', '.join(missing)}, which the {sc.model} model never emits")
    world = world or sim.simulate(sc)
    path, _ = write_test(sc, world, ruleset, engine, outdir, observe=True)
    rc, out = run_tool(engine, path, external_labels=sc.vm_external_labels)
    status, _, note = verdict(rc, out)
    if status == "ERROR":
        raise RuntimeError(f"{engine} did not run {path}: {note}")
    fired = defaultdict(list)
    for r in parse_output(out):
        for lab, _ in r["got"]:
            fired[(r["alert"], tuple(sorted(lab.items())))].append(r["t"])
    return dict(visible_firings(fired, sc, ruleset, world))


def windows(fired, sc):
    """{(alert, labels): [(from, to)]} relative to the scenario's event time, one entry per episode."""
    ev = sc.cluster.eval
    out = {}
    for k, ts in fired.items():
        ts = sorted(set(ts))
        eps, s, p = [], ts[0], ts[0]
        for x in ts[1:]:
            if x - p > ev:
                eps.append((s - sc.t0, p - sc.t0))
                s = x
            p = x
        eps.append((s - sc.t0, p - sc.t0))
        out[k] = eps
    return out


# ---------------------------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------------------------

def scenario_files(args):
    paths = args or [os.path.join(HERE, "scenarios")]
    out = []
    for p in paths:
        if os.path.isdir(p):
            for root, _, files in os.walk(p):
                out += [os.path.join(root, f) for f in files if f.endswith(".yaml")]
        else:
            out.append(p)
    return sorted(out)


def scenario_specs(args):
    """Every scenario to run: each file, then each of its profiles as FILE@PROFILE. A FILE@PROFILE
    argument names that one profile."""
    out = []
    for f in scenario_files(args):
        if "@" in os.path.basename(f):
            out.append(f)
            continue
        out.append(f)
        out += [f"{f}@{p}" for p in sim.Scenario.profiles_of(f)]
    return out


BACKLOG = os.path.join(HERE, "backlog.yaml")


def pins_of(path):
    """[(where, what, rows)]: the pending, ignore and engine pins of a scenario file (its profiles too),
    each with the rows that cover it: the entry's own row, else the file's (or the profile's) row or known."""
    with open(path) as f:
        d = yaml.safe_load(f) or {}
    out = []

    def walk(doc, where, inherited):
        rows = list(inherited) + sim._as_list(doc.get("row")) + sim._as_list(doc.get("known"))
        if doc.get("pending"):
            out.append((where, "pending", rows))
        if doc.get("ignore"):
            out.append((where, f"ignore {sim._as_list(doc['ignore'])}", rows))
        eng = sim._as_list(doc.get("engines"))
        if eng and set(eng) != set(ENGINES):
            out.append((where, f"engines {eng}", rows))
        for key in ("expect", "expect_records"):
            for i, ent in enumerate(doc.get(key) or []):
                if isinstance(ent, dict) and ent.get("engine"):
                    out.append((f"{where}{key}[{i}]", f"engine {ent['engine']}",
                                sim._as_list(ent.get("row")) + rows))
        return rows

    top = walk(d, "", [])
    for name, prof in (d.get("profiles") or {}).items():
        if isinstance(prof, dict):
            walk(prof, f"profiles.{name}.", top)
    return out


def row_problems(files, backlog=BACKLOG):
    """The process rule of process-redesign.md 2.4: a pending, ignore or engine pin names a backlog row
    (row: or known:), and every row named exists in backlog.yaml."""
    with open(backlog) as f:
        known_rows = set(((yaml.safe_load(f) or {}).get("rows") or {}))
    out = []
    for path in files:
        for where, what, rows in pins_of(path):
            if not rows:
                out.append(f"{path}: {where or 'scenario'}: {what} without a row: (name the backlog row)")
        with open(path) as f:
            d = yaml.safe_load(f) or {}
        named = sim._as_list(d.get("row")) + sim._as_list(d.get("known"))
        for prof in (d.get("profiles") or {}).values():
            if isinstance(prof, dict):
                named += sim._as_list(prof.get("row")) + sim._as_list(prof.get("known"))
                named += [r for k in ("expect", "expect_records") for e in prof.get(k) or [] if isinstance(e, dict)
                          for r in sim._as_list(e.get("row"))]
        named += [r for k in ("expect", "expect_records") for e in d.get(k) or [] if isinstance(e, dict)
                  for r in sim._as_list(e.get("row"))]
        for r in sorted(set(named) - known_rows):
            out.append(f"{path}: row {r!r} is not in {os.path.relpath(backlog, HERE)}")
    return out


def cmd_rows(a):
    probs = row_problems(scenario_files(a.scenarios))
    for p in probs:
        print(p)
    print(f"rows: {len(probs)} problems" if probs else "rows: every pin names a backlog row")
    return 1 if probs else 0


def cmd_canon_report(a):
    """Every model 3.0 scenario (profiles too) where a pair alert's two directions fold onto one series
    with different windows: the merge takes the earlier start and the later end, so read those by hand."""
    n = 0
    for spec in scenario_specs(a.scenarios):
        try:
            sc = sim.Scenario.load(spec)
        except sim.SpecError:
            continue
        for alert, labels, ws in canon_differs(sc):
            n += 1
            pair = "{}/{}".format(*[labels.get(f"{x}_{PAIR_CANON[alert]}") for x in ("source", "destination")])
            print(f"{os.path.relpath(spec, os.path.join(HERE, 'scenarios'))}: {alert} {pair}: "
                  + "; ".join(f"{d} {f}..{t}" for d, f, t in ws))
    print(f"canon-report: {n} merged series with different windows")
    return 0


def expected_summary(sc):
    def b(v):
        return "-".join(map(str, v)) if isinstance(v, list) else str(v)

    recs = {}
    for ent in sc.expect_records:
        n = sum(1 for _ in _record_labels(ent.get("labels") or {}, sc.cluster))
        win = f" {b(ent['from'])}..{b(ent.get('to', 'end'))}" if "from" in ent else ""
        k = (str(ent["record"]).removeprefix("kconmon:"), b(ent["value"]), win)
        recs[k] = recs.get(k, 0) + n
    rparts = [f"{r}{f' x{n}' if n > 1 else ''}={v}{w}" for (r, v, w), n in recs.items()]
    rtext = ("records: " + "; ".join(rparts[:4]) + (f"; +{len(rparts) - 4} more" if len(rparts) > 4 else "")
             if rparts else "")
    if not sc.alerts_asserted:
        return rtext
    if sc.expect_silent:
        return "nothing" + (f"; {rtext}" if rtext else "")
    agg = {}
    for ent in sc.expect:
        n = sum(1 for _ in expand_labels(ent.get("labels") or {}, sc.cluster))
        k = (ent["alert"], b(ent["from"]), b(ent.get("to", "end")), ent.get("engine") or "")
        agg[k] = agg.get(k, 0) + n
    parts = []
    for (alert, f, to, e), n in agg.items():
        tag = {"prometheus": " (prom)", "vmalert": " (vm)"}.get(e, "")
        parts.append(f"{alert}{f' x{n}' if n > 1 else ''} {f}..{to}{tag}")
    if len(parts) > 6:
        parts = parts[:6] + [f"+{len(parts) - 6} more windows"]
    return "; ".join(parts + ([rtext] if rtext else []))


def rules_for(model, default, per_model):
    return per_model.get(model, default)


def _job(path, rules_path, engines, outdir, oracle="tolerance"):
    started = time.perf_counter()
    sc = sim.Scenario.load(path)
    ruleset = RuleSet.load(rules_path)
    res = run_scenario(sc, ruleset, engines, outdir, oracle=oracle)
    row = path, sc.name, sc.model, sc.pending, expected_summary(sc), res
    return row, time.perf_counter() - started


def select_profiles(files, slow, part):
    selected, names = [], defaultdict(list)
    for f in files:
        sc = sim.Scenario.load(f)
        handovers(sc)  # a malformed entry stops the run here, not inside a worker
        names[sc.name].append(f)
        if "slow" in sc.tags and not slow:
            continue
        selected.append(f)
    dup = {n: fs for n, fs in names.items() if len(fs) > 1}
    if dup:
        sys.exit("scenario names must be unique (they name the generated files): " +
                 "; ".join(f"{n}: {', '.join(fs)}" for n, fs in sorted(dup.items())))
    # Validate names across shards before splitting. Both engines stay on the same worker.
    selected = profiles(selected, part)
    if not selected:
        sys.exit("no scenarios selected")
    return selected


def cmd_run(a):
    engines = [e for e in a.engines.split(",") if e]
    for e in engines:
        if e not in ENGINES:
            sys.exit(f"unknown engine {e!r}")
    if "vmalert" in engines and not find_vmalert_tool():
        sys.exit("vmalert-tool not found: set VMALERT_TOOL, put it on PATH, or pass --engines prometheus")
    files = [f for f in scenario_specs(a.scenarios) if a.k in f and not any(x in f for x in a.exclude)]
    selected = select_profiles(files, a.slow, a.shard)
    per_model = {}
    for item in a.rules_for:
        model, _, path = item.partition("=")
        if model not in sim.MODELS or not path:
            sys.exit(f"--rules-for {item!r}: expected MODEL=PATH with MODEL in {sim.MODELS}")
        per_model[model] = path
    if not a.rules and not a.chart:
        sys.exit("give --rules, --chart or both")
    os.makedirs(a.out, exist_ok=True)
    # Each 3.0 scenario runs against a render of its own resolution, evaluation interval and checker
    # set when --chart is given; --rules-for 3.0=PATH or --rules alone pins one file for all.
    # A full Prometheus replay and its shadow can exhaust the one-hour driver
    # budget when they compete with the other workers on a small CI runner.
    # Day-long histories also need the runner to themselves during the
    # 30-minute stock tool runs. Warmup contributes to the same history.
    # The stock run still decides whether a fixture qualifies for replay.
    server_checks = a.oracle == "episodes" and "prometheus" in engines and os.environ.get("ALERT_SIM_SERVER_TEST")
    exclusive = set()
    if server_checks:
        import server_gate
        exclusive = server_gate.LARGE_FIXTURES.keys() | server_gate.LOSS_TICKS.keys()
    rules_path, cache = {}, {}
    serial, parallel = [], []
    for f in selected:
        sc = sim.Scenario.load(f)
        if sc.name in exclusive or (server_checks and sc.t0 + sc.cluster.duration >= 24 * 3600):
            serial.append(f)
        else:
            parallel.append(f)
        if sc.model in per_model:
            rules_path[f] = per_model[sc.model]
        elif a.chart and sc.model == "3.0":
            rules_path[f] = render_for(a.chart, a.out, render_settings(sc), cache, sc.console)
        elif a.rules:
            rules_path[f] = a.rules
        else:
            sys.exit(f"{f}: no rules for model {sc.model}: give --rules or --rules-for {sc.model}=PATH")
    root = os.path.join(HERE, "scenarios")
    results, timings = [], {}

    def collect(future, isolated):
        row, seconds = future.result()
        results.append(row)
        key = os.path.relpath(row[0], root).replace(os.sep, "/")
        timings[key] = {"seconds": seconds, "serial": isolated}

    with concurrent.futures.ProcessPoolExecutor(max_workers=a.jobs) as ex:
        def submit(f):
            return ex.submit(_job, f, rules_path[f], engines, a.out, a.oracle)

        started = time.perf_counter()
        for f in serial:
            collect(submit(f), True)
        split = time.perf_counter()
        futs = [submit(f) for f in parallel]
        for fut in concurrent.futures.as_completed(futs):
            collect(fut, False)
        finished = time.perf_counter()
    results.sort()
    rows = []
    bad = 0
    counts = defaultdict(int)
    for path, name, model, pending, expected, res in results:
        rel = os.path.relpath(path, root) if path.startswith(root) else path
        rel = re.sub(r"\.yaml(?=@|$)", "", rel)
        rows.append((rel, model,
                     *[res[e].status for e in engines], expected, res))
        for e in engines:
            counts[res[e].status] += 1
            if res[e].status in ("FAIL", "ERROR"):
                bad += 1
    w0 = max(len(r[0]) for r in rows)
    head = f"{'SCENARIO':<{w0}}  MODEL  " + "  ".join(f"{e.upper():<10}" for e in engines) + "  EXPECTED"
    print(head)
    print("-" * len(head))
    for r in rows:
        stats = r[2:2 + len(engines)]
        print(f"{r[0]:<{w0}}  {r[1]:<5}  " + "  ".join(f"{s:<10}" for s in stats) + f"  {r[2 + len(engines)]}")
        res = r[-1]
        for e in engines:
            if res[e].status in ("FAIL", "ERROR", "XPASS") or (a.verbose and res[e].status in ("XFAIL", "KNOWN")):
                print(f"{'':<{w0}}    {e}: {res[e].summary()}")
                print(f"{'':<{w0}}    {'':<{len(e)}}  {res[e].path}")
    print()
    print(f"{len(rows)} scenarios x {len(engines)} engines: " +
          ", ".join(f"{v} {k}" for k, v in sorted(counts.items())))
    if a.json:
        # One line per scenario and engine, for the battery matrix (matrix.py) and the gate.
        with open(a.json, "w") as f:
            for path, name, model, pending, expected, res in results:
                for e in engines:
                    r = res[e]
                    f.write(json.dumps({"spec": path, "name": name, "engine": e, "status": r.status,
                                        "oracle": a.oracle, "summary": r.summary(limit=12),
                                        "episodes": getattr(r, "episodes", {}),
                                        **({"sample_limit": r.sample_limit} if getattr(r, "sample_limit", None) else {}),
                                        **({"server_test": r.server_test} if getattr(r, "server_test", None) else {}),
                                        "test": r.path}) + "\n")
        if server_checks and os.path.realpath(os.path.dirname(a.json)) == os.path.realpath(
                os.path.join(server_checks, "evidence")) and os.path.basename(a.json) != "timings.json":
            with open(os.path.join(server_checks, "evidence", "timings.json"), "w") as f:
                json.dump({"serial_seconds": split - started, "parallel_seconds": finished - split,
                           "profiles": timings}, f, indent=2, sort_keys=True)
                f.write("\n")
    return 1 if bad else 0


def _compact(labs, cluster):
    """Label dicts as few expect label maps as possible: list values expand by product (self pairs
    skipped) and zone labels that follow their node become 'auto'."""
    def zone_auto(d):
        d = dict(d)
        for zk, nk in (("source_zone", "source_node"), ("destination_zone", "destination_node"), ("zone", "node")):
            if zk in d and nk in d and cluster.zone.get(d[nk]) == d[zk]:
                d[zk] = "auto"
        return d

    def fits(group):
        keys = sorted({k for d in group for k in d})
        if any(set(d) != set(keys) for d in group):
            return None
        vals = {k: sorted({d[k] for d in group}) for k in keys}
        m = {k: (v if len(v) > 1 else v[0]) for k, v in vals.items()}
        want = {tuple(sorted(d.items())) for d in group}
        got = {tuple(sorted(zone_auto(d).items())) for d in expand_labels(m, cluster)}
        return m if want == got else None

    labs = [zone_auto(d) for d in labs]
    whole = fits(labs)
    if whole is not None:
        return [whole]
    for pivot in ("source_node", "destination_node", "node"):
        groups = defaultdict(list)
        for d in labs:
            groups[tuple(sorted((k, v) for k, v in d.items() if k != pivot and k not in ("source_zone", "destination_zone")))].append(d)
        out = [fits(g) for g in groups.values()]
        if all(x is not None for x in out) and len(out) < len(labs):
            return out
    return labs


def window_to(last, end):
    """'end' only when the episode was still firing at the last asserted evaluation."""
    return "end" if last >= end else sim.fmt(last)


def suggest(sc, ruleset, engines, outdir):
    """Expect entries equal to what fires: one entry where every engine agrees within one
    evaluation, engine-tagged entries where they do not."""
    ev = sc.cluster.eval
    end = sc.assert_to - sc.t0
    world = sim.simulate(sc)
    per = {e: windows(observe(sc, ruleset, e, outdir, world), sc) for e in engines}
    static = ruleset.labels
    groups = defaultdict(list)
    for k in sorted(set().union(*[set(w) for w in per.values()])):
        eps = {e: per[e].get(k, []) for e in engines}
        first = eps[engines[0]]
        same = all(len(v) == len(first) and all(abs(a - x) <= ev and abs(b - y) <= ev
                                               for (a, b), (x, y) in zip(v, first)) for v in eps.values())
        alert, labels = k
        lab = {kk: vv for kk, vv in labels if static.get(alert, {}).get(kk) != vv}
        for e in ([None] if same else engines):
            for f, t in (first if same else eps[e]):
                to = window_to(t, end)
                groups[(f, alert, sim.fmt(f), to, e or "")].append(lab)
    entries = []
    for (_, alert, f, to, e), labs in sorted(groups.items()):
        for m in _compact(labs, sc.cluster):
            ent = {"alert": alert, "labels": m, "from": f, "to": to}
            if e:
                ent["engine"] = e
            entries.append(ent)
    return entries


def cmd_observe(a):
    sc = sim.Scenario.load(a.scenario)
    ruleset = RuleSet.load(a.rules)
    engines = [e for e in a.engines.split(",") if e]
    entries = suggest(sc, ruleset, engines, a.out)
    if not entries:
        print("expect_silent: true")
    else:
        print(yaml.safe_dump({"expect": entries}, sort_keys=False, default_flow_style=None, width=200), end="")
    return 0


def trace(sc, ruleset, engine, outdir, expr, world=None):
    """[(t relative to the event, got text)] of expr at every evaluation of the assert range: each
    evaluation asserts an empty result, so the tool prints what it got wherever there is any."""
    os.makedirs(outdir, exist_ok=True)
    world = world or sim.simulate(sc)
    rplan = []
    t = -(-sc.assert_from // sc.cluster.eval) * sc.cluster.eval
    while t <= sc.assert_to:
        rplan.append((t, expr, None, None))
        t += sc.cluster.eval
    base = copy.copy(sc)
    base.expect, base.expect_records, base.alerts_asserted = [], [], False
    path, _ = write_test(base, world, ruleset, engine, outdir)
    with open(path) as f:
        text = f.read()
    cases = "".join(f'      - expr: {json.dumps(e)}\n        eval_time: {t}s\n        exp_samples: []\n'
                    for t, e, _, _ in rplan)
    text = text.replace("    metricsql_expr_test:\n" if engine == "vmalert" else "    promql_expr_test:\n",
                        ("    metricsql_expr_test:\n" if engine == "vmalert" else "    promql_expr_test:\n") + cases, 1)
    with open(path, "w") as f:
        f.write(text)
    _, out = run_tool(engine, path, external_labels=sc.vm_external_labels)
    got = {r["t"]: r["got"] for r in parse_expr_failures(out) if r["expr"] == expr}
    return [(t - sc.t0, got.get(t, "")) for t, _, _, _ in rplan]


def cmd_trace(a):
    sc = sim.Scenario.load(a.scenario)
    ruleset = RuleSet.load(a.rules)
    world = sim.simulate(sc)
    for engine in [e for e in a.engines.split(",") if e]:
        print(f"== {engine}: {a.expr}")
        for t, got in trace(sc, ruleset, engine, a.out, a.expr, world):
            print(f"{sim.fmt(t):>8}  {got}")
    return 0


def cmd_emit(a):
    ruleset = RuleSet.load(a.rules)
    os.makedirs(a.out, exist_ok=True)
    for f in scenario_specs(a.scenarios):
        sc = sim.Scenario.load(f)
        world = sim.simulate(sc)
        for engine in sc.engines:
            path, n = write_test(sc, world, ruleset, engine, a.out)
            print(f"{path}  ({n} assertions)")
    return 0


def cmd_render(a):
    if a.scenario:
        sc = sim.Scenario.load(a.scenario)
        res, ev, extra = render_settings(sc)
        print(render_rules(a.chart, a.out, res, ev, extra, sc.console))
    else:
        print(render_rules(a.chart, a.out, a.resolution))
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("render")
    p.add_argument("--chart", default=os.path.normpath(os.path.join(HERE, "..", "..", "charts", "kconmon-ng")))
    p.add_argument("--out", required=True)
    p.add_argument("--resolution", default="15s", help="prometheusRule.resolution of the render")
    p.add_argument("--for", dest="scenario", metavar="SCENARIO",
                   help="render what this 3.0 scenario runs against (resolution, evaluation, checkers, detail)")
    p.set_defaults(fn=cmd_render)
    for name, fn in (("run", cmd_run), ("emit", cmd_emit)):
        p = sub.add_parser(name)
        p.add_argument("--rules", required=name == "emit")
        p.add_argument("--out", required=True)
        p.add_argument("scenarios", nargs="*")
        if name == "run":
            p.add_argument("--chart", help="render the rules of each 3.0 scenario from this chart: its "
                                           "resolution max(scrape, dedup), evaluation interval and checkers")
            p.add_argument("-j", "--jobs", type=int, default=os.cpu_count() or 4)
            p.add_argument("--engines", default="prometheus,vmalert")
            p.add_argument("-k", default="", help="only scenario paths containing this substring")
            p.add_argument("--exclude", action="append", default=[], metavar="SUBSTR",
                           help="leave out scenario paths containing this substring (e.g. /rv- for the harvested probes)")
            p.add_argument("--shard", type=shard, default="1/1", metavar="K/N",
                           help="run one of N cost-balanced shards of selected profiles (one-based)")
            p.add_argument("--slow", action="store_true", help="include scenarios tagged slow")
            p.add_argument("-v", "--verbose", action="store_true", help="print XFAIL details too")
            p.add_argument("--rules-for", action="append", default=[], metavar="MODEL=PATH",
                           help="rule file for the scenarios of one model (run.sh pins 2.5.2 to baseline/)")
            p.add_argument("--oracle", choices=ORACLES, default=os.environ.get("ALERT_SIM_ORACLE", "tolerance"),
                           help="tolerance: every evaluation outside a boundary's one-evaluation zone; episodes: "
                                "one firing episode per expected series inside its window, nothing else of that "
                                "name at any time (ALERT_SIM_ORACLE)")
            p.add_argument("--json", help="write one JSON line per scenario and engine to this file")
        p.set_defaults(fn=fn)
    p = sub.add_parser("trace", help="print an expression's result at every evaluation, per engine")
    p.add_argument("--rules", required=True)
    p.add_argument("--out", required=True)
    p.add_argument("--engines", default="prometheus,vmalert")
    p.add_argument("--expr", required=True)
    p.add_argument("scenario")
    p.set_defaults(fn=cmd_trace)
    p = sub.add_parser("rows", help="every pending, ignore and engine pin names a row of backlog.yaml")
    p.add_argument("scenarios", nargs="*")
    p.set_defaults(fn=cmd_rows)
    p = sub.add_parser("canon-report", help="model 3.0 pair series merged from directions with different windows")
    p.add_argument("scenarios", nargs="*")
    p.set_defaults(fn=cmd_canon_report)
    p = sub.add_parser("observe")
    p.add_argument("--rules", required=True)
    p.add_argument("--out", required=True)
    p.add_argument("--engines", default="prometheus,vmalert")
    p.add_argument("scenario")
    p.set_defaults(fn=cmd_observe)
    a = ap.parse_args(argv)
    return a.fn(a)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except sim.SpecError as error:
        sys.exit(str(error))
