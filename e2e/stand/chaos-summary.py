#!/usr/bin/env python3
"""Summarise chaos run records (TestStand/chaos JSON files) into markdown tables.

    e2e/stand/chaos-summary.py DIR_OR_FILE...

Prints, per engine: the verdicts per scenario and CNI; every alert transition whose evaluation does
not match its activeAt, with the evaluation it should have had; per scenario, every page of every
run and the expected alert's first firing and resolve; for the node-down events (the hang
scenarios), the median and maximum delay from the injection to each input series changing and to
each alert's pending and firing, with the run and sample counts; the lead of the node count over the
pair-verdict cluster condition; and the rule groups' evaluation phases. Delays are seconds on the
engine's clock against the injection moved by the measured clock offset (chaos_test.go); alert
delays use the corrected evaluation where a transition was flagged.
"""
import collections
import datetime
import json
import math
import pathlib
import re
import statistics
import sys

# Per-victim delay keys are "<node>/<input>"; the tables pool them over victims.
VICTIM_KEY = re.compile(r"^(?P<node>[^/]+)/(?P<input>[a-z_0-9]+)$")
ALERT_KEY = re.compile(r"^alert/(?P<name>[A-Za-z]+)\{.*\}/(?P<what>pending|firing|resolved)$")
INPUTS = ["ready0", "lost", "up0", "node_episode", "pair_down_first", "pair_down_all", "node_down"]
GROUP = ["count_all", "cluster_down", "zone_split"]

# The stand's rule groups evaluate every 30 s. vmalert queries at the evaluation start aligned down
# to the interval minus -rule.evalDelay (30 s) and stamps activeAt with that query time; Prometheus
# stamps activeAt with the evaluation time itself.
EVAL_S = 30.0
VM_EVAL_DELAY_S = 30.0
SLACK_S = 1.0
# Records before schema 2 carry no rule groups; the node and group alerts are all in this one.
DEFAULT_GROUP = "kconmon-alerts"


def load(paths):
    records = []
    for p in paths:
        p = pathlib.Path(p)
        files = sorted(p.glob("*.json")) if p.is_dir() else [p]
        for f in files:
            with open(f) as fh:
                rec = json.load(fh)
            rec["_file"] = f.name
            records.append(rec)
    return records


def ts(s):
    """Seconds since the epoch from a Go RFC 3339 time (nanoseconds cut to microseconds)."""
    if not s or s.startswith("0001-"):
        return None
    m = re.match(r"^(.*T\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$", s)
    if not m:
        return None
    frac = (m[2] or ".0")[:7]
    tz = "+00:00" if m[3] == "Z" else m[3]
    return datetime.datetime.fromisoformat(m[1] + frac + tz).timestamp()


def alert_key(track):
    labels = {k: v for k, v in track.get("labels", {}).items() if k != "alertname"}
    return track["alertname"] + "{" + ",".join(f"{k}={labels[k]}" for k in sorted(labels)) + "}"


def query_time(engine, at):
    """The query time of the evaluation stamped at: the activeAt a state it sets would carry."""
    if engine == "vmalert":
        return math.floor(at / EVAL_S) * EVAL_S - VM_EVAL_DELAY_S
    return at


def eval_for_query(engine, q, evals):
    """The recorded group evaluation whose query time is q."""
    for e in evals:
        if abs(query_time(engine, e) - q) <= SLACK_S:
            return e
    return None


def checked(rec, eng):
    """The engine's alert tracks with each pending/firing transition checked against its activeAt:
    yields (track, transition, ok, corrected_at or None, why)."""
    for_s = eng.get("rule_for_s") or {}
    groups = eng.get("rule_group") or {}
    evals_by_group = {g: [ts(x) for x in v] for g, v in (eng.get("group_evaluations") or {}).items()}
    engine = eng["engine"]
    for tr in eng.get("alerts", []):
        evals = sorted(e for e in evals_by_group.get(groups.get(tr["alertname"]) or DEFAULT_GROUP, []) if e)
        hold = for_s.get(tr["alertname"])
        for x in tr.get("transitions", []):
            if x["state"] not in ("pending", "firing") or not x.get("active_at"):
                continue
            at, aa = ts(x["at"]), ts(x["active_at"])
            if at is None or aa is None:
                continue
            d = query_time(engine, at) - aa
            if x["state"] == "pending":
                ok, want = abs(d) <= SLACK_S, aa
                early = d < -SLACK_S
                why = f"pending query time {d:+.1f}s from activeAt"
            else:
                steps = d / EVAL_S
                ok = d > 0 and abs(steps - round(steps)) * EVAL_S <= SLACK_S
                early = d <= 0
                want = None
                if hold is not None:
                    want = aa + math.ceil(hold / EVAL_S - 1e-9) * EVAL_S
                    ok = ok and abs(query_time(engine, at) - want) <= SLACK_S
                    early = query_time(engine, at) < want - SLACK_S
                why = f"firing query time {d:+.1f}s after activeAt" + (f", for {hold:.0f}s" if hold is not None else "")
            # Early: the state is paired with an evaluation before the one that set it, which cannot
            # happen on a consistent read. Late: first seen after the evaluation that set it (already
            # active when the observer started, or a gap in the polls).
            if not ok:
                why = ("early: " if early else "late: ") + why
            corrected = None
            if not ok and want is not None:
                corrected = eval_for_query(engine, want, evals) if engine == "vmalert" else want
            yield tr, x, ok, corrected, why


def corrected_delays(rec, eng):
    """delays_s with the first pending and firing of each alert moved to the evaluation its
    activeAt says, where the recorded one does not match."""
    d = dict(eng.get("delays_s", {}))
    first = {}
    for tr, x, ok, corr, _ in checked(rec, eng):
        k = (alert_key(tr), x["state"])
        if k in first:
            continue
        first[k] = True
        key = f"alert/{k[0]}/{k[1]}"
        if not ok and corr is not None and key in d:
            d[key] = round(d[key] + corr - ts(x["at"]), 1)
    return d


def stat(xs):
    if not xs:
        return "-"
    return f"{statistics.median(xs):.0f} / {max(xs):.0f} (n={len(xs)})"


def engines(records):
    return sorted({e["engine"] for r in records for e in r.get("engines", [])})


def verdicts(records):
    print("## Verdicts\n")
    print("| scenario | cni | engine | runs | pass | known failure | errors (first run with any) |")
    print("|---|---|---|---|---|---|---|")
    rows = collections.defaultdict(list)
    for r in records:
        for e in r.get("engines", []):
            rows[(r["scenario"], r["cni"], e["engine"])].append((r, e))
    for (sc, cni, eng), runs in sorted(rows.items()):
        passed = sum(1 for _, e in runs if e["verdict"]["pass"])
        xfail = next((e["verdict"].get("xfail") for _, e in runs if e["verdict"].get("xfail")), "")
        first = next((e["verdict"]["errors"] for _, e in runs if e["verdict"].get("errors")), [])
        print(f"| {sc} | {cni} | {eng} | {len(runs)} | {passed} | {'yes' if xfail else ''} | {'; '.join(first)[:400]} |")
    print()


def transition_check(records):
    print("## Alert transitions against activeAt\n")
    n, bad, early = 0, [], 0
    for r in records:
        for e in r.get("engines", []):
            for tr, x, ok, corr, why in checked(r, e):
                n += 1
                if not ok:
                    early += why.startswith("early")
                    fix = "-" if corr is None else f"{corr - ts(x['at']):+.0f}s"
                    bad.append(f"| {r['_file']} | {e['engine']} | {alert_key(tr)} | {x['state']} | {why} | {fix} |")
    print(f"{n} pending/firing transitions with an activeAt checked: {early} early (paired with an older")
    print(f"evaluation), {len(bad) - early} seen late.\n")
    if bad:
        print("| record | engine | alert | state | found | correction |")
        print("|---|---|---|---|---|---|")
        print("\n".join(bad))
    print()


def t0_restored(rec):
    f = rec.get("fault") or {}
    off = rec.get("clock_offset_ms", 0) / 1000
    inj = [ts(v) for v in (f.get("injected_at") or {}).values()]
    inj = [v for v in inj if v]
    t0 = min(inj) + off if inj else None
    rs = ts(f.get("restored_at"))
    return t0, (rs + off if rs else None)


def pages(rec, eng):
    """Every alert that fired in the run: (key, first firing s after the injection, firing count,
    resolved s after the restore or None, ended s after the injection while the fault held or None)."""
    t0, restored = t0_restored(rec)
    corr = {}
    for tr, x, ok, c, _ in checked(rec, eng):
        if not ok and c is not None:
            corr[(alert_key(tr), x["at"])] = c
    out = []
    for tr in eng.get("alerts", []):
        key = alert_key(tr)
        fires = [corr.get((key, x["at"]), ts(x["at"])) for x in tr.get("transitions", []) if x["state"] == "firing"]
        if not fires or t0 is None:
            continue
        resolved = ended = None
        for x in tr.get("transitions", []):
            at = ts(x["at"])
            if x["state"] != "inactive" or at is None or at <= fires[0]:
                continue
            if restored is not None and at >= restored:
                resolved = at - restored if resolved is None else resolved
            elif ended is None:
                ended = at - t0
        out.append((key, fires[0] - t0, len(fires), resolved, ended))
    return sorted(out, key=lambda p: p[1])


def expected_names(rec):
    return [x["alert"] for x in rec.get("expected") or []]


# Schema 1 records come from renders with the 2.5.2 pair and agent rules, which the harness ignored.
LEGACY_IGNORED = {"KconmonAgentsMissing", "TCPChecksFailing", "UDPLossHigh", "DNSChecksFailing"}

SHORT_LABELS = ("node", "source_node", "destination_node")


def short(key):
    name, _, rest = key.partition("{")
    labels = dict(kv.split("=", 1) for kv in rest.rstrip("}").split(",") if "=" in kv)
    keys = SHORT_LABELS[1:] if "source_node" in labels else SHORT_LABELS[:1]
    who = "->".join(labels[k].replace("kconmon-stand-", "") for k in keys if k in labels)
    return name, who


def events(records):
    by_sc = collections.defaultdict(list)
    for r in records:
        if r.get("expected"):
            by_sc[r["scenario"]].append(r)
    for sc in sorted(by_sc):
        print(f"## Event {sc}\n")
        print("Every page per run: alert[series first firing s after the injection, x count when it paged")
        print("again], resolve s after the restore (or 'ended +s' while the fault held). Pages other than the")
        print("expected alert are in bold; (ignored) marks the 2.5.2 rules of schema 1 records, an excused")
        print("NodeNetworkLossChronic and a NodeNetworkFlapping the run's own episodes made expected.\n")
        print("| run | cni | engine | pages |")
        print("|---|---|---|---|")
        exp_fire = collections.defaultdict(list)
        exp_res = collections.defaultdict(list)
        doubles = collections.Counter()
        runs = collections.Counter()
        for r in sorted(by_sc[sc], key=lambda r: (r["cni"], r["_file"])):
            want = expected_names(r)
            legacy = r.get("schema", 1) < 2
            for e in r.get("engines", []):
                runs[e["engine"]] += 1
                verdict = e.get("verdict", {})
                waived = {x.split("{")[0] for x in verdict.get("ignored_fired", [])}
                waived |= {n.split("{")[0] for n in verdict.get("notes", []) if "expected: the run took" in n}
                grouped = collections.OrderedDict()
                extra = False
                for key, fire, count, res, ended in pages(r, e):
                    name, who = short(key)
                    ignored = (legacy and name in LEGACY_IGNORED) or name in waived
                    tail = f" x{count}" if count > 1 else ""
                    after = f" ended +{ended:.0f}" if ended is not None else ""
                    after += f" res +{res:.0f}" if res is not None else ""
                    grouped.setdefault((name, ignored), []).append(f"{who + ' ' if who else ''}{fire:.0f}{tail}{after}")
                    if name in want and not ignored:
                        exp_fire[e["engine"]].append(fire)
                        if res is not None:
                            exp_res[e["engine"]].append(res)
                        elif ended is not None:
                            exp_res[e["engine"] + " ended"].append(ended)
                    if count > 1 and not ignored:
                        extra = True
                cells = []
                for (name, ignored), series in grouped.items():
                    if name not in want and not ignored:
                        extra = True
                    body = ", ".join(series) if len(series) <= 3 else f"{len(series)} series, {series[0]} .. {series[-1]}"
                    cell = f"{name}[{body}]" + (" (ignored)" if ignored else "")
                    cells.append(cell if name in want or ignored else f"**{cell}**")
                if extra:
                    doubles[e["engine"]] += 1
                print(f"| {r['_file'][:16]} r{r.get('repeat')} | {r['cni']} | {e['engine']} | {'; '.join(cells) or 'none'} |")
        print()
        print("| engine | runs | runs with more than the one expected page | expected page, median / max | resolve, median / max |")
        print("|---|---|---|---|---|")
        for eng in sorted(runs):
            res = stat(exp_res.get(eng, []))
            extra = exp_res.get(eng + " ended")
            if extra:
                res += f"; ended while held, from the injection, {stat(extra)}"
            print(f"| {eng} | {runs[eng]} | {doubles[eng]} | {stat(exp_fire.get(eng, []))} | {res} |")
        print()


def pooled(records, eng, size):
    """Delays of one engine's node-down (hang) runs of the given size, pooled."""
    out = collections.defaultdict(list)
    runs = 0
    for r in records:
        if r.get("size") != size or not r["scenario"].startswith("hang-") or r["scenario"] == "hang-2-zone":
            continue
        for e in r.get("engines", []):
            if e["engine"] != eng:
                continue
            runs += 1
            for k, v in corrected_delays(r, e).items():
                if k.startswith("lead/"):
                    # lead/<node>/x pools over the victims as lead/x.
                    out[re.sub(r"^lead/[^/]+/", "lead/", k) if k.count("/") > 1 else k].append(v)
                    continue
                m = VICTIM_KEY.match(k)
                if m and m["input"] in INPUTS:
                    out[m["input"]].append(v)
                    continue
                m = ALERT_KEY.match(k)
                if m:
                    out[f"{m['name']} {m['what']}"].append(v)
                    continue
                if k in GROUP:
                    out[k].append(v)
    return runs, out


def timing(records):
    for eng in engines(records):
        print(f"## Node-down events, {eng}\n")
        print("Seconds from the injection (resolved: from the restore), median / max (n samples).\n")
        sizes = sorted({r.get("size") for r in records if r.get("size")})
        cols = []
        for size in sizes:
            runs, d = pooled(records, eng, size)
            cols.append((size, runs, d))
        print("| input | " + " | ".join(f"{s} node{'s' if s > 1 else ''} ({n} runs)" for s, n, _ in cols) + " |")
        print("|---|" + "---|" * len(cols))
        keys = INPUTS + GROUP
        extra = sorted({k for _, _, d in cols for k in d if k not in keys})
        for k in keys + extra:
            if not any(d.get(k) for _, _, d in cols):
                continue
            print(f"| {k} | " + " | ".join(stat(d.get(k, [])) for _, _, d in cols) + " |")
        print()


def phases(records):
    print("## Evaluation phases\n")
    print("Median offset of each group's evaluations within 30s, and the alerts group's lag behind")
    print("the verdicts group, per cluster and engine (Prometheus places groups by a hash of the rule")
    print("file, which carries the PrometheusRule's UID, so every install has its own phases).\n")
    print("| cni | cluster | engine | rule sha | runs | kconmon-verdicts | kconmon-alerts | alerts - verdicts |")
    print("|---|---|---|---|---|---|---|---|")
    rows = collections.OrderedDict()
    for r in records:
        for e in r.get("engines", []):
            key = (r["cni"], r.get("cluster_created") or r["_file"][:16], e["engine"], e.get("rule_sha"))
            rows.setdefault(key, [e.get("group_phase_s", {}), []])[1].append(f"{r['scenario']} r{r.get('repeat')}")
    for (cni, cluster, eng, sha), (ph, runs) in rows.items():
        v, a = ph.get("kconmon-verdicts"), ph.get("kconmon-alerts")
        lag = "-" if v is None or a is None else f"{(a - v) % 30:.1f}"
        print(f"| {cni} | {cluster[:19]} | {eng} | {sha} | {', '.join(runs)} | {v} | {a} | {lag} |")
    print()


def scrape_phases(records):
    print("## Scrape phases\n")
    print("Median offset of each agent's and controller's `up` samples within its interval, first run of")
    print("each stand and engine.\n")
    seen = set()
    for r in records:
        for e in r.get("engines", []):
            key = (r["cni"], e["engine"])
            if key in seen:
                continue
            seen.add(key)
            row = []
            for s in e.get("series", {}).get("up", []):
                lab = s["labels"]
                who = lab.get("node") or lab.get("pod", "?")
                row.append(f"{lab.get('job', '?').replace('kconmon-ng-', '')}:{who.replace('kconmon-stand-', '')}={s['phase_s']}")
            print(f"- {r['cni']}, {e['engine']}: " + ", ".join(sorted(row)))
    print()


def main():
    if len(sys.argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    records = load(sys.argv[1:])
    if not records:
        print("no records", file=sys.stderr)
        return 1
    verdicts(records)
    transition_check(records)
    events(records)
    timing(records)
    phases(records)
    scrape_phases(records)
    return 0


if __name__ == "__main__":
    sys.exit(main())
