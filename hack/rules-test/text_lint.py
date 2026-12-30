#!/usr/bin/env python3
"""Lint the alert texts of a rendered rule file against the 3.0 text standard.

  summary      one line, about 70 characters at most, "<object>: <what>, <how much>", no linking verbs;
               a node list carries at most five names (the summary caps it) and the full list in a
               `nodes` or `zones` annotation; a count of nodes, sources or agents comes with that list
  description  one line, 110 characters at most, the same for every series: no label templating
  annotations  summary, description, runbook_url, nodes, zones, investigateUrl; direction and scale
               belong in the summary

Lengths are estimates: a label prints as 12 characters (a node name such as `node-name-04`), a value as
3, a humanized percentage as 5, the names of a capped list not at all. The standard says "about", so the
limits carry a five-character margin: 75 and 115.

Usage: text_lint.py [--check NAME]... FILE...  (rendered PrometheusRule or rule groups). Exit 1 on any finding.
"""
import re
import sys

import yaml

SUMMARY_MAX = 75
DESCRIPTION_MAX = 115
ALLOWED = {"summary", "description", "runbook_url", "nodes", "zones", "investigateUrl"}
ACTION = re.compile(r"{{-?(.*?)-?}}", re.S)
LINKING = re.compile(r"\b(is|are|was|were|has been|have been)\b", re.I)
CAP = re.compile(r"\b(le|lt) \(len \$\w+\) \d+")
# A summary that prints node or zone names from a query is a list: capped, with the full list beside it.
# Other query loops (a value, a bounded set of reasons) are not.
NAMES = re.compile(r"\.Labels\.(node|source_node|destination_node|zone|source_zone|destination_zone)\b")
# A count printed as "<n> nodes" (the alert value or a list's length) is a node list given as a number.
COUNT = re.compile(r"{{-?\s*(\$value|len \$\w+)\s*-?}}\s+(nodes|sources|agents)\b")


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


def action_width(body):
    if "$labels." in body:
        return 12
    if "humanizePercentage" in body:
        return 5
    if re.search(r"(\$value|\.Value)\b", body):
        return 3
    if re.search(r"^\s*len \$\w+\s*$", body):
        return 1
    return 0


def static_text(s):
    return ACTION.sub("", s)


def tokens(s):
    pos = 0
    for m in ACTION.finditer(s):
        if m.start() > pos:
            yield "text", s[pos:m.start()]
        yield "action", m.group(1).strip()
        pos = m.end()
    if pos < len(s):
        yield "text", s[pos:]


def estimate(s):
    """Printed width of the longest branch: an if/else prints one of its branches, not both."""
    def walk(it, stop):
        width, branches = 0, []
        for kind, body in it:
            if kind == "text":
                width += len(body)
                continue
            word = body.split()[0] if body.split() else ""
            if word in ("if", "with"):
                width += walk(it, True)
            elif word in ("range", "define", "block"):
                width += walk(it, False)
            elif word == "else" and stop:
                branches.append(width)
                width = 0
            elif word == "end":
                return max(branches + [width])
            else:
                width += action_width(body)
        return max(branches + [width])
    return walk(iter(list(tokens(s))), False)


def lint_rule(rule):
    ann = rule.get("annotations") or {}
    out = []
    summary = ann.get("summary")
    description = ann.get("description")
    if not summary:
        out.append(("summary-missing", "no summary"))
    else:
        if "\n" in summary.strip():
            out.append(("summary-one-line", "summary spans lines"))
        if estimate(summary) > SUMMARY_MAX:
            out.append(("summary-length", f"about {estimate(summary)} characters, standard {SUMMARY_MAX}"))
        if ":" not in static_text(summary):
            out.append(("summary-object", "no '<object>:' in the summary"))
        if LINKING.search(static_text(summary)):
            out.append(("summary-linking-verb", f"linking verb in {static_text(summary).strip()!r}"))
        named = "query" in summary and NAMES.search(summary)
        if COUNT.search(summary) and not named:
            out.append(("summary-count-names", "a count of nodes without their names (up to five inline, all "
                                               "in a `nodes` annotation)"))
        if named:
            if not CAP.search(summary):
                out.append(("summary-list-cap", "a list in the summary without a cap on its length"))
            if not ({"nodes", "zones"} & set(ann)):
                out.append(("summary-list-annotation", "a list in the summary without a nodes/zones annotation"))
    if not description:
        out.append(("description-missing", "no description"))
    else:
        if "\n" in description.strip():
            out.append(("description-one-line", "description spans lines"))
        if "{{" in description:
            out.append(("description-labels", "templating in the description: it must be the same for every series"))
        elif len(description.strip()) > DESCRIPTION_MAX:
            out.append(("description-length", f"{len(description.strip())} characters, standard {DESCRIPTION_MAX}"))
    for k in sorted(set(ann) - ALLOWED):
        out.append(("extra-annotation", f"annotation {k!r}: direction and scale belong in the summary"))
    return out


def lint_file(path):
    found = []
    for g in load_groups(path):
        for r in g.get("rules") or []:
            if "alert" in r:
                found += [(r["alert"], check, detail) for check, detail in lint_rule(r)]
    return found


def main(argv):
    # --check NAME (repeatable): only these checks, for a gate that holds the render to the rules it has
    # already met while the older findings wait for the docs pass.
    only = set()
    while len(argv) > 1 and argv[0] == "--check":
        only.add(argv[1])
        argv = argv[2:]
    if not argv:
        print(__doc__)
        return 2
    found = []
    for path in argv:
        found += [f for f in lint_file(path) if not only or f[1] in only]
    for alert, check, detail in found:
        print(f"{alert}: {check}: {detail}")
    return 1 if found else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
