#!/usr/bin/env python3
"""Replay alerting rules over a real Prometheus or VictoriaMetrics history and print the episodes they would
have fired, or, with --compare, the episodes only one of two rule sets fires.

Rules come from a rendered chart (`helm template` output: the PrometheusRule documents are read, the rest
skipped) or from a plain rules file. Every alert expression is evaluated with query_range at --step and `for`
is emulated as "returned a sample at every step for at least `for`". Steps at which Prometheus itself had no
fresh data are a gap: no evaluation happened there, so a gap neither fires nor carries `for` across.

Prometheus is reached directly (--prom-url, e.g. a port-forward or a vmselect URL) or through the Kubernetes
API server's service proxy (--ctx/--svc, `kubectl get --raw`). The tool only reads; nothing is written to the
cluster. Not replayed: recording rules (alerts read the stored records), keep_firing_for, `for` state
restored after a Prometheus restart. docs/operations/backtest.md has the details.
"""
import argparse
import calendar
import datetime as dt
import json
import math
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

import yaml

# Points per query_range call; Prometheus refuses more than 11000 per series.
MAX_POINTS = 10000
TIMEOUT = 300
# Labels that name the object an alert is about: the text report prints them and --compare matches on them.
# pod, instance and job are left out, so a rule set that drops them still matches.
SCOPE_KEYS = ("node", "source_node", "destination_node", "source_zone", "destination_zone",
              "host", "resolver", "target")
DURATION = re.compile(r"(\d+)(ms|s|m|h|d|w|y)")
UNITS = {"ms": 0.001, "s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800, "y": 31536000}


def parse_duration(s):
    """Prometheus duration ("1h30m", "500ms") or bare seconds, in seconds."""
    if s is None or s == "":
        return 0
    if isinstance(s, (int, float)):
        return s
    s = str(s).strip()
    if s.isdigit():
        return int(s)
    pos, total = 0, 0.0
    for match in DURATION.finditer(s):
        if match.start() != pos:
            break
        total += int(match.group(1)) * UNITS[match.group(2)]
        pos = match.end()
    if pos != len(s):
        raise ValueError(f"not a duration: {s!r}")
    return int(total) if total.is_integer() else total


def alive_query(max_age, selector="up"):
    """Present at the steps where Prometheus had scraped anything within max_age seconds. count(up) alone
    keeps answering from the 5m lookback window through a short Prometheus outage; the sample age does not.
    A store shared by several clusters needs a selector naming this one: their scrapes would cover its gaps."""
    return f"count({selector}) and on() (time() - max(timestamp({selector})) <= {max_age})"


def load_rules(path):
    """Alert rules and the names of the recording rules in a rules file or rendered chart."""
    with open(path) as fh:
        docs = [d for d in yaml.safe_load_all(fh) if isinstance(d, dict)]
    alerts, records = [], set()
    for d in docs:
        if "groups" in d:
            groups = d["groups"]
        elif d.get("kind") in ("PrometheusRule", "VMRule"):
            groups = (d.get("spec") or {}).get("groups") or []
        else:
            continue
        for g in groups:
            for r in g.get("rules") or []:
                if "alert" in r:
                    alerts.append(r)
                elif "record" in r:
                    records.add(r["record"])
    return alerts, records


def parse_response(text):
    """The series of a query_range response body; RuntimeError on any error answer."""
    try:
        body = json.loads(text)
    except ValueError:
        raise RuntimeError(f"not JSON: {str(text)[:300]}") from None
    if not isinstance(body, dict) or body.get("status") != "success":
        err = body.get("error") if isinstance(body, dict) else None
        raise RuntimeError(err or str(body)[:300])
    data = body.get("data") or {}
    if data.get("resultType") != "matrix":
        raise RuntimeError(f"expected a matrix, got {data.get('resultType')}")
    return data.get("result") or []


def http_fetch(base_url):
    """fetch(expr, start, end, step) against the Prometheus HTTP API at base_url."""
    url = base_url.rstrip("/") + "/api/v1/query_range"

    def fetch(expr, start, end, step):
        form = urllib.parse.urlencode({"query": expr, "start": start, "end": end, "step": step}).encode()
        # POST: a rendered expression with its suppression terms can outgrow a safe GET URL.
        req = urllib.request.Request(url, data=form,
                                     headers={"Content-Type": "application/x-www-form-urlencoded"})
        try:
            with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
                text = resp.read().decode()
        except urllib.error.HTTPError as e:
            # Prometheus answers bad queries with 4xx and a JSON error body.
            text = e.read().decode(errors="replace")
        except (urllib.error.URLError, OSError) as e:
            raise RuntimeError(f"{url}: {e}") from None
        return parse_response(text)

    return fetch


def kubectl_fetch(ctx, svc):
    """fetch(expr, start, end, step) through the API server's proxy to svc ("namespace/service:port")."""
    ns, sep, name = svc.partition("/")
    if not sep or not ns or not name:
        raise ValueError(f"--svc wants namespace/service:port, got {svc!r}")

    def fetch(expr, start, end, step):
        params = urllib.parse.urlencode({"query": expr, "start": start, "end": end, "step": step})
        path = f"/api/v1/namespaces/{ns}/services/{name}/proxy/api/v1/query_range?{params}"
        out = subprocess.run(["kubectl", "--context", ctx, "get", "--raw", path],
                             capture_output=True, text=True, timeout=TIMEOUT)
        if out.returncode != 0:
            raise RuntimeError(out.stderr.strip()[:300])
        return parse_response(out.stdout)

    return fetch


def steps_by_series(fetch, expr, start, end, step):
    """{labels json: set of steps with a sample}, querying at most MAX_POINTS steps per call."""
    span = MAX_POINTS * step
    series = {}
    t = start
    while t <= end:
        chunk_end = min(end, t + span)
        for s in fetch(expr, t, chunk_end, step):
            key = json.dumps(s.get("metric") or {}, sort_keys=True)
            series.setdefault(key, set()).update(int(round(float(v[0]))) for v in s.get("values") or [])
        t = chunk_end + step
    return series


def alive_steps(fetch, start, end, step, max_age, selector="up"):
    return set().union(*steps_by_series(fetch, alive_query(max_age, selector), start, end, step).values())


def runs(ts, step):
    """Maximal runs of consecutive steps in a sorted list, as (first, last)."""
    out = []
    for x in ts:
        if out and x - out[-1][1] <= step:
            out[-1][1] = x
        else:
            out.append([x, x])
    return out


def replay(alerts, fetch, start, end, step, alive):
    """Episodes the alerts would have fired, and the (alert, error) pairs of rules that failed to evaluate."""
    episodes, errors = [], []
    for r in alerts:
        hold = parse_duration(r.get("for"))
        try:
            series = steps_by_series(fetch, r["expr"], start, end, step)
        except RuntimeError as e:
            errors.append((r["alert"], str(e)))
            continue
        for key, ts in series.items():
            labels = {k: v for k, v in json.loads(key).items() if k != "__name__"}
            for first, last in runs(sorted(ts & alive), step):
                if last - first >= hold:
                    # fires at the first evaluation that is `for` past the run's start
                    s = first + math.ceil(hold / step) * step
                    episodes.append({"alert": r["alert"], "start": s, "end": last,
                                     "minutes": (last - s) // 60 + 1, "labels": labels})
    episodes.sort(key=lambda e: (e["start"], e["alert"]))
    return episodes, errors


def scope(e):
    return e["alert"], tuple((k, e["labels"][k]) for k in SCOPE_KEYS if k in e["labels"])


def compare(old, new, step):
    """Episodes of each set that no episode of the other set with the same alert and scope labels overlaps
    (within one step)."""
    def unmatched(eps, others):
        by_scope = {}
        for o in others:
            by_scope.setdefault(scope(o), []).append(o)
        return [e for e in eps if not any(o["start"] <= e["end"] + step and e["start"] <= o["end"] + step
                                          for o in by_scope.get(scope(e), []))]
    return unmatched(old, new), unmatched(new, old)


def fmt(t):
    return dt.datetime.fromtimestamp(t, dt.timezone.utc).strftime("%m-%d %H:%M")


def episode_line(e):
    lbl = " ".join(f"{k}={v}" for k, v in scope(e)[1])
    return f"  {fmt(e['start'])} ~{e['minutes']}m {e['alert']} {lbl}".rstrip()


def utc(s):
    return calendar.timegm(dt.datetime.strptime(s, "%Y-%m-%dT%H:%M").timetuple())


def notes(alerts, records):
    """What this replay cannot reproduce, per alert."""
    for r in alerts:
        read = sorted(n for n in records if re.search(rf"(?<![\w:]){re.escape(n)}(?![\w:])", r["expr"]))
        if read:
            print(f"note: {r['alert']} reads recording rules ({', '.join(read)}): replayed from the stored "
                  "series, not re-evaluated", file=sys.stderr)
        if parse_duration(r.get("keep_firing_for")):
            print(f"note: {r['alert']} has keep_firing_for: not emulated, its episodes end at the last true step",
                  file=sys.stderr)


def parse_args(argv):
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0],
                                 epilog="docs/operations/backtest.md: how to render the rules and read the report")
    what = ap.add_mutually_exclusive_group(required=True)
    what.add_argument("--rules", help="rendered chart or rules file to replay")
    what.add_argument("--compare", nargs=2, metavar=("OLD", "NEW"),
                      help="replay both and print the episodes only one of them fires")
    ap.add_argument("--prom-url", help="Prometheus API base URL, e.g. http://localhost:9090 or "
                                       "http://vmselect:8481/select/0/prometheus")
    ap.add_argument("--ctx", help="kubectl context, with --svc")
    ap.add_argument("--svc", help="namespace/service:port of Prometheus, reached through the API server proxy")
    ap.add_argument("--days", type=float, default=30, help="window length (default 30)")
    ap.add_argument("--start", help="UTC start, YYYY-MM-DDTHH:MM (default --end minus --days)")
    ap.add_argument("--end", help="UTC end, YYYY-MM-DDTHH:MM (default now)")
    ap.add_argument("--step", default="30s", help="evaluation step (default 30s, the chart's rule interval)")
    ap.add_argument("--max-sample-age", default="90s",
                    help="a step is a Prometheus gap when its freshest `up` sample is older (default 90s; "
                         "keep it above the scrape interval)")
    ap.add_argument("--alive-selector", default="up",
                    help="series that tell whether Prometheus was scraping (default up); name the cluster on "
                         "a store shared by several, e.g. 'up{cluster=\"x\"}'")
    ap.add_argument("--only", help="regex on the alert name")
    ap.add_argument("--json", action="store_true")
    a = ap.parse_args(argv)
    if bool(a.prom_url) == bool(a.svc):
        ap.error("give either --prom-url or --ctx with --svc")
    if a.svc and not a.ctx:
        ap.error("--svc needs --ctx: name the cluster explicitly")
    try:
        a.fetch = http_fetch(a.prom_url) if a.prom_url else kubectl_fetch(a.ctx, a.svc)
        a.step = int(parse_duration(a.step))
        a.max_age = parse_duration(a.max_sample_age)
        a.end = utc(a.end) if a.end else int(dt.datetime.now(dt.timezone.utc).timestamp())
        a.start = utc(a.start) if a.start else a.end - round(a.days * 86400)
    except ValueError as e:
        ap.error(str(e))
    if a.step <= 0 or a.start >= a.end:
        ap.error("need a positive --step and --start before --end")
    return a


def main(argv=None):
    a = parse_args(argv)
    sets = []
    for name, path in [("old", a.compare[0]), ("new", a.compare[1])] if a.compare else [("rules", a.rules)]:
        alerts, records = load_rules(path)
        # Before --only: an empty set would make --compare list every episode of the other as only there.
        if not alerts:
            print(f"no alert rules in {path}", file=sys.stderr)
            return 2
        if a.only:
            alerts = [r for r in alerts if re.search(a.only, r["alert"])]
        sets.append((name, path, alerts, records))
    try:
        alive = alive_steps(a.fetch, a.start, a.end, a.step, a.max_age, a.alive_selector)
    except RuntimeError as e:
        print(f"!! {alive_query(a.max_age, a.alive_selector)}: {e}", file=sys.stderr)
        return 1
    total = (a.end - a.start) // a.step + 1
    print(f"prometheus had data at {len(alive)} of {total} steps", file=sys.stderr)
    if not alive:
        print("no data in the window: wrong URL or service, or a window outside retention", file=sys.stderr)
        return 1

    results, failed = [], 0
    for name, path, alerts, records in sets:
        notes(alerts, records)
        eps, errors = replay(alerts, a.fetch, a.start, a.end, a.step, alive)
        for alert, err in errors:
            print(f"!! {alert}: {err}", file=sys.stderr)
        failed += len(errors)
        results.append((name, path, len(alerts), eps))

    window = f"window {fmt(a.start)} .. {fmt(a.end)} UTC, step {a.step}s"
    if a.compare:
        (_, old_path, old_n, old), (_, new_path, new_n, new) = results
        only_old, only_new = compare(old, new, a.step)
        if a.json:
            print(json.dumps({"only_old": only_old, "only_new": only_new}, indent=1))
        else:
            print(window)
            print(f"old {old_path}: {old_n} rules, {len(old)} episodes")
            print(f"new {new_path}: {new_n} rules, {len(new)} episodes")
            for side, eps in (("old", only_old), ("new", only_new)):
                print(f"only in {side} ({len(eps)}):")
                for e in eps:
                    print(episode_line(e))
    else:
        _, _, n, eps = results[0]
        if a.json:
            print(json.dumps(eps, indent=1))
        else:
            counts = {}
            for e in eps:
                counts[e["alert"]] = counts.get(e["alert"], 0) + 1
            per_alert = " ".join(f"{k}={v}" for k, v in counts.items())
            print(f"{window}, {n} rules, {len(eps)} episodes: {per_alert}".rstrip(": "))
            for e in eps:
                print(episode_line(e))
    if failed:
        print(f"{failed} rules failed to evaluate: the report above lacks their episodes", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
