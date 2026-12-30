#!/usr/bin/env python3
"""Writes hack/rules-test/tests-30-console*/console.yaml: the console's own alerts (KconmonConsole*)
against hand-made series, at the 15s and the 60s resolution, with every `for` at its default and at its
minimum (0s; KconmonConsoleStoreErrors refuses less than window + 1m).

  python3 hack/rules-test/gen_console_tests.py      # from the repo root, after changing a case

Each case is a timeline of console, controller and record series and the evaluations where an alert
must or must not fire; check times sit an evaluation or more away from a boundary, so both engines
pass them. The printed $value of an annotation is computed here as Prometheus computes increase()
(vmflavour.py drops those annotations from the vmalert-tool flavour). Cases marked shift also run
one scrape interval later.
"""
import os
import sys

import yaml

ROOT = sys.argv[1] if len(sys.argv) > 1 else "."
END = 3600  # 60m

NS = "default"
LBL = {"severity": "warning", "scope": "self", "namespace": NS}

PROFILES = {
    # step, gapBridge, fast, factWindow, KconmonConsoleDown's long window (2 x gapBridge)
    "15s": dict(step=15, W=330, F=60, K=240, L=660),
    "1m": dict(step=60, W=420, F=240, K=420, L=840),
}

DESC = {
    "KconmonConsoleDown": "Console mostly unscraped: pods down, crashlooping or pending. Check the console Deployment and target.",
    "KconmonConsoleIngesterDisconnected": "Live events and incident history stop. Check console logs, then its egress to the controller gRPC port.",
    "KconmonConsoleStoreErrors": "Console database queries fail; history, users and audit suffer. Check the database, then console logs.",
    "KconmonConsoleWebhookDeliveryFailing": "Notifications to this endpoint are lost. Check its last status under Settings, Webhooks, then console egress.",
}
ALERTS = list(DESC)
STORE_FOR_MIN = 360  # window 5m + 1m, the render's floor


def fmt_dur(s):
    out = ""
    for u, n in (("h", 3600), ("m", 60), ("s", 1)):
        if s >= n:
            out += f"{s // n}{u}"
            s %= n
    return out or "0s"


def compress(vals):
    """Samples (number, None or 'stale') to promtool's notation."""
    out, i, n = [], 0, len(vals)
    while i < n:
        v = vals[i]
        if v is None:
            j = i
            while j < n and vals[j] is None:
                j += 1
            out.append(f"_x{j - i}")
            i = j
            continue
        if v == "stale":
            out.append("stale")
            i += 1
            continue
        j = i
        d = None
        while j + 1 < n and vals[j + 1] is not None and vals[j + 1] != "stale":
            nd = vals[j + 1] - vals[j]
            if d is None:
                d = nd
            elif nd != d:
                break
            j += 1
        k = j - i
        if k == 0:
            out.append(f"{v:g}")
        else:
            out.append(f"{v:g}{'+' if d >= 0 else '-'}{abs(d):g}x{k}")
        i = j + 1
    return " ".join(out)


def sel(name, labels):
    return name + "{" + ",".join(f'{k}="{v}"' for k, v in labels.items()) + "}"


def bi(pod, node, ns=NS):
    return sel("kconmon_ng_console_build_info", {"commit": "abc", "instance": f"{pod}:9090", "job": "kconmon-ng-console",
                                                 "namespace": ns, "node": node, "pod": pod, "version": "3.0.0"})


def ic(pod, ns=NS):
    return sel("kconmon_ng_console_ingester_connected", {"instance": f"{pod}:9090", "job": "kconmon-ng-console",
                                                         "namespace": ns, "pod": pod})


def leader(pod):
    return sel("kconmon_ng_controller_leader", {"instance": f"{pod}:9090", "job": "kconmon-ng-controller",
                                                "namespace": NS, "pod": pod})


def sq(result, q="ListIncidents"):
    return sel("kconmon_ng_console_store_queries_total", {"instance": "console-a:9090", "job": "kconmon-ng-console",
                                                          "namespace": NS, "pod": "console-a", "query": q, "result": result})


def wd(result, ns=NS):
    return sel("kconmon_ng_console_webhook_deliveries_total", {"instance": "console-a:9090", "job": "kconmon-ng-console",
                                                               "namespace": ns, "pod": "console-a", "result": result})


def wf(ep, ns=NS, pod="console-a"):
    return sel("kconmon_ng_console_webhook_endpoint_failing", {"endpoint": ep, "instance": f"{pod}:9090",
                                                               "job": "kconmon-ng-console", "namespace": ns, "pod": pod})


def wl(ep, ns=NS, pod="console-a"):
    return sel("kconmon_ng_console_webhook_endpoint_last_delivery_timestamp_seconds",
               {"endpoint": ep, "instance": f"{pod}:9090", "job": "kconmon-ng-console", "namespace": ns, "pod": pod})


RETIRED = 600  # webhooks.stateRetired: a switched-off or deleted endpoint reads 0 this long, then its series go


def hooks(spec, ns=NS):
    """Endpoint rows as the console exports them, {endpoint: [(t, "ok"|"failed"|"deleted")...]}: failing 1
    from a final failure to the next success, the outcome's time (test seconds) as the last delivery; a
    deleted endpoint reads 0 for RETIRED, then its series go stale. The 2.x-shaped delivery counter rises
    with the same outcomes, so a rule on it reads the same events."""
    out, ok, failed = {}, [], []
    for ep, outcomes in spec.items():
        f, last = [(0, 0)], []
        for at, what in outcomes:
            if what == "deleted":
                f += [(at, 0), (at + RETIRED, "stale")]
                last.append((at + RETIRED, "stale"))
                continue
            f.append((at, 0 if what == "ok" else 1))
            last.append((at, at))
            (ok if what == "ok" else failed).append((at, 1))
        out[wf(ep, ns)] = gauge(f)
        if last:
            out[wl(ep, ns)] = gauge(last)
    out[wd("ok", ns)] = bursts(ok)
    out[wd("failed", ns)] = bursts(failed)
    return out


def nd(node):
    return sel("kconmon:node_down:bool", {"node": node})


def ready(node):
    return sel("kconmon_ng_node_ready", {"instance": "controller-a:9090", "job": "kconmon-ng-controller", "namespace": NS,
                                         "node": node, "pod": "controller-a"})


def present(a, b, v=1):
    """Gauge v on [a, b), stale on the first scrape at or after b, absent elsewhere."""
    def f(t, step):
        if a <= t < b:
            return v
        if b <= t < b + step and b < END:
            return "stale"
        return None
    return f


def const(v):
    return lambda t, step: v


def gauge(points):
    """[(from, value)...] piecewise constant; value None = absent, 'stale' only at the first sample."""
    def f(t, step):
        cur = None
        for at, v in points:
            if t >= at:
                cur = (at, v)
        if cur is None:
            return None
        if cur[1] == "stale":
            return "stale" if t < cur[0] + step else None
        return cur[1]
    return f


def counter(rate_fn):
    """A counter from 0 at t=0, increasing by rate_fn(t) per second (integral over each step, exact)."""
    def f(t, step):
        total = 0.0
        x = 0
        while x < t:
            total += rate_fn(x) * step
            x += step
        return round(total, 6)
    return f


def bursts(points):
    """A counter with jumps: [(at, +n)...]; the jump shows at the first sample at or after at."""
    def f(t, step):
        return sum(n for at, n in points if at <= t)
    return f


def with_gap(fn, a, b):
    """No sample at all in (a, b): a Prometheus outage, no stale markers."""
    def f(t, step):
        if a < t < b:
            return None
        return fn(t, step)
    return f


def prom_increase(fn, t, W, step):
    """Prometheus 3 increase(x[W]) at t over the samples (t-W, t], with extrapolation."""
    pts = [(x, fn(x, step)) for x in range(0, END + 1, step) if t - W < x <= t]
    pts = [(x, v) for x, v in pts if v is not None and v != "stale"]
    if len(pts) < 2:
        return None
    (t1, v1), (t2, v2) = pts[0], pts[-1]
    delta = 0.0
    prev = v1
    for _, v in pts[1:]:
        delta += v - prev if v >= prev else v
        prev = v
    sampled = t2 - t1
    avg = sampled / (len(pts) - 1)
    to_start = t1 - (t - W)
    to_end = t - t2
    thr = avg * 1.1
    if to_start >= thr:
        to_start = avg / 2
    if delta > 0 and v1 >= 0:
        to_zero = sampled * (v1 / delta)
        if to_zero < to_start:
            to_start = to_zero
    if to_end >= thr:
        to_end = avg / 2
    return delta * (sampled + to_start + to_end) / sampled


def go_g4(x):
    return "%.4g" % x


def crashloop(start, gap, until, run=2):
    """A console in a crashloop from start to until: runs of `run` scrapes, about gap seconds apart, stale at
    the scrape after each run; scraped every step before and after."""
    def f(t, step):
        if t < start or t >= until:
            return 1
        x = (t - start) % (gap + step)
        if gap - (run - 1) * step <= x <= gap:
            return 1
        return "stale" if x == 0 else None
    return f


def scraped(pred, scrape, off):
    """A console scraped every `scrape` seconds at `off` past the resolution grid, up while pred(t): 1, stale
    at the first scrape after a run, nothing between scrapes. Needs an input interval dividing off."""
    def f(t, step):
        if (t - off) % scrape:
            return None
        if pred(t):
            return 1
        return "stale" if t >= scrape and pred(t - scrape) else None
    return f


def twice(cut, spans):
    """The records of cut (cnd or zp) over two spans [(a, b), (c, d)]."""
    pts = [(0, 0)] + [x for a, b in spans for x in ((a, 1), (b, 0))]
    return {k: gauge(pts) for k in cut(*spans[0])}


def cnd(a, b):
    """ClusterNetworkDown on [a, b): its strict and hold records."""
    return {sel("kconmon:cluster_down:bool", {}): gauge([(0, 0), (a, 1), (b, 0)]),
            sel("kconmon:cluster_down_hold:bool", {}): gauge([(0, 0), (a, 1), (b, 0)])}


def zp(a, b):
    """ZonePartition between zones a and b on [a, b): its strict and hold records."""
    z = {"source_zone": "a", "destination_zone": "b"}
    return {sel("kconmon:zone_split:bool", z): gauge([(0, 0), (a, 1), (b, 0)]),
            sel("kconmon:zone_split_hold:bool", z): gauge([(0, 0), (a, 1), (b, 0)])}


def healthy():
    """The steady healthy series every case starts from; a case overrides some of them."""
    return {
        bi("console-a", "n1"): present(0, END + 1),
        ic("console-a"): const(1),
        leader("controller-a"): const(1),
        leader("controller-b"): const(0),
        sq("ok"): counter(lambda t: 100 / 60),
        sq("error"): const(0),
        wd("ok"): const(0),
        wd("failed"): const(0),
        wf("e0"): const(0),
    }


def build(profile, for0):
    p = PROFILES[profile]
    W, K = p["W"], p["K"]

    def S(a15, a60):
        return a15 if profile == "15s" else a60

    # A ConsoleDown resolves once the console is back on half of the scrapes of max(3m, 3 x resolution).
    clear = 120
    run = S(2, 1)

    # A: the console goes away for 20m, a new pod comes back.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[bi("console-b", "n2")] = present(1800, END + 1)
    s[ic("console-b")] = present(1800, END + 1)
    # condition from 600 + W; fires `for` later
    on = 600 + W
    fire = on + (0 if for0 else 120)
    yield dict(name="console-down", series=s, shift=True,
               checks=[(on - 90, "KconmonConsoleDown", False), (fire + 90, "KconmonConsoleDown", True),
                       (1740, "KconmonConsoleDown", True), (1830, "KconmonConsoleDown", True),
                       (1800 + clear, "KconmonConsoleDown", False)] +
               [(t, a, False) for t in (fire + 90, 1740, 1830) for a in ALERTS[1:]])

    # A1: two replicas (with Redis) go away together for good: the same page time as one replica, a scrape
    # of each replica at one time counts once.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[bi("console-b", "n2")] = present(0, 600)
    s[ic("console-b")] = present(0, 600)
    yield dict(name="console-two-replicas-down", series=s, shift=True,
               checks=[(on - 90, "KconmonConsoleDown", False), (fire + 90, "KconmonConsoleDown", True),
                       (END - 60, "KconmonConsoleDown", True)])

    # A1b: one of two replicas goes away for good, the other serves: silent.
    s = healthy()
    s[bi("console-b", "n2")] = present(0, 600)
    s[ic("console-b")] = present(0, 600)
    yield dict(name="console-one-of-two-replicas-down", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", False) for t in (900, 1200, 1500, 2400)])

    # A1c: a fresh install whose rules load before the console's first scrape (90s at 15s, 2m at 60s: the
    # rules ConfigMap, the scrape config and the image pull sync apart): no history is no outage. At 0s
    # the absence before that scrape is not pinned here; the first scrape clears it.
    first = S(90, 120)
    s = healthy()
    s[bi("console-a", "n1")] = present(first, END + 1)
    s[ic("console-a")] = present(first, END + 1)
    yield dict(name="console-install-first-scrape-late", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", False) for t in range(first + 30 if for0 else 30, first + 391, 30)])

    # A1d: a young console (first scrape at 15s, 1m at 60s) scraped to 3m, then a planned gap of 3m (4m at
    # 60s), back for good: the steps before its first scrape are not an outage, silent at any for. At 0s
    # the 60s render pages the evaluation before the first scrape, as for any fresh install; not pinned.
    gap = S(180, 240)
    young = gauge([(15, 1), (180, "stale"), (180 + gap, 1)])
    s = healthy()
    s[bi("console-a", "n1")] = young
    s[ic("console-a")] = young
    yield dict(name="console-young-gap", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", False) for t in range(S(30, 90) if for0 else 30, 180 + gap + 901, 30)])

    # A1e: a young console gone for good at 2m pages after its last scrape as an old one does (7m45s at
    # 15s, 10m at 60s, less for at 0s), not early on the steps before its first scrape.
    last = S(105, 60)
    lead = 120 if for0 else 0
    s = healthy()
    s[bi("console-a", "n1")] = present(15, 120)
    s[ic("console-a")] = present(15, 120)
    yield dict(name="console-young-gone", series=s, shift=False,
               checks=[(last + S(435, 570) - lead, "KconmonConsoleDown", False),
                       (last + S(525, 690) - lead, "KconmonConsoleDown", True)])

    # A2: back a scrape or two after gapBridge: with for, that absence is shorter than gapBridge + for and
    # silent; at 0s it pages once and is held over the first scrapes back.
    back = 600 + W + S(30, 60)
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[bi("console-b", "n2")] = present(back, END + 1)
    s[ic("console-b")] = present(back, END + 1)
    yield dict(name="console-back-just-after-gapbridge", series=s, shift=False,
               checks=[(back + 30, "KconmonConsoleDown", for0), (back + clear, "KconmonConsoleDown", False)])

    # A3: a crashlooping console, gapBridge + 30s (60s: + 60s) without a scrape between runs of two scrapes
    # (one at 60s), each absence shorter than gapBridge + for: one page held over the runs, not one per run,
    # at any for.
    s = healthy()
    s[bi("console-a", "n1")] = crashloop(600, W + S(30, 60), 2700, run)
    s[ic("console-a")] = crashloop(600, W + S(30, 60), 2700, run)
    yield dict(name="console-crashloop", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", True) for t in range(S(1020, 1050) + (0 if for0 else 120), 2731, 60)] +
               [(2700 + clear + 60, "KconmonConsoleDown", False)])

    # A3b: CrashLoopBackOff with runs 2m30s apart (5m at 60s): the console is scraped on a fifth of the
    # scrapes (two fifths at 60s), never absent for gapBridge, and pages once.
    s = healthy()
    s[bi("console-a", "n1")] = crashloop(600, S(135, 240), 2700, run)
    s[ic("console-a")] = crashloop(600, S(135, 240), 2700, run)
    yield dict(name="console-crashloop-fast", series=s, shift=True,
               checks=[(t, "KconmonConsoleDown", False) for t in (660, 840)] +
               [(t, "KconmonConsoleDown", True) for t in range(S(1260, 1440), 2700, 60)] +
               [(2700 + clear + 60, "KconmonConsoleDown", False)])

    # A3c: a release beside another one in the same Prometheus: the other release's console masks nothing.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[bi("console-x", "n2", "other")] = present(0, END + 1)
    s[ic("console-x", "other")] = const(1)
    fire = 600 + W + (0 if for0 else 120)
    yield dict(name="console-down-beside-another-release", series=s, shift=False,
               checks=[(fire + 90, "KconmonConsoleDown", True), (END - 60, "KconmonConsoleDown", True)])

    # A4: the console's node keeps its pod network dead (NodeNetworkDown: Ready, no eviction) for the rest
    # of the hour and the console never moves: the node's trouble the whole time.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[nd("n1")] = gauge([(0, 0), (570, 1)])
    s[nd("n2")] = const(0)
    yield dict(name="console-on-a-network-down-node", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", False) for t in (1200, 2100, 2400, 3000, END - 60)])

    # A5: the console's node reboots without a drain for 6m40s (NotReady from 10m40s): Kubernetes evicts the
    # console at 15m40s and its new pod on n2 pulls the image for 2m (3m at 60s): silent.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    back = S(1110, 1200)
    s[bi("console-b", "n2")] = present(back, END + 1)
    s[ic("console-b")] = present(back, END + 1)
    s[ready("n1")] = gauge([(0, 1), (640, 0), (1000, 1)])
    s[ready("n2")] = const(1)
    yield dict(name="console-node-reboot-then-pull", series=s, shift=True,
               checks=[(t, "KconmonConsoleDown", False) for t in (960, 1020, back - 30, back + 30, back + 90, 1320, 1500)])

    # A6: the same, and the new pod never starts: the reboot explains 2 x gapBridge after the last scrape at
    # most, then it pages.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[ready("n1")] = gauge([(0, 1), (640, 0), (1000, 1)])
    s[ready("n2")] = const(1)
    yield dict(name="console-node-reboot-never-back", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", False) for t in (960, 1080, 1200)] +
               [(t, "KconmonConsoleDown", True) for t in (S(1440, 1620), END - 60)])

    # B: a rollout with a 4 minute gap (Recreate, slow pull): silent.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[bi("console-b", "n2")] = present(840, END + 1)
    s[ic("console-b")] = present(840, END + 1)
    yield dict(name="console-rollout", series=s, shift=False,
               checks=[(t, a, False) for t in (660, 900, 960, 1200, 1500) for a in ALERTS])

    # B2: the same with a 5 minute gap, the bound alerts.md gives: silent at any for.
    s = healthy()
    s[bi("console-a", "n1")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    s[bi("console-b", "n2")] = present(900, END + 1)
    s[ic("console-b")] = present(900, END + 1)
    yield dict(name="console-rollout-5m", series=s, shift=True,
               checks=[(t, "KconmonConsoleDown", False) for t in (660, 900, 930, 960, 990, 1020, 1080, 1200, 1500)])

    # C: a Prometheus outage of 5 minutes: no samples, no stale markers: silent.
    s = {k: with_gap(v, 600, 900) for k, v in healthy().items()}
    yield dict(name="prometheus-gap-5m", series=s, shift=False,
               checks=[(t, a, False) for t in (700, 880, 960, 1200, 1500) for a in ALERTS])

    # D: the console's node is down (node_down) and Kubernetes reschedules the console late: silent.
    s = healthy()
    s[bi("console-a", "n3")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    del s[bi("console-a", "n1")]
    s[bi("console-b", "n4")] = present(1500, END + 1)
    s[ic("console-b")] = present(1500, END + 1)
    s[nd("n3")] = gauge([(0, 0), (560, 1), (2100, 0)])
    s[nd("n4")] = const(0)
    yield dict(name="console-on-a-down-node", series=s, shift=False,
               checks=[(t, "KconmonConsoleDown", False) for t in (1110, 1200, 1440, 1530)])

    # E: the same with an unrelated node down: the console's own outage pages.
    s = healthy()
    s[bi("console-a", "n3")] = present(0, 600)
    s[ic("console-a")] = present(0, 600)
    del s[bi("console-a", "n1")]
    s[bi("console-b", "n4")] = present(1500, END + 1)
    s[ic("console-b")] = present(1500, END + 1)
    s[nd("n5")] = gauge([(0, 0), (560, 1), (2100, 0)])
    s[nd("n3")] = const(0)
    yield dict(name="console-down-beside-another-node", series=s, shift=False,
               checks=[(fire + 90, "KconmonConsoleDown", True), (1440, "KconmonConsoleDown", True),
                       (1500 + clear, "KconmonConsoleDown", False)])

    # F: the only replica loses the stream at 10m, back at 25m.
    s = healthy()
    s[ic("console-a")] = gauge([(0, 1), (600, 0), (1500, 1)])
    on = S(660, 840)
    fire = on + (0 if for0 else 300)
    yield dict(name="ingester-disconnected", series=s, shift=True,
               checks=[(on - 60, "KconmonConsoleIngesterDisconnected", False),
                       (fire + 60, "KconmonConsoleIngesterDisconnected", True),
                       (1470, "KconmonConsoleIngesterDisconnected", True),
                       (1530, "KconmonConsoleIngesterDisconnected", False)] +
               [(t, a, False) for t in (fire + 60, 1470) for a in ALERTS if a != "KconmonConsoleIngesterDisconnected"])

    # F2: the same beside another release whose console and controller stay connected and leading.
    s = healthy()
    s[ic("console-a")] = gauge([(0, 1), (600, 0), (1500, 1)])
    s[ic("console-x", "other")] = const(1)
    s[sel("kconmon_ng_controller_leader", {"instance": "controller-x:9090", "job": "kconmon-ng-controller",
                                           "namespace": "other", "pod": "controller-x"})] = const(1)
    s[leader("controller-a")] = const(1)
    fire = S(660, 840) + (0 if for0 else 300)
    yield dict(name="ingester-disconnected-beside-another-release", series=s, shift=False,
               checks=[(fire + 60, "KconmonConsoleIngesterDisconnected", True),
                       (1470, "KconmonConsoleIngesterDisconnected", True)])

    # G: reconnects of 30s and 45s (one scrape at 60s); a second replica never connected: silent.
    s = healthy()
    s[ic("console-a")] = gauge([(0, 1), (600, 0), (630, 1), (1200, 0), (1245, 1)]) if profile == "15s" else \
        gauge([(0, 1), (600, 0), (660, 1), (1200, 0), (1260, 1)])
    s[ic("console-b")] = const(0)
    yield dict(name="ingester-short-reconnects", series=s, shift=False,
               checks=[(t, "KconmonConsoleIngesterDisconnected", False) for t in (630, 660, 900, 1230, 1260, 1300, 1600)])

    # G2: a 47s break that four 15s scrapes read as 0 (10m15s to 11m00s): silent.
    s = healthy()
    s[ic("console-a")] = gauge([(0, 1), (614, 0), (661, 1)])
    yield dict(name="ingester-break-under-a-minute", series=s, shift=False,
               checks=[(t, "KconmonConsoleIngesterDisconnected", False) for t in (660, 690, 720, 780)])

    # H: the controller is down 10m-20m (stale, then nothing), the stream comes back 45s after it: silent.
    s = healthy()
    s[leader("controller-a")] = present(0, 600)
    s[leader("controller-b")] = present(0, 600, 0)
    s[leader("controller-c")] = present(1200, END + 1)
    s[ic("console-a")] = gauge([(0, 1), (600, 0), (1245 if profile == "15s" else 1260, 1)])
    yield dict(name="ingester-under-controller-outage", series=s, shift=False,
               checks=[(t, "KconmonConsoleIngesterDisconnected", False) for t in (900, 1100, 1260, 1400, 1600, 1800)])

    # I: a 2m controller outage, then the stream never comes back: pages once the outage is K behind.
    s = healthy()
    s[leader("controller-a")] = gauge([(0, 1), (600, "stale"), (720, 1)])
    s[ic("console-a")] = gauge([(0, 1), (600, 0)])
    last_absent = 690
    on = last_absent + K + 30
    fire = on + (0 if for0 else 300)
    yield dict(name="ingester-down-after-controller-returns", series=s, shift=False,
               checks=[(on - 60, "KconmonConsoleIngesterDisconnected", False),
                       (fire + 60, "KconmonConsoleIngesterDisconnected", True),
                       (END - 60, "KconmonConsoleIngesterDisconnected", True)])

    # J: 10% of queries fail from 10m to 30m: minErrors after a minute of errors.
    s = healthy()
    s[sq("error")] = counter(lambda t: 10 / 60 if 600 <= t < 1800 else 0)
    yield dict(name="store-errors", series=s, shift=True,
               checks=[(960 if for0 else 1200, "KconmonConsoleStoreErrors", False),
                       (1140 if for0 else 1380, "KconmonConsoleStoreErrors", True),
                       (1770, "KconmonConsoleStoreErrors", True),
                       (2160, "KconmonConsoleStoreErrors", False)] +
               [(t, a, False) for t in (1770,) for a in ALERTS if a != "KconmonConsoleStoreErrors"])

    # K: bursts: 8 errors at once, under minErrors; 40 errors at a 0.4% share and a 30-error burst (a
    # database switchover) are silent by for.
    s = healthy()
    s[sq("ok")] = counter(lambda t: (2000 if 1100 <= t < 1500 else 100) / 60)
    burst = [(600, 8), (1200, 40), (1800, 30)]
    s[sq("error")] = bursts(burst)
    yield dict(name="store-error-bursts", series=s, shift=False,
               checks=[(t, "KconmonConsoleStoreErrors", False) for t in (630, 700, 900, 1230, 1300, 1500, 1830, 1900, 2100, 2300)])

    # K1: a 30s database switchover at 20 queries a minute: 20 errors, 50% of queries: silent.
    s = healthy()
    s[sq("ok")] = counter(lambda t: 20 / 60)
    s[sq("error")] = bursts([(600, 10), (615, 10)])
    yield dict(name="store-switchover-30s", series=s, shift=False,
               checks=[(t, "KconmonConsoleStoreErrors", False) for t in (630, 700, 800, 900, 1000)])

    # K2: an idle console (4 queries a minute) and a burst of 8 errors: 29% of queries, under minErrors.
    s = healthy()
    s[sq("ok")] = counter(lambda t: 4 / 60)
    s[sq("error")] = bursts([(600, 8)])
    yield dict(name="store-errors-idle-burst", series=s, shift=False,
               checks=[(t, "KconmonConsoleStoreErrors", False) for t in (630, 700, 800, 900)])

    # K3: one query fails for good from 10m (2.5 a minute, a 30s loop's read) beside 300 healthy queries a
    # minute: 0.8% of the traffic, a lasting failure: pages ~for after minErrors and holds.
    s = healthy()
    s[sq("ok")] = counter(lambda t: 300 / 60)
    s[sq("error", "ListMaintenanceWindows")] = counter(lambda t: 2.5 / 60 if t >= 600 else 0)
    yield dict(name="store-lasting-failure-low-share", series=s, shift=True,
               checks=[(1020 if for0 else 1380, "KconmonConsoleStoreErrors", False)] +
               [(t, "KconmonConsoleStoreErrors", True) for t in ((1320 if for0 else 1560), 2400, END - 60)])

    # K4: closed browser tabs: 60 cancelled queries a minute for 40m beside 100 healthy ones: no error, silent.
    s = healthy()
    s[sq("canceled")] = counter(lambda t: 60 / 60 if 600 <= t < 3000 else 0)
    yield dict(name="store-cancelled-queries", series=s, shift=False,
               checks=[(t, "KconmonConsoleStoreErrors", False) for t in (900, 1500, 2100, 2700, 3300)])

    # K5: a database half down under heavy cancelling: 20 errors a minute against 20 answered queries and 400
    # cancelled ones. The summary's share is of the answered queries (50%), not of every call (4.5%).
    s = healthy()
    s[sq("ok")] = counter(lambda t: (20 if t >= 600 else 100) / 60)
    s[sq("error")] = counter(lambda t: 20 / 60 if t >= 600 else 0)
    s[sq("canceled")] = counter(lambda t: 400 / 60 if t >= 600 else 0)
    yield dict(name="store-share-of-answered-queries", series=s, shift=False,
               checks=[(t, "KconmonConsoleStoreErrors", True) for t in (1800, 2400, END - 60)])

    if not for0:
        # L: the error share hovers around 5% for 40m (3m at 9/min, 3m at 1/min): one page, held.
        s = healthy()
        s[sq("error")] = counter(lambda t: (9 if ((t - 600) // 180) % 2 == 0 else 1) / 60 if 600 <= t < END else 0)
        yield dict(name="store-errors-hovering", series=s, shift=False,
                   checks=[(t, "KconmonConsoleStoreErrors", True) for t in range(1800, END - 59, 120)])

    WH = "KconmonConsoleWebhookDeliveryFailing"
    up = 0 if for0 else 60  # the alert's for

    # M: one final failure pages its endpoint; its next delivery succeeding resolves it.
    s = healthy()
    s.update(hooks({"e1": [(600, "failed"), (1500, "ok")]}))
    yield dict(name="webhook-endpoint-fails-then-delivers", series=s, shift=True,
               checks=[(540, WH, False), (720 + up, WH, ["e1"]), (1380, WH, ["e1"]), (1680, WH, False), (2400, WH, False)])

    # N: two endpoints, one series each; a third delivering resolves nothing of theirs.
    s = healthy()
    s.update(hooks({"e1": [(600, "failed"), (1500, "ok")], "e2": [(900, "failed")], "e3": [(300, "ok"), (1200, "ok")]}))
    yield dict(name="webhook-two-endpoints", series=s, shift=False,
               checks=[(780 + up, WH, ["e1"]), (1140, WH, ["e1", "e2"]), (1380, WH, ["e1", "e2"]),
                       (1680, WH, ["e2"]), (END - 60, WH, ["e2"])])

    # N1: an endpoint that keeps failing 20m apart and never delivers: one page, held to the end.
    s = healthy()
    s.update(hooks({"e1": [(600, "failed"), (1800, "failed"), (3000, "failed")]}))
    yield dict(name="webhook-endpoint-keeps-failing", series=s, shift=False,
               checks=[(t, WH, ["e1"]) for t in (780 + up, 1500, 2400, 3300)])

    # N2: another release's console fails deliveries; this one's deliver: silent.
    s = healthy()
    s.update(hooks({"e1": [(600, "failed"), (900, "failed")]}, "other"))
    yield dict(name="webhook-failing-in-another-release", series=s, shift=False,
               checks=[(t, WH, False) for t in (960, 1260, 1800)])

    # O: an endpoint deleted (or switched off) while failing: its series go, the page resolves.
    s = healthy()
    s.update(hooks({"e1": [(600, "failed"), (1500, "deleted")]}))
    yield dict(name="webhook-endpoint-deleted-while-failing", series=s, shift=False,
               checks=[(780 + up, WH, ["e1"]), (1380, WH, ["e1"]), (1680, WH, False), (2400, WH, False)])

    # O1: a console rollout while an endpoint fails: the old pod's series end, the new pod's first scrape
    # comes a scrape later. One page, held through the hand-over.
    step = p["step"]
    s = healthy()
    del s[wf("e0")]
    s[wf("e1")] = gauge([(0, 0), (600, 1), (1500, "stale")])
    s[wl("e1")] = gauge([(600, 600), (1500, "stale")])
    s[wf("e1", pod="console-b")] = gauge([(1500 + step, 1)])
    s[wl("e1", pod="console-b")] = gauge([(1500 + step, 600)])
    yield dict(name="webhook-rollout-while-failing", series=s, shift=False,
               checks=[(t, WH, ["e1"]) for t in (720 + up, 1200, 1470, 1500, 1530, 1560, 1590, 1620, 1680, 1800, 2400)])

    # O2: the endpoint delivers right after the rollout, on the new pod: resolved at once, whatever the
    # old pod exported last.
    s = healthy()
    del s[wf("e0")]
    s[wf("e1")] = gauge([(0, 0), (600, 1), (1500, "stale")])
    s[wl("e1")] = gauge([(600, 600), (1500, "stale")])
    s[wf("e1", pod="console-b")] = gauge([(1500 + step, 1), (1620, 0)])
    s[wl("e1", pod="console-b")] = gauge([(1500 + step, 600), (1620, 1620)])
    yield dict(name="webhook-rollout-then-delivers", series=s, shift=False,
               checks=[(1560, WH, ["e1"]), (1680, WH, False), (1800, WH, False), (2400, WH, False)])

    # O3: the database away 2m while an endpoint fails: the replica drops its series after a minute
    # without a read and exports them again on its first read. One page, held.
    s = healthy()
    s[wf("e1")] = gauge([(0, 0), (600, 1), (1560, "stale"), (1680, 1)])
    s[wl("e1")] = gauge([(600, 600), (1560, "stale"), (1680, 600)])
    yield dict(name="webhook-database-blip-while-failing", series=s, shift=False,
               checks=[(t, WH, ["e1"]) for t in (720 + up, 1200, 1530, 1590, 1650, 1710, 1740, 1770, 1800, 2400)])

    # O4: one failed scrape of the console (its series stale for a scrape) while an endpoint fails.
    s = healthy()
    s[wf("e1")] = gauge([(0, 0), (600, 1), (1500, "stale"), (1500 + step, 1)])
    s[wl("e1")] = gauge([(600, 600), (1500, "stale"), (1500 + step, 600)])
    yield dict(name="webhook-failed-scrape-while-failing", series=s, shift=False,
               checks=[(t, WH, ["e1"]) for t in (720 + up, 1470, 1500, 1530, 1560, 1590, 1620, 1800)])

    # O5: the database away 5m + 2 x resolution while an endpoint fails, at the worst phase: the replica's
    # last read at 25m just before the database went, its series dropped a minute later just before a
    # scrape, its first read back 15s after the database, the series on the next scrape. One page, held.
    back = -(-(1500 + p["W"] + 15) // step) * step
    s = healthy()
    s[wf("e1")] = gauge([(0, 0), (600, 1), (1560, "stale"), (back, 1)])
    s[wl("e1")] = gauge([(600, 600), (1560, "stale"), (back, 600)])
    yield dict(name="webhook-database-away-gapbridge-while-failing", series=s, shift=False,
               checks=[(t, WH, ["e1"]) for t in (720 + up, *range(1500, back + 241, 30))])

    # P: ClusterNetworkDown and ZonePartition explain each alert's condition, held inside a 31m cut
    # (9m-40m), and the console trouble the cut left behind after it ends.
    WH = "KconmonConsoleWebhookDeliveryFailing"
    for kind, cut in (("cnd", cnd), ("zp", zp)):
        s = healthy()
        s.update(cut(540, 2400))
        s[bi("console-a", "n1")] = present(0, 600)
        s[ic("console-a")] = present(0, 600)
        s[bi("console-b", "n2")] = present(2400, END + 1)
        s[ic("console-b")] = present(2400, END + 1)
        yield dict(name=f"{kind}-console-down-inside-the-cut", series=s, shift=False,
                   checks=[(t, "KconmonConsoleDown", False) for t in (1200, 1800, 2370, 2460, 2520, 2640, 2760)])
        s = healthy()
        s.update(cut(540, 2400))
        s[ic("console-a")] = gauge([(0, 1), (600, 0), (2430, 1)])
        yield dict(name=f"{kind}-ingester-inside-the-cut", series=s, shift=False,
                   checks=[(t, "KconmonConsoleIngesterDisconnected", False) for t in (1200, 1800, 2370, 2460)])
        s = healthy()
        s.update(cut(540, 2400))
        s[sq("error")] = counter(lambda t: 100 / 60 if 600 <= t < 2400 else 0)
        yield dict(name=f"{kind}-store-inside-the-cut", series=s, shift=False,
                   checks=[(t, "KconmonConsoleStoreErrors", False) for t in (1500, 1800, 2370, 2600, 2800)])
        # Endpoints whose last outcome failed inside the cut stay quiet after it, to their next delivery.
        s = healthy()
        s.update(cut(540, 2400))
        s.update(hooks({"e1": [(700, "failed")], "e2": [(1000, "failed")]}))
        yield dict(name=f"{kind}-webhook-failures-inside-the-cut", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1800, 2370, 2520, 2700, END - 300)])
        s = healthy()
        s.update(cut(600, 1500))
        s.update(hooks({"e1": [(1000, "failed"), (2400, "ok")]}))
        yield dict(name=f"{kind}-webhook-cut-failure-then-delivers", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1620, 2100, 2700)])
        # The next failure after the cut pages at once, for after it: the cut does not explain it, and the
        # record writes the endpoint a zero, so the latch is not read for a window more.
        s = healthy()
        s.update(cut(600, 1500))
        s.update(hooks({"e1": [(1000, "failed"), (1800, "failed")]}))
        yield dict(name=f"{kind}-webhook-fails-again-after-the-cut", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1440, 1620, 1770)] +
                   [(t, WH, ["e1"]) for t in (1845 + up, 2700, END - 60)])
        # An endpoint dead before the cut: paged, quiet while the cut holds, paged again after it.
        s = healthy()
        s.update(cut(900, 1800))
        s.update(hooks({"e1": [(120, "failed")]}))
        yield dict(name=f"{kind}-webhook-dead-before-the-cut", series=s, shift=False,
                   checks=[(600, WH, ["e1"]), (1200, WH, False), (1500, WH, False), (2400, WH, ["e1"]), (END - 60, WH, ["e1"])])
        # The cut takes the console's scrape too: an endpoint whose delivery failed inside it is read back
        # when the scrape returns, its last outcome inside the cut's span: quiet to its next delivery.
        s = healthy()
        del s[wf("e0")]
        s.update(cut(540, 2400))
        s[wf("e1")] = gauge([(0, 0), (600, "stale"), (2400, 1)])
        s[wl("e1")] = gauge([(0, 300), (600, "stale"), (2400, 900)])
        yield dict(name=f"{kind}-webhook-failure-inside-unscraped-cut", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 2370, 2430, 2490, 2550, 2610, 2700, 3000, END - 60)])
        # The same, read back 15m after the cut.
        s = healthy()
        del s[wf("e0")]
        s.update(cut(540, 1800))
        s[wf("e1")] = gauge([(0, 0), (600, "stale"), (2700, 1)])
        s[wl("e1")] = gauge([(0, 300), (600, "stale"), (2700, 900)])
        yield dict(name=f"{kind}-webhook-cut-failure-read-back-later", series=s, shift=False,
                   checks=[(t, WH, False) for t in (2100, 2670, 2700, 2730, 2760, 2790, 2820, 3000, END - 60)])
        # A failure after the cut while the console is still unscraped is not the cut's: read back, it pages.
        s = healthy()
        del s[wf("e0")]
        s.update(cut(540, 1800))
        s[wf("e1")] = gauge([(0, 0), (600, "stale"), (2700, 1)])
        s[wl("e1")] = gauge([(0, 300), (600, "stale"), (2700, 2400)])
        yield dict(name=f"{kind}-webhook-failure-after-the-cut-read-back", series=s, shift=False,
                   checks=[(2670, WH, False), (2760 + up, WH, ["e1"]), (3000, WH, ["e1"]), (END - 60, WH, ["e1"])])
        # A cut's failure stays the cut's through a database blip after the cut (series gone 3m).
        s = healthy()
        s.update(cut(600, 1500))
        s.update(hooks({"e1": [(1000, "failed")]}))
        s[wf("e1")] = gauge([(0, 0), (1000, 1), (2400, "stale"), (2580, 1)])
        s[wl("e1")] = gauge([(1000, 1000), (2400, "stale"), (2580, 1000)])
        yield dict(name=f"{kind}-webhook-cut-failure-then-database-blip", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1800, 2370, 2430, 2490, 2550, 2610, 2700, 3000)])
        # Two cuts 15m apart, then a database blip (series gone 3m). e1 failed inside the first cut and has
        # not delivered since: quiet throughout. e2 failed between the cuts: paged, quiet in the second,
        # paged after it (the second cut's span is its own) and held through the blip.
        s = healthy()
        s.update(twice(cut, [(300, 900), (1800, 2400)]))
        s.update(hooks({"e1": [(600, "failed")], "e2": [(1200, "failed")]}))
        for ep, at in (("e1", 600), ("e2", 1200)):
            s[wf(ep)] = gauge([(0, 0), (at, 1), (3000, "stale"), (3180, 1)])
            s[wl(ep)] = gauge([(at, at), (3000, "stale"), (3180, at)])
        yield dict(name=f"{kind}-webhook-two-cuts", series=s, shift=False,
                   checks=[(900, WH, False), (1320 + up, WH, ["e2"]), (2100, WH, False)] +
                   [(t, WH, ["e2"]) for t in (2850, 3030, 3090, 3150, 3210, 3300, END - 60)])
        # e1 failed inside a first cut and gets no delivery after it. A second cut takes the console's
        # scrape for 19m, longer than the hold and the latch's own window together, and moves the span:
        # read back after it, e1 is still the first cut's, quiet.
        s = healthy()
        del s[wf("e0")]
        s.update(twice(cut, [(300, 900), (1500, 2700)]))
        s[wf("e1")] = gauge([(0, 0), (600, 1), (1560, "stale"), (2700, 1)])
        s[wl("e1")] = gauge([(0, 120), (600, 600), (1560, "stale"), (2700, 600)])
        yield dict(name=f"{kind}-webhook-cut-failure-read-back-after-a-second-unscraped-cut", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 2400, 2670, 2730, 2760 + up, 3000, 3300, END - 60)])
        # The same failure; the second cut leaves the console scraped, then its series are away 20m (the
        # console down, or the database away and the replica dropping them): still the first cut's.
        s = healthy()
        del s[wf("e0")]
        s.update(twice(cut, [(300, 900), (1500, 1800)]))
        s[wf("e1")] = gauge([(0, 0), (600, 1), (2100, "stale"), (3300, 1)])
        s[wl("e1")] = gauge([(0, 120), (600, 600), (2100, "stale"), (3300, 600)])
        yield dict(name=f"{kind}-webhook-cut-failure-then-a-second-cut-then-console-away", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1650, 2400, 3000, 3270, 3330, 3360 + up, END - 60)])
        # Deleted while latched: quiet. Its latch series stays, idle: ids are never reused.
        s = healthy()
        s.update(cut(300, 900))
        s.update(hooks({"e1": [(600, "failed"), (1200, "deleted")]}))
        yield dict(name=f"{kind}-webhook-cut-failure-then-deleted", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1500, 2400, END - 60)])
        # e1 failed inside cut 1 and gets no delivery after it; cut 2 (scraped) moves the span; e1 is
        # switched off at 35m (reads 0, series gone 10m later) and on again at 50m with its row unchanged:
        # its last outcome is still cut 1's failure, quiet until its next delivery.
        s = healthy()
        del s[wf("e0")]
        s.update(twice(cut, [(300, 900), (1500, 1800)]))
        s[wf("e1")] = gauge([(0, 0), (600, 1), (2100, 0), (2700, "stale"), (3000, 1)])
        s[wl("e1")] = gauge([(0, 120), (600, 600), (2700, "stale"), (3000, 600)])
        yield dict(name=f"{kind}-webhook-cut-failure-second-cut-then-switched-off-and-on", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1650, 2040, 2400, 2760, 3030, 3060 + up, 3300, 3600, END - 60)])
        # The same, switched on again inside stateRetired (off 35m-40m, series never gone).
        s = healthy()
        del s[wf("e0")]
        s.update(twice(cut, [(300, 900), (1500, 1800)]))
        s[wf("e1")] = gauge([(0, 0), (600, 1), (2100, 0), (2400, 1)])
        s[wl("e1")] = gauge([(0, 120), (600, 600)])
        yield dict(name=f"{kind}-webhook-cut-failure-second-cut-then-off-and-on-within-retire", series=s, shift=False,
                   checks=[(t, WH, False) for t in (1200, 1650, 2040, 2400, 2460 + up, 3000, END - 60)])
    # A 5m cut that takes the console's scrape, the failure inside it: quiet.
    s = healthy()
    del s[wf("e0")]
    s.update(cnd(600, 900))
    s[wf("e1")] = gauge([(0, 0), (630, "stale"), (900, 1)])
    s[wl("e1")] = gauge([(0, 300), (630, "stale"), (900, 700)])
    yield dict(name="cnd-webhook-failure-inside-short-unscraped-cut", series=s, shift=False,
               checks=[(t, WH, False) for t in (870, 930, 990, 1050, 1110, 1200, 1500, END - 60)])


OFF_GRID_EVAL = {"15s": 10, "1m": 30}


def off_grid(profile, for0):
    """KconmonConsoleDown with the console scraped 5s (15s at 60s) past the resolution grid. Its bars count a
    resolution step once the step has closed, so an evaluation between the scrape that ends an absence longer
    than a bar's window and the end of that scrape's step sees no step at all: the bar must count that as
    zero steps, not drop out of the condition. vmalert evaluates on :00 and :30, which at 60s puts every other evaluation
    there; Prometheus evaluates a group at an offset inside its interval, which the 10s evaluations of the
    15s file stand in for (two of three off the grid). One page held, at any for."""
    def S(a15, a60):
        return a15 if profile == "15s" else a60

    ev, scrape, off = OFF_GRID_EVAL[profile], S(15, 60), S(5, 15)
    run, down = S(30, 60), 300
    A = "KconmonConsoleDown"

    def one_page(first, last, dense):
        """Firing from an evaluation after first to one before last: checked every minute up to dense and at
        every evaluation from there. Quiet before and after."""
        return ([(t, A, False) for t in (900, last + 2 * ev, last + 300)] +
                [(t, A, True) for t in [*range(first + ev, dense, 60), *range(dense, last - ev + 1, ev)]])

    def crash(start, until):
        return lambda t: t < start or t >= until or (t - start) % (run + down) >= down

    # Q1: CrashLoopBackOff at its 5m cap from 10m, runs of two scrapes (one at 60s), back for good with
    # the third run: the run after the page does not read as a return.
    first = S(980, 1140) + (0 if for0 else 120)
    yield dict(name="console-crashloop-off-grid", istep=off, shift=False,
               series={bi("console-a", "n1"): scraped(crash(600, S(1560, 1620)), scrape, off)},
               checks=one_page(first, S(1640, 1710), first + ev))

    # Q2: gone for longer than 2 x gapBridge from 10m, back for good: the first scrape back does not end the
    # page early (at 0s it would page twice).
    back = S(1500, 1560)
    first = S(950, 1080) + (0 if for0 else 120)
    yield dict(name="console-back-after-long-outage-off-grid", istep=off, shift=False,
               series={bi("console-a", "n1"): scraped(lambda t: t < 600 or t >= back, scrape, off)},
               checks=one_page(first, S(1580, 1650), back - 30))

    # Q3: the same, back into a crashloop for one run, then for good.
    until = back + run + down
    yield dict(name="console-crashloop-after-long-outage-off-grid", istep=off, shift=False,
               series={bi("console-a", "n1"): scraped(lambda t: t < 600 or t >= until or (t >= back and (t - back) % (run + down) < run),
                                                      scrape, off)},
               checks=one_page(first, S(1910, 2010), back - 30))


def annotations(alert, profile, value):
    W = fmt_dur(PROFILES[profile]["W"])
    summary = {
        "KconmonConsoleDown": f"console: down, no metrics for {W} of {fmt_dur(PROFILES[profile]['L'])}",
        "KconmonConsoleIngesterDisconnected": "console: controller event stream down, all replicas",
        "KconmonConsoleStoreErrors": f"console store: {value} of queries failing, 5m",
        "KconmonConsoleWebhookDeliveryFailing": f"webhook {value}: last delivery failed after retries",
    }[alert]
    return {"summary": summary, "description": DESC[alert],
            "runbook_url": "https://esdmitrii.github.io/kconmon-ng/reference/alerts/#" + alert.lower()}


def value_for(alert, series, t, step):
    t = t // 30 * 30  # the annotation is the one of the last evaluation at or before t
    if alert == "KconmonConsoleStoreErrors":
        err = sum(prom_increase(v, t, 300, step) or 0 for k, v in series.items() if "store_queries" in k and 'result="error"' in k)
        tot = sum(prom_increase(v, t, 300, step) or 0 for k, v in series.items()
                  if "store_queries" in k and 'result="canceled"' not in k)
        return go_g4(err / tot * 100) + "%"
    return None


def shifted(series, by):
    return {k: (lambda fn: (lambda t, step: fn(t - by, step) if t - by >= 0 else fn(0, step)))(v) for k, v in series.items()}


def emit(profile, cases):
    tests = []
    for c in cases:
        step = c.get("istep", PROFILES[profile]["step"])
        variants = [(c["name"], c["series"], 0)]
        if c["shift"]:
            variants.append((c["name"] + " shifted one scrape", shifted(c["series"], step), step))
        for name, series, by in variants:
            inputs = []
            for k, fn in series.items():
                vals = [fn(t, step) for t in range(0, END + 1, step)]
                inputs.append({"series": k, "values": compress(vals)})
            checks = []
            for t, alert, firing in c["checks"]:
                t = t + by
                exp = []
                if isinstance(firing, list):
                    exp = [{"exp_labels": dict(LBL, endpoint=ep), "exp_annotations": annotations(alert, profile, ep)} for ep in firing]
                elif firing:
                    exp = [{"exp_labels": dict(LBL), "exp_annotations": annotations(alert, profile, value_for(alert, series, t, step))}]
                checks.append({"eval_time": fmt_dur(t), "alertname": alert, "exp_alerts": exp})
            test = {"name": name, "interval": f"{step}s", "input_series": inputs, "alert_rule_test": checks}
            if c.get("exprs"):
                test["promql_expr_test"] = [{"expr": e, "eval_time": fmt_dur(t + by), "exp_samples": [{"labels": "{}", "value": v}]}
                                            for t, e, v in c["exprs"]]
            tests.append(test)
    return tests


def main():
    for profile in PROFILES:
        res = "15s" if profile == "15s" else "60s"
        for for0 in (False, True):
            d = os.path.join(ROOT, "hack/rules-test", "tests-30-console" + ("" if profile == "15s" else "-1m") + ("-for0" if for0 else ""))
            os.makedirs(d, exist_ok=True)
            fors = f"every `for` at {'its minimum' if for0 else 'its default'}"
            files = (("console.yaml", "30s", build(profile, for0),
                      f"the console's own alerts at the {res} resolution, {fors}."),
                     ("console-off-grid.yaml", f"{OFF_GRID_EVAL[profile]}s", off_grid(profile, for0),
                      f"KconmonConsoleDown at the {res} resolution, {fors}, scraped and evaluated off the resolution grid."))
            for fname, ev, cases, what in files:
                doc = {"rule_files": ["RULES_FILE"], "evaluation_interval": ev, "tests": emit(profile, cases)}
                head = (f"# Generated by hack/rules-test/gen_console_tests.py, do not edit: {what}\n"
                        "# Each test names the property it pins; render-and-test.sh renders the chart for this directory.\n")
                with open(os.path.join(d, fname), "w") as fh:
                    fh.write(head)
                    yaml.safe_dump(doc, fh, sort_keys=False, width=1000)


main()
