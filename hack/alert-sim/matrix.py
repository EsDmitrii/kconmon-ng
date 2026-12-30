#!/usr/bin/env python3
"""Battery matrices (process-redesign.md 2.4 "Base matrix"): run a family battery against a chart, store the
result keyed by the chart's tree hash, and diff two matrices.

  matrix.py run MANIFEST (--chart CHART | --rev COMMIT) --store DIR [--tier 1|2] [-j 3] [--extra SCENARIO...]
      -> DIR/<key>/<family>-t<tier>.json and .md; prints the matrix path
  matrix.py diff BASE.json HEAD.json [--md OUT]
      -> every cell that moved; exit 1 when a cell green on the base is red on the head

key = <hash of the chart directory>-<hash of sim.py and gen.py>: a cell's result depends on the rules and
the model, nothing else. Cells already stored under the key with the same content are not run again, so
the coordinator's base matrix of an integ head serves every lane gated against it.
Green is PASS or XPASS; red is FAIL, ERROR or a pending/known cell (XFAIL, KNOWN) on the base.
"""
import argparse
import hashlib
import json
import os
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import battery  # noqa: E402

GREEN = {"PASS", "XPASS"}
RED = {"FAIL", "ERROR"}


def dir_hash(path):
    """sha256 over the relative paths and contents of every file under path (a git-independent tree hash,
    so an exported base and a worktree with staged changes hash alike when their files do)."""
    h = hashlib.sha256()
    for root, dirs, files in os.walk(path):
        dirs.sort()
        for f in sorted(files):
            p = os.path.join(root, f)
            h.update(os.path.relpath(p, path).encode() + b"\0")
            with open(p, "rb") as fh:
                h.update(fh.read() + b"\0")
    return h.hexdigest()


def harness_hash():
    h = hashlib.sha256()
    for f in ("sim.py", "gen.py"):
        with open(os.path.join(HERE, f), "rb") as fh:
            h.update(fh.read())
    return h.hexdigest()


def key_for(chart):
    return f"{dir_hash(chart)[:16]}-{harness_hash()[:8]}"


def run_cells(files, chart, out, jobs, engines):
    """gen.py run --oracle episodes over files; {spec: {engine: (status, summary)}}."""
    os.makedirs(out, exist_ok=True)
    js = os.path.join(out, "run.jsonl")
    cmd = [sys.executable, os.path.join(HERE, "gen.py"), "run", "--chart", chart, "--out", out,
           "--rules-for", f"2.5.2={os.path.join(HERE, 'baseline', 'rules-2.5.2.yaml')}",
           "--engines", engines, "--oracle", "episodes", "--slow", "-j", str(jobs), "--json", js, *files]
    p = subprocess.run(cmd, capture_output=True, text=True)
    with open(os.path.join(out, "run.log"), "w") as f:
        f.write(p.stdout + p.stderr)
    res = {}
    if not os.path.exists(js):
        raise SystemExit(f"gen.py run wrote no results (exit {p.returncode}); see {out}/run.log:\n{p.stderr[-2000:]}")
    with open(js) as f:
        for line in f:
            r = json.loads(line)
            res.setdefault(r["spec"], {})[r["engine"]] = (r["status"], r["summary"])
    return res


def cmd_run(a):
    m = battery.load_manifest(a.manifest)
    family = m["family"]
    if a.rev:
        # The chart as committed at REV (an integ head): the coordinator's base matrix.
        d = tempfile.mkdtemp(prefix="matrix-rev-", dir=a.work)
        root = os.path.dirname(os.path.dirname(HERE))
        p = subprocess.run(["git", "-C", root, "archive", a.rev, "charts/kconmon-ng"], capture_output=True)
        if p.returncode:
            raise SystemExit(f"git archive {a.rev}: {p.stderr.decode(errors='replace').strip()}")
        subprocess.run(["tar", "-x", "-C", d], input=p.stdout, check=True)
        a.chart = os.path.join(d, "charts", "kconmon-ng")
    if not a.chart:
        raise SystemExit("give --chart or --rev")
    chart = os.path.abspath(a.chart)
    key = key_for(chart)
    kdir = os.path.join(a.store, key)
    cdir = os.path.join(kdir, "cells")
    os.makedirs(cdir, exist_ok=True)
    work = tempfile.mkdtemp(prefix=f"battery-{family}-", dir=a.work)
    cells, skipped, notes = battery.generate(m, a.tier)
    index = battery.write_cells(cells, os.path.join(work, "cells"))
    extra = []
    for spec in a.extra:
        # A file without @ is the file and each of its profiles, as run.sh runs it.
        extra.append(spec)
        if "@" not in os.path.basename(spec):
            extra += [f"{spec}@{p}" for p in battery.sim.Scenario.profiles_of(spec)]
    for spec in extra:
        # Scenarios that run as they are (a card table, a reader family's tier 1).
        path, _, prof = spec.partition("@")
        with open(path, "rb") as f:
            h = hashlib.sha256(f.read() + prof.encode()).hexdigest()[:16]
        rel = os.path.relpath(path, battery.SCENARIOS) if path.startswith(battery.SCENARIOS) else path
        index.append({"id": rel.replace("/", "~") + (f"@{prof}" if prof else ""), "op": "scenario",
                      "path": spec, "hash": h, "base": rel, "profile": prof or None, "anchor": None})
    todo, results = [], {}
    for c in index:
        cache = os.path.join(cdir, f"{c['id']}.{c['hash']}.json")
        if os.path.exists(cache):
            with open(cache) as f:
                results[c["id"]] = json.load(f)
        else:
            todo.append(c)
    if todo:
        print(f"running {len(todo)} of {len(index)} cells against {chart} (key {key})", flush=True)
        # gen.py runs a plain file with all its profiles: pass FILE@PROFILE only where FILE is not passed.
        plain = {c["path"] for c in todo if "@" not in os.path.basename(c["path"])}
        files = sorted({c["path"] for c in todo if c["path"] in plain or c["path"].partition("@")[0] not in plain})
        got = run_cells(files, chart, os.path.join(work, "out"), a.jobs, a.engines)
        for c in todo:
            r = got.get(c["path"]) or got.get(c["path"].partition("@")[0])
            if r is None:
                r = {e: ("ERROR", "no result") for e in a.engines.split(",")}
            entry = {"id": c["id"], "op": c["op"], "base": c["base"], "anchor": c.get("anchor"),
                     "known": c.get("known"),
                     "engines": {e: {"status": s, "summary": t} for e, (s, t) in r.items()}}
            with open(os.path.join(cdir, f"{c['id']}.{c['hash']}.json"), "w") as f:
                json.dump(entry, f)
            results[c["id"]] = entry
    matrix = {"key": key, "chart": chart, "family": family, "tier": a.tier, "manifest": os.path.abspath(a.manifest),
              "caps": battery.capabilities(), "skipped": skipped, "notes": notes,
              "cells": {c["id"]: results[c["id"]] for c in index}}
    out = os.path.join(kdir, f"{family}-t{a.tier}{'-' + a.name if a.name else ''}.json")
    with open(out, "w") as f:
        json.dump(matrix, f, indent=1)
    with open(out[:-5] + ".md", "w") as f:
        f.write(render_md(matrix))
    counts = {}
    for c in matrix["cells"].values():
        for e in c["engines"].values():
            counts[e["status"]] = counts.get(e["status"], 0) + 1
    print(f"{len(index)} cells: " + ", ".join(f"{v} {k}" for k, v in sorted(counts.items())))
    print(out)
    return 0


def render_md(matrix):
    lines = [f"# Battery matrix: {matrix['family']} tier {matrix['tier']}", "",
             f"key `{matrix['key']}`, chart `{matrix['chart']}`", "",
             "| cell | op | prometheus | vmalert | first finding |", "|---|---|---|---|---|"]
    for cid, c in sorted(matrix["cells"].items()):
        e = c["engines"]
        p, v = e.get("prometheus", {}), e.get("vmalert", {})
        find = next((x.get("summary", "") for x in (p, v) if x.get("status") not in GREEN), "")
        lines.append(f"| {cid} | {c['op']} | {p.get('status', '-')} | {v.get('status', '-')} | {find[:160]} |")
    if matrix.get("skipped"):
        lines += ["", "Not generated:", ""] + [f"- {s[0]} {s[1]}: {s[2]}" for s in matrix["skipped"]]
    return "\n".join(lines) + "\n"


def diff(base, head):
    """(regressions, moved, new): lists of (cell, engine, base status, head status, head finding)."""
    reg, moved, new = [], [], []
    for cid, c in sorted(head["cells"].items()):
        b = base["cells"].get(cid)
        for eng, he in c["engines"].items():
            hs = he["status"]
            if b is None or eng not in b["engines"]:
                new.append((cid, eng, "-", hs, he.get("summary", "")))
                continue
            bs = b["engines"][eng]["status"]
            if bs in GREEN and hs not in GREEN:
                reg.append((cid, eng, bs, hs, he.get("summary", "")))
            elif bs != hs or (hs not in GREEN and b["engines"][eng].get("summary") != he.get("summary")):
                moved.append((cid, eng, bs, hs, he.get("summary", "")))
    return reg, moved, new


def cmd_diff(a):
    with open(a.base) as f:
        base = json.load(f)
    with open(a.head) as f:
        head = json.load(f)
    reg, moved, new = diff(base, head)
    lines = [f"# Matrix diff: {head['family']} tier {head['tier']}", "",
             f"base `{base['key']}`, head `{head['key']}`: {len(head['cells'])} cells, {len(reg)} green to red, "
             f"{len(moved)} moved, {len(new)} without a base result", ""]
    for title, rows in (("Green on the base, red on the head (regressions)", reg), ("Moved", moved),
                        ("No base result", new)):
        if rows:
            lines += [f"## {title}", "", "| cell | engine | base | head | head finding |", "|---|---|---|---|---|"]
            lines += [f"| {r[0]} | {r[1]} | {r[2]} | {r[3]} | {r[4][:200]} |" for r in rows]
            lines.append("")
    text = "\n".join(lines) + "\n"
    if a.md:
        with open(a.md, "w") as f:
            f.write(text)
    print(text, end="")
    return 1 if reg or new else 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("run")
    p.add_argument("manifest")
    p.add_argument("--chart", help="the chart directory to render the rules from")
    p.add_argument("--rev", help="instead of --chart: the chart as committed at this revision of this repository")
    p.add_argument("--store", required=True)
    p.add_argument("--tier", type=int, choices=(1, 2), default=2)
    p.add_argument("-j", "--jobs", type=int, default=3)
    p.add_argument("--engines", default="prometheus,vmalert")
    p.add_argument("--extra", nargs="*", default=[], help="scenarios run as they are, as cells of the matrix")
    p.add_argument("--name", default="", help="suffix of the matrix file (several matrices of one family)")
    p.add_argument("--work", default=None, help="where generated cells and tool files go (default: TMPDIR)")
    p.set_defaults(fn=cmd_run)
    p = sub.add_parser("diff")
    p.add_argument("base")
    p.add_argument("head")
    p.add_argument("--md")
    p.set_defaults(fn=cmd_diff)
    a = ap.parse_args(argv)
    return a.fn(a)


if __name__ == "__main__":
    sys.exit(main())
