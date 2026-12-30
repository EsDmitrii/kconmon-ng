#!/usr/bin/env python3
"""The hand-over gate of process-redesign.md 2.5: hack/gate.sh TASK BASE [options].

Runs on the worktree it lives in, against the commit BASE (integ). Writes, under
$GATE_PERSIST/handoff/TASK/: review.diff, gate-TASK.json (every step with pass/fail/skip and why) and
matrix.md (the matrix diffs). Exit 0 only when every step passes or is n/a for the task.

  1 tree      `git add -A`, `git write-tree`; the diff against BASE is not empty; review.diff; if the task
              has commits, the battery commit precedes the first template change
  2 owner     every changed file belongs to the task's families in hack/ownership (or `any`)
  3 static    helm lint, rules-test/render-and-test.sh (both engines), chart-render-check.py, alert-sim
              rows (pins name a backlog row), lint.py --budget on the alert-sim render: BASE's
              state-budget.yaml, measured section plus the delta of the task's card (battery `card:`,
              else the card whose `tasks:` lists the task); every lint run of the step, render-and-test.sh's
              too, lets that budget's and card's self-readers read themselves in kconmon-verdicts
  4 card      every cell of battery/TASK.yaml `cells:` PASS on both engines by the episode oracle.
              With --step L1[,L2] only
              the cells of those steps and the cells without a step must PASS; a cell of another step
              (`{cell: FILE[@PROFILE], step: ID}`) may stay red or KNOWN but must not go green to red
              against the same cell on BASE
  5 battery   the family battery (battery/FAMILY.yaml, tier 2) on BASE and on the head: no cell green to
              red; every moved cell listed
  6 readers   tier 1 of each family in battery/TASK.yaml `readers:`, the same diff; a family with no
              battery/FAMILY.yaml runs its scenario directories (hack/ownership) instead: each 3.0 base
              scenario at 15s as written, both engines, episode oracle, BASE against the head
  7 mutants   each mutant of battery/TASK.yaml turns its cell red; with --step only the mutants of those
              steps run (a mutant's step is its `step:`, else its cell's). An engine ERROR on the mutated
              render can count as a kill (reported killed-by-error). Missing runs, timeouts and unresolved
              sample limits are errors.
  8 go/web    go test (no e2e) if Go changed; the web tests if web/ changed
  9 docs      docs-delta/TASK.md exists in the SDD directory; nothing under docs/ changed

Steps 1-3 stop the gate when they fail (no battery runs on a broken render); 4-9 all run.
Env: PYTHON, VMALERT_TOOL, GATE_PERSIST (default: the directory above wt/), GATE_SDD (docs-delta's parent),
GATE_STORE (matrix store, default GATE_PERSIST/matrices), GATE_JOBS (alert-sim -j, default 3).
"""
import argparse
import fnmatch
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
# Approved 3.0.0 bootstrap only for base trees predating the first tracked budget.
INITIAL_BUDGET_SHA256 = "661f9ae2570d33767fdf59e1b97ddcb75a7bd88520c9037ca58edacf720490f8"
ROOT = os.path.dirname(HERE)
SIM = os.path.join(HERE, "alert-sim")
CHART = os.path.join(ROOT, "charts", "kconmon-ng")
SDD_RELATIVE = os.path.join(".superpowers", "sdd", "2026-10-25-kconmon-ng-3.0.0-alerting")
TEMPLATE_RE = re.compile(r"^charts/kconmon-ng/templates/_rules[^/]*\.tpl$")
RULE_FAMILIES = {"core", "node", "degraded", "group_nu", "group_cluster", "levels", "pair", "pmtu", "agent",
                 "target", "self"}


def sh(cmd, cwd=ROOT, env=None, check=False, timeout=None):
    p = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, env=env, timeout=timeout)
    if check and p.returncode:
        raise RuntimeError(f"{' '.join(cmd)}: {p.stderr.strip()[-500:]}")
    return p


def git(*args, check=True):
    return sh(["git", "-C", ROOT, *args], check=check).stdout


def tail(text, n=15):
    return "\n".join(text.strip().splitlines()[-n:])


def battery_mod():
    if SIM not in sys.path:
        sys.path.insert(0, SIM)
    import battery
    return battery


def apply_mutant(m, tmp):
    """Return a private mutated chart and None, or None and the step 7 diagnostic."""
    if not str(m.get("file", "")).startswith("charts/kconmon-ng/"):
        return None, (f"{m.get('id')}: a mutant changes a file of charts/kconmon-ng/, not {m.get('file')!r}")
    d = os.path.join(tmp, "mut", str(m["id"]))
    shutil.rmtree(d, ignore_errors=True)
    shutil.copytree(CHART, os.path.join(d, "charts", "kconmon-ng"))
    rel = os.path.relpath(os.path.join(ROOT, m["file"]), os.path.join(ROOT, "charts", "kconmon-ng"))
    target = os.path.join(d, "charts", "kconmon-ng", rel)
    with open(target) as f:
        text = f.read()
    if text.count(m["old"]) != 1:
        return None, (f"{m['id']}: `old` occurs {text.count(m['old'])} times in {m['file']}, want once")
    with open(target, "w") as f:
        f.write(text.replace(m["old"], m["new"]))
    return os.path.join(d, "charts", "kconmon-ng"), None


def default_sdd():
    """Linked worktrees share the primary checkout's untracked review notes."""
    local = os.path.join(ROOT, SDD_RELATIVE)
    if os.path.isdir(local) or not os.path.isfile(os.path.join(ROOT, ".git")):
        return local
    common = subprocess.check_output(
        ["git", "rev-parse", "--path-format=absolute", "--git-common-dir"], cwd=ROOT, text=True
    ).strip()
    return os.path.join(os.path.dirname(common), SDD_RELATIVE)


class Gate:
    def __init__(self, a):
        self.a = a
        self.task, self.base = a.task, a.base
        self.persist = os.environ.get("GATE_PERSIST") or os.path.dirname(os.path.dirname(ROOT))
        self.sdd = os.environ.get("GATE_SDD") or default_sdd()
        self.out = os.path.join(self.persist, "handoff", self.task)
        self.store = os.environ.get("GATE_STORE") or os.path.join(self.persist, "matrices")
        self.jobs = int(os.environ.get("GATE_JOBS", "3"))
        self.steps = []
        self.matrix_md = []
        self.env = dict(os.environ, PATH=os.path.dirname(sys.executable) + os.pathsep + os.environ.get("PATH", ""),
                        PYTHON=sys.executable, GOMAXPROCS=os.environ.get("GOMAXPROCS", "2"),
                        ALERT_SIM_ISOLATE_REPLAYS="1")
        self.tmp = tempfile.mkdtemp(prefix=f"gate-{self.task}-")
        self.changed = []
        self.manifest = None
        self.families = []
        # --step: the card steps whose cells must pass; None means every cell (the final hand-over).
        self.steps_sel = {s.strip() for s in (getattr(a, "step", None) or "").split(",") if s.strip()} or None

    # -- bookkeeping ---------------------------------------------------------------------------
    def step(self, n, name, status, detail=""):
        self.steps.append({"step": n, "name": name, "status": status, "detail": detail})
        print(f"[{n}] {name}: {status.upper()}" + (f"\n    " + detail.replace("\n", "\n    ") if detail else ""),
              flush=True)
        return status

    def write(self):
        os.makedirs(self.out, exist_ok=True)
        failed = [s for s in self.steps if s["status"] == "fail"]
        res = {"task": self.task, "base": self.base, "tree": getattr(self, "tree", None),
               "base_tree": getattr(self, "base_tree", None), "families": self.families,
               "card_steps": sorted(self.steps_sel) if self.steps_sel else "all",
               "result": "fail" if failed else "pass", "failed_steps": [s["step"] for s in failed],
               "steps": self.steps, "finished": time.strftime("%Y-%m-%dT%H:%M:%S")}
        with open(os.path.join(self.out, f"gate-{self.task}.json"), "w") as f:
            json.dump(res, f, indent=1)
        with open(os.path.join(self.out, "matrix.md"), "w") as f:
            f.write("\n".join(self.matrix_md) if self.matrix_md else "No battery ran.\n")
        return res

    # -- ownership -----------------------------------------------------------------------------
    def ownership(self):
        fams, tasks, anys, pins = {}, {}, [], []
        with open(os.path.join(HERE, "ownership")) as f:
            for line in f:
                line = line.split("#", 1)[0].split()
                if not line:
                    continue
                if line[0] == "family":
                    fams[line[1]] = line[2:]
                elif line[0] == "task":
                    tasks[line[1]] = line[2:]
                elif line[0] == "any":
                    anys += line[1:]
                elif line[0] == "pin":
                    pins += line[1:]
        return fams, tasks, anys, pins

    @staticmethod
    def owns(path, pattern):
        return path.startswith(pattern) if pattern.endswith("/") else fnmatch.fnmatch(path, pattern)

    # -- steps ---------------------------------------------------------------------------------
    def s1_tree(self):
        git("add", "-A")
        self.tree = git("write-tree").strip()
        try:
            self.base_tree = git("rev-parse", f"{self.base}^{{tree}}").strip()
        except RuntimeError as e:
            return self.step(1, "tree", "fail", f"base {self.base!r} does not resolve: {e}")
        diff = git("diff", "--cached", "--binary", self.base)
        self.changed = [x for x in git("diff", "--cached", "--name-only", self.base).splitlines() if x]
        if self.tree == self.base_tree or not diff.strip():
            return self.step(1, "tree", "fail", f"empty: tree {self.tree[:12]} is the base's tree, nothing to review")
        os.makedirs(self.out, exist_ok=True)
        with open(os.path.join(self.out, "review.diff"), "w") as f:
            f.write(diff)
        detail = f"tree {self.tree[:12]} (base {self.base_tree[:12]}), {len(self.changed)} files, review.diff written"
        commits = git("rev-list", "--reverse", f"{self.base}..HEAD").split()
        first_tpl = first_bat = None
        for i, c in enumerate(commits):
            files = git("diff-tree", "--no-commit-id", "--name-only", "-r", c).split()
            if first_tpl is None and any(TEMPLATE_RE.match(x) for x in files):
                first_tpl = i
            if first_bat is None and any(x.startswith("hack/alert-sim/battery/") or
                                         x.startswith("hack/alert-sim/scenarios/") for x in files):
                first_bat = i
        if first_tpl is not None and (first_bat is None or first_bat > first_tpl):
            return self.step(1, "tree", "fail", detail + f"; commit {commits[first_tpl][:10]} changes a rule template "
                                                          "before any battery commit (2.1: battery red on base first)")
        if commits:
            detail += f"; {len(commits)} commits, battery order ok"
        return self.step(1, "tree", "pass", detail)

    def s2_owner(self):
        fams, tasks, anys, pins = self.ownership()
        mpath = os.path.join(SIM, "battery", f"{self.task}.yaml")
        if os.path.exists(mpath):
            import yaml
            with open(mpath) as f:
                self.manifest = yaml.safe_load(f) or {}
        self.families = tasks.get(self.task) or ([self.manifest["family"]] if self.manifest and
                                                 self.manifest.get("family") else [])
        if not self.families:
            return self.step(2, "owner", "fail", f"task {self.task} has no families: add `task {self.task} FAMILY` to "
                                                 "hack/ownership or `family:` to its battery")
        unknown = [f for f in self.families if f not in fams]
        if unknown:
            return self.step(2, "owner", "fail", f"unknown families {unknown} in hack/ownership")
        allowed = [p for fam in self.families for p in fams[fam]] + [p.replace("{task}", self.task) for p in anys]
        outside = [x for x in self.changed if not any(self.owns(x, p) for p in allowed)]
        # Pins (2.5 step 2, 2.9): expectations any task may move when the page or the text they pin moved.
        # They pass, and each one is listed: the reviewer reads this list against the card.
        self.pins = [x for x in outside if any(self.owns(x, p) for p in pins)]
        outside = [x for x in outside if x not in self.pins]
        if outside:
            return self.step(2, "owner", "fail", f"files outside {self.families}:\n" + "\n".join(outside))
        detail = f"{len(self.changed)} files inside {', '.join(self.families)}"
        if self.pins:
            detail += f"; {len(self.pins)} pins outside the family, each needs its line in the card:\n" + "\n".join(self.pins)
        return self.step(2, "owner", "pass", detail)

    def s3_static(self):
        fails, notes = [], []
        budget, card, why = self.budget_and_card()
        p = sh(["helm", "lint", CHART], env=self.env)
        (fails if p.returncode else notes).append("helm lint" + (": " + tail(p.stdout + p.stderr, 8) if p.returncode else ""))
        # Every lint.py run here, render-and-test.sh's too, takes the self-readers verdict-read lets pass
        # from BASE's budget and the task's card: a self-read the card approves passes in both, and the
        # head's own budget edit does not count.
        lint_env = dict(self.env, LINT_BUDGET=budget, LINT_CARD=card or "")
        p = sh(["bash", os.path.join(HERE, "rules-test", "render-and-test.sh")], env=lint_env)
        (fails if p.returncode else notes).append("render-and-test.sh" + (": " + tail(p.stdout + p.stderr, 12) if p.returncode else ""))
        p = sh([sys.executable, os.path.join(HERE, "chart-render-check.py"), CHART], env=self.env)
        (fails if p.returncode else notes).append("chart-render-check.py" + (": " + tail(p.stdout + p.stderr, 8) if p.returncode else ""))
        p = sh([sys.executable, os.path.join(SIM, "gen.py"), "rows"], env=self.env)
        (fails if p.returncode else notes).append("rows" + (": " + tail(p.stdout + p.stderr, 12) if p.returncode else ""))
        render = os.path.join(self.tmp, "render", "rules.yaml")
        p = sh([sys.executable, os.path.join(SIM, "gen.py"), "render", "--out", render], env=self.env)
        if p.returncode:
            fails.append("alert-sim render: " + tail(p.stderr, 8))
        else:
            p = sh([sys.executable, os.path.join(HERE, "rules-test", "lint.py"), "--budget", budget,
                    *(["--card", card] if card else []), render], env=lint_env)
            (fails if p.returncode else notes).append(f"lint.py --budget ({why})" + (": " + tail(p.stdout, 12) if p.returncode else ""))
        if fails:
            return self.step(3, "static", "fail", "\n".join(fails))
        return self.step(3, "static", "pass", ", ".join(notes))

    def budget_and_card(self):
        """(budget file, card or None, how they were chosen). The budget is the BASE commit's
        state-budget.yaml, so a task's own edit of its card's delta does not widen what it may grow by;
        the card is the battery's `card:`, else the card whose `tasks:` lists the task."""
        import yaml
        rel = "hack/rules-test/state-budget.yaml"
        path = os.path.join(self.tmp, "state-budget-base.yaml")
        tree = git("rev-parse", "--verify", f"{self.base}^{{tree}}").strip()
        if git("ls-tree", tree, "--", rel):
            data = git("show", f"{tree}:{rel}").encode("utf-8")
            where = f"the budget of {self.base}"
        else:
            with open(os.path.join(ROOT, rel), "rb") as f:
                data = f.read()
            if hashlib.sha256(data).hexdigest() != INITIAL_BUDGET_SHA256:
                raise RuntimeError("BASE has no state-budget.yaml and the initial budget checksum differs")
            where = "the pinned initial budget (absent in BASE)"
        with open(path, "wb") as f:
            f.write(data)
        with open(path) as f:
            cards = (yaml.safe_load(f) or {}).get("cards") or {}
        card = (self.manifest or {}).get("card")
        if card:
            card = os.path.splitext(os.path.basename(str(card)))[0]
            return path, card, f"{where}, card {card} from the battery"
        hits = [c for c, d in cards.items() if self.task in ((d or {}).get("tasks") or [])]
        if len(hits) == 1:
            return path, hits[0], f"{where}, card {hits[0]} by task id"
        return path, None, f"{where}, no card" + (f" ({self.task} is in {hits}: set `card:` in the battery)"
                                                   if hits else ": the measured section only")

    def rule_task(self):
        return any(f in RULE_FAMILIES for f in self.families) or any(TEMPLATE_RE.match(x) for x in self.changed)

    def run_specs(self, specs, chart, tag):
        """gen.py run --oracle episodes; {spec: {engine: (status, summary)}}."""
        out = os.path.join(self.tmp, tag)
        js = os.path.join(out, "run.jsonl")
        os.makedirs(out, exist_ok=True)
        engines = ["--engines", self.engines] if getattr(self, "engines", None) else []
        p = sh([sys.executable, os.path.join(SIM, "gen.py"), "run", "--chart", chart, "--out", out, "--rules-for",
                f"2.5.2={os.path.join(SIM, 'baseline', 'rules-2.5.2.yaml')}", "--oracle", "episodes", "--slow",
                "-j", str(self.jobs), "--json", js, *engines, *specs], env=self.env)
        res = {}
        if os.path.exists(js):
            for line in open(js):
                r = json.loads(line)
                detail = r["summary"]
                if r.get("sample_limit"):
                    detail = "stock sample limit: " + json.dumps(r["sample_limit"], sort_keys=True)
                res.setdefault(r["spec"], {})[r["engine"]] = (r["status"], detail)
        return res, p

    def s4_card(self):
        if not self.rule_task():
            return self.step(4, "card", "skip", "n/a: the task owns no rule family")
        if not self.manifest:
            return self.step(4, "card", "fail", f"no battery: hack/alert-sim/battery/{self.task}.yaml")
        entries = self.card_entries()
        if not entries:
            return self.step(4, "card", "fail", "the battery lists no card cells (cells:)")
        sel = self.steps_sel
        if sel:
            unknown = sorted(sel - {st for _, st in entries if st})
            if unknown:
                return self.step(4, "card", "fail", f"--step {','.join(unknown)}: no cell of the battery carries it")
        need = [s for s, st in entries if not sel or st is None or st in sel]
        rest = [s for s, st in entries if s not in need]
        res, p = self.run_specs(need, CHART, "card")
        self.card_res = res
        if not res:
            return self.step(4, "card", "fail", "no results: " + tail(p.stdout + p.stderr))
        red = [f"{s}: missing result" for s in sorted(set(need) - res.keys())]
        for s, r in sorted(res.items()):
            if set(r) != {"prometheus", "vmalert"}:
                red.append(f"{s}: expected both engines, got {sorted(r)}")
            red += [f"{os.path.relpath(s, os.path.join(SIM, 'scenarios'))} {e}: {st} {sm}"[:300]
                    for e, (st, sm) in r.items() if st != "PASS"]
        n = sum(len(r) for r in res.values())
        status = "fail" if red else "pass"
        detail = f"{len(red)} of {n} cells red:\n" + "\n".join(red) if red else \
            f"{n} cells (scenario x profile x engine) green"
        if sel:
            detail += (f"\nsteps {','.join(sorted(sel))}: {len(need)} of {len(entries)} card entries must pass; "
                       f"{len(rest)} of other steps must not go green to red against {self.base}")
        if rest:
            st, d = self.matrix_pair(self.cells_manifest("card-other"), 1, f"{self.task}-card-other", extra=rest)
            detail += f"\nother steps: {d}"
            status = "fail" if st == "fail" else status
        return self.step(4, "card", status, detail)

    def card_entries(self):
        """[(absolute spec, step or None)]: the battery's card table."""
        return [(os.path.join(SIM, "scenarios", s), st) for s, st in battery_mod().card_entries(self.manifest or {})]

    def cells_manifest(self, name):
        """A manifest with no base: matrix.py then runs exactly its --extra scenarios."""
        import yaml
        path = os.path.join(self.tmp, f"{name}.yaml")
        with open(path, "w") as f:
            yaml.safe_dump({"family": f"{self.task}-{name}"}, f)
        return path

    def base_chart(self):
        if getattr(self, "_base_chart", None):
            return self._base_chart
        d = os.path.join(self.tmp, "base")
        os.makedirs(d, exist_ok=True)
        p = subprocess.run(["git", "-C", ROOT, "archive", self.base, "charts/kconmon-ng"], capture_output=True)
        if p.returncode:
            raise RuntimeError(p.stderr.decode(errors="replace"))
        subprocess.run(["tar", "-x", "-C", d], input=p.stdout, check=True)
        self._base_chart = os.path.join(d, "charts", "kconmon-ng")
        return self._base_chart

    def matrix_pair(self, manifest, tier, name, extra=()):
        """Runs the battery (plus the scenarios in extra, absolute specs) on the base chart and on the head
        chart, diffs; (status, detail)."""
        mx = os.path.join(SIM, "matrix.py")
        paths = []
        for chart in (self.base_chart(), CHART):
            p = sh([sys.executable, mx, "run", manifest, "--chart", chart, "--store", self.store, "--tier", str(tier),
                    "-j", str(self.jobs), "--name", name, "--work", self.tmp,
                    *(["--extra", *extra] if extra else [])], env=self.env)
            if p.returncode:
                return "fail", f"matrix.py run on {chart}: " + tail(p.stdout + p.stderr)
            paths.append(p.stdout.strip().splitlines()[-1])
        md = os.path.join(self.tmp, f"diff-{name}.md")
        p = sh([sys.executable, mx, "diff", *paths, "--md", md], env=self.env)
        with open(md) as f:
            self.matrix_md.append(f.read())
        first = p.stdout.splitlines()[2] if len(p.stdout.splitlines()) > 2 else p.stdout
        return ("fail" if p.returncode else "pass"), f"{first}\nbase {paths[0]}\nhead {paths[1]}"

    def s5_battery(self):
        if not self.rule_task():
            return self.step(5, "battery", "skip", "n/a: the task owns no rule family")
        out = []
        status = "pass"
        tier = 1 if self.a.tier1 else 2
        mans = [os.path.join(SIM, "battery", f"{f}.yaml") for f in self.families]
        mans = [m for m in mans if os.path.exists(m)]
        own = os.path.join(SIM, "battery", f"{self.task}.yaml")
        # A task named after its family (levels) has one file for both: run it once.
        if self.manifest and self.manifest.get("base") and own not in mans:
            mans.append(own)
        if not mans:
            return self.step(5, "battery", "fail", f"no family battery for {self.families} (battery/FAMILY.yaml)")
        for m in mans:
            st, d = self.matrix_pair(m, tier, f"{self.task}-{os.path.basename(m)[:-5]}")
            out.append(f"{os.path.basename(m)} tier {tier}: {d}")
            status = "fail" if st == "fail" else status
        return self.step(5, "battery", status, "\n".join(out))

    def s6_readers(self):
        readers = (self.manifest or {}).get("readers") or []
        if not readers:
            return self.step(6, "readers", "skip", "n/a: the battery names no reader families"
                             if self.manifest else "n/a: no battery")
        out, status = [], "pass"
        fams = self.ownership()[0]
        dirs_done = {}
        for fam in readers:
            m = os.path.join(SIM, "battery", f"{fam}.yaml")
            if os.path.exists(m):
                st, d = self.matrix_pair(m, 1, f"{self.task}-readers-{fam}")
                out.append(f"{fam} tier 1: {d}")
                status = "fail" if st == "fail" else status
                continue
            # No family battery yet: tier 1 of the family's scenario directories instead, each base
            # scenario as written at 15s, on BASE and on the head. Families that share a directory
            # (group_nu, group_cluster, levels) run it once.
            dirs = [p for p in fams.get(fam, []) if p.startswith("hack/alert-sim/scenarios/") and p.endswith("/")]
            todo = [d for d in dirs if d not in dirs_done]
            for d in dirs:
                if d in dirs_done:
                    out.append(f"{fam}: no battery/{fam}.yaml; {d} ran for {dirs_done[d]}")
            for d in todo:
                dirs_done[d] = fam
                specs, skipped = self.dir_tier1(d)
                if not specs:
                    out.append(f"{fam}: no battery/{fam}.yaml and no 15s 3.0 scenario under {d}")
                    status = "fail"
                    continue
                name = d.rstrip("/").rsplit("/", 1)[-1]
                st, det = self.matrix_pair(self.cells_manifest(f"dir-{name}"), 1, f"{self.task}-readers-dir-{name}",
                                           extra=specs)
                out.append(f"{fam}: no battery/{fam}.yaml; tier 1 of {d} ({len(specs)} scenarios at 15s, "
                           f"{skipped} at 60s or 2.5.2 left out): {det}")
                status = "fail" if st == "fail" else status
            if not dirs:
                out.append(f"{fam}: no battery/{fam}.yaml and no scenario directory in hack/ownership")
                status = "fail"
        return self.step(6, "readers", status, "\n".join(out))

    @staticmethod
    def dir_tier1(rel):
        """(specs, skipped): every scenario file under the directory as its base alone (FILE@, no profile),
        where the base is a 3.0 scenario at 15s; the 2.5.2 ones read the frozen baseline rules."""
        sim = battery_mod().sim
        root = os.path.join(ROOT, rel)
        specs, skipped = [], 0
        for dp, _, files in sorted(os.walk(root)):
            for f in sorted(files):
                if not f.endswith(".yaml"):
                    continue
                path = os.path.join(dp, f)
                sc = sim.Scenario.load(path)
                if sc.model != "3.0" or sc.cluster.scrape != 15:
                    skipped += 1
                    continue
                specs.append(path + "@")
        return specs, skipped

    def s7_mutants(self):
        muts = (self.manifest or {}).get("mutants") or []
        if not muts:
            return self.step(7, "mutants", "skip" if not self.rule_task() else "fail",
                             "n/a: the task owns no rule family" if not self.rule_task() else "the battery has no mutants")
        out, status = [], "pass"
        head = {}
        ran = 0
        for m in muts:
            if self.steps_sel:
                # A mutant of a later step breaks a term that does not exist yet (`old` is TODO-impl).
                ms = self.mutant_step(m)
                if ms is not None and ms not in self.steps_sel:
                    out.append(f"{m.get('id')}: step {ms}, not run at --step {','.join(sorted(self.steps_sel))}")
                    continue
            ran += 1
            verdict, detail, _ = self.check_mutant(m, head)
            out.append(detail)
            if verdict != "killed":
                status = "fail"
        if not ran:
            out.append(f"no mutant of steps {','.join(sorted(self.steps_sel))} (a mutant without `step:` and with a "
                       "cell of no step always runs)")
            status = "fail"
        return self.step(7, "mutants", status, "\n".join(out))

    def check_fallback(self, chart):
        """Require the stale source alone to flip the fleet verdict."""
        for variant, source in (("head", CHART), ("mutant", chart)):
            out = os.path.join(self.tmp, "fallback-" + variant)
            script = os.path.join(HERE, "rules-test", "verdict-fallback.py")
            sh([sys.executable, script, source, out], env=self.env, check=True)
            p = sh(["promtool", "test", "rules", os.path.join(out, "fallback.yaml")], env=self.env)
            log = p.stdout + p.stderr
            if variant == "head":
                if p.returncode or "SUCCESS" not in log:
                    return False
            elif p.returncode != 1 or log.count("expr:") != 1 or not re.search(
                    r'expr: "kconmon:tcp_wide:bool", time: 1m,\s+'
                    r'exp: \{__name__="kconmon:tcp_wide:bool"\} 0E\+00\s+'
                    r'got: \{__name__="kconmon:tcp_wide:bool"\} 1E\+00\s*\Z', log):
                return False
        return True

    def check_mutant(self, m, head):
        """Return verdict, gate message and engine results. Cache clean runs by spec."""
        # A mutant is killed only by a cell that is green without it. A cell that is red on the head
        # anyway (not a card cell, so step 4 never ran it) would "kill" every mutant.
        if not m.get("cell"):
            return "error", f"{m.get('id')}: the mutant names no cell", {}
        cell = os.path.join(SIM, "scenarios", str(m["cell"]))
        if cell not in head:
            # Step 4 ran exactly this spec when it is a card cell; anything else runs here.
            card = {s for s, _ in self.card_entries()}
            res0 = {s: r for s, r in getattr(self, "card_res", {}).items()
                    if cell in card and (s == cell or s.startswith(cell + "@"))}
            if not res0:
                res0, _ = self.run_specs([cell], CHART, f"mut-head-{len(head)}")
            head[cell] = res0
        baseline = head[cell]
        states = [st for r in baseline.values() for st, _ in r.values()]
        expected_engines = set((getattr(self, "engines", None) or "prometheus,vmalert").split(","))
        if (cell not in baseline or set(states) != {"PASS"} or
                any(set(r) != expected_engines for r in baseline.values())):
            return "error", (f"{m.get('id')}: {m.get('cell')} is not green on the head without the mutant "
                       f"({states}): a red cell kills nothing"), baseline
        chart, error = apply_mutant(m, self.tmp)
        if error:
            return "error", error, baseline
        res, p = self.run_specs([os.path.join(SIM, "scenarios", m["cell"])], chart,
                                f"mut-{m['id']}")
        sts = [st for r in res.values() for st, _ in r.values()]
        # A validation mutant can refuse a known-good cell before either engine
        # starts. Require the named Helm diagnostic, never just a failed process.
        refusal = m.get("render_refusal")
        if refusal:
            if not sts and p.returncode and any(
                    "Error: execution error at (" in line and "): " + refusal in line
                    for line in p.stderr.splitlines()):
                return "killed", f"{m['id']}: killed by {m['cell']} at render: {refusal}", res
            else:
                return "error", f"{m['id']}: expected Helm refusal {refusal!r} from {m['cell']}, got {sts}", res
        elif not sts:
            return "error", f"{m['id']}: {m['cell']} did not run: " + tail(p.stdout + p.stderr, 5), res
        elif (res.keys() != baseline.keys() or any(r.keys() != baseline[k].keys() for k, r in res.items())
              or set(sts) - {"PASS", "FAIL", "ERROR"}):
            return "error", f"{m['id']}: incomplete mutant report for {m['cell']} ({sts})", res
        elif m.get("stock_limit"):
            # A resource regression must match the complete stock diagnostic
            # at the specified tick. The other engine must still evaluate.
            reason = "stock sample limit: " + json.dumps(m["stock_limit"], sort_keys=True)
            expected = {"prometheus": ("ERROR", reason), "vmalert": ("PASS", "")}
            if m.get("check_fallback") and not self.check_fallback(chart):
                return "error", f"{m['id']}: missing independent stale-source failure", res
            if res == {cell: expected} and p.returncode == 1:
                return "killed", f"{m['id']}: reproduced {reason}", res
            return "error", f"{m['id']}: expected {reason}, got {res}", res
        elif any(marker in str(sm) for r in res.values() for st, sm in r.values() if st == "ERROR"
                 for marker in ("too many samples", "timed out", "server test failed", "stock sample limit:")):
            return "error", f"{m['id']}: incomplete evaluation of {m['cell']} ({sts})", res
        elif "ERROR" in sts:
            errors = [(engine, sm) for r in res.values() for engine, (st, sm) in r.items() if st == "ERROR"]
            expected = m.get("engine_errors", {})
            if set(expected) != {engine for engine, _ in errors} or not all(
                    expected[engine] and expected[engine] in sm for engine, sm in errors):
                return "error", f"{m['id']}: unexpected engine error on {m['cell']}: {errors}", res
            why = errors[0][1]
            return "killed", f"{m['id']}: killed-by-error by {m['cell']} ({sts}): {str(why)[:200]}", res
        elif "FAIL" in sts:
            return "killed", f"{m['id']}: killed by {m['cell']} ({sts})", res
        else:
            return "survived", f"{m['id']}: SURVIVES {m['cell']} ({sts})", res

    def mutant_step(self, m):
        """The mutant's `step:`, else the step of the card entry its cell is (or the plain file of), else None."""
        if m.get("step") is not None:
            return str(m["step"])
        cell = str(m.get("cell") or "")
        entries = battery_mod().card_entries(self.manifest or {})
        steps = {st for s, st in entries if s == cell} or \
            {st for s, st in entries if "@" not in s and s == cell.split("@")[0]}
        return steps.pop() if len(steps) == 1 else None

    def s8_code(self):
        go = [x for x in self.changed if x.endswith(".go") or x in ("go.mod", "go.sum")]
        web = [x for x in self.changed if x.startswith("web/")]
        out, status = [], "skip"
        if go:
            pk = sh(["go", "list", "./..."], env=self.env).stdout.split()
            pk = [x for x in pk if "/e2e" not in x]
            p = sh(["go", "test", "-p", "2", *pk], env=self.env, timeout=3600)
            out.append("go test: " + ("ok" if not p.returncode else tail(p.stdout + p.stderr)))
            status = "fail" if p.returncode else "pass"
        if web:
            p = sh(["npm", "--prefix", os.path.join(ROOT, "web"), "test", "--silent"], env=self.env, timeout=1800)
            out.append("web tests: " + ("ok" if not p.returncode else tail(p.stdout + p.stderr)))
            status = "fail" if p.returncode or status == "fail" else "pass"
        return self.step(8, "go/web", status, "\n".join(out) or "n/a: no Go and no web change")

    def s9_docs(self):
        delta = os.path.join(self.sdd, "docs-delta", f"{self.task}.md")
        docs = [x for x in self.changed if x.startswith("docs/")]
        fails = []
        if not os.path.exists(delta):
            fails.append(f"no {delta}")
        if docs and "docs" not in self.families:
            fails.append("docs/ changed (rule tasks write docs-delta instead):\n" + "\n".join(docs))
        return self.step(9, "docs", "fail" if fails else "pass", "\n".join(fails) or f"{os.path.basename(delta)} present")

    def run(self):
        print(f"gate {self.task} against {self.base} in {ROOT}", flush=True)
        try:
            if self.s1_tree() == "fail" or self.s2_owner() == "fail" or self.s3_static() == "fail":
                return self.finish()
            for s in (self.s4_card, self.s5_battery, self.s6_readers, self.s7_mutants, self.s8_code, self.s9_docs):
                try:
                    s()
                except Exception as e:  # noqa: BLE001  (a crashed step is a red step, the rest still run)
                    self.step(len(self.steps) + 1, s.__name__[3:], "fail", f"{type(e).__name__}: {e}")
        finally:
            if not self.a.keep:
                shutil.rmtree(self.tmp, ignore_errors=True)
        return self.finish()

    def finish(self):
        res = self.write()
        print(f"gate {self.task}: {res['result'].upper()}" + (f" (steps {res['failed_steps']})" if res["failed_steps"] else "")
              + f"; {os.path.join(self.out, f'gate-{self.task}.json')}")
        return 0 if res["result"] == "pass" else 1


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("task")
    ap.add_argument("base")
    ap.add_argument("--tier1", action="store_true", help="step 5 at tier 1 (the edit loop; hand-over needs tier 2)")
    ap.add_argument("--keep", action="store_true", help="keep the temporary directory (renders, tool files)")
    ap.add_argument("--step", help="L1[,L2]: step 4 requires PASS only of the card cells of these steps and of the "
                                   "cells with no step; the others must not regress against BASE")
    a = ap.parse_args(argv)
    return Gate(a).run()


if __name__ == "__main__":
    sys.exit(main())
