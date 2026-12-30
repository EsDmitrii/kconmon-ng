#!/usr/bin/env python3
"""The perturbation battery of process-redesign.md 2.4: operators O1-O14 applied to a family's base
scenarios at the anchors pending, firing, tail and just after recovery, at 15s and at 60s.

  battery.py gen MANIFEST --out DIR [--tier 1|2] [--only-cells]   write the cells, print the listing
  battery.py list MANIFEST [--tier 1|2]                           the cells, nothing written
  battery.py caps                                                 which sim capabilities the operators find

A manifest is hack/alert-sim/battery/<name>.yaml:

  family: node                       # the family whose files the task owns (hack/ownership)
  card: cards/node.md                # the card, relative to the SDD directory; its name keys the state budget's
                                     # cards: (gate step 3 holds the task to the measured budget plus that delta)
  cells: [node/x.yaml, node/y.yaml@60s]   # the card table: scenarios run as they are (gate step 4)
    - {cell: group/z.yaml@60s, step: L3}  # a cell of a later lane step: gate --step L1 holds it to no regression
  base:                              # what the operators perturb
    - spec: node/hang-before-cordon.yaml # relative to scenarios/; its 60s profile is taken when it has one
      subject: n5                    # default: the first node the first timeline event names
      join_zone: zone-c              # O8 join2, defaults to the first zone in sorted order
      anchors: {pending: 1m, firing: 5m, tail: 20m, after: 32m}   # default: from the expectations
      hover: {event: 0, param: pct, threshold: 20}                 # O13: the event and parameter to scale
      render: {for: prometheusRule.nodeLost.for, for_min: 1m, neighbours: [prometheusRule.nodesUnreachable.enabled]}
  operators: [O1, O2, ...]           # default O1-O10, plus O11-O14 where a base names what they need
  override:                          # per operator cell: permanent control, n/a or known
    some-case.O12-repeat6m: {permanent: degraded/example.yaml@repeat6m}
    O10: {skip: "n/a: ..."}          # key: OP, OP@ANCHOR or a full cell id
    O7@pending: {known: T23}
  readers: [group, agent]            # gate step 6: the reader families whose tier 1 runs
  mutants:                           # gate step 7: each must turn its cell red
    - {id: m1, file: charts/kconmon-ng/templates/_rules_node.tpl, old: "...", new: "...", cell: node/x.yaml@60s}

The expectation of an operator cell is the base scenario's own (process-redesign.md 2.4, the metamorphic
relations): the same alerts and series, one episode each, each boundary within one evaluation (plus one
resolution at 60s) and later by what the operator holds up (the gap, the stagger). O12 repeats expect a
second episode per series, O13 levels below the threshold expect silence. The cells run with the episode
oracle (gen.py run --oracle episodes).
"""
import argparse
import copy
import hashlib
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import yaml  # noqa: E402

import sim  # noqa: E402

SCENARIOS = os.path.join(HERE, "scenarios")
DEFAULT_OPS = ["O1", "O2", "O3", "O4", "O5", "O6", "O7", "O8", "O9", "O10"]
ALL_OPS = DEFAULT_OPS + ["O11", "O12", "O13", "O14"]
# Events that are the trouble itself (O11 staggers them, O12 repeats them); planned events are not.
TROUBLE = {"node_hang", "node_isolate", "pod_net_down", "kubelet_down", "iptables", "pair_block", "loss",
           "tcp_block", "pmtu_hole", "dns_fail", "external_down", "agent_hang", "agent_overload", "agent_starve",
           "agent_crashloop", "agent_pending", "udp_send_fail", "segment_isolate", "zone_partition", "coredns_down",
           "uplink_loss", "interseg_loss", "upstream_loss", "controller_cut"}
NODE_KEYS = ("node", "nodes", "a", "b", "src", "dst", "pair", "except")


# ------------------------------------------------------------------------------------------------
# Capabilities: operators that need a sim feature another task adds run once it exists.
# ------------------------------------------------------------------------------------------------

def capabilities():
    ev = set(sim.Timeline.EVENTS)
    keys = set(sim.Cluster.KEYS)
    hole = next((e for e in ("rule_hole", "eval_hole", "rule_gap", "evaluation_gap") if e in ev), None)
    return {"rule_hole": hole,
            "scrape_phase": next((k for k in ("scrape_phase",) if k in keys), None),
            "group_order": next((k for k in ("vmalert_phase", "group_order", "eval_order") if k in keys), None)}


# ------------------------------------------------------------------------------------------------
# Base scenarios
# ------------------------------------------------------------------------------------------------

class Base:
    """One base scenario at one resolution: its dict (profile applied), expectations and anchors."""

    def __init__(self, entry, profile=None):
        self.entry = entry
        self.spec = entry["spec"]
        self.path = os.path.join(SCENARIOS, self.spec)
        with open(self.path) as f:
            raw = yaml.safe_load(f)
        self.profile = profile
        d = sim.Scenario.apply_profile(raw, profile, self.spec) if profile else \
            {k: v for k, v in raw.items() if k != "profiles"}
        self.d = d
        self.sc = sim.Scenario.from_dict(copy.deepcopy(d), path=self.path)
        c = self.sc.cluster
        self.ev = c.eval
        self.res = max(c.scrape, c.dedup)
        self.nodes = list(c.nodes)
        self.stem = os.path.splitext(os.path.basename(self.spec))[0] + (f".{profile}" if profile else "")
        self.subject = entry.get("subject") or self._first_node()
        self.anchors = self._anchors(entry.get("anchors") or {})

    def _first_node(self):
        for ev in self.sc.timeline:
            for k in NODE_KEYS:
                v = ev.get(k)
                if v:
                    return str(v[0] if isinstance(v, list) else v)
        return self.nodes[-1]

    def window_bounds(self):
        """(earliest from, latest from, earliest to, latest to) over the alert expectations, in seconds
        relative to the event; to None when an alert is still firing at the end."""
        fl, fh, tl, th = [], [], [], []
        for e in self.d.get("expect") or []:
            f = e["from"] if isinstance(e["from"], list) else [e["from"], e["from"]]
            fl.append(sim.dur(f[0]))
            fh.append(sim.dur(f[1]))
            to = e.get("to", "end")
            if to == "end":
                tl.append(None)
                continue
            t = to if isinstance(to, list) else [to, to]
            tl.append(sim.dur(t[0]))
            th.append(sim.dur(t[1]))
        if not fl:
            return None
        return min(fl), max(fh), (None if None in tl else min(tl)), (max(th) if th and None not in tl else None)

    def _anchors(self, given):
        out = {k: sim.dur(v) for k, v in given.items()}
        if out:
            return out
        b = self.window_bounds()
        if b is None:
            return {"pending": 60, "firing": 5 * 60, "tail": 15 * 60}
        fl, fh, tl, th = b
        out = {"pending": max(self.ev, fl - 60), "firing": fh + 60}
        if tl is not None and tl - 120 > out["firing"]:
            out["tail"] = tl - 120
        if th is not None:
            out["after"] = th + 60
        return out

    def trouble(self):
        return [(i, e) for i, e in enumerate(self.sc.timeline) if e.get("event") in TROUBLE]

    def recovery(self):
        """When the last trouble event ends, in seconds after the event; None if one lasts to the end."""
        ends = []
        for _, e in self.trouble():
            if "for" not in e or e["for"] == "end":
                return None
            ends.append(sim.dur(e["at"]) + sim.dur(e["for"]))
        return max(ends) if ends else None

    def peer(self, avoid=()):
        """A node the scenario does not touch and no controller or Prometheus runs on."""
        named = set(avoid) | {self.subject}
        for e in self.sc.timeline:
            for k in NODE_KEYS:
                v = e.get(k)
                for n in (v if isinstance(v, list) else [v] if v else []):
                    named.add(str(n))
        c = self.sc.cluster
        busy = set(getattr(c, "ctrl_nodes", []) or []) | {getattr(c, "prometheus", None)}
        free = [n for n in reversed(self.nodes) if n not in named and n not in busy]
        return free[0] if free else None


# ------------------------------------------------------------------------------------------------
# Cells
# ------------------------------------------------------------------------------------------------

class Cell:
    def __init__(self, base, op, variant, anchor, d, slack_late, note=""):
        self.base, self.op, self.variant, self.anchor = base, op, variant, anchor
        self.d, self.slack_late, self.note = d, slack_late, note
        self.skip = None
        self.known = None

    @property
    def id(self):
        parts = [self.base.stem, self.op + (f"-{self.variant}" if self.variant else "")]
        if self.anchor:
            parts.append(self.anchor)
        return re.sub(r"[^A-Za-z0-9_.-]", "-", ".".join(parts))


def widen(d, base, slack_late, shift=0, stall=None):
    """The base's alert expectations with every boundary widened by one evaluation (plus a resolution at
    60s) on both sides and by slack_late more on the late side; shift moves the window (O12)."""
    early = base.ev + (base.res if base.res > 15 else 0)
    late = early + slack_late
    out = []
    for e in d.get("expect") or []:
        e = dict(e)
        # The relation is the page set. A pair alert's direction reads verdicts that a gap or a restart
        # empties for a while, and its switch times are not shifted with the window.
        e.pop("direction", None)
        f = e["from"] if isinstance(e["from"], list) else [e["from"], e["from"]]
        # A stall keeps firing instances. Adding its length to an onset already due
        # before it can push the end floor past the first fresh evaluation.
        from_hi = sim.dur(f[1]) + shift + late
        held = stall is not None and sim.dur(f[1]) <= stall
        if held:
            from_hi = min(stall, sim.dur(f[1]) + early)
        e["from"] = [sim.fmt(max(-120, sim.dur(f[0]) + shift - early)), sim.fmt(from_hi)]
        to = e.get("to", "end")
        if to != "end":
            t = to if isinstance(to, list) else [to, to]
            # A short episode widened on both sides can get an end window that opens before the start window
            # closes (60s, a 90s gap: 4m30s of slack); the oracle refuses that, so the end opens no earlier.
            # A pending stall can delay the page, but cannot move the fault's recovery.
            # When evaluations resume at or before the earliest original end, require the
            # page by that end instead of requiring a recovered fault to stay firing.
            if stall is not None and not held and stall + slack_late <= sim.dur(t[0]) < from_hi:
                from_hi = sim.dur(t[0])
                e["from"][1] = sim.fmt(from_hi)
            floor = from_hi
            if held and sim.dur(t[0]) > stall:
                # The oracle allows one evaluation, i.e. the last tick inside the stall.
                floor = stall + slack_late
            e["to"] = [sim.fmt(max(sim.dur(t[0]) + shift - early, floor)), sim.fmt(max(sim.dur(t[1]) + shift + late, floor))]
        out.append(e)
    return out


def cell_dict(base, name, timeline_add=(), cluster=None, expect=None, slack_late=0, values=None, duration_min=0):
    d = copy.deepcopy(base.d)
    d["name"] = name
    d["description"] = f"battery cell of {base.spec}" + (f"@{base.profile}" if base.profile else "")
    d["source"] = "hack/alert-sim/battery.py"
    d.pop("expect_records", None)
    d["timeline"] = list(d.get("timeline") or []) + list(timeline_add)
    if cluster:
        d["cluster"] = {**(d.get("cluster") or {}), **cluster}
    if duration_min:
        cur = sim.dur((d.get("cluster") or {}).get("duration", "75m"))
        if cur < duration_min:
            d["cluster"] = {**(d.get("cluster") or {}), "duration": sim.fmt(duration_min)}
    if values:
        d["values"] = {**(d.get("values") or {}), **values}
    if expect is not None:
        d["expect"] = expect
        d.pop("expect_silent", None)
        if not expect:
            d.pop("expect", None)
            d["expect_silent"] = True
    elif d.get("expect"):
        d["expect"] = widen(d, base, slack_late)
    for k in ("tags",):
        d.pop(k, None)
    return d


def at(t):
    return sim.fmt(t)


def explicit_nodes(base, add):
    """cluster.nodes as a list with add appended, zones pinned so the old nodes keep theirs."""
    c = base.sc.cluster
    nodes = list(c.nodes) + list(add)
    out = {"nodes": nodes}
    if any(c.zone.values()):
        zones = {}
        for n in c.nodes:
            zones.setdefault(c.zone[n], []).append(n)
        join_zone = base.entry.get("join_zone", sorted(zones)[0])
        zones[join_zone] += list(add)
        out["zones"] = zones
    segs = ((base.d or {}).get("cluster") or {}).get("segments")
    if isinstance(segs, dict) and segs:
        # Every node needs a segment once segments are explicit; joiners take the first one's gateway.
        segs = copy.deepcopy(segs)
        first = next(iter(segs))
        if isinstance(segs[first], dict):
            segs[first]["nodes"] = list(sim._as_list(segs[first].get("nodes"))) + list(add)
        else:
            segs[first] = list(sim._as_list(segs[first])) + list(add)
        out["segments"] = segs
    return out


GROUP_LETTERS = {"V": "kconmon-verdicts", "R": "kconmon-records", "A": "kconmon-alerts"}


def group_phases(order, phases):
    """{group: phase} that evaluates the groups in order ("VRA": verdicts, records, alerts)."""
    return {GROUP_LETTERS[c]: p for c, p in zip(order, phases)}


def adjust_departing_source(cell, scenario, event):
    """P7 V1. Only the departing source loses its pair with the affected node."""
    base = cell.base
    peer = event["node"]
    when = sim.dur(event["at"])
    if cell.op == "O7" and cell.anchor == "pending" and (
            when >= base.window_bounds()[0] or when + sim.dur(event["for"]) < base.recovery()):
        raise sim.SpecError(f"{cell.id}: reboot no longer spans onset and recovery")
    for e in scenario["expect"]:
        labels = e.get("labels", {})
        if e["alert"] != "PairNetworkDown" or labels.get("destination_node") != base.subject:
            continue
        sources = labels["source_node"]
        if not isinstance(sources, list) or peer not in sources or len(sources) < 2:
            raise sim.SpecError(f"{cell.id}: expected a group of sources including {peer}")
        e["labels"] = dict(labels, source_node=[n for n in sources if n != peer])
        if cell.anchor == "firing":
            # Only the departing peer resolves. Every other pair keeps firing.
            start = [e["from"][0], sim.fmt(min(sim.dur(e["from"][1]), when))]
            pair = dict(labels, source_node=peer)
            scenario["expect"].append({**e, "labels": pair, "from": start, "to": sim.fmt(when)})
            if cell.op == "O7":
                # V1 uses the default factWindow (2m + fast + two evaluations)
                # after maintenance, followed by PairNetworkDown's 3m timer.
                # At 60s the cut ends before this peer can page again.
                fast = max(60, 4 * base.res)
                rearm = when + sim.dur(event["for"]) + 120 + fast + 2 * base.ev + 180
                if rearm < base.recovery():
                    scenario["expect"].append({**e, "labels": dict(pair),
                                               "from": [at(rearm), at(min(rearm + 2 * base.ev, base.recovery()))]})
        return
    raise sim.SpecError(f"{cell.id}: missing pair expectation for {base.subject}")


def tcp_tail_controls(cell):
    """P25: a restart can carry a measured destination only after fleet hold fell."""
    d = cell.d
    blocks, crash = d["timeline"][:-1], d["timeline"][-1]
    if (cell.base.ev != 30 or cell.base.res != 15 or crash["node"] != "n7"
            or crash["at"] != "28m" or crash["restart_after"] != "10s"
            or [(b["event"], b["dst"], b["for"]) for b in blocks] != [
                ("tcp_block", f"n{i}", f"{12 + 3*i}m") for i in range(1, 8)]):
        raise sim.SpecError("recheck the TCP tail restart grid")

    def tail(node, value, start, end):
        return {"record": "kconmon:tcp_wide_tail:bool", "labels": {"destination_node": node},
                "value": value, "from": start, "to": end, "else": "any"}

    def control(suffix):
        other = Cell(cell.base, cell.op, cell.variant + suffix, cell.anchor, copy.deepcopy(d), 0)
        other.d["name"] = other.id
        return other

    # Moving only the restart leaves a measured n7 after hold drops.
    # Preserve the original page bounds and require an actual carry.
    late = control("-after-hold")
    late.d["timeline"][-1]["at"] = "29m30s"
    late.d["expect_records"] = [tail("n7", 1, "28m30s", "29m"), tail("n7", 0.5, "31m30s", "32m30s")]
    # A simultaneous lift must not leave the restarting destination on the page.
    lifted = control("-lift-all")
    for event in lifted.d["timeline"][5:7]:
        event["for"] = "27m"
    lifted.d["expect"][0]["to"] = ["28m", "29m"]
    lifted.d["expect_records"] = [tail("n7", 0, "29m", "32m30s")]
    # At 28m n7 disappears on the very tick hold drops. The last
    # eligible destination is n6, whose policy ends at 30m.
    d["expect"][0]["to"] = ["31m", "31m30s"]
    d["expect_records"] = [tail("n7", 1, "26m", "27m30s"), tail("n6", 1, "29m", "30m"),
                           tail("n7", 0, "29m", "32m30s")]
    return late, lifted


def adjust_segment_maintenance(base, d, anchor):
    """U3: a planned departure ends only the departing node's UDP page."""
    cordon, reboot = d["timeline"][-2:]
    when = sim.dur(reboot["at"])
    if (base.ev != 30 or base.res not in (15, 60) or base.recovery() != 1200
            or (anchor, when, sim.dur(reboot["for"])) not in (("pending", 660, 1200), ("firing", 1020, 300))
            or cordon["node"] != reboot["node"]):
        raise sim.SpecError(f"{base.stem}: recheck the segment maintenance grid")
    pages = []
    for group in d["expect"]:
        nodes = group["labels"]["node"]
        for node in nodes if isinstance(nodes, list) else [nodes]:
            page = {**group, "labels": dict(group["labels"], node=node)}
            if node == reboot["node"]:
                # The long reboot spans the expected onset and repair.
                # A page already firing must reach the maintenance boundary.
                if anchor == "pending":
                    continue
                page["from"] = [page["from"][0], at(min(sim.dur(page["from"][1]), when - 2 * base.ev))]
                page["to"] = [at(when - base.ev), at(when + base.ev)]
            pages.append(page)
    d["expect"] = pages


def observed_restart_control(cell):
    """Pair a controller-visible crash with a restart between two scrapes."""
    base, d = cell.base, cell.d
    event = d["timeline"][-1]
    when = sim.dur(event["at"])
    segment = base.entry.get("near_loss_after_restart")
    original = copy.deepcopy(d)
    if segment:
        adjust_near_loss(base, d, event)
    pages = [p for p in d["expect"] if p["alert"] == "NodeNetworkDegraded"
             and p["labels"]["node"] == event["node"]]
    if not pages or when % base.res:
        return
    if base.ev != 30 or base.res not in (15, 60) or event["restart_after"] != "10s":
        raise sim.SpecError(f"{base.stem}: recheck the controller restart grid")

    # Between scrapes both processes are measured, but crashloop is not.
    # Keep the original recovery bounds through the counter reset.
    other = Cell(base, cell.op, cell.variant + "-between", cell.anchor, original, cell.slack_late)
    other.d["name"] = other.id
    other.d["timeline"][-1]["at"] = at(when + 1)
    if segment:
        adjust_near_loss(base, other.d, other.d["timeline"][-1])

    # A sampled crashloop masks this node for 15m. The last firing
    # sample is the preceding tick in Prometheus or this tick in VM.
    for page in pages:
        page["from"][1] = at(min(sim.dur(page["from"][1]), when - base.ev))
        page["to"] = [at(when - base.ev), at(when)]
    return other


def adjust_near_loss(base, scenario, event):
    """D2: a reboot in a three-node segment also drops the neighbours' probes."""
    segment = base.entry["near_loss_after_restart"]
    if (len(segment) != 3 or event["node"] not in segment or sim.dur(event["restart_after"]) != 10
            or base.res not in (15, 60) or base.ev != 30):
        raise sim.SpecError(f"{base.stem}: recheck near loss after changed restart timing")
    start = sim.dur(event["at"])
    expanded = []
    for group in scenario["expect"]:
        nodes = group["labels"]["node"]
        for node in nodes if isinstance(nodes, list) else [nodes]:
            entry = {**group, "labels": dict(group["labels"], node=node)}
            if node not in segment or node == event["node"]:
                expanded.append(entry)
                continue
            for engine in ("prometheus", "vmalert"):
                expected = {**entry, "engine": engine}
                if base.res == 60:
                    # Only Prometheus crosses 2% here (see the manifest).
                    if engine == "prometheus":
                        change = (start // base.res + 1) * base.res + base.ev
                        expected["locus_steps"] = [[at(change), f"inside the cluster at {node}"]]
                else:
                    # A probe exactly on the crash tick loses five packets
                    # before that scrape. Otherwise the next scrape loses
                    # ten. The last loss is in the next scrape either way.
                    # VM also reads the preceding sample in increase().
                    lag = base.ev if engine == "vmalert" else 0
                    scrape = start // base.res * base.res
                    first = scrape + base.ev + lag
                    aligned = start == scrape and (base.sc.t0 + start - sim.h(node, "p")) % sim.PROBE == 0
                    change = first if aligned else first + base.ev
                    expected["locus_steps"] = [
                        [at(change), f"inside the cluster at {node}"],
                        [at(first + base.ev + 120 + lag), group["annotations"]["locus"]],
                    ]
                expanded.append(expected)
    scenario["expect"] = expanded


def adjust_external_outage(base, d, gap):
    """OPT1e: the new gap can overlap X3's existing Prometheus outage."""
    if base.ev != 30:
        return
    _, existing = base.d["timeline"]
    start = sim.dur(gap["at"])
    split = sim.dur(existing["at"])
    resume = split + sim.dur(existing["for"])
    if base.res == 60 and gap["event"] == "prometheus_down" and split <= start < resume:
        # Last leader at 9m, seven missing scrapes (10m through 16m).
        # factBridge + for = 7m30s. The next scrape clears the page.
        # VM sees the new sample one evaluation later. A failed scrape
        # instead of a missing one breaks ControllerDown's timer.
        if (split, start, resume, start + sim.dur(gap["for"])) != (600, 720, 900, 1020):
            raise sim.SpecError("recheck the X3 leader scrape grid")
        d["expect"] = copy.deepcopy(base.d["expect"])
        for engine, tick in (("prometheus", "16m30s"), ("vmalert", "17m")):
            d["expect"].append({"alert": "KconmonControllerDown", "engine": engine,
                                "labels": {"scope": "self", "severity": "warning"}, "from": tick, "to": tick})
        return
    if base.res != 15:
        return
    if not start < split <= start + sim.dur(gap["for"]) <= resume:
        return
    # This profile tests a continuous blackout beyond both timers.
    if existing["event"] != "prometheus_down" or (start, split, resume) != (360, 600, 900):
        raise sim.SpecError("recheck the combined X3 outage and controller deadline")
    page, = base.d["expect"]
    # The last measured failure survives one fast window and the bridge.
    # On return, the first fresh probes still fail. Preserve the final end.
    controller = "KconmonControllerNotScraped" if gap["event"] == "scrape_gap" else "KconmonControllerDown"
    d["expect"] = [
        {**page, "to": ["12m", "12m30s"]},
        {**page, "from": ["16m", "17m"]},
        {"alert": controller, "labels": {"scope": "self", "severity": "warning"},
         "from": ["12m", "12m30s"], "to": ["14m30s", "15m"]},
    ]


def adjust_pmtu_gap(base, d, gap):
    """Keep the original PMTU page and account for a hidden deletion or hang."""
    start = sim.dur(gap["at"])
    resume = start + sim.dur(gap["for"])
    entries = list(zip(base.d.get("expect") or [], d.get("expect") or []))
    for src, dst in entries:
        if src["alert"] == "NodePathMTUBlackHole":
            # A hidden deregistration does not extend presence. Count the
            # bridge from the last visible scrape, then allow one read.
            for event in base.d.get("timeline", []):
                if (event["event"] == "node_remove" and event.get("drained", True)
                        and event["node"] == src["labels"].get("node")
                        and start < sim.dur(event["at"]) <= resume
                        and sim.dur(src["from"][-1]) < start):
                    bridge = start + 300 + 2 * base.res
                    dst["from"] = src["from"]
                    dst["to"] = [at(bridge - base.ev), at(bridge + base.ev)]
            continue
        if src["alert"] not in ("PathMTUBlackHole", "ZonePathMTUBlackHole"):
            continue
        onset = src["from"]
        if sim.dur(onset[-1] if isinstance(onset, list) else onset) >= start:
            continue
        for event in base.d.get("timeline") or []:
            kind = event["event"]
            if src["alert"] == "PathMTUBlackHole" and kind == "node_remove" and event.get("drained", True):
                # Deletion follows the drain by 1m. When the gap hides it,
                # count gapBridge from the pre-gap scrape and allow one
                # evaluation for the pair record to clear.
                deleted = sim.dur(event["at"]) + 60
                end = start + 300 + 2 * base.res + base.ev
                if (src.get("labels", {}).get("destination_node") == event["node"] and start < deleted <= resume
                        and dst.get("to", "end") != "end" and end < sim.dur(dst["to"][0])):
                    dst["from"], dst["to"] = onset, at(end)
            if (src["alert"] != "ZonePathMTUBlackHole" or kind != "node_hang"
                    or event.get("recover") != "resume" or not event.get("for")):
                continue
            hang = sim.dur(event["at"])
            end = hang + sim.dur(event["for"])
            if not start <= hang < resume < end:
                continue
            # Detection may slip, but the node resumes on time and the
            # existing zone page must keep its identity and direction.
            for old, node in entries:
                if (old["alert"] == "NodeLost" and old.get("labels", {}).get("node") == event["node"]
                        and old.get("to") == at(end) and sim.dur(node["from"][1]) > end):
                    lo = old["from"][0] if isinstance(old["from"], list) else old["from"]
                    node["from"], node["to"] = [lo, at(end - base.ev)], at(end)
                    dst.update(src)


def adjust_pending_rollout(base, d):
    """The rollout replaces a Pending pod, so its original pull can no longer determine recovery."""
    trouble = base.trouble()
    if len(trouble) != 1 or trouble[0][1]["event"] != "agent_pending":
        return
    pending = trouble[0][1]
    end = base.recovery()
    if end is None:
        return
    node = pending["node"]
    # Resolve the original Pending pod and its successor from the input timeline.
    # A rollout before the pull or one reaching the node too late changes nothing.
    sc = sim.Scenario.from_dict(copy.deepcopy(d))
    created = sc.t0 + sim.dur(pending["at"]) + sim.GRACEFUL_EXIT
    original = sim.Timeline(base.sc).pod_at(node, created)
    timeline = sim.Timeline(sc)
    old = timeline.pod_at(node, created)
    if not (old and original and old.uid == original.uid and old.created == created and
            old.runs and old.deleted < old.runs[0].start):
        return
    new = timeline.pod_at(node, old.deleted)
    if not (new and new.created == old.deleted and new.uid != old.uid and new.runs):
        return
    recovery = new.runs[0].start - sc.t0
    for e, orig in zip(d.get("expect", []), base.d.get("expect", [])):
        if (e["alert"] == "KconmonAgentsMissing" and e.get("labels", {}).get("node") == node
                and isinstance(orig.get("to"), list) and sim.dur(orig["to"][0]) == end
                and sim.dur(e["from"][1]) < recovery < end):
            e["to"] = [sim.fmt(sim.dur(v) - end + recovery) for v in orig["to"]]


def warm_node_pages(pages, warm, start):
    out = []
    for page in pages:
        if page["alert"] != "NodeNetworkDegraded":
            out.append(page)
            continue
        node = page["labels"]["node"]
        override = warm.get("by_node", {}).get(node) if isinstance(node, str) else None
        if override:
            for engine in ("prometheus", "vmalert"):
                out.append({**page, "engine": engine, "from": [at(start + sim.dur(t)) for t in override[engine]]})
        else:
            out.append({**page, "from": [at(start + sim.dur(t)) for t in warm["default"]]})
    return out


def operator_cells(base, op, caps, tier):
    """[Cell] for one operator on one base, or [(None, reason)] when it does not apply."""
    A = base.anchors
    hole = base.entry.get("rule_hole") if op == "O3" else None
    if hole:
        A = {**A, **{k: sim.dur(hole[k]) for k in ("pending", "firing") if k in hole}}
    if op in ("O1", "O2") and base.profile in base.entry.get("gap_pending", {}):
        A = {**A, "pending": sim.dur(base.entry["gap_pending"][base.profile])}
    out = []

    def pick(*names):
        """The anchors an operator runs at in tier 2 (the axes the reviews found it on); tier 1 is the
        firing anchor only."""
        want = ["firing"] if tier == 1 else list(names or ("pending", "firing", "tail", "after"))
        return [a for a in want if a in A]

    def require_early_nodes(d, variant):
        """Check each early page and its handover without moving the cluster window."""
        profiles = base.entry.get("early_nodes", {})
        owners = profiles.get(base.profile or "base", {}).get(f"{op}-{variant}")
        if not owners:
            return
        for owner in owners:
            labels = dict(node=copy.deepcopy(owner["node"]), scope="node", severity="warning")
            d["expect"].append({"alert": "NodeNetworkDegraded", "labels": labels,
                                "engine": owner["engine"], "from": owner["from"], "to": owner["to"]})
        overlap = "1e" if op in ("O10", "O12") else "7e"
        if op == "O10" and base.profile == "60s":
            # Both evaluations of the first shared minute can see the previous node in vmalert.
            overlap = {"prometheus": "1e", "vmalert": "2e"}
        d.setdefault("handover", []).append({"from": "NodeNetworkDegraded", "to": "ClusterNetworkDegraded",
                                              "max_gap": "1e", "max_overlap": overlap})

    def mk(variant, anchor, **kw):
        # If the widened onset reaches a gap after recovery, it also forces the
        # end into that gap. Use the normal windows for this completed episode.
        if op in ("O1", "O2") and anchor == "after":
            bounds = base.window_bounds()
            allowance = base.ev + (base.res if base.res > 15 else 0)
            if (bounds and bounds[3] is not None and A[anchor] > bounds[3]
                    and bounds[1] + allowance + kw["slack_late"] >= A[anchor]):
                kw["slack_late"] = 0
        cell = Cell(base, op, variant, anchor, None, kw.get("slack_late", 0))
        d = cell_dict(base, cell.id, **kw)
        if op in ("O9", "O12"):
            require_early_nodes(d, variant)
        if op == "O9":
            if variant == "scrapephase7-13":
                phase = base.entry.get("scrape_phase_7_13", {}).get(base.profile or "base")
                if phase:
                    d["expect"] = copy.deepcopy(phase["expect"])
                    d["expect_records"] = copy.deepcopy(phase["expect_records"])
        checker = base.entry.get("lost_checker_on_failover")
        if checker and (op, variant, anchor) == ("O6", "leader-crash", "pending"):
            # The new leader has no registration from the isolated checker.
            # Keep its own egress page and require evidence of the exclusion.
            d["expect_records"] = [{"record": "kconmon:node_explained:bool", "labels": {"node": checker},
                                    "from": "9m", "to": "13m", "value": 1, "else": "any"}]
            minimum = base.d.get("values", {}).get("prometheusRule.nodeNetworkDown.minPeers", 3)
            floor = max(2, min(minimum, len(base.nodes) - 1))
            if len(base.nodes) - 2 < floor:
                d["expect"] = [e for e in d["expect"] if not (
                    e["alert"] == "NodeNetworkDown" and e["labels"]["node"] == base.subject)]
        # A later outage cannot delay an earlier hand-over. If the gap slack
        # forces the first page past its hand-over, restore its original
        # engine windows and check continuity against the actual successor.
        hand = base.entry.get("gap_handover", {}).get(base.profile)
        if hand and op in ("O1", "O2"):
            for src, dst in zip(base.d["expect"], d["expect"]):
                if src["alert"] != hand["from"]:
                    continue
                end = src["to"]
                earliest = sim.dur(end[0] if isinstance(end, list) else end)
                if earliest <= A[anchor] and sim.dur(dst["from"][1]) > earliest:
                    dst["from"], dst["to"] = src["from"], end
                    if hand not in d.setdefault("handover", []):
                        d["handover"].append(hand)
        if op in ("O1", "O2"):
            if (base.entry.get("external_repair_at_resume") and base.profile == "60s"
                    and anchor == "pending" and kw["slack_late"] == 300):
                fault, gap = d["timeline"]
                if (base.res, base.ev, fault["event"], base.recovery(), sim.dur(gap["at"])) != (
                        60, 30, "external_down", 600, 300):
                    raise sim.SpecError("recheck the external probe grid at recovery")
                # The last measured ratio predates the hold. A hold alone cannot
                # start a page when the first fresh delta already shows success.
                cell.d = cell_dict(base, cell.id, timeline_add=[gap], expect=[])
                out.append(cell)
                # Change only the repair time. Fresh failures after the gap
                # must trigger the same source alert and clear within one fast window.
                cell = Cell(base, op, variant + "-still-down", anchor, None, 0)
                d["name"] = cell.id
                fault["for"] = "12m"
                page, = d["expect"]
                page.update({"from": ["11m", "13m"], "to": ["14m", "16m"]})
            if base.entry.get("combined_outage"):
                adjust_external_outage(base, d, kw["timeline_add"][-1])
            # A pending pair cut can already have enough evidence to fire
            # through the gap. If collection resumes before repair, adding
            # the entire gap to onset must not force a later resolution.
            if anchor == "pending" and base.profile in base.entry.get("pair_gap_before_repair", []):
                repair = base.recovery()
                if repair is not None and A[anchor] + kw["slack_late"] <= repair:
                    for e, normal in zip(d["expect"], widen(base.d, base, 0)):
                        if (e["alert"] == "PairNetworkDown" and normal.get("to", "end") != "end"
                                and sim.dur(e["from"][1]) > sim.dur(normal["to"][0])):
                            e.update(normal)
            # U1: the scrape gap does not move the repair. When the added
            # onset slack would force the end past the entire recovery window,
            # keep the normal bounds for both ends of this single page.
            if base.entry.get("uplink_gap_same_page"):
                repair = base.recovery()
                if repair is not None and (A[anchor] + kw["slack_late"] <= repair or A[anchor] > repair):
                    for e, normal, src in zip(d["expect"], widen(base.d, base, 0), base.d["expect"]):
                        if (e["alert"] == "NodeNetworkDegraded" and isinstance(src.get("to"), list)
                                and sim.dur(e["to"][0]) > sim.dur(src["to"][1])):
                            e.update(normal)
            adjust_pmtu_gap(base, d, kw["timeline_add"][-1])
        if op == "O5":
            adjust_pending_rollout(base, d)
        if op in ("O7", "O8") and base.profile is None and "summary_steps" in base.entry:
            entry, = d["expect"]
            entry["summary_steps"] = base.entry["summary_steps"][variant]
        if (op == "O4" and variant == "crash-subject" and base.entry.get("uplink_crash_at_repair")
                and base.recovery() is not None and A[anchor] >= base.recovery()):
            # U1: the controller observes crashloop at the restart. The
            # network page ends on that evaluation, with its locus intact.
            for page in d["expect"]:
                if page["alert"] == "NodeNetworkDegraded" and page["labels"]["node"] == base.subject:
                    page["from"][1] = at(min(sim.dur(page["from"][1]), A[anchor] - base.ev))
                    page["to"] = [at(A[anchor])] * 2
        if base.entry.get("pair_source_leaves") and (op, variant, anchor) in {
            ("O8", "remove-peer", "firing"), ("O7", "reboot20m", "pending"),
            ("O7", "reboot5m", "firing")
        }:
            adjust_departing_source(cell, d, kw["timeline_add"][-1])
        if base.entry.get("pair_sources_join") and (op, variant) == ("O8", "join2"):
            # P7 V1 uses default timers. New sources wait out newNodeAge
            # (5m + fast + recWindow), the record read and the pair timer.
            read = 2 * base.ev
            onset = A[anchor] + 300 + max(60, 4 * base.res) + 2 * read + 180
            if onset < base.recovery():
                original, = d["expect"]
                peers = [event["node"] for event in kw["timeline_add"]]
                d["expect"].append({**original, "labels": dict(original["labels"], source_node=peers),
                                    "from": [at(onset - base.ev), at(onset + base.ev)]})
        if variant == "repeat6m" and "pending_repeat_for" in base.entry:
            # O12 repeats Pending, not the planned reboot that preceded it.
            # The previous majority survives. Require the previous verdict to
            # clear, then allow one scrape and one group read before the timer.
            retry = sim.dur(kw["timeline_add"][0]["at"])
            _, repeat = d["expect"]
            read = max(base.ev, base.res) + base.ev
            repeat["from"] = at(retry + read + sim.dur(base.entry["pending_repeat_for"]))
            verdict = {"record": "kconmon:agent_missing:bool", "labels": {"node": base.subject}, "else": "any"}
            d["expect_records"] = [
                {**verdict, "value": 0, "from": at(retry - 120), "to": at(retry - base.ev)},
                {**verdict, "value": 1, "from": at(retry + read), "to": at(retry + read + 120)},
            ]
        if variant == "repeat6m-uplink-off":
            d["expect_records"] = [{"record": "kconmon:uplink_locus:code",
                                    "labels": {"node": "all"}, "value": "absent"}]
        if hole and anchor == "pending":
            resume = A[anchor] + kw["slack_late"]
            # A stalled group retains firing instances. A pending verdict with
            # no fresh record at resume has to rebuild both reads and its timer.
            for alert in d["expect"]:
                alert["from"] = at(resume + 2 * base.ev + sim.dur(hole["pending_for"]))
            if hole.get("check_owner"):
                d["expect_records"] = [{"record": "kconmon:node_degraded_owner:state",
                                        "labels": {"node": base.subject}, "value": 0,
                                        "from": at(resume), "to": at(resume + base.ev), "else": "any"}]
        if op == "O10" and "young_onset" in base.entry:
            for alert in d["expect"]:
                alert["from"] = base.entry["young_onset"]
        if op == "O10":
            # With only six minutes of history the first three sources can
            # finish their node hold before the fourth joins the majority.
            require_early_nodes(d, variant)
        if op == "O7" and base.entry.get("near_loss_after_restart") and d["timeline"][-1]["event"] == "reboot":
            adjust_segment_maintenance(base, d, anchor)
            if variant == "reboot5m-still-down":
                # The segment remains lossy after this peer returns.
                # Only this peer may have a second episode.
                d["timeline"][0]["for"] = "40m"
                for page in d["expect"]:
                    if page["labels"]["node"] != peer:
                        page["to"] = ["40m", "49m"]
                local, = (p for p in d["expect"] if p["labels"]["node"] == peer)
                d["expect"].append({**local, "from": ["23m", "33m"], "to": ["40m", "49m"]})
        cell.d = d
        out.append(cell)
        if op == "O4" and (base.entry.get("near_loss_after_restart") or base.spec == "degraded/strong-loss-recovery.yaml"):
            control = observed_restart_control(cell)
            if control:
                out.append(control)
        if (op == "O4" and variant == "crash-subject" and anchor == "tail"
                and base.profile is None and base.entry.get("tcp_tail_restart")):
            out.extend(tcp_tail_controls(cell))

    if op == "O1":
        for g in (90, 300):
            for a in pick():
                mk(f"gap{at(g)}", a, timeline_add=[{"at": at(A[a]), "event": "scrape_gap", "targets": "all",
                                                    "for": at(g)}], slack_late=g)
    elif op == "O2":
        for a in pick():
            mk("promdown5m", a, timeline_add=[{"at": at(A[a]), "event": "prometheus_down", "for": "5m"}],
               slack_late=300)
    elif op == "O3":
        if not caps["rule_hole"]:
            return [(None, "the sim has no rule-hole event yet (W0.8 adds it in wt/hb)")]
        for h in (120, 300):
            for a in pick():
                mk(f"hole{at(h)}", a, timeline_add=[{"at": at(A[a]), "event": caps["rule_hole"], "for": at(h)}],
                   # A stall late in a short scenario can outlast the original observation window.
                   # Observe the first fresh evaluation before checking the end of the held page.
                   duration_min=A[a] + h + base.ev,
                   slack_late=h, expect=widen(base.d, base, h, stall=A[a]) if base.d.get("expect") else None)
                group = base.entry.get("extra_rule_hole_group")
                if group:
                    # Keep the original all-groups cell and its assertions.
                    # A stalled verdicts group leaves alert evaluations live.
                    mk(f"{group}-hole{at(h)}", a, timeline_add=[{"at": at(A[a]), "event": caps["rule_hole"],
                                                               "for": at(h), "groups": [group]}],
                       duration_min=A[a] + h + base.ev, slack_late=h,
                       expect=widen(base.d, base, h, stall=A[a]) if base.d.get("expect") else None)
    elif op == "O4":
        peer = base.peer()
        for who, node in (("subject", base.subject), ("peer", peer)):
            if not node:
                continue
            for a in pick("firing", "tail"):
                mk(f"crash-{who}", a, timeline_add=[{"at": at(A[a]), "event": "agent_crash", "node": node,
                                                     "restart_after": "10s"}])
    elif op == "O5":
        for a in pick("firing"):
            mk("rollout", a, timeline_add=[{"at": at(A[a]), "event": "rollout"}])
    elif op == "O6":
        for a in pick("firing"):
            mk("ctrl-rollout", a, timeline_add=[{"at": at(A[a]), "event": "controller_rollout"}])
        for a in pick("pending", "firing"):
            mk("leader-crash", a, timeline_add=[{"at": at(A[a]), "event": "controller_crash", "replica": "leader"}])
    elif op == "O7":
        peer = base.peer()
        if not peer:
            return [(None, "no free peer node")]
        for length, where in ((300, ("firing",)), (1200, ("pending",))):
            for a in pick(*where):
                t = A[a]
                variant = f"reboot{at(length)}"
                segment = base.entry.get("near_loss_after_restart")
                for node in ([peer, "n6"] if segment else [peer]):
                    cordon = {"at": at(t - 60), "event": "cordon", "node": node, "for": at(length + 180)}
                    reboot = {"at": at(t), "event": "reboot", "node": node, "for": at(length)}
                    mk(variant if node == peer else f"{variant}-{node}", a, timeline_add=[cordon, reboot],
                       duration_min=t + length + 600)
                    if segment:
                        mk(f"cordon-{node}", a, timeline_add=[cordon], duration_min=t + length + 600)
                        if node == peer and length == 300:
                            mk("reboot5m-still-down", a, timeline_add=[cordon, reboot], duration_min=3600)
    elif op == "O8":
        peer = base.peer()
        new = ["nb1", "nb2"]
        for a in pick("firing"):
            mk("join2", a, cluster=explicit_nodes(base, new), timeline_add=[
                {"at": at(A[a]), "event": "node_add", "node": n, "pull": "60s"} for n in new])
            if peer:
                mk("remove-peer", a, timeline_add=[{"at": at(A[a]), "event": "node_remove", "node": peer,
                                                    "drained": True}])
    elif op == "O9":
        # kconmon-records sits where its records were inside kconmon-alerts: at the alerts' phase and first in
        # Prometheus (which saw them at once), just after the alerts in vmalert (which saw them an evaluation late).
        for name, ph in (("21-8", {"kconmon-alerts": "21s", "kconmon-records": "21s", "kconmon-verdicts": "8s"}),
                         ("8-21", {"kconmon-alerts": "8s", "kconmon-records": "8s", "kconmon-verdicts": "21s"})):
            mk(f"evalphase{name}", None, cluster={"eval_phase": ph})
        if caps["scrape_phase"]:
            # Off the evaluation grid, and the agents and the controller apart.
            mk("scrapephase7-13", None, cluster={caps["scrape_phase"]: {"agents": "7s", "controller": "13s"}})
        else:
            out.append((None, "scrape phase: the sim has no scrape-phase knob yet (W0.8)"))
        if caps["group_order"]:
            # vmalert evaluates the groups of one interval in phase order (wt/hb's vmalert_phase).
            for name, ph in (("21-8", {"kconmon-alerts": "21s", "kconmon-records": "22s", "kconmon-verdicts": "8s"}),
                             ("8-21", {"kconmon-alerts": "8s", "kconmon-records": "9s", "kconmon-verdicts": "21s"})):
                mk(f"vmorder{name}", None, cluster={caps["group_order"]: ph})
            # The other orders of verdicts (V), records (R) and alerts (A): with the four cells above each
            # engine runs all six, Prometheus by eval_phase and vmalert by vmalert_phase in the same cell.
            for prom, vm in (("VAR", "VRA"), ("RVA", "RVA"), ("AVR", "AVR"), ("ARV", "RAV")):
                mk(f"grouporder{prom}-{vm}", None, cluster={"eval_phase": group_phases(prom, ("5s", "13s", "24s")),
                                                            caps["group_order"]: group_phases(vm, ("1s", "2s", "3s"))})
        else:
            out.append((None, "group order: the sim has no group-order knob yet (W0.8)"))
    elif op == "O10":
        young = {"warmup": "6m"}
        if base.entry.get("replay_loss_seed"):
            young["loss_seed_warmup"] = sim.fmt(base.sc.cluster.warmup)
        mk("young6m", None, cluster=young)
    elif op == "O11":
        tr = base.trouble()
        by_at = {}
        for i, e in tr:
            by_at.setdefault(str(e["at"]), []).append(i)
        groups = [ix for ix in by_at.values() if len(ix) >= 2]
        if not groups:
            return [(None, "no members: no two trouble events start together")]
        ix = groups[0]
        for spread in (45, 90, 180):
            tl = copy.deepcopy(base.d["timeline"])
            for k, i in enumerate(ix):
                tl[i]["at"] = at(sim.dur(tl[i]["at"]) + spread * k // (len(ix) - 1))
            cell = Cell(base, op, f"onset{at(spread)}", None, None, spread)
            d = cell_dict(base, cell.id, slack_late=spread)
            d["timeline"] = tl
            require_early_nodes(d, cell.variant)
            # A growing outage may have paged the group before reaching the
            # cluster floor. Require both pages and a continuous handover.
            group = base.entry.get("nu_handover", {}).get(base.profile or "base", {}).get(cell.variant)
            if group:
                for page in group:
                    d["expect"].append({"alert": "NodesUnreachable", "labels": {"scope": "nodes", "severity": "critical"},
                                        **page})
                d.setdefault("handover", []).append({"from": "NodesUnreachable", "to": "ClusterNetworkDown",
                                                     "max_gap": "1e", "max_overlap": {"prometheus": "1e", "vmalert": "3e"}})
            cell.d = d
            out.append(cell)
        if all("for" in base.d["timeline"][i] and base.d["timeline"][i]["for"] != "end" for i in ix):
            tl = copy.deepcopy(base.d["timeline"])
            for k, i in enumerate(ix):
                tl[i]["for"] = at(sim.dur(tl[i]["for"]) + 60 * k)
            cell = Cell(base, op, "recover-one-by-one", None, None, 60 * (len(ix) - 1))
            d = cell_dict(base, cell.id, slack_late=60 * (len(ix) - 1))
            d["timeline"] = tl
            cell.d = d
            out.append(cell)
    elif op == "O12":
        rec = base.recovery()
        if rec is None:
            return [(None, "the trouble does not end, nothing to repeat")]
        if any(e.get("to", "end") == "end" for e in base.d.get("expect") or []):
            return [(None, "an expected alert fires to the end")]
        first = min(sim.dur(e["at"]) for _, e in base.trouble())
        length = rec - first
        for gap in (360, 840):
            shift = rec + gap - first
            again = []
            for _, e in base.trouble():
                e2 = dict(e)
                e2["at"] = at(sim.dur(e["at"]) + shift)
                if base.entry.get("repeat_uplink_draws") and e["event"] == "uplink_loss":
                    e2["seed_shift"] = at(shift)
                again.append(e2)
            exp = widen(base.d, base, 0) + widen(base.d, base, 0, shift=shift)
            # PMTU R6: the 30m arm still remembers a repaired path at
            # both repeat anchors. Only the second onset uses the warm timer.
            if base.entry.get("pmtu_repeat") and gap < 26 * 60:
                for page in exp[len(base.d["expect"]):]:
                    if page["alert"] == "NodePathMTUBlackHole":
                        start = rec + gap
                        page["from"] = [at(start + 360), at(start + (480 if base.res == 60 else 450))]
            # After six clean minutes the 15m median can still be high. Require
            # fresh loss, three record/evaluation ticks and the full 2m timer.
            retry = base.entry.get("repeat6m_onset", {}).get(base.profile or "base")
            if gap == 360 and retry:
                for page in exp[len(base.d["expect"]):]:
                    page["from"] = at(rec + gap + sim.dur(retry))
            group = base.entry.get("repeat6m_cluster_onset", {}).get(base.profile or "base", {})
            if gap == 360 and group:
                for page in exp[len(base.d["expect"]):]:
                    if page["alert"] == "ClusterNetworkDegraded" and page.get("engine") in group:
                        page["from"] = at(rec + gap + sim.dur(group[page["engine"]]))
            warm = base.entry.get("repeat6m_node_onset", {}).get(base.profile or "base")
            if gap == 360 and warm:
                # The first episode, repair bounds, labels and annotations
                # all stay fixed. Only re-entry can use the previous loss.
                first_pages = len(base.d["expect"])
                exp = exp[:first_pages] + warm_node_pages(exp[first_pages:], warm, rec + gap)
            mk(f"repeat{at(gap)}", None, timeline_add=again, expect=exp, duration_min=rec + gap + length + 900)
            if gap == 360 and base.entry.get("repeat6m_pulse"):
                # Use one simultaneous pulse with the same nodes, loss and seeds.
                # A 30s burst must neither extend the first page nor start a second.
                short = [{**event, "at": at(rec + gap), "for": "30s"} for event in again]
                mk("stray-all6m", None, timeline_add=short, duration_min=rec + gap + length + 900)
            if gap == 360 and base.entry.get("repeat6m_uplink_control"):
                # U3's comparator keeps the two episodes and their exact
                # windows. Only the uplink checker and its locus are absent.
                # Repeated episodes can share the original annotations.
                control = [copy.deepcopy(page) for page in exp]
                for page in control:
                    page["annotations"].pop("locus")
                    if not page["annotations"]:
                        del page["annotations"]
                checkers = {**base.d["cluster"].get("checkers", {}), "uplink": False}
                mk("repeat6m-uplink-off", None, timeline_add=again, expect=control,
                   cluster={"checkers": checkers}, duration_min=rec + gap + length + 900)
        stray = dict(base.trouble()[0][1])
        stray["at"] = at(rec + 360)
        stray["for"] = "30s"
        mk("stray30s", None, timeline_add=[stray], duration_min=rec + 1200)
    elif op == "O13":
        hv = base.entry.get("hover")
        if not hv:
            return [(None, "the base names no hover parameter (hover: {event, param, threshold})")]
        i, param, thr = int(hv["event"]), hv["param"], float(hv["threshold"])
        for k in (0.5, 0.8, 1.0, 1.2, 2, 4):
            tl = copy.deepcopy(base.d["timeline"])
            tl[i][param] = round(thr * k, 3)
            cell = Cell(base, op, f"x{k}", None, None, 0)
            if k < 1:
                d = cell_dict(base, cell.id, expect=[])
            elif k >= 1.2:
                d = cell_dict(base, cell.id)
            else:
                cell.note = "at the threshold: the card states the expectation"
                d = cell_dict(base, cell.id)
                cell.skip = "level 1.0: needs the card's expectation"
            d["timeline"] = tl
            cell.d = d
            out.append(cell)
    elif op == "O14":
        # The additional-label variant is valid even without per-alert settings.
        rv = base.entry.get("render") or {}
        if rv.get("for") and rv.get("for_min"):
            exp = copy.deepcopy(base.d.get("expect") or [])
            mk("for-min", None, values={rv["for"]: rv["for_min"]}, slack_late=0)
            out[-1].d["expect"] = widen(base.d, base, 0)
            for e in out[-1].d["expect"]:
                e["from"] = ["-2m", e["from"][1]]
            del exp
        for key in rv.get("neighbours") or []:
            block = key.split(".")[1] if key.count(".") >= 2 else key
            mk(f"off-{block}", None, values={key: False})
        if alert := rv.get("disable_only_alert"):
            if {e["alert"] for e in base.d.get("expect") or []} != {alert}:
                raise sim.SpecError(f"{base.stem}: expected {alert} as the only alert")
            block = alert[0].lower() + alert[1:]
            mk(f"off-{block}", None, values={f"prometheusRule.{block}.enabled": False}, expect=[])
        mk("extlabel", None, values={"prometheusRule.additionalLabels.team": "net"})
        out.append((None, "two replicas: the sim has one Prometheus; n/a until it models an HA pair"))
    return out


def load_manifest(path):
    with open(path) as f:
        m = yaml.safe_load(f) or {}
    for k in ("family",):
        if k not in m:
            raise SystemExit(f"{path}: {k} is required")
    return m


def bases(m):
    """[Base] for each base entry, at 15s and at its 60s profile when it has one."""
    out, notes = [], []
    for entry in m.get("base") or []:
        b = Base(entry)
        out.append(b)
        with open(b.path) as f:
            raw = yaml.safe_load(f)
        p60 = None
        for name, p in (raw.get("profiles") or {}).items():
            cl = (p or {}).get("cluster") or {}
            if sim.dur(cl.get("scrape", 0)) == 60 and (p or {}).get("expect") is not None or \
                    (sim.dur(cl.get("scrape", 0)) == 60 and name == "60s"):
                p60 = name
                break
        if p60:
            out.append(Base(entry, p60))
        else:
            notes.append(f"{entry['spec']}: no 60s profile, its operators run at 15s only")
    return out, notes


def permanent_expectations(cell, spec):
    """Use a checked-in oracle only for the exact same generated inputs."""
    path, _, profile = spec.partition("@")
    with open(os.path.join(SCENARIOS, path)) as f:
        raw = yaml.safe_load(f)
    control = (sim.Scenario.apply_profile(raw, profile, spec) if profile else
               {k: v for k, v in raw.items() if k != "profiles"})
    if not (control.get("expect") or control.get("expect_silent")):
        raise sim.SpecError(f"{spec}: permanent control must assert the alert set")
    if any(control.get(k) for k in ("ignore", "pending", "known")):
        raise sim.SpecError(f"{spec}: permanent control must not have exceptions")
    oracle = sim.Scenario.EXPECT_KEYS | {"handover"}
    metadata = {"name", "description", "source", "row"}
    inputs = (cell.keys() | control.keys()) - metadata - oracle
    changed = sorted(k for k in inputs if k not in cell or k not in control or
                     json.dumps(cell[k], sort_keys=True) != json.dumps(control[k], sort_keys=True))
    if changed:
        raise sim.SpecError(f"{cell['name']}: {spec} differs in {', '.join(changed)}")
    for k in oracle:
        if k in control:
            cell[k] = copy.deepcopy(control[k])
        else:
            cell.pop(k, None)


def generate(m, tier):
    caps = capabilities()
    ops = m.get("operators") or DEFAULT_OPS
    override = m.get("override") or {}
    cells, skipped = [], []
    bs, notes = bases(m)
    for b in bs:
        if not b.d.get("expect") and not b.d.get("expect_silent"):
            skipped.append((b.stem, "*", "the base asserts no alerts (records only): no page set to keep"))
            continue
        if tier == 1 and b.profile:
            continue
        for op in ops:
            made = operator_cells(b, op, caps, tier)
            if tier == 1:
                # Tier 1, the edit loop: the first variant of each of O1-O10 at the firing anchor, 15s.
                if op not in DEFAULT_OPS:
                    continue
                made = [c for c in made if not isinstance(c, tuple)][:1]
            for c in made:
                if isinstance(c, tuple):
                    skipped.append((b.stem, op, c[1]))
                    continue
                for key in (c.id, f"{op}@{c.anchor}" if c.anchor else None, op):
                    o = override.get(key) if key else None
                    if o:
                        if "permanent" in o:
                            if len(o) != 1 or c.skip:
                                raise sim.SpecError(f"{c.id}: permanent control cannot be skipped or known")
                            permanent_expectations(c.d, o["permanent"])
                        c.skip = c.skip or o.get("skip")
                        c.known = o.get("known")
                        break
                if c.skip:
                    skipped.append((c.id, op, c.skip))
                    continue
                if c.known:
                    c.d["known"] = str(c.known)
                if b.d.get("pending") or b.d.get("known"):
                    c.d["pending"] = True
                cells.append(c)
    return cells, skipped, notes


def write_cells(cells, out):
    os.makedirs(out, exist_ok=True)
    index = []
    for c in cells:
        text = yaml.safe_dump(c.d, sort_keys=False, width=120)
        path = os.path.join(out, c.id + ".yaml")
        with open(path, "w") as f:
            f.write(f"# Generated by hack/alert-sim/battery.py ({c.op}); do not edit.\n" + text)
        index.append({"id": c.id, "op": c.op, "base": c.base.spec, "profile": c.base.profile,
                      "anchor": c.anchor, "path": path,
                      "hash": hashlib.sha256(text.encode()).hexdigest()[:16], "known": c.known})
    return index


CELL_KEYS = {"cell", "step"}


def card_entries(m):
    """[(spec, step or None)] of the card table: an entry is FILE[@PROFILE] under scenarios/, or
    {cell: FILE[@PROFILE], step: ID} for a cell that a later lane step turns green (gate --step)."""
    out = []
    for i, e in enumerate(m.get("cells") or []):
        if isinstance(e, dict):
            if "cell" not in e or set(e) - CELL_KEYS:
                raise SystemExit(f"cells[{i}]: an entry is FILE[@PROFILE] or {{cell: FILE[@PROFILE], step: ID}}, "
                                 f"not {e}")
            out.append((str(e["cell"]), None if e.get("step") is None else str(e["step"])))
        else:
            out.append((str(e), None))
    return out


def card_cells(m):
    out = []
    for spec, _ in card_entries(m):
        path, _, prof = spec.partition("@")
        full = os.path.join(SCENARIOS, path)
        if not os.path.exists(full):
            raise SystemExit(f"cells: {spec}: no such scenario")
        out.append(full + (f"@{prof}" if prof else ""))
    return out


def cmd_gen(a, write=True):
    m = load_manifest(a.manifest)
    cells, skipped, notes = generate(m, a.tier)
    index = write_cells(cells, a.out) if write else [{"id": c.id, "op": c.op} for c in cells]
    if write:
        with open(os.path.join(a.out, "cells.json"), "w") as f:
            json.dump({"manifest": os.path.abspath(a.manifest), "tier": a.tier, "cells": index,
                       "card": card_cells(m), "skipped": skipped, "notes": notes, "caps": capabilities()}, f, indent=1)
    by_op = {}
    for c in cells:
        by_op[c.op] = by_op.get(c.op, 0) + 1
    print(f"{len(cells)} cells (tier {a.tier}): " + ", ".join(f"{k} {v}" for k, v in sorted(by_op.items(), key=lambda kv: int(kv[0][1:]))))
    for s in skipped:
        print(f"  not generated: {s[0]} {s[1]}: {s[2]}")
    for n in notes:
        print(f"  note: {n}")
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("gen", "list"):
        p = sub.add_parser(name)
        p.add_argument("manifest")
        p.add_argument("--tier", type=int, choices=(1, 2), default=2)
        if name == "gen":
            p.add_argument("--out", required=True)
    sub.add_parser("caps")
    a = ap.parse_args(argv)
    if a.cmd == "caps":
        print(json.dumps(capabilities()))
        return 0
    return cmd_gen(a, write=a.cmd == "gen")


if __name__ == "__main__":
    sys.exit(main())
