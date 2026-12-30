#!/usr/bin/env python3
"""Record dependencies of the rendered rules: who reads what, record depth, self-readers, windows, size.

  deps.py graph RENDER                    every rule with the kconmon: records it reads and how
  deps.py readers RENDER NAME...          every rule that reads NAME (a record), directly or through
                                          other records, with its scope: the reader list of a card
  deps.py define-readers CHART DEFINE...  the rules whose expression carries the output of a Helm define
                                          (the define's output is marked in a copy of the chart), and their
                                          readers
  deps.py state RENDER                    the state numbers lint.py --budget checks

RENDER is `helm template` output or a rules file. Started as the Fable architecture review's probe
(persist/probes/fable-architecture/deps.py).
"""
import argparse
import os
import re
import shutil
import subprocess
import sys
import tempfile
from collections import defaultdict

import yaml

RANGE_FNS = ("max_over_time|last_over_time|min_over_time|avg_over_time|sum_over_time|count_over_time|"
             "quantile_over_time|increase|rate|changes|resets|absent_over_time|present_over_time")
READ = re.compile(r"(?:(" + RANGE_FNS + r")\(\s*)?(kconmon:[a-z0-9_:]+)(\{[^}]*\})?(\[[^\]]+\])?(\s*offset\s+[0-9a-z]+)?")
WINDOW = re.compile(r"\[(\d+(?:ms|[smhdwy])(?:\d+(?:ms|[smhdwy]))*)(?::(\d+(?:ms|[smhdwy])(?:\d+(?:ms|[smhdwy]))*)?)?\]")
SCOPE_FAMILY = {"cluster": "group", "zones": "group", "nodes": "group", "node": "node", "pair": "pair",
                "target": "target", "agent": "agent", "self": "self"}


class Rule:
    __slots__ = ("group", "index", "name", "kind", "expr", "labels")

    def __init__(self, group, index, rule):
        self.group, self.index = group, index
        self.name = rule.get("record") or rule.get("alert")
        self.kind = "R" if "record" in rule else "A"
        self.expr = str(rule.get("expr", ""))
        self.labels = rule.get("labels") or {}


def load(path):
    """The rules of a render or rules file, in file order."""
    with open(path) as f:
        docs = [d for d in yaml.safe_load_all(f) if d]
    groups = []
    for d in docs:
        if d.get("kind") == "PrometheusRule":
            groups += d["spec"]["groups"]
        elif "groups" in d:
            groups += d["groups"]
    return [Rule(g.get("name"), i, r) for g in groups for i, r in enumerate(g.get("rules") or [])]


def reads(expr):
    """{record: {how}}: the kconmon: records expr reads, how being the function and window around it."""
    out = defaultdict(set)
    for m in READ.finditer(expr):
        fn, rec, _, win, off = m.groups()
        out[rec].add((fn or "instant") + (win or "") + ((" " + off.strip()) if off else ""))
    return out


class Graph:
    def __init__(self, rules):
        self.rules = rules
        self.recorded = {r.name for r in rules if r.kind == "R"}
        self.deps = defaultdict(set)      # rule name -> records it reads (union over its definitions)
        for r in rules:
            self.deps[r.name] |= set(reads(r.expr))
        self.users = defaultdict(set)     # record -> rule names reading it
        for n, ds in self.deps.items():
            for d in ds:
                self.users[d].add(n)
        self._depth = {}

    def self_readers(self):
        return sorted(n for n in self.recorded if n in self.deps[n])

    def depth(self, name):
        """Longest chain of records under name: a record over raw series is 1, an alert reading only raw
        series 0. A record's read of itself (a latch) does not add depth, and a chain never passes a record
        twice (records that read each other)."""
        return self._depth_of(name, ())

    def _cycle(self, name):
        """The records that read name and that name reads, through any chain: its strongly connected
        component without name's own self-read; empty for a record in no loop."""
        if not hasattr(self, "_reach"):
            self._reach = {}
            for r in sorted(self.recorded):
                seen, todo = set(), [r]
                while todo:
                    for x in self.deps[todo.pop()]:
                        if x in self.recorded and x not in seen:
                            seen.add(x)
                            todo.append(x)
                self._reach[r] = seen
        if name not in self.recorded:
            return frozenset()
        return frozenset(x for x in self._reach[name] if x != name and name in self._reach[x])

    def _depth_of(self, name, stack):
        # A record in a loop has a longest chain that depends on which of its loop's records the chain
        # above it already passed; outside a loop nothing under it can reach the stack. The key holds
        # exactly that, so the answer does not depend on which record was asked first.
        key = (name, frozenset(s for s in stack if s in self._cycle(name)))
        if key in self._depth:
            return self._depth[key]
        d = 0
        for x in sorted(self.deps[name]):
            if x in self.recorded and x != name and x not in stack:
                d = max(d, self._depth_of(x, stack + (name,)))
        d += 1 if name in self.recorded else 0
        self._depth[key] = d
        return d

    def readers(self, names, transitive=True):
        """{rule name: path}: every rule reading one of names, with the record chain it reads them through."""
        out, todo = {}, [(n, n) for n in names]
        while todo:
            name, path = todo.pop()
            for u in sorted(self.users.get(name, ())):
                if u in out or u in names:
                    continue
                out[u] = path
                if transitive and u in self.recorded:
                    todo.append((u, f"{path} <- {u}"))
        return out


def scope_of(rules):
    return {r.name: str(r.labels.get("scope", "")) for r in rules if r.kind == "A"}


def windows(expr):
    return {m.group(0) for m in WINDOW.finditer(expr)}


def state(rules):
    """The numbers of the state budget (Fable R3): records, self-readers, distinct windows, and per alert
    its record depth and expression bytes (the largest of its definitions)."""
    g = Graph(rules)
    alerts = {}
    for r in rules:
        if r.kind != "A":
            continue
        a = alerts.setdefault(r.name, {"depth": 0, "bytes": 0})
        a["depth"] = max(a["depth"], g.depth(r.name))
        a["bytes"] = max(a["bytes"], len(r.expr.encode()))
    return {"records": len(g.recorded), "self_readers": g.self_readers(),
            "windows": len(set().union(*(windows(r.expr) for r in rules)) if rules else 0),
            "alerts": dict(sorted(alerts.items()))}


def cmd_graph(a):
    rules = load(a.render)
    where = {r.name: (r.group, r.index) for r in rules if r.kind == "R"}
    for r in rules:
        rs = reads(r.expr)
        print(f"{r.kind} {r.group}:{r.index:02d} {r.name}  {'<<SELFREF>>' if r.name in rs else ''}")
        for rec, hows in rs.items():
            rg, ri = where.get(rec, ("?", -1))
            rel = ("SELF" if rec == r.name else "same-group-earlier" if rg == r.group and ri < r.index
                   else "same-group-LATER" if rg == r.group else rg)
            print(f"    {rec} [{rel}] via {sorted(hows)}")
    return 0


def print_readers(rules, names):
    g = Graph(rules)
    scope = scope_of(rules)
    found = g.readers(set(names))
    if not found:
        print("no readers")
    for n, path in sorted(found.items(), key=lambda kv: (kv[0] not in scope, SCOPE_FAMILY.get(scope.get(kv[0]), "~"), kv[0])):
        kind = "alert" if n in scope else "record"
        fam = SCOPE_FAMILY.get(scope.get(n), "-") if n in scope else "-"
        print(f"{kind:6} {fam:6} {n}  reads {path}")
    return 0


def cmd_readers(a):
    return print_readers(load(a.render), a.names)


def _render(chart, out):
    """The alert-sim render (every rule block on, resolution 15s): (ok, error text)."""
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "alert-sim"))
    import gen  # noqa: PLC0415
    try:
        gen.render_rules(chart, out)
        return True, ""
    except RuntimeError as e:
        return False, str(e)


def cmd_define_readers(a):
    rc = 0
    with tempfile.TemporaryDirectory(prefix="deps-") as tmp:
        for name in a.defines:
            chart = os.path.join(tmp, "chart")
            shutil.rmtree(chart, ignore_errors=True)
            shutil.copytree(a.chart, chart)
            marker = "kconmon_deps_marker_" + re.sub(r"\W", "_", name)
            hit = 0
            for root, _, files in os.walk(os.path.join(chart, "templates")):
                for fn in files:
                    p = os.path.join(root, fn)
                    text = open(p).read()
                    new, n = re.subn(r'(\{\{-?\s*define\s+"' + re.escape(name) + r'"\s*-?\}\})', r"\1" + marker + " ", text)
                    if n:
                        hit += n
                        open(p, "w").write(new)
            if not hit:
                print(f"{name}: no such define")
                rc = 1
                continue
            path = os.path.join(tmp, "render.yaml")
            ok, err = _render(chart, path)
            if not ok:
                print(f"{name}: the chart does not render with the define's output marked (it is parsed as a value, "
                      f"not pasted into an expression): read its callers by hand\n  {err.strip().splitlines()[-1][:300]}")
                rc = 1
                continue
            rules = load(path)
            direct = sorted({r.name for r in rules if marker in r.expr})
            print(f"== {name}: {len(direct)} rules carry it")
            for n in direct:
                print(f"   {n}")
            clean = rules
            for r in clean:
                r.expr = r.expr.replace(marker + " ", "")
            recs = [n for n in direct if n.startswith("kconmon:")]
            if recs:
                print(f"== readers of the records among them")
                print_readers(clean, recs)
    return rc


def cmd_state(a):
    print(yaml.safe_dump(state(load(a.render)), sort_keys=False), end="")
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("graph")
    p.add_argument("render")
    p.set_defaults(fn=cmd_graph)
    p = sub.add_parser("readers")
    p.add_argument("render")
    p.add_argument("names", nargs="+")
    p.set_defaults(fn=cmd_readers)
    p = sub.add_parser("define-readers")
    p.add_argument("chart")
    p.add_argument("defines", nargs="+")
    p.set_defaults(fn=cmd_define_readers)
    p = sub.add_parser("state")
    p.add_argument("render")
    p.set_defaults(fn=cmd_state)
    a = ap.parse_args(argv)
    return a.fn(a)


if __name__ == "__main__":
    sys.exit(main())
