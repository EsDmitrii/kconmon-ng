"""Tests for the alert-sim model (sim.py) and the test generator (gen.py).

Run: python3 hack/alert-sim/test_sim.py  (stdlib unittest + PyYAML). The calibration tests need
promtool on PATH and read the frozen 2.5.2 rules in baseline/; the two-engine tests also use
vmalert-tool ($VMALERT_TOOL or PATH).
"""
import contextlib
import glob
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml
from collections import defaultdict

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import gen  # noqa: E402
import sim  # noqa: E402

HAVE_TOOLS = bool(shutil.which("promtool"))


def scenario(timeline=(), model="2.5.2", warmup="10m", duration="20m", **cluster):
    return sim.Scenario.from_dict({
        "name": "t", "model": model, "expect_silent": True,
        "cluster": {"nodes": 7, "zones": 2, "warmup": warmup, "duration": duration, **cluster},
        "timeline": list(timeline),
    })


def points(world, name, **labels):
    """The one series matching name and labels, as a sorted [(t, value)] list."""
    found = world.select(name, **labels)
    if len(found) != 1:
        raise AssertionError(f"{name}{labels}: {len(found)} series")
    return sorted(found[0][1].items())


def node_fact(world, name, node):
    """node_ready or node_schedulable as every controller replica exports it (F2), merged into one
    [(t, value)] list; the replicas must agree wherever both have a sample."""
    found = world.select(name, node=node)
    if not found:
        raise AssertionError(f"{name}{{node={node}}}: no series")
    merged = {}
    for _, pts in found:
        for t, v in pts.items():
            if t in merged and v == v and merged[t] == merged[t] and merged[t] != v:
                raise AssertionError(f"{name}{{node={node}}} at {t}: replicas disagree")
            merged.setdefault(t, v)
    return sorted(merged.items())


def read(path):
    with open(path) as fh:
        return fh.read()


def value_at(pts, t):
    """Last sample at or before t, None when there is none."""
    v = None
    for ts, x in pts:
        if ts > t:
            break
        v = x
    return v


class Durations(unittest.TestCase):
    def test_parse_and_format(self):
        self.assertEqual(sim.dur("14m30s"), 870)
        self.assertEqual(sim.dur("-2m"), -120)
        self.assertEqual(sim.dur("1h10m0s"), 4200)
        self.assertEqual(sim.dur(45), 45)
        self.assertEqual(sim.fmt(870), "14m30s")
        self.assertEqual(sim.fmt(-120), "-2m")
        self.assertEqual(sim.fmt(0), "0s")
        with self.assertRaises(ValueError):
            sim.dur("5 minutes")

    def test_failures_past_a_day_parse(self):
        """promtool prints times past 24h as 1d3h7m30s; a failing day-long scenario must read FAIL."""
        self.assertEqual(sim.dur("1d2h"), 93600)
        out = ('  FAILED:\n    alertname: A, time: 1d3h7m30s, \n        exp:[\n            0:\n'
               '              Labels:{alertname="A", node="n6"}\n              Annotations:{}\n'
               '            ], \n        got:[]\n'
               '    expr: "r:bool", time: 1d1m,\n        exp: {} 1E+00\n        got: {} 0E+00\n')
        status, recs, _ = gen.verdict(1, out)
        self.assertEqual(status, "FAIL")
        self.assertEqual([r["t"] for r in recs], [97650, 86460])


class Model252(unittest.TestCase):
    def test_probe_cadence_in_steady_state(self):
        w = sim.simulate(scenario())
        tcp = points(w, "kconmon_ng_tcp_results_total", source_node="n1", destination_node="n2", result="success")
        steps = [b[1] - a[1] for a, b in zip(tcp, tcp[1:]) if a[0] >= 120]
        self.assertTrue(steps and all(s == 3 for s in steps), steps[:10])
        pm = points(w, "kconmon_ng_pmtu_results_total", source_node="n1", destination_node="n2", result="success")
        per_min = [b[1] - a[1] for a, b in zip(pm[::4], pm[4::4]) if a[0] >= 120]
        self.assertTrue(per_min and all(s == 1 for s in per_min), per_min[:10])

    def test_eviction_25_to_45s_after_hang(self):
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n5", "for": "10m"}])
        w = sim.simulate(sc)
        ev = [t - sc.t0 for t, e in w.events if e.startswith("evicted n5-")]
        self.assertTrue(ev, w.events[-20:])
        self.assertTrue(25 <= ev[0] <= 45, ev)

    def test_failed_scrape_writes_stale_markers_and_up_zero(self):
        sc = scenario([{"at": 0, "event": "scrape_gap", "for": "2m", "targets": "agents"}])
        w = sim.simulate(sc)
        tcp = points(w, "kconmon_ng_tcp_results_total", source_node="n1", destination_node="n2", result="success")
        self.assertEqual(dict(tcp).get(sc.t0), sim.STALE)
        self.assertNotIn(sc.t0 + 15, dict(tcp))
        up = points(w, "up", job="kconmon-ng-agent", pod="agent-n1")
        self.assertEqual(dict(up)[sc.t0], 0)
        self.assertEqual(dict(up)[sc.t0 + 120], 1)

    def test_peers_drop_an_evicted_agent(self):
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n5", "for": "10m"}])
        w = sim.simulate(sc)
        pi = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n5")
        self.assertEqual(value_at(pi, sc.t0 + 300), sim.STALE)

    def test_wide_rollout_keeps_agents_missing_all_along(self):
        """maxUnavailable slots drift apart in a real DaemonSet rollout; lockstep batches would
        leave every agent registered between batches and hide a continuously missing count."""
        sc = scenario([{"at": 0, "event": "rollout", "maxUnavailable": 5, "pull": "10s", "step": "28s"}],
                      nodes=20, zones=0)
        w = sim.simulate(sc)
        reg = points(w, "kconmon_ng_controller_registered_agents", pod="ctrl-0")
        during = [v for t, v in reg if sc.t0 + 15 <= t <= sc.t0 + 3 * 28]
        self.assertTrue(during and all(v < 20 for v in during), during)

    def test_graceful_stop_deregisters_at_once(self):
        sc = scenario([{"at": 0, "event": "reboot", "node": "n5", "for": "3m"}])
        w = sim.simulate(sc)
        dereg = [t - sc.t0 for t, e in w.events if e == "n5 deregistered"]
        self.assertEqual(dereg, [0])


class Model30(unittest.TestCase):
    def test_pmtu_reduced_and_probe_sizes(self):
        """pmtu_reduced (card pmtu M2): the probe succeeds and pmtu_bytes reads the size that crossed;
        cluster.node_mtu sets a node's pmtu_probe_bytes, and agent_pmtu_probe_bytes is its largest,
        the one size series zone-only keeps."""
        sc = scenario([{"at": "2m", "event": "pmtu_reduced", "node": "n5", "mtu": 1400, "for": "5m"}],
                      model="3.0", node_mtu={"n6": 1400})
        w = sim.simulate(sc)
        got = points(w, "kconmon_ng_pmtu_bytes", source_node="n5", destination_node="n1")
        self.assertEqual([value_at(got, sc.t0 + m * 60) for m in (1, 6, 9)], [1450, 1400, 1450])
        fail = points(w, "kconmon_ng_pmtu_results_total", source_node="n5", destination_node="n1", result="fail")
        self.assertEqual(fail[-1][1], 0)
        for src, size in (("n6", 1400), ("n1", 1450)):
            self.assertEqual(points(w, "kconmon_ng_pmtu_probe_bytes", source_node=src, destination_node="n2")[-1][1],
                             size)
            self.assertEqual(points(w, "kconmon_ng_agent_pmtu_probe_bytes", source_node=src)[-1][1], size)
        self.assertEqual(points(w, "kconmon_ng_pmtu_bytes", source_node="n6", destination_node="n2")[-1][1], 1400)
        sc = scenario([{"at": "2m", "event": "node_mtu", "node": "n6", "mtu": 1400, "for": "5m"}], model="3.0")
        got = points(sim.simulate(sc), "kconmon_ng_pmtu_probe_bytes", source_node="n6", destination_node="n2")
        self.assertEqual([value_at(got, sc.t0 + m * 60) for m in (1, 6, 9)], [1450, 1400, 1450])
        z = sim.simulate(scenario(model="3.0", node_mtu={"n6": 1400}, detail="zone-only"))
        self.assertEqual(z.select("kconmon_ng_pmtu_probe_bytes"), [])
        self.assertEqual(points(z, "kconmon_ng_agent_pmtu_probe_bytes", source_node="n6")[-1][1], 1400)

    def test_lost_peer_stays_in_peer_lists(self):
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n5", "for": "15m"}], model="3.0")
        w = sim.simulate(sc)
        pi = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n5")
        self.assertEqual(value_at(pi, sc.t0 + 600), 1)
        lost = points(w, "kconmon_ng_node_agent", node="n5", state="lost")
        self.assertEqual(value_at(lost, sc.t0 - 60), 0)
        self.assertEqual(value_at(lost, sc.t0 + 120), 1)
        self.assertEqual(value_at(lost, sc.t0 + 14 * 60), 1)
        timeouts = points(w, "kconmon_ng_tcp_failures_total", source_node="n1", destination_node="n5",
                          reason="timeout")
        self.assertGreater(value_at(timeouts, sc.t0 + 600) - value_at(timeouts, sc.t0 + 300), 50)

    def test_degraded_leader_keeps_a_hung_node_planned(self):
        """Spec 3.1 (14.11): degraded, a node whose registration ran out without a Deregister stays in
        the plan for the whole hang, one that deregistered leaves it, and, as the controller, the leader
        exports no node_agent at all."""
        sc = scenario([{"at": "-5m", "event": "controller_degraded", "reason": "forbidden", "for": "25m"},
                       {"at": 0, "event": "node_hang", "node": "n5", "for": "15m"},
                       {"at": "2m", "event": "reboot", "node": "n6", "for": "10m"}], model="3.0", duration="25m")
        w = sim.simulate(sc)
        hung = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n5")
        self.assertTrue(all(value_at(hung, sc.t0 + m * 60) == 1 for m in range(0, 16)))
        left = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n6")
        self.assertEqual(value_at(left, sc.t0 + 5 * 60), sim.STALE)
        shown = [(lab["node"], t - sc.t0) for lab, p in w.select("kconmon_ng_node_agent") for t, v in p.items()
                 if sc.t0 - 4 * 60 <= t < sc.t0 + 20 * 60 and v is not sim.STALE]
        self.assertEqual(shown, [])

    def test_kept_nodes_survive_a_leader_change_while_degraded(self):
        """The leader's node hangs while degraded: the standby takes over the kept set (the Lease) and
        keeps planning the node it never hears from."""
        sc = scenario([{"at": "-5m", "event": "controller_degraded", "reason": "forbidden", "for": "25m"},
                       {"at": 0, "event": "node_hang", "node": "n1", "for": "15m"}], model="3.0", duration="25m")
        w = sim.simulate(sc)
        self.assertTrue(any("leader" in e for _, e in w.events if _ > sc.t0))
        pi = points(w, "kconmon_ng_probe_intended", source_node="n2", destination_node="n1")
        self.assertTrue(all(value_at(pi, sc.t0 + m * 60) == 1 for m in range(0, 16)))

    def test_presence_back_keeps_the_kept_node_through_the_sync_grace(self):
        """Degraded mode ends during a hang: the sync grace starts over (no node_agent for the silent
        node for 30 s), and the node stays planned through it and after, lost."""
        sc = scenario([{"at": "-5m", "event": "controller_degraded", "reason": "forbidden", "for": "15m"},
                       {"at": 0, "event": "node_hang", "node": "n5", "for": "20m"}], model="3.0", duration="25m")
        w = sim.simulate(sc)
        pi = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n5")
        self.assertTrue(all(value_at(pi, sc.t0 + s) == 1 for s in range(0, 20 * 60, 15)))
        lost = points(w, "kconmon_ng_node_agent", node="n5", state="lost")
        self.assertEqual([t - sc.t0 for t, v in lost if 600 <= t - sc.t0 < 630 and v is not sim.STALE], [])
        self.assertEqual(value_at(lost, sc.t0 + 660), 1)

    def test_departure_while_degraded_is_recorded_when_presence_returns(self):
        """A degraded leader acknowledges a graceful reboot without a record; the departure waits on the
        Lease (a leader change included) and goes into the state when presence returns: the node still
        down reads departed after the sync grace, never lost."""
        for crash in (False, True):
            with self.subTest(failover=crash):
                tl = [{"at": "-5m", "event": "controller_degraded", "reason": "forbidden", "for": "15m"},
                      {"at": 0, "event": "reboot", "node": "n5", "for": "20m"}]
                if crash:
                    tl.append({"at": "5m", "event": "controller_crash", "replica": "leader", "restart_after": "10s"})
                sc = scenario(tl, model="3.0", duration="25m")
                w = sim.simulate(sc)
                # A failover gives each leader its own series.
                dep = [value_at(sorted(p.items()), sc.t0 + 11 * 60)
                       for _, p in w.select("kconmon_ng_node_agent", node="n5", state="departed")]
                self.assertIn(1, dep)
                lost = [t - sc.t0 for _, p in w.select("kconmon_ng_node_agent", node="n5", state="lost")
                        for t, v in p.items() if v == 1]
                self.assertEqual(lost, [])

    def test_a_leader_stepping_down_takes_its_nodes_departure(self):
        """SIGTERM reaches the degraded leader with its node: the agent's Deregister, right behind it,
        is still taken in the step-down window."""
        sc = scenario([{"at": "-5m", "event": "controller_degraded", "reason": "forbidden", "for": "25m"},
                       {"at": 0, "event": "reboot", "node": "n1", "for": "5m"}], model="3.0", duration="25m")
        w = sim.simulate(sc)
        self.assertIn((sc.t0, "n1 deregistered"), w.events)

    def test_a_new_leader_that_cannot_list_takes_departures_at_once(self):
        """A refused list degrades a new leader at once; informers that just do not sync are waited out,
        and the departures meanwhile are "state not loaded"."""
        for reason, refused in (("forbidden", None), ("unsynced", "state not loaded")):
            with self.subTest(reason=reason):
                sc = scenario([{"at": "-5m", "event": "controller_degraded", "reason": reason, "for": "25m"}],
                              model="3.0", duration="25m")
                w = sim.simulate(sc)
                w.leader_since = sc.t0
                self.assertEqual(w.departure_refused("n5", sc.t0 + 10), refused)

    def test_kept_node_leaves_with_its_node_object(self):
        """Degraded, a node killed without a Deregister stays planned until its Node object is deleted."""
        sc = scenario([{"at": "-5m", "event": "controller_degraded", "reason": "forbidden", "for": "25m"},
                       {"at": 0, "event": "node_remove", "node": "n5", "drained": False}], model="3.0", duration="25m")
        w = sim.simulate(sc)
        pi = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n5")
        self.assertEqual(value_at(pi, sc.t0 + 4 * 60), 1)
        self.assertEqual(value_at(pi, sc.t0 + 6 * 60), sim.STALE)

    def test_auto_threshold_switches_full_and_sparse(self):
        """topology.sparse.autoThreshold (spec 4.1 #35): a sparse fleet below the threshold is full mesh;
        a node added past it moves the plan to sparse, so a pair the plan drops stops being probed."""
        sc = scenario([{"at": 0, "event": "node_add", "node": "n8", "pull": "30s"}], model="3.0",
                      nodes=8, topology="sparse", auto_threshold=8)
        w = sim.simulate(sc)
        before = {(l["source_node"], l["destination_node"]) for l, p in w.select("kconmon_ng_probe_intended")
                  if value_at(sorted(p.items()), sc.t0 - 60) == 1}
        after = {(l["source_node"], l["destination_node"]) for l, p in w.select("kconmon_ng_probe_intended")
                 if value_at(sorted(p.items()), sc.t0 + 300) == 1}
        self.assertEqual(len(before), 7 * 6)
        self.assertEqual(len(after), 8 * sim.DEFAULT_PROBERS_PER_NODE)

    def test_states_are_one_hot(self):
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n5", "for": "5m"}], model="3.0")
        w = sim.simulate(sc)
        for t in range(sc.t0 - 60, sc.t0 + 600, 15):
            for fam in ("kconmon_ng_node_agent", "kconmon_ng_node_agent_pod"):
                total = sum(value_at(sorted(p.items()), t) or 0 for _, p in w.select(fam, node="n5"))
                self.assertEqual(total, 1, (fam, t - sc.t0))

    def test_graceful_reboot_is_departed_not_lost(self):
        sc = scenario([{"at": 0, "event": "reboot", "node": "n5", "for": "5m"}], model="3.0")
        w = sim.simulate(sc)
        dep = points(w, "kconmon_ng_node_agent", node="n5", state="departed")
        lost = points(w, "kconmon_ng_node_agent", node="n5", state="lost")
        reg = points(w, "kconmon_ng_node_agent", node="n5", state="registered")
        self.assertEqual(value_at(dep, sc.t0 + 120), 1)
        self.assertTrue(all(v in (0, sim.STALE) for t, v in lost))
        self.assertEqual(value_at(reg, sc.t0 + 7 * 60), 1)

    def test_planned_reboot_is_never_lost(self):
        """for + restart_after on the 15s scrape grid put the restarted container's first second on a
        scrape: the voided departed record must keep the state departed for the lost grace."""
        for down, back in (("3m", "30s"), ("3m", "45s"), ("5m", "15s"), ("4m", "1m")):
            with self.subTest(down=down, restart_after=back):
                sc = scenario([{"at": 0, "event": "reboot", "node": "n5", "for": down, "restart_after": back}],
                              model="3.0")
                w = sim.simulate(sc)
                lost = points(w, "kconmon_ng_node_agent", node="n5", state="lost")
                self.assertEqual([t - sc.t0 for t, v in lost if v == 1], [])
                self.assertEqual([t - sc.t0 for t, n, s in w.state_changes if n == "n5" and s == "lost"], [])
                seen = [s for t, n, s in w.state_changes if n == "n5" and t >= sc.t0]
                self.assertEqual(seen, ["departed", "registered"])

    def test_a_restart_keeps_the_state_it_restarts_from(self):
        """presence.go since F1a: a container restart in place keeps the state before it for the grace,
        departed when a departure covered the previous run, else lost, so a lost agent that restarts
        stays lost and planned. Back from a graceful reboot behind an egress cut the node reads
        departed (restart) until 30 s after the start, then lost; the two crashes after it change
        nothing."""
        sc = scenario([{"at": 0, "event": "reboot", "node": "n5", "for": "3m"},
                       {"at": "2m", "event": "iptables", "node": "n5", "direction": "egress"},
                       {"at": "6m", "event": "agent_crash", "node": "n5"},
                       {"at": "10m", "event": "agent_crash", "node": "n5"}], model="3.0", duration="15m")
        w = sim.simulate(sc)
        seq = [(t - sc.t0, s) for t, n, s in w.state_changes if n == "n5" and t >= sc.t0]
        self.assertEqual(seq, [(0, "departed"), (230, "lost")])
        self.assertEqual({w.reason["n5"]}, {"silent"})
        pi = points(w, "kconmon_ng_probe_intended", source_node="n1", destination_node="n5")
        self.assertEqual([(t - sc.t0, v) for t, v in pi if 245 <= t - sc.t0 < 900 and v != 1], [])

    def test_lost_at_the_eviction_and_through_the_restart(self):
        """An agent that crashes and restarts 50s later behind an egress block cannot register: lost at
        its eviction, and its restart in place keeps it lost (reason restart) until it registers."""
        sc = scenario([{"at": 0, "event": "iptables", "node": "n5", "direction": "egress", "for": "10m"},
                       {"at": 0, "event": "agent_crash", "node": "n5", "restart_after": "50s"}], model="3.0")
        w = sim.simulate(sc)
        evicted = min(t for t, e in w.events if t >= sc.t0 and "evicted n5" in e) - sc.t0
        seq = [(t - sc.t0, s) for t, n, s in w.state_changes if n == "n5" and t >= sc.t0]
        self.assertEqual(seq[:2], [(evicted, "lost"), (610, "registered")])

    def test_agent_crash_does_not_finish_a_pending_pull(self):
        sc = scenario([
            {"at": "2m", "event": "agent_pending", "node": "n5", "for": "6m"},
            {"at": "4m", "event": "agent_crash", "node": "n5"},
        ], model="3.0")
        world = sim.simulate(sc)
        pending = dict(points(world, "kconmon_ng_node_agent_pod", node="n5", state="pending"))
        self.assertEqual(pending[sc.t0 + sim.dur("5m")], 1)
        self.assertEqual(pending[sc.t0 + sim.dur("10m")], 0)

    def test_crashloop_pod_state_and_refused_probes(self):
        sc = scenario([{"at": 0, "event": "agent_crashloop", "node": "n5", "for": "15m"}], model="3.0")
        w = sim.simulate(sc)
        cl = points(w, "kconmon_ng_node_agent_pod", node="n5", state="crashloop")
        self.assertIn(1, [v for t, v in cl if sc.t0 < t < sc.t0 + 900])
        refused = points(w, "kconmon_ng_tcp_failures_total", source_node="n1", destination_node="n5",
                         reason="refused")
        self.assertGreater(value_at(refused, sc.t0 + 900), 0)
        icmp_fail = points(w, "kconmon_ng_icmp_results_total", source_node="n1", destination_node="n5",
                           result="fail")
        self.assertEqual(value_at(icmp_fail, sc.t0 + 900), 0)

    def test_node_ready_follows_a_hang(self):
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n5", "for": "5m"}], model="3.0")
        w = sim.simulate(sc)
        ready = node_fact(w, "kconmon_ng_node_ready", "n5")
        self.assertEqual(value_at(ready, sc.t0 + 30), 1)
        self.assertEqual(value_at(ready, sc.t0 + 60), 0)
        self.assertEqual(value_at(ready, sc.t0 + 8 * 60), 1)

    def test_node_grace_per_node(self):
        """Nodes that stop together turn NotReady on their own lease timers."""
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n5", "for": "5m"},
                       {"at": 0, "event": "node_hang", "node": "n6", "for": "5m"}],
                      model="3.0", node_grace={"default": "62s", "n5": "50s"})
        w = sim.simulate(sc)
        n5, n6 = node_fact(w, "kconmon_ng_node_ready", "n5"), node_fact(w, "kconmon_ng_node_ready", "n6")
        self.assertEqual((value_at(n5, sc.t0 + 45), value_at(n5, sc.t0 + 60)), (1, 0))
        self.assertEqual((value_at(n6, sc.t0 + 60), value_at(n6, sc.t0 + 75)), (1, 0))
        with self.assertRaises(sim.SpecError):
            scenario(model="3.0", node_grace={"n99": "50s"})

    def test_evict_grace_zero_is_lost_at_the_eviction(self):
        """The controller counts no grace from an eviction: a running agent that stops is lost when its
        registration goes, the default. evict_grace 30s is the model's older calibration."""
        hang = [{"at": 0, "event": "node_hang", "node": "n5", "for": "5m"}]
        firsts = {}
        for eg in ("30s", None):
            sc = scenario(hang, model="3.0", **({"evict_grace": eg} if eg else {}))
            w = sim.simulate(sc)
            evicted = min(t for t, e in w.events if t >= sc.t0 and "evicted n5" in e)
            firsts[eg] = min(t for t, n, s in w.state_changes if n == "n5" and s == "lost") - evicted
        self.assertEqual(firsts, {"30s": 30, None: 0})

    def test_new_leader_withholds_a_silent_agent_in_its_sync_grace(self):
        """Spec 4.1 #10: the leader's node hangs. The new leader exports no node_agent for that node
        until its sync grace is over (the controller has not heard from the agent), then lost; it never
        claims departed."""
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n1", "for": "5m"}], model="3.0")
        w = sim.simulate(sc)
        new = [lab["pod"] for lab, pts in w.select("kconmon_ng_controller_leader")
               if any(v == 1 for t, v in pts.items() if t > sc.t0 + 30)]
        self.assertEqual(len(new), 1, new)
        lost = points(w, "kconmon_ng_node_agent", node="n1", state="lost", pod=new[0])
        dep = points(w, "kconmon_ng_node_agent", node="n1", state="departed", pod=new[0])
        first = min(t for t, v in lost if t > sc.t0) - sc.t0
        self.assertGreaterEqual(first, 17 + sim.INFORMER_SYNC + 30)
        self.assertEqual(value_at(lost, sc.t0 + 4 * 60), 1)
        self.assertEqual([v for t, v in dep if v == 1], [])
        ready = points(w, "kconmon_ng_node_ready", node="n1", pod=new[0])
        self.assertLess(min(t for t, v in ready) - sc.t0, first)

    def test_segment_isolation_keeps_the_segment_talking(self):
        sc = scenario([{"at": 0, "event": "segment_isolate", "nodes": ["n4", "n5", "n6"], "for": "10m"}],
                      model="3.0", prometheus="n5")
        w = sim.simulate(sc)
        inside = points(w, "kconmon_ng_tcp_results_total", source_node="n4", destination_node="n5", result="success")
        self.assertGreater(value_at(inside, sc.t0 + 300) - value_at(inside, sc.t0 + 60), 40)
        across = points(w, "kconmon_ng_tcp_failures_total", source_node="n4", destination_node="n1", reason="timeout")
        self.assertGreater(value_at(across, sc.t0 + 300) - value_at(across, sc.t0 + 60), 40)
        self.assertEqual([w.tl.node_ready("n5", sc.t0 + s) for s in (30, 120, 12 * 60)], [True, False, True])

    def test_a_removed_agent_on_a_cordoned_node_is_not_expected(self):
        sc = scenario([{"at": 0, "event": "cordon", "node": "n5"},
                       {"at": "1m", "event": "agent_removed", "node": "n5"}], model="3.0")
        w = sim.simulate(sc)
        state = points(w, "kconmon_ng_node_agent", node="n5", state="not_expected")
        self.assertEqual([value_at(state, sc.t0 + s) for s in (30, 5 * 60)], [0, 1])
        self.assertIsNone(w.tl.pod_at("n5", sc.t0 + 5 * 60))

    def test_an_overloaded_agent_stays_registered_and_scraped_with_its_pod_not_ready(self):
        """kubelet probes the same /readyz its peers time out on."""
        sc = scenario([{"at": 0, "event": "agent_overload", "node": "n5", "for": "10m"}], model="3.0")
        w = sim.simulate(sc)
        at = sc.t0 + 5 * 60
        self.assertEqual(value_at(points(w, "kconmon_ng_node_agent", node="n5", state="registered"), at), 1)
        self.assertEqual(value_at(points(w, "up", job="kconmon-ng-agent", node="n5"), at), 1)
        self.assertEqual(value_at(points(w, "kconmon_ng_node_agent_pod", node="n5", state="not_ready"), at), 1)
        self.assertEqual(value_at(points(w, "kconmon_ng_node_agent_pod", node="n5", state="ready"), sc.t0 + 11 * 60), 1)

    def test_a_hung_agent_is_lost_unscraped_and_times_out_readiness(self):
        sc = scenario([{"at": 0, "event": "agent_hang", "node": "n5", "for": "10m"}], model="3.0")
        w = sim.simulate(sc)
        self.assertEqual(value_at(points(w, "kconmon_ng_node_agent", node="n5", state="lost"), sc.t0 + 5 * 60), 1)
        self.assertEqual(value_at(points(w, "up", job="kconmon-ng-agent", node="n5"), sc.t0 + 5 * 60), 0)
        self.assertEqual(value_at(points(w, "kconmon_ng_node_agent_pod", node="n5", state="not_ready"),
                                  sc.t0 + 5 * 60), 1)
        slow = points(w, "kconmon_ng_tcp_failures_total", source_node="n1", destination_node="n5",
                      reason="readiness_timeout")
        self.assertGreater(value_at(slow, sc.t0 + 5 * 60) - value_at(slow, sc.t0 + 60), 40)
        pings = points(w, "kconmon_ng_icmp_results_total", source_node="n1", destination_node="n5", result="success")
        self.assertGreater(value_at(pings, sc.t0 + 5 * 60) - value_at(pings, sc.t0 + 60), 40)
        self.assertEqual(value_at(points(w, "kconmon_ng_node_agent", node="n5", state="registered"),
                                  sc.t0 + 12 * 60), 1)

    def test_kubelet_death_is_not_ready_and_nothing_else(self):
        sc = scenario([{"at": 0, "event": "kubelet_down", "node": "n5", "for": "10m"}], model="3.0")
        w = sim.simulate(sc)
        ready = node_fact(w, "kconmon_ng_node_ready", "n5")
        self.assertEqual([value_at(ready, sc.t0 + s) for s in (30, 60, 9 * 60, 11 * 60)], [1, 0, 0, 1])
        registered = points(w, "kconmon_ng_node_agent", node="n5", state="registered")
        self.assertEqual(value_at(registered, sc.t0 + 5 * 60), 1)
        up = points(w, "up", job="kconmon-ng-agent", node="n5")
        self.assertEqual(value_at(up, sc.t0 + 5 * 60), 1)
        probes = points(w, "kconmon_ng_tcp_results_total", source_node="n1", destination_node="n5", result="success")
        self.assertGreater(value_at(probes, sc.t0 + 5 * 60) - value_at(probes, sc.t0 + 60), 40)

    def test_agent_series_carry_the_node_label(self):
        w = sim.simulate(scenario(model="3.0"))
        self.assertTrue(w.select("kconmon_ng_tcp_results_total", node="n3", source_node="n3"))
        self.assertTrue(w.select("up", job="kconmon-ng-agent", node="n3"))

    def test_starvation_gauges_carry_source_node(self):
        sc = scenario([{"at": 0, "event": "agent_starve", "node": "n3", "for": "2m"}], model="3.0",
                      warmup="5m", duration="5m")
        w = sim.simulate(sc)
        for fam, quiet, starved in (("agent_sched_latency_p99_seconds", 0.0004, 0.2),
                                    ("agent_cpu_throttled_ratio", 0, 0.5),
                                    ("agent_cpu_pressure_some_ratio", 0.02, 0.9)):
            pts = points(w, f"kconmon_ng_{fam}", source_node="n3", node="n3")
            self.assertEqual((value_at(pts, sc.t0 - 15), value_at(pts, sc.t0 + 60)), (quiet, starved), fam)
            self.assertEqual(value_at(pts, sc.t0 + 180), quiet, fam)

    def test_pair_order_is_byte_order_of_the_names(self):
        """Card pair-identity I0: beside each pair, 1 when the source's name sorts first in byte order;
        the zone family the same per agent and destination zone, 0 for a zone with itself."""
        sc = scenario(model="3.0", warmup="2m", duration="1m", nodes=["n9", "n10", "n3"],
                      zones={"z2": ["n9"], "z1": ["n10", "n3"]})
        w = sim.simulate(sc)
        at = sc.t0 + 30
        for src, dst, want in (("n10", "n9", 1), ("n9", "n10", 0), ("n3", "n9", 1), ("n9", "n3", 0),
                               ("n10", "n3", 1), ("n3", "n10", 0)):
            pts = points(w, "kconmon_ng_pair_order", source_node=src, destination_node=dst, node=src)
            self.assertEqual(value_at(pts, at), want, (src, dst))
        lab = points(w, "kconmon_ng_pair_order", source_node="n9", destination_node="n10")
        self.assertTrue(w.select("kconmon_ng_pair_order", source_node="n9", destination_node="n10",
                                 source_zone="z2", destination_zone="z1"), lab)
        for node, src, dst, want in (("n9", "z2", "z1", 0), ("n10", "z1", "z2", 1), ("n10", "z1", "z1", 0)):
            pts = points(w, "kconmon_ng_zone_pair_order", source_zone=src, destination_zone=dst, node=node)
            self.assertEqual(value_at(pts, at), want, (node, src, dst))

    def test_pair_order_by_detail(self):
        """counters-only keeps both gauges; zone-only drops pair_order with every pair series and keeps
        zone_pair_order."""
        for detail, pair, zone in (("full", True, True), ("counters-only", True, True), ("zone-only", False, True)):
            with self.subTest(detail=detail):
                w = sim.simulate(scenario(model="3.0", warmup="2m", duration="1m", detail=detail))
                self.assertEqual(bool(w.select("kconmon_ng_pair_order")), pair)
                self.assertEqual(bool(w.select("kconmon_ng_zone_pair_order")), zone)
        w = sim.simulate(scenario(model="2.5.2", warmup="2m", duration="1m"))
        self.assertFalse(w.select("kconmon_ng_pair_order") or w.select("kconmon_ng_zone_pair_order"))

    def test_no_pair_order_models_an_older_agent(self):
        """cluster.no_pair_order: [n6] leaves both gauges out for n6's agent (card I10); {n6: 3m} only
        for its runs started before 3m, so a restart at 3m brings them (I11)."""
        w = sim.simulate(scenario(model="3.0", warmup="2m", duration="2m", no_pair_order=["n6"]))
        self.assertFalse(w.select("kconmon_ng_pair_order", node="n6"))
        self.assertFalse(w.select("kconmon_ng_zone_pair_order", node="n6"))
        self.assertTrue(w.select("kconmon_ng_pair_order", source_node="n3", destination_node="n6"))
        sc = scenario([{"at": "3m", "event": "agent_crash", "node": "n6"}], model="3.0", warmup="2m",
                      duration="6m", no_pair_order={"n6": "3m"})
        w = sim.simulate(sc)
        pts = points(w, "kconmon_ng_pair_order", source_node="n6", destination_node="n3")
        self.assertGreater(pts[0][0], sc.t0 + 180)
        self.assertEqual(value_at(pts, sc.t0 + 330), 0)
        with self.assertRaises(sim.SpecError):
            scenario(model="3.0", no_pair_order=["n99"])

    def test_breaks_match_the_agent_golden(self):
        """testdata/breaks-golden.json is what internal/agent's tracker counts round by round (card misc
        P9a, rows A1-A5 at every phase); the simulator's BreakTracker must count the same."""
        with open(os.path.join(HERE, "testdata", "breaks-golden.json")) as fh:
            doc = json.load(fh)
        self.assertGreater(len(doc["cases"]), 50)
        for case in doc["cases"]:
            tracker = sim.BreakTracker(doc["min_rounds"])
            for ms, check, ok, breaks, long_ in case["rounds"]:
                tracker.round(check, doc["interval_ms"], ms, {f"p{i}": c == "1" for i, c in enumerate(ok)},
                              case["tcp"], case["icmp"])
                with self.subTest(case=case["id"], ms=ms):
                    self.assertEqual((tracker.breaks, tracker.long), (breaks, long_))

    def test_break_gap_restarts_after_a_reload(self):
        """As TestPeerBreakGapAfterAReload: a changed interval or deciding checker reads no missed rounds."""
        healthy = {"a": True, "b": True, "c": True}
        for check, interval, tcp_on, want in (("tcp", 1, True, 0), ("icmp", 5, False, 0), ("tcp", 5, True, 1)):
            with self.subTest(check=check, interval=interval):
                b = sim.BreakTracker()
                b.round("tcp", 5, 0, healthy, True, True)
                b.round(check, interval, 16, healthy, tcp_on, True)
                self.assertEqual(b.breaks, want)

    def test_breaks_by_length(self):
        """A 20s loss of the node's own pod network is a break under the bar, a 30s one and a 30s stall
        are long ones; the peers that lose one probed node see no break; a restart starts the counters
        over (A6)."""
        for event, length, long_ in (("pod_net_down", "20s", 0), ("pod_net_down", "30s", 1),
                                     ("node_hang", "30s", 1), ("node_hang", "20s", 0)):
            with self.subTest(event=event, length=length):
                ev = {"at": "1m", "event": event, "node": "n4", "for": length}
                if event == "node_hang":
                    ev["recover"] = "resume"
                sc = scenario([ev], model="3.0", warmup="2m", duration="4m")
                w = sim.simulate(sc)
                end = sc.t0 + 225
                for node, want in (("n4", (1, long_)), ("n1", (0, 0))):
                    got = tuple(value_at(points(w, f"kconmon_ng_agent_peer_breaks{fam}_total", source_node=node,
                                                node=node), end) for fam in ("", "_long"))
                    self.assertEqual(got, want, node)
        sc = scenario([{"at": "1m", "event": "pod_net_down", "node": "n4", "for": "30s"},
                       {"at": "2m", "event": "agent_crash", "node": "n4"}], model="3.0", warmup="2m", duration="4m")
        w = sim.simulate(sc)
        for fam in ("", "_long"):
            pts = sorted((t, v) for lab, p in w.select(f"kconmon_ng_agent_peer_breaks{fam}_total", node="n4")
                         for t, v in p.items() if v != sim.STALE)
            self.assertEqual((value_at(pts, sc.t0 + 105), value_at(pts, sc.t0 + 225)), (1, 0), fam)

    def test_tcp_failure_reasons_appear_on_the_first_failure(self):
        """The agent does not preinitialise tcp_failures_total: a reason's series starts at the first
        failure with it, so no sample of 0 precedes it."""
        sc = scenario([{"at": 0, "event": "tcp_block", "src": "n1", "dst": "n2", "reason": "refused", "for": "1m"}],
                      model="3.0", warmup="5m", duration="5m")
        w = sim.simulate(sc)
        self.assertEqual(w.select("kconmon_ng_tcp_failures_total", source_node="n1", destination_node="n2",
                                  reason="timeout"), [])
        self.assertEqual(w.select("kconmon_ng_tcp_failures_total", source_node="n2", destination_node="n1"), [])
        refused = points(w, "kconmon_ng_tcp_failures_total", source_node="n1", destination_node="n2", reason="refused")
        self.assertGreaterEqual(refused[0][0], sc.t0)
        self.assertGreater(refused[0][1], 0)
        self.assertEqual(value_at(refused, sc.t0 + 240), 12)

    def test_udp_send_fail_moves_no_packet_counter(self):
        sc = scenario([{"at": 0, "event": "udp_send_fail", "src": "n1", "dst": "n2", "for": "2m"}], model="3.0",
                      warmup="5m", duration="5m")
        w = sim.simulate(sc)
        a, b = sc.t0 + 15, sc.t0 + 105
        for fam in ("udp_packets_sent_total", "udp_packets_received_total"):
            pts = points(w, f"kconmon_ng_{fam}", source_node="n1", destination_node="n2")
            self.assertEqual(value_at(pts, b) - value_at(pts, a), 0, fam)
            back = points(w, f"kconmon_ng_{fam}", source_node="n2", destination_node="n1")
            self.assertEqual(value_at(back, b) - value_at(back, a), 90, fam)
        fail = points(w, "kconmon_ng_udp_results_total", source_node="n1", destination_node="n2", result="fail")
        self.assertEqual(value_at(fail, b) - value_at(fail, a), 18)
        loss = points(w, "kconmon_ng_udp_packet_loss_ratio", source_node="n1", destination_node="n2")
        self.assertEqual(value_at(loss, b), 1)

    def test_reject_cut_refuses_tcp_and_loses_pings(self):
        sc = scenario([{"at": 0, "event": "pair_block", "a": "n3", "b": "n6", "mode": "reject", "for": "2m"}],
                      model="3.0", warmup="5m", duration="5m")
        w = sim.simulate(sc)
        a, b = sc.t0 + 15, sc.t0 + 105
        refused = points(w, "kconmon_ng_tcp_failures_total", source_node="n3", destination_node="n6", reason="refused")
        self.assertEqual(value_at(refused, b) - value_at(refused, a), 18)
        self.assertEqual(w.select("kconmon_ng_tcp_failures_total", source_node="n3", destination_node="n6",
                                  reason="timeout"), [])
        lost = points(w, "kconmon_ng_icmp_results_total", source_node="n6", destination_node="n3", result="fail")
        self.assertEqual(value_at(lost, b) - value_at(lost, a), 18)
        recv = points(w, "kconmon_ng_udp_packets_received_total", source_node="n3", destination_node="n6")
        self.assertEqual(value_at(recv, b) - value_at(recv, a), 0)

    def test_a_disabled_checker_writes_none_of_its_series(self):
        w = sim.simulate(scenario(model="3.0", warmup="5m", duration="2m", checkers={"icmp": False}))
        names = {sim.parse_key(k)[0] for k in w.series}
        for fam in ("icmp_results_total", "zone_icmp_results_total", "zone_icmp_packets_sent_total"):
            self.assertNotIn(f"kconmon_ng_{fam}", names)
        self.assertIn("kconmon_ng_tcp_results_total", names)
        self.assertIn("kconmon_ng_udp_packets_sent_total", names)

    def test_pod_network_death_with_host_network(self):
        sc = scenario([{"at": 0, "event": "pod_net_down", "node": "n5", "for": "10m"}], model="3.0",
                      hostNetwork=True)
        w = sim.simulate(sc)
        ok = points(w, "kconmon_ng_tcp_results_total", source_node="n1", destination_node="n5", result="success")
        self.assertGreater(value_at(ok, sc.t0 + 300) - value_at(ok, sc.t0 + 60), 40)
        up = points(w, "up", job="kconmon-ng-agent", node="n5")
        self.assertEqual(value_at(up, sc.t0 + 300), 0)


class ControllerFacts(unittest.TestCase):
    """The simulator's capabilities for P15 (cards/group-cluster.md section 4.2): agents cut from the
    controller, a node cut that takes the open streams, the Lease hand-back and the dead-endpoint dial."""

    @staticmethod
    def states(w, node, after=0):
        return [(t - w.sc.t0, s) for t, n, s in w.state_changes if n == node and t >= w.sc.t0 + after]

    def test_controller_replica_placement_and_lease(self):
        # O14 D1 uses the default pair. C8 puts one controller on the
        # surviving node. In C9 the standby on that node must take over.
        for spec, placement in (("lv-d1-group-shrinks-to-one", ["n1", "n2"]),
                                ("cnd-arm-cni-dead", ["n2"]),
                                ("cnd-arm-leader-elsewhere", ["n1", "n2"])):
            for profile, scrape in (("", 15), ("@60s", 60)):
                with self.subTest(spec=spec, profile=profile):
                    sc = sim.Scenario.load(os.path.join(HERE, "scenarios", "group", spec + ".yaml" + profile))
                    self.assertEqual(sc.cluster.ctrl_nodes, placement)
                    self.assertEqual(sc.cluster.scrape, scrape)
                    w = sim.simulate(sc)
                    metric = "kconmon_ng_controller_leader"
                    self.assertEqual(len(w.select(metric)), len(placement))
                    first = dict(points(w, metric, pod="ctrl-0"))
                    self.assertEqual(first[sc.t0 - scrape], 1)
                    failover = spec == "cnd-arm-leader-elsewhere"
                    if failover:
                        self.assertEqual(first[sc.t0], "stale")
                    else:
                        self.assertEqual(first[sc.t0 + 60], 1)
                    if len(placement) == 2:
                        second = dict(points(w, metric, pod="ctrl-1"))
                        self.assertEqual(second[sc.t0], 0)
                        self.assertEqual(second[sc.t0 + 60], int(failover))

    def test_controller_replica_count(self):
        for model, default in (("2.5.2", ["n1"]), ("3.0", ["n1", "n2"])):
            with self.subTest(model=model):
                self.assertEqual(scenario(model=model).cluster.ctrl_nodes, default)
                for n in (2, "2", 2.0):
                    sc = scenario(model=model, controller={"replicas": n})
                    self.assertEqual(sc.cluster.ctrl_nodes, ["n1", "n2"])
                explicit = {"replicas": 2, "nodes": ["n3", "n1"]}
                self.assertEqual(scenario(model=model, controller=explicit).cluster.ctrl_nodes, ["n3", "n1"])
            for ctrl in ({"replicas": 0}, {"replicas": -1}, {"replicas": 8}, {"replicas": 1.5},
                         {"replicas": True}, {"replicas": None}, {"replicas": "many"}, {"nodes": []},
                         {"replicas": 2, "nodes": ["n1"]}, {"nodes": ["unknown"]}):
                with self.subTest(model=model, controller=ctrl), self.assertRaises(sim.SpecError):
                    scenario(model=model, controller=ctrl)

    def test_controller_cut_leaves_probes_and_scrapes_alone(self):
        sc = scenario([{"at": "1m", "event": "controller_cut", "for": "6m"}], model="3.0",
                      controller={"nodes": ["n1", "n2"]})
        w = sim.simulate(sc)
        lost = [x for x in self.states(w, "n3") if x[1] == "lost"]
        self.assertTrue(lost and 60 < lost[0][0] < 3 * 60, self.states(w, "n3"))
        self.assertEqual(self.states(w, "n3")[-1][1], "registered")
        ready = points(w, "kconmon_ng_node_ready", node="n3", pod="ctrl-0")
        self.assertEqual({v for _, v in ready}, {1})
        up = [x for x in w.select("up", job="kconmon-ng-agent") if x[0]["node"] == "n3"]
        self.assertTrue(all(v == 1 for _, pts in up for t, v in pts.items() if sc.t0 + 120 <= t < sc.t0 + 6 * 60))
        probes = points(w, "kconmon_ng_tcp_results_total", source_node="n3", destination_node="n4", result="success")
        self.assertGreater(value_at(probes, sc.t0 + 6 * 60), value_at(probes, sc.t0 + 2 * 60))

    def test_controller_cut_names_the_agents_it_cuts(self):
        sc = scenario([{"at": "1m", "event": "controller_cut", "nodes": ["n3", "n4"], "for": "4m"}],
                      model="3.0", controller={"nodes": ["n1", "n2"]})
        w = sim.simulate(sc)
        self.assertTrue([x for x in self.states(w, "n3") if x[1] == "lost"])
        self.assertTrue([x for x in self.states(w, "n4") if x[1] == "lost"])
        self.assertEqual([x for x in self.states(w, "n5") if x[1] == "lost"], [])
        with self.assertRaises(sim.SpecError):
            sim.simulate(scenario([{"at": 0, "event": "controller_cut", "nodes": ["n99"]}], model="3.0"))

    def test_iptables_established_takes_the_open_streams(self):
        """The default filter keeps the agents' open streams (they stay registered); established: true is
        a cut of the node's overlay and routes: the other agents read lost on Ready nodes."""
        def run(est):
            ev = {"at": "1m", "event": "iptables", "node": "n2", "direction": "both", "scope": "all", "for": "6m"}
            if est:
                ev["established"] = True
            return sim.simulate(scenario([ev], model="3.0", controller={"nodes": ["n2"]}, prometheus="n2"))
        kept, cut = run(False), run(True)
        self.assertEqual([x for x in self.states(kept, "n3") if x[1] == "lost"], [])
        lost = [x for x in self.states(cut, "n3") if x[1] == "lost"]
        self.assertTrue(lost and lost[0][0] < 3 * 60, self.states(cut, "n3"))
        self.assertEqual({v for _, v in points(cut, "kconmon_ng_node_ready", node="n3")}, {1})
        self.assertEqual(cut.state["n2"], "registered")
        self.assertEqual(cut.state["n3"], "registered")
        with self.assertRaises(sim.SpecError):
            sim.simulate(scenario([{"at": 0, "event": "iptables", "node": "n2", "direction": "both",
                                    "established": "yes"}], model="3.0"))

    def leaders(self, w):
        """[(t, replica)] of every leader change after the incident start."""
        return [(t - w.sc.t0, x.split(" -> ")[1]) for t, x in w.events if x.startswith("leader ") and t >= w.sc.t0]

    def test_a_leader_on_a_dead_pod_network_loses_the_lease_before_any_hand_back(self):
        """Without a datapath the leader's pod cannot renew the Lease (node-terms), so the other replica
        leads once it runs out, hand-back on or off, and hears every agent but n1's."""
        ev = [{"at": 0, "event": "pod_net_down", "node": "n1", "for": "20m"}]
        for kw in ({}, {"lease_handback": True}):
            w = sim.simulate(scenario(ev, model="3.0", controller={"nodes": ["n1", "n2"]}, duration="12m", **kw))
            self.assertEqual(self.leaders(w), [(0, "None"), (sim.LEASE_CRASH, "ctrl-1")], kw)
            self.assertEqual([x for _, x in w.events if "hands the lease back" in x], [], kw)
            self.assertEqual((w.state["n3"], w.state["n2"], w.state["n1"]), ("registered", "registered", "lost"))

    def test_the_hand_back_is_damped_when_no_replica_hears_an_agent(self):
        """A cut of every agent from the controller with two replicas: each hands back once (W1-g3), then
        the Lease stays; the damping lets go after its window."""
        ev = [{"at": 0, "event": "controller_cut", "for": "20m"}]
        w = sim.simulate(scenario(ev, model="3.0", controller={"nodes": ["n1", "n2"]}, duration="25m",
                                  lease_handback=True))
        names = [x for _, x in self.leaders(w)]
        self.assertEqual(names, ["None", "ctrl-1", "None", "ctrl-0"], names)
        # The first hand-back comes two agent TTLs after the last agent was heard; the other replica
        # leads 2s after the release.
        t_none, t_new = self.leaders(w)[0][0], self.leaders(w)[1][0]
        self.assertTrue(55 <= t_none <= 70 and t_new - t_none == 2, self.leaders(w))
        d = sim.simulate(scenario(ev, model="3.0", controller={"nodes": ["n1", "n2"]}, duration="25m",
                                  lease_handback=True, handback_damping="2m"))
        self.assertGreater([x for _, x in self.leaders(d)].count("None"), 2)
        with self.assertRaises(sim.SpecError):
            sim.simulate(scenario(model="3.0", lease_handback="yes"))

    def test_a_leader_that_hears_its_agents_keeps_the_lease(self):
        w = sim.simulate(scenario(model="3.0", controller={"nodes": ["n1", "n2"]}, duration="15m",
                                  lease_handback=True))
        self.assertEqual(self.leaders(w), [])

    def test_dead_endpoint_dial_delays_the_registration_behind_a_hung_leader(self):
        ev = [{"at": "1m", "event": "node_hang", "node": "n1", "for": "10m"}]
        kw = dict(model="3.0", controller={"nodes": ["n1", "n2"]}, duration="8m")

        def back(w):
            out = {}
            for t, n, s in w.state_changes:
                if t > w.sc.t0 + 60 and s == "registered" and n not in out:
                    out[n] = t - w.sc.t0
            return out
        plain = sim.simulate(scenario(ev, **kw))
        dead = sim.simulate(scenario(ev, dead_endpoint={"share": 1.0, "dial": "20s"}, **kw))
        self.assertEqual([x for _, x in plain.events if "dead replica" in x], [])
        self.assertTrue([x for _, x in dead.events if "dead replica" in x])
        late = [n for n in back(dead) if back(dead)[n] > back(plain).get(n, 0)]
        self.assertTrue(late, (back(plain), back(dead)))
        f10 = sim.simulate(scenario(ev, dead_endpoint={"share": 1.0, "dial": "20s", "old": 0.0}, **kw))
        self.assertEqual([x for _, x in f10.events if "dead replica" in x], [])
        with self.assertRaises(sim.SpecError):
            sim.simulate(scenario(model="3.0", dead_endpoint={"share": 2}))


class Validation(unittest.TestCase):
    BAD = [
        ("pair_block.b", {"event": "pair_block", "a": "n1", "b": ["n2", "n9"]}),
        ("pmtu_hole.pair", {"event": "pmtu_hole", "pair": ["n1", "nX"]}),
        ("pmtu_hole.pair size", {"event": "pmtu_hole", "pair": ["n1", "n2", "n3"]}),
        ("pmtu_hole.zones", {"event": "pmtu_hole", "zones": ["z1", "z9"]}),
        ("pmtu_reduced.mtu", {"event": "pmtu_reduced", "node": "n1"}),
        ("pmtu_reduced.pair", {"event": "pmtu_reduced", "mtu": 1400, "pair": ["n1", "nX"]}),
        ("node_isolate.except", {"event": "node_isolate", "node": "n1", "except": ["n2", "ghost"]}),
        ("zone_partition.zones", {"event": "zone_partition", "zones": ["z1", "zz"]}),
        ("loss.pair", {"event": "loss", "pct": 5, "pair": ["n1", "n0"]}),
        ("external_down.nodes", {"event": "external_down", "target": "gw", "nodes": ["n1", "m1"]}),
        ("scrape_gap.targets", {"event": "scrape_gap", "targets": ["n1", "n99"]}),
        ("segment_isolate.nodes", {"event": "segment_isolate", "nodes": ["n1", "q"]}),
        ("loss.protocols", {"event": "loss", "pct": 5, "node": "n1", "protocols": ["tcp", "sctp"]}),
    ]

    def test_unknown_names_fail_loudly(self):
        for what, ev in self.BAD:
            with self.subTest(what=what):
                sc = sim.Scenario.from_dict({
                    "name": "t", "model": "3.0", "expect_silent": True,
                    "cluster": {"nodes": 4, "zones": 2, "external_targets": ["gw"]},
                    "timeline": [dict(ev, at=0)]})
                with self.assertRaises(sim.SpecError):
                    sim.Timeline(sc)

    def test_pair_block_mode_is_drop_or_reject(self):
        with self.assertRaises(sim.SpecError):
            sim.Timeline(scenario([{"at": 0, "event": "pair_block", "a": "n1", "b": "n2", "mode": "reset"}], model="3.0"))

    def test_checkers_are_known_booleans(self):
        for bad in ({"icmp": "no"}, {"dns": False}):
            with self.subTest(checkers=bad), self.assertRaises(sim.SpecError):
                scenario(model="3.0", checkers=bad)

    def test_zone_events_need_zones(self):
        sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "expect_silent": True, "cluster": {"nodes": 4},
                                     "timeline": [{"at": 0, "event": "zone_partition", "zones": ["", "z1"]}]})
        with self.assertRaises(sim.SpecError):
            sim.Timeline(sc)

    def test_profiles_merge_the_cluster_and_replace_the_rest(self):
        d = {"name": "p", "model": "3.0", "cluster": {"nodes": 5, "zones": 2},
             "expect_silent": True, "ignore": ["UDPLossHigh"],
             "profiles": {"60s": {"cluster": {"scrape": "60s", "dedup": "60s"},
                                  "expect": [{"alert": "NodeLost", "labels": {"node": "n1"}, "from": "4m"}]}}}
        base = sim.Scenario.from_dict(d)
        self.assertEqual((base.name, base.cluster.scrape, base.expect_silent), ("p", 15, True))
        p = sim.Scenario.from_dict(d, profile="60s")
        self.assertEqual((p.name, p.profile, p.cluster.scrape, p.cluster.dedup), ("p@60s", "60s", 60, 60))
        self.assertEqual(len(p.cluster.nodes), 5)
        self.assertFalse(p.expect_silent)
        self.assertEqual(p.expect[0]["alert"], "NodeLost")
        self.assertEqual(p.ignore, ["UDPLossHigh"])
        with self.assertRaises(sim.SpecError):
            sim.Scenario.from_dict(d, profile="30s")
        with self.assertRaises(sim.SpecError):
            sim.Scenario.from_dict({**d, "profiles": {"x": {"model": "2.5.2"}}}, profile="x")

    def test_profiles_load_as_file_at_profile(self):
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            path = os.path.join(tmp, "s.yaml")
            with open(path, "w") as fh:
                fh.write('model: "3.0"\ncluster: {nodes: 3}\nexpect_silent: true\n'
                         'profiles: {"60s": {cluster: {scrape: 60s}}, slow: {tags: [slow]}}\n')
            self.assertEqual(sim.Scenario.profiles_of(path), ["60s", "slow"])
            self.assertEqual(gen.scenario_specs([tmp]), [path, path + "@60s", path + "@slow"])
            self.assertEqual(gen.scenario_specs([path + "@60s"]), [path + "@60s"])
            specs = gen.scenario_specs([tmp])
            self.assertEqual(gen.select_profiles(specs, True, gen.shard("1/1")), specs)
            self.assertEqual(gen.select_profiles(specs, True, gen.shard("1/2")), [path, path + "@slow"])
            self.assertEqual(gen.select_profiles(specs, True, gen.shard("2/2")), [path + "@60s"])
            self.assertEqual(gen.select_profiles(specs, False, gen.shard("1/2")), [path])
            with self.assertRaisesRegex(SystemExit, "no scenarios selected"):
                gen.select_profiles(specs, False, gen.shard("3/3"))
            with self.assertRaisesRegex(SystemExit, "scenario names must be unique"):
                gen.select_profiles([path, path], True, gen.shard("1/2"))
            sc = sim.Scenario.load(path + "@60s")
            self.assertEqual((sc.name, sc.path, sc.cluster.scrape), ("s@60s", path, 60))
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_zone_map_with_unknown_node_fails(self):
        with self.assertRaises(sim.SpecError):
            sim.Cluster({"nodes": 3, "zones": {"a": ["n1", "n2"], "b": ["n3", "n4"]}}, "3.0")

    def test_uplink_names_fail_loudly(self):
        cl = {"nodes": 4, "segments": {"s1": ["n1", "n2"], "s2": ["n3", "n4"]}, "anchors": ["a1", "a2"]}
        bad = [
            ("anchor_down.anchor", {"event": "anchor_down", "anchor": "a9"}),
            ("upstream_loss.anchors", {"event": "upstream_loss", "pct": 5, "anchors": ["a1", "zz"]}),
            ("upstream_loss.nodes", {"event": "upstream_loss", "pct": 5, "nodes": ["n1", "n9"]}),
            ("interseg_loss.segments", {"event": "interseg_loss", "pct": 5, "segments": ["s1", "s7"]}),
            ("interseg_loss one segment", {"event": "interseg_loss", "pct": 5, "segments": ["s1"]}),
            ("gateway_policed node and segment", {"event": "gateway_policed", "pct": 3, "node": "n1", "segment": "s1"}),
            ("gateway_silent neither", {"event": "gateway_silent"}),
            ("gateway_change.segment", {"event": "gateway_change", "segment": "s5", "address": "10.0.0.1"}),
            ("uplink_loss.node", {"event": "uplink_loss", "node": "n5", "pct": 4}),
            ("uplink_loss tcp_only without pairs", {"event": "uplink_loss", "node": "n1", "pct": 4, "pairs": False,
                                                    "tcp_only_pairs": 0.5}),
            ("uplink_loss tcp_only true", {"event": "uplink_loss", "node": "n1", "pct": 4, "tcp_only_pairs": True}),
            ("uplink_loss tcp_only 0", {"event": "uplink_loss", "node": "n1", "pct": 4, "tcp_only_pairs": 0}),
        ]
        for what, ev in bad:
            with self.subTest(what=what):
                sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "expect_silent": True, "cluster": cl,
                                             "timeline": [dict(ev, at=0)]})
                with self.assertRaises(sim.SpecError):
                    sim.Timeline(sc)

    def test_segments_and_anchors_are_checked(self):
        for cl in ({"nodes": 3, "segments": {"s1": ["n1", "n2"]}},                    # n3 in none
                   {"nodes": 3, "segments": {"s1": ["n1", "n2"], "s2": ["n2", "n3"]}},  # n2 in two
                   {"nodes": 3, "segments": {"s1": ["n1", "n4"], "s2": ["n2", "n3"]}},  # unknown node
                   {"nodes": 3, "segments": {"s1": {"nodes": ["n1"], "gateway": "10.0.0.1"},
                                             "s2": {"nodes": ["n2", "n3"], "gateway": "10.0.0.1"}}},
                   {"nodes": 3, "anchors": ["gateway"]},
                   {"nodes": 3, "anchors": ["a1", "a1"]},
                   {"nodes": 3, "external_targets": [{"name": "t1", "via": "router"}]}):
            with self.subTest(cluster=cl), self.assertRaises(sim.SpecError):
                sim.Cluster(cl, "3.0")


class Uplink(unittest.TestCase):
    """The uplink checker's series (internal/metrics/uplink.go) and the events of the uplink-trace card."""

    A3 = {"nodes": ["n08", "n09", "n10"], "segments": {"s1": ["n08", "n09"], "s2": ["n10"]},
          "anchors": ["a1", "a2"], "zones": 0}

    @staticmethod
    def delta(world, name, a, b, **labels):
        pts = points(world, name, **labels)
        return value_at(pts, b) - value_at(pts, a)

    def run_a3(self, timeline=(), **cl):
        sc = scenario(timeline, model="3.0", warmup="5m", duration="12m", **{**self.A3, **cl})
        return sc, sim.simulate(sc)

    def loss(self, w, node, target, a, b):
        sent = self.delta(w, "kconmon_ng_uplink_packets_sent_total", a, b, source_node=node, target=target)
        recv = self.delta(w, "kconmon_ng_uplink_packets_received_total", a, b, source_node=node, target=target)
        return 1 - recv / sent

    def bucket(self, w, node, scope, a, b):
        sent = self.delta(w, "kconmon_ng_peer_packets_sent_total", a, b, source_node=node, peer_scope=scope)
        recv = self.delta(w, "kconmon_ng_peer_packets_received_total", a, b, source_node=node, peer_scope=scope)
        return sent, 1 - recv / sent

    def test_series_as_the_agent_writes_them(self):
        sc, w = self.run_a3()
        a, b = sc.t0, sc.t0 + 300
        # 10 echoes per target every 5s, from counted bursts only; labels as uplink.go names them.
        lab = sim.parse_key(next(k for k in w.series if k.startswith("kconmon_ng_uplink_packets_sent_total")
                                 and 'source_node="n10"' in k and 'target="gateway"' in k))[1]
        self.assertEqual(set(lab) - {"pod", "instance", "job", "node"}, {"source_node", "target", "target_kind"})
        self.assertEqual(self.delta(w, "kconmon_ng_uplink_packets_sent_total", a, b, source_node="n10",
                                    target="a1", target_kind="anchor"), 600)
        self.assertEqual(self.loss(w, "n10", "gateway", a, b), 0)
        info = {(l["source_node"], l["target"]): l for l, _ in w.select("kconmon_ng_uplink_target_info")}
        self.assertEqual(len(info), 9)
        self.assertEqual(info[("n10", "gateway")]["address"], "198.51.100.2")
        self.assertEqual(info[("n08", "gateway")]["address"], info[("n09", "gateway")]["address"])
        self.assertEqual((info[("n08", "gateway")]["discovery"], info[("n08", "a2")]["discovery"]), ("trace", "static"))
        self.assertEqual({l["state"] for l in info.values()}, {"ok"})
        self.assertEqual(value_at(points(w, "kconmon_ng_uplink_bursts_dropped_total", source_node="n09",
                                         reason="late"), b), 0)
        # Near is the peer behind the same gateway: n08 has n09 near and n10 far, n10 has no near peer.
        self.assertEqual(self.bucket(w, "n08", "near", a, b), (60 * 6, 0))
        self.assertEqual(self.bucket(w, "n08", "far", a, b), (60 * 6, 0))
        self.assertEqual(w.select("kconmon_ng_peer_packets_sent_total", source_node="n10", peer_scope="near"), [])
        self.assertEqual(w.select("kconmon_ng_external_target_via"), [])

    def test_default_cluster_is_one_segment_without_anchors(self):
        sc = scenario(model="3.0", warmup="5m", duration="3m", nodes=4)
        w = sim.simulate(sc)
        self.assertEqual({l["target"] for l, _ in w.select("kconmon_ng_uplink_target_info")}, {"gateway"})
        # Probes that ran before the agent or its peer had a gateway went far (uplink.PeerScope); after
        # that every peer is near.
        for _, pts in w.select("kconmon_ng_peer_packets_sent_total", peer_scope="far"):
            self.assertEqual(value_at(sorted(pts.items()), sc.t0), value_at(sorted(pts.items()), 60))
        self.assertEqual(len(w.select("kconmon_ng_peer_packets_sent_total", peer_scope="near")), 4)
        self.assertEqual(w.select("kconmon_ng_uplink_packets_sent_total", source_node="n1", target="gateway")[0][0]
                         ["source_zone"], "z1")

    def test_series_survive_zone_only_and_go_with_the_checker(self):
        w = sim.simulate(scenario(model="3.0", warmup="5m", duration="2m", detail="zone-only"))
        self.assertTrue(w.select("kconmon_ng_peer_packets_sent_total"))
        self.assertTrue(w.select("kconmon_ng_uplink_packets_sent_total"))
        sc = scenario(model="3.0", warmup="5m", duration="2m", checkers={"uplink": False})
        w = sim.simulate(sc)
        names = {sim.parse_key(k)[0] for k in w.series}
        for fam in ("uplink_packets_sent_total", "peer_packets_sent_total", "uplink_target_info",
                    "uplink_bursts_dropped_total"):
            self.assertNotIn(f"kconmon_ng_{fam}", names)
        self.assertIn("config.checkers.uplink.enabled=false", gen.render_settings(sc)[2])
        self.assertNotIn("uplink", "".join(gen.render_settings(scenario(model="3.0"))[2]))
        w = sim.simulate(scenario(warmup="5m", duration="2m"))
        self.assertEqual(w.select("kconmon_ng_uplink_target_info"), [])

    def test_uplink_loss_takes_gateway_anchors_and_pairs(self):
        sc, w = self.run_a3([{"at": 0, "event": "uplink_loss", "node": "n10", "pct": 10, "anchor_pct": 8}])
        a, b = sc.t0, sc.t0 + 600
        self.assertAlmostEqual(self.loss(w, "n10", "gateway", a, b), 0.10, delta=0.03)
        self.assertAlmostEqual(self.loss(w, "n10", "a2", a, b), 0.08, delta=0.03)
        self.assertEqual(self.loss(w, "n09", "gateway", a, b), 0)
        self.assertAlmostEqual(self.bucket(w, "n10", "far", a, b)[1], 0.10, delta=0.03)
        self.assertAlmostEqual(self.bucket(w, "n08", "far", a, b)[1], 0.10, delta=0.03)
        self.assertEqual(self.bucket(w, "n08", "near", a, b)[1], 0)

    def test_uplink_loss_without_pairs_is_a_private_network(self):
        sc, w = self.run_a3([{"at": 0, "event": "uplink_loss", "node": "n10", "pct": 10, "pairs": False}])
        a, b = sc.t0, sc.t0 + 600
        self.assertAlmostEqual(self.loss(w, "n10", "a1", a, b), 0.10, delta=0.03)
        self.assertEqual(self.bucket(w, "n10", "far", a, b)[1], 0)
        self.assertEqual(self.delta(w, "kconmon_ng_tcp_results_total", a, b, source_node="n08",
                                    destination_node="n10", result="fail"), 0)

    def test_uplink_loss_tcp_only_pairs_fails_tcp_at_clean_pings(self):
        sc, w = self.run_a3([{"at": 0, "event": "uplink_loss", "node": "n10", "pct": 9.5, "tcp_only_pairs": 0.6}])
        a, b = sc.t0, sc.t0 + 600
        self.assertAlmostEqual(self.loss(w, "n10", "gateway", a, b), 0.095, delta=0.03)
        for s, d in (("n09", "n10"), ("n10", "n08")):
            fail = self.delta(w, "kconmon_ng_tcp_results_total", a, b, source_node=s, destination_node=d, result="fail")
            self.assertAlmostEqual(fail / 120, 0.6, delta=0.12)
            self.assertEqual(self.delta(w, "kconmon_ng_icmp_results_total", a, b, source_node=s,
                                        destination_node=d, result="fail"), 0)
        self.assertEqual(self.delta(w, "kconmon_ng_tcp_results_total", a, b, source_node="n08",
                                    destination_node="n09", result="fail"), 0)
        self.assertEqual(self.bucket(w, "n10", "far", a, b)[1], 0)

    def test_upstream_loss_leaves_gateway_and_pairs(self):
        sc, w = self.run_a3([{"at": 0, "event": "upstream_loss", "pct": 5, "anchors": ["a1"]}])
        a, b = sc.t0, sc.t0 + 600
        for n in ("n08", "n10"):
            self.assertAlmostEqual(self.loss(w, n, "a1", a, b), 0.05, delta=0.025)
            self.assertEqual(self.loss(w, n, "a2", a, b), 0)
            self.assertEqual(self.loss(w, n, "gateway", a, b), 0)
            self.assertEqual(self.bucket(w, n, "far", a, b)[1], 0)

    def test_interseg_loss_is_far_only(self):
        sc, w = self.run_a3([{"at": 0, "event": "interseg_loss", "pct": 5, "seed": 3}])
        a, b = sc.t0, sc.t0 + 600
        self.assertAlmostEqual(self.bucket(w, "n08", "far", a, b)[1], 0.05, delta=0.025)
        self.assertEqual(self.bucket(w, "n08", "near", a, b)[1], 0)
        self.assertEqual(self.loss(w, "n10", "gateway", a, b), 0)
        self.assertEqual(self.loss(w, "n10", "a1", a, b), 0)

    def test_anchor_down_reads_as_loss_once_it_answered(self):
        sc, w = self.run_a3([{"at": 0, "event": "anchor_down", "anchor": "a1", "for": "5m"},
                             {"at": "2m", "event": "agent_crash", "node": "n09"}])
        a, b = sc.t0, sc.t0 + 60
        self.assertEqual(self.loss(w, "n08", "a1", a, b), 1)
        self.assertEqual(self.loss(w, "n08", "a2", a, b), 0)
        # n09's agent restarted while a1 was down: it never heard a1, so a1 is not counted until it answers.
        nev = [t for l, pts in w.select("kconmon_ng_uplink_target_info", source_node="n09", target="a1")
               if l["state"] == "never_answered" for t, v in pts.items() if v == 1]
        self.assertTrue(nev)
        self.assertGreater(min(nev), sc.t0 + 120)
        self.assertLess(max(nev), sc.t0 + 300 + 30)
        sent = points(w, "kconmon_ng_uplink_packets_sent_total", source_node="n09", target="a1")
        self.assertTrue(all(v == sim.STALE for t, v in sent if sc.t0 + 140 < t < sc.t0 + 300))
        self.assertGreater(value_at(sent, sc.t0 + 360), 0)

    def test_anchor_blocked_from_the_start_is_never_counted(self):
        sc, w = self.run_a3([{"at": "-5m", "event": "anchor_blocked", "anchors": ["a2"], "nodes": ["n08"]}])
        self.assertEqual(w.select("kconmon_ng_uplink_packets_sent_total", source_node="n08", target="a2"), [])
        self.assertEqual({l["state"] for l, _ in w.select("kconmon_ng_uplink_target_info", source_node="n08",
                                                          target="a2")}, {"never_answered"})
        self.assertEqual(self.loss(w, "n09", "a2", sc.t0, sc.t0 + 300), 0)

    def test_gateway_policed_and_silent_touch_the_gateway_echo_only(self):
        sc, w = self.run_a3([{"at": 0, "event": "gateway_policed", "node": "n10", "pct": 3, "seed": 2},
                             {"at": 0, "event": "gateway_silent", "segment": "s1", "for": "5m"}])
        a, b = sc.t0, sc.t0 + 600
        self.assertAlmostEqual(self.loss(w, "n10", "gateway", a, b), 0.03, delta=0.02)
        self.assertEqual(self.loss(w, "n10", "a1", a, b), 0)
        self.assertEqual(self.bucket(w, "n10", "far", a, b)[1], 0)
        self.assertEqual(self.loss(w, "n09", "gateway", a, a + 290), 1)
        self.assertEqual(self.loss(w, "n09", "gateway", a + 310, b), 0)
        # A silent gateway is still found: the walk is not echo.
        self.assertEqual({l["address"] for l, _ in w.select("kconmon_ng_uplink_target_info", source_node="n08",
                                                            target="gateway")}, {"198.51.100.1"})

    def test_a_cut_port_leaves_the_gateway_undiscovered_in_the_pod_network(self):
        tl = [{"at": "-5m", "event": "uplink_loss", "node": "n10", "pct": 100, "for": "7m"}]
        sc, w = self.run_a3(tl)
        info = w.select("kconmon_ng_uplink_target_info", source_node="n10", target="gateway")
        states = {l["state"]: min(pts) for l, pts in info}
        self.assertEqual(set(states), {"undiscovered", "ok"})
        self.assertGreater(states["ok"], sc.t0 + 120)
        self.assertLessEqual(states["ok"], sc.t0 + 120 + sim.GW_RETRY + sim.UPLINK + 15)
        # Every peer is far while the own gateway is unknown.
        self.assertEqual(w.select("kconmon_ng_peer_packets_sent_total", source_node="n10", peer_scope="near"), [])
        sc, w = self.run_a3(tl, hostNetwork=True)
        info = w.select("kconmon_ng_uplink_target_info", source_node="n10", target="gateway")
        self.assertEqual({(l["state"], l["discovery"]) for l, _ in info}, {("ok", "route")})
        self.assertEqual(self.loss(w, "n10", "gateway", sc.t0, sc.t0 + 60), 1)

    def test_gateway_change_is_taken_on_the_second_lookup_without_a_gap(self):
        sc, w = self.run_a3([{"at": "1m", "event": "gateway_change", "segment": "s2", "address": "198.51.100.9"}])
        info = {l["address"]: (min(pts), max(pts)) for l, pts in
                w.select("kconmon_ng_uplink_target_info", source_node="n10", target="gateway")}
        self.assertEqual(set(info), {"198.51.100.2", "198.51.100.9"})
        switch = info["198.51.100.9"][0]
        # Lookups every 10m from the agent's start, a new address confirmed by the next one a minute later.
        self.assertGreater(switch, sc.t0 + 60)
        self.assertLessEqual(switch, sc.t0 + 60 + sim.GW_REDISCOVER + sim.GW_RETRY + 15)
        sent = points(w, "kconmon_ng_uplink_packets_sent_total", source_node="n10", target="gateway")
        self.assertNotIn(sim.STALE, [v for _, v in sent])
        self.assertGreater(value_at(sent, switch + 15), value_at(sent, switch - 15))

    def test_lost_peers_stay_out_of_the_buckets(self):
        sc = scenario([{"at": 0, "event": "node_hang", "node": "n3", "for": "6m"}], model="3.0", warmup="5m",
                      duration="10m", nodes=4, zones=0)
        w = sim.simulate(sc)
        lost = [t for t, n, s in w.state_changes if n == "n3" and s == "lost"]
        self.assertTrue(lost)
        a, b = lost[0] + 15, sc.t0 + 330
        sent, ratio = self.bucket(w, "n1", "near", a, b)
        # Two live peers, one UDP burst and one ping each per 5s: n3 adds nothing while it is lost.
        self.assertAlmostEqual(sent / ((b - a) / 5), 2 * (sim.UDP_PACKETS + 1), delta=0.5)
        self.assertEqual(ratio, 0)
        before, _ = self.bucket(w, "n1", "near", sc.t0 - 120, sc.t0)
        self.assertAlmostEqual(before / 24, 3 * (sim.UDP_PACKETS + 1), delta=0.5)

    def test_external_targets_carry_their_path(self):
        sc = scenario(model="3.0", warmup="5m", duration="3m", nodes=3,
                      external_targets=["t1", {"name": "t2", "via": "local"}])
        w = sim.simulate(sc)
        via = {(l["source_node"], l["target"]): l["via"] for l, _ in w.select("kconmon_ng_external_target_via")}
        self.assertEqual(via[("n2", "t1")], "gateway")
        self.assertEqual(via[("n2", "t2")], "local")
        self.assertEqual(len(via), 6)
        self.assertEqual(sc.cluster.external_targets, ["t1", "t2"])

    def test_the_replays_carry_the_card_numbers(self):
        """history/uplink-adm-kuber-10-1111 and -3011 produce the losses the card and the 11.11 note give."""
        sc = sim.Scenario.load(os.path.join(HERE, "scenarios/history/uplink-adm-kuber-10-1111.yaml"))
        w = sim.simulate(sc)
        a, b = sc.t0, sc.t0 + 17 * 60
        for target in ("gateway", "cloudflare", "google", "hetzner"):
            self.assertAlmostEqual(self.loss(w, "n10", target, a, b), 0.04, delta=0.015, msg=target)
        self.assertAlmostEqual(self.bucket(w, "n10", "far", a, b)[1], 0.04, delta=0.015)
        self.assertEqual(self.bucket(w, "n08", "near", a, b)[1], 0)
        self.assertEqual(self.loss(w, "n09", "gateway", a, b), 0)
        info = {l["source_node"]: l["address"] for l, _ in w.select("kconmon_ng_uplink_target_info", target="gateway")}
        self.assertEqual(info, {"n08": "88.198.126.65", "n09": "88.198.126.65", "n10": "138.199.240.1"})
        sc = sim.Scenario.load(os.path.join(HERE, "scenarios/history/uplink-adm-kuber-10-3011.yaml"))
        w = sim.simulate(sc)
        a, b = sc.t0, sc.t0 + 50 * 60
        self.assertAlmostEqual(self.loss(w, "n10", "gateway", a, b), 0.095, delta=0.015)
        self.assertAlmostEqual(self.loss(w, "n10", "cloudflare", a, b), 0.085, delta=0.015)
        self.assertEqual(self.bucket(w, "n10", "far", a, b)[1], 0)
        for s, d in (("n09", "n10"), ("n10", "n08"), ("n08", "n10"), ("n10", "n09")):
            fail = self.delta(w, "kconmon_ng_tcp_results_total", a, b, source_node=s, destination_node=d, result="fail")
            self.assertAlmostEqual(fail / 600, 0.6, delta=0.06, msg=(s, d))
        self.assertEqual(self.delta(w, "kconmon_ng_tcp_results_total", a, b, source_node="n08", destination_node="n09",
                                    result="fail"), 0)

    def test_a_starved_agent_drops_its_late_bursts_instead_of_losing_them(self):
        sc, w = self.run_a3([{"at": 0, "event": "agent_starve", "node": "n09", "probe_fail": 0.5, "for": "5m"}])
        a, b = sc.t0, sc.t0 + 300
        dropped = self.delta(w, "kconmon_ng_uplink_bursts_dropped_total", a, b, source_node="n09", reason="late")
        self.assertAlmostEqual(dropped / 180, 0.5, delta=0.12)
        sent = self.delta(w, "kconmon_ng_uplink_packets_sent_total", a, b, source_node="n09", target="gateway")
        self.assertLess(sent, 600)
        self.assertEqual(self.loss(w, "n09", "gateway", a, b), 0)


class Plans(unittest.TestCase):
    def test_sparse_252_ring_and_chords(self):
        nodes = [f"m{i:02d}" for i in range(1, 21)]
        zone = {n: f"z{i % 3 + 1}" for i, n in enumerate(nodes)}
        plan = sim.sparse_plan_252(nodes, zone)
        for i, n in enumerate(nodes):
            self.assertIn(nodes[(i + 1) % 20], plan[n])
            self.assertIn(nodes[(i + 2) % 20], plan[n])
            self.assertNotIn(n, plan[n])
            self.assertGreaterEqual(sum(1 for p in plan[n] if zone[p] != zone[n]), 2)

    def test_sparse_30_is_4_regular(self):
        for size in (5, 6, 7, 8, 9, 12, 20, 68, 125):
            nodes = [f"n{i:03d}" for i in range(1, size + 1)]
            plan = sim.sparse_plan_30(nodes, 4)
            indeg = {n: 0 for n in nodes}
            for n, peers in plan.items():
                self.assertNotIn(n, peers)
                for p in peers:
                    indeg[p] += 1
            with self.subTest(size=size):
                self.assertEqual({len(plan[n]) for n in nodes}, {4})
                self.assertEqual(set(indeg.values()), {4})

    def test_sparse_30_unpadded_names(self):
        """Short sequential names (n1..n12) barely move FNV-1a; the splitmix64 finalizer spreads them."""
        for size in (12, 30):
            nodes = [f"n{i}" for i in range(1, size + 1)]
            plan = sim.sparse_plan_30(nodes, 4)
            indeg = {n: 0 for n in nodes}
            for peers in plan.values():
                for p in peers:
                    indeg[p] += 1
            with self.subTest(size=size):
                self.assertEqual({len(v) for v in plan.values()}, {4})
                self.assertEqual(set(indeg.values()), {4})

    def test_sparse_30_ring_key_is_the_documented_function(self):
        """README "Sparse plan 3.0": splitmix64(fnv1a64("ring" NUL salt NUL name NUL)); Go must match."""
        def fnv1a64(*parts):
            x = 0xCBF29CE484222325
            for part in parts:
                for byte in part.encode() + b"\0":
                    x = ((x ^ byte) * 0x100000001B3) % 2 ** 64
            return x

        def splitmix64(x):
            z = (x + 0x9E3779B97F4A7C15) % 2 ** 64
            z = ((z ^ (z >> 30)) * 0xBF58476D1CE4E5B9) % 2 ** 64
            z = ((z ^ (z >> 27)) * 0x94D049BB133111EB) % 2 ** 64
            return z ^ (z >> 31)

        for salt, name in ((0, "n1"), (1, "n1"), (7, "node-08"), (1999, "n125")):
            self.assertEqual(sim.ring_key(salt, name), splitmix64(fnv1a64("ring", str(salt), name)))

    def test_sparse_30_small_fleet_is_full_mesh(self):
        nodes = ["a", "b", "c", "d"]
        self.assertEqual(sim.sparse_plan_30(nodes, 4), {n: [m for m in nodes if m != n] for n in nodes})

    @staticmethod
    def perm0(nodes):
        return sorted(nodes, key=lambda n: (sim.ring_key(0, n), n))

    @staticmethod
    def edges(plan):
        return {(s, d) for s, ds in plan.items() for d in ds}

    def test_sparse_30_falls_back_to_one_thick_ring(self):
        """A controller that cannot plan probes nothing: without an edge-disjoint salt the plan is
        permutation 0 with successor offsets 1..probers, never an error."""
        nodes = [f"n{i}" for i in range(1, 8)]
        detail = sim.sparse_plan_30_detail(nodes, 4, tries=0)
        perm = self.perm0(nodes)
        want = {n: sorted(perm[(i + d) % 7] for d in range(1, 5)) for i, n in enumerate(perm)}
        self.assertEqual(detail["plan"], want)
        self.assertEqual((detail["shape"], detail["salt"], detail["repairs"]), ("fallback", None, []))
        self.assertEqual(sim.sparse_plan_30(nodes, 4, tries=0), want)

    def test_sparse_30_above_4_probers_is_one_thick_ring(self):
        """k > 2: a disjoint salt has a chance of about e^-(k*k), so there is no search: permutation 0
        with 2k successors, whatever the salt budget."""
        for size, probers in ((9, 8), (20, 6), (68, 16)):
            nodes = [f"n{i}" for i in range(1, size + 1)]
            perm = self.perm0(nodes)
            want = {n: sorted(perm[(i + d) % size] for d in range(1, probers + 1)) for i, n in enumerate(perm)}
            for tries in (0, sim.SPARSE_SALTS):
                with self.subTest(size=size, probers=probers, tries=tries):
                    detail = sim.sparse_plan_30_detail(nodes, probers, tries)
                    self.assertEqual((detail["shape"], detail["salt"]), ("ring", None))
                    self.assertEqual(detail["plan"], want)
                    indeg = defaultdict(int)
                    for peers in detail["plan"].values():
                        for p in peers:
                            indeg[p] += 1
                    self.assertEqual(set(indeg.values()), {probers})

    def test_sparse_30_four_probers_search_without_a_natural_fallback(self):
        """k <= 2 keeps the search, and on these fleets it always finds a salt; only a smaller budget
        than the controller's reaches the fallback."""
        for size in (5, 6, 7, 12, 20, 68, 125):
            for probers in (2, 4):
                nodes = [f"n{i}" for i in range(1, size + 1)]
                if size <= probers:
                    continue
                with self.subTest(size=size, probers=probers):
                    self.assertEqual(sim.sparse_plan_30_detail(nodes, probers)["shape"], "salted")

    def test_sparse_30_repairs_uncovered_zone_pairs(self):
        """Every ordered pair of present zones gets an edge: from the source zone's node with the
        lowest ring_key(0) to the target zone's one."""
        nodes = [f"worker-{i:02d}" for i in range(1, 21)]
        zone = {n: "zone-c" for n in nodes}
        zone[nodes[0]], zone[nodes[1]] = "zone-a", "zone-b"
        bare = sim.sparse_plan_30(nodes, 4)
        detail = sim.sparse_plan_30_detail(nodes, 4, zone=zone)
        zones = sorted(set(zone.values()))
        covered = {(zone[s], zone[d]) for s, d in self.edges(bare)}
        lowest = {z: self.perm0([n for n in nodes if zone[n] == z])[0] for z in zones}
        want = [[lowest[a], lowest[b]] for a in zones for b in zones if a != b and (a, b) not in covered]
        self.assertTrue(want, "the fleet must need a repair to test it")
        self.assertEqual(detail["repairs"], want)
        self.assertEqual(self.edges(detail["plan"]) - self.edges(bare), {tuple(e) for e in want})
        self.assertEqual(self.edges(bare) - self.edges(detail["plan"]), set())
        self.assertLessEqual({(a, b) for a in zones for b in zones if a != b},
                             {(zone[s], zone[d]) for s, d in self.edges(detail["plan"])})

    def test_sparse_30_odd_probers_never_probe_themselves(self):
        for probers in (1, 3):
            for size in range(1, 7):
                plan = sim.sparse_plan_30([f"n{i}" for i in range(1, size + 1)], probers, tries=0)
                with self.subTest(probers=probers, size=size):
                    self.assertFalse([n for n, peers in plan.items() if n in peers])

    def test_sparse_30_one_zone_needs_no_repair(self):
        nodes = [f"n{i}" for i in range(1, 21)]
        self.assertEqual(sim.sparse_plan_30(nodes, 4, zone={n: "" for n in nodes}), sim.sparse_plan_30(nodes, 4))

    def test_sparse_30_matches_the_golden(self):
        """hack/alert-sim/testdata/sparse-plan-30.json is what meshplan's Go test checks the controller
        against; regenerate it with plan_golden.py when the plan changes on purpose."""
        import plan_golden
        with open(plan_golden.GOLDEN) as fh:
            golden = json.load(fh)
        for case in golden["cases"]:
            with self.subTest(case=case["name"]):
                got = sim.sparse_plan_30_detail(case["nodes"], case["probersPerNode"], case["salts"],
                                                case["zones"])
                self.assertEqual(got["plan"], case["plan"])
                self.assertEqual((got["shape"], got["salt"], got["repairs"]),
                                 (case["shape"], case["salt"], case["repairs"]))
        self.assertEqual(plan_golden.build(), golden, "plan_golden.py and the golden file disagree: regenerate it")

    def test_presence_matches_the_golden(self):
        """The sim part of hack/alert-sim/testdata/presence-golden.json is what TestPresenceGolden
        replays through the controller's Presence; the simulator must still decide it as it is.
        Regenerate it with presence_golden.py when presence changes on purpose, in sim.py and in the
        controller together."""
        import presence_golden
        self.assertEqual(presence_golden.load()["sim"], presence_golden.sim_part(),
                         "the simulator's presence and the golden file disagree")

    def test_presence_golden_card_cases_through_the_simulator(self):
        """Every tick of the golden's card cases (TestPresenceGolden's own, cards/presence.md
        section 2) through the simulator's presence: the same word, plan, departed_since, maintenance
        and stored cordon as the controller exports."""
        import presence_golden
        doc = presence_golden.load()
        self.assertGreater(len(doc["cases"]), 30)
        for case in doc["cases"]:
            got = presence_golden.replay(case, doc["grace_s"], doc["default_bound_s"])
            for tk, w in zip(case["ticks"], got):
                want = {k: v for k, v in tk["want"].items() if v not in (None, "")}
                with self.subTest(case=case["id"], t=tk["t"]):
                    self.assertEqual(w, want)

    def test_presence_golden_rows_are_what_the_simulator_exports(self):
        """The golden's export is the series the simulated leader writes at a scrape."""
        import presence_golden
        case = next(c for c in presence_golden.CASES if c["name"] == "crash-under-egress-cut")
        sc = presence_golden.scenario(case)
        rec = presence_golden.Recorder(sc, case["subject"]).run()
        by_t = {tk["t"]: tk["want"] for tk in rec.ticks}
        checked = 0
        for t in range(0, 16 * 60, sc.cluster.scrape):
            want = by_t[max(x for x in by_t if x <= t)]
            series = {lab["state"]: value_at(sorted(p.items()), sc.t0 + t)
                      for lab, p in rec.select("kconmon_ng_node_agent", node="n3")}
            pods = {lab["state"]: value_at(sorted(p.items()), sc.t0 + t)
                    for lab, p in rec.select("kconmon_ng_node_agent_pod", node="n3")}
            self.assertEqual([s for s, v in series.items() if v == 1], [] if want["agent"] == "-" else [want["agent"]], t)
            self.assertEqual([s for s, v in pods.items() if v == 1], [want["pod"]], t)
            checked += 1
        self.assertGreater(checked, 60)

    def test_presence_golden_holds_the_controllers_words_where_f1_was_known(self):
        """The rows the pre-g2 golden pinned as known F1 are plain expectations now: a restart under an
        outage stays lost, a hung node whose pod was force-deleted is lost (node_silent) and still
        planned, and a departure past the bound is lost (departure_expired)."""
        import presence_golden
        cases = {c["id"]: c for c in presence_golden.load()["sim"]["cases"]}
        cut = cases["crash-under-egress-cut"]["ticks"]
        self.assertNotIn("departed", [tk["want"]["agent"] for tk in cut])
        self.assertIn("restart", [tk["want"]["reason"] for tk in cut if tk["want"]["agent"] == "lost"])
        for name in ("crashloop-no-register", "crashloop-then-notready"):
            self.assertNotIn("departed", [tk["want"]["agent"] for tk in cases[name]["ticks"] if tk["t"] > 60], name)
        silent = [tk for tk in cases["hang-pod-force-deleted"]["ticks"] if tk["want"]["reason"] == "node_silent"]
        self.assertTrue(silent and all(tk["want"]["agent"] == "lost" and tk["want"]["planned"] and tk["node"]["silent"]
                                       for tk in silent))
        expired = [tk for tk in cases["reboot-never-returns"]["ticks"] if tk["want"]["reason"] == "departure_expired"]
        self.assertTrue(expired and expired[0]["want"]["agent"] == "lost"
                        and expired[0]["t"] - expired[0]["facts"][expired[0]["pods"][0]["uid"]] == sim.DEPARTURE_BOUND)

    def test_sparse_30_golden_covers_every_branch(self):
        import plan_golden
        with open(plan_golden.GOLDEN) as fh:
            cases = json.load(fh)["cases"]
        shapes = {(c["shape"], c["salts"] == sim.SPARSE_SALTS) for c in cases}
        self.assertLessEqual({("full-mesh", True), ("salted", True), ("ring", True), ("fallback", False)}, shapes)
        for shape in ("salted", "ring", "fallback"):
            with self.subTest(repairs_on=shape):
                self.assertTrue(any(c["repairs"] for c in cases if c["shape"] == shape))
        for size in (5, 6, 7, 12, 20, 68, 125):
            for names in ("n", "realistic"):
                for zoned in (False, True):
                    with self.subTest(size=size, names=names, zoned=zoned):
                        self.assertTrue(any(len(c["nodes"]) == size and c["names"] == names
                                            and bool(c["zones"]) == zoned and c["probersPerNode"] == 4
                                            and c["salts"] == sim.SPARSE_SALTS for c in cases))
        for size in (7, 12, 20, 68, 125):
            for names in ("n", "realistic"):
                for zoned in (False, True):
                    with self.subTest(size=size, names=names, zoned=zoned, probers=sim.DEFAULT_PROBERS_PER_NODE):
                        self.assertTrue(any(len(c["nodes"]) == size and c["names"] == names
                                            and bool(c["zones"]) == zoned
                                            and c["probersPerNode"] == sim.DEFAULT_PROBERS_PER_NODE
                                            and c["salts"] == sim.SPARSE_SALTS for c in cases))


class StarvationCoverage(unittest.TestCase):
    @unittest.skipUnless(HAVE_TOOLS and shutil.which("helm"), "needs helm and promtool")
    def test_sustained_cpu_needs_samples_of_the_same_gauge(self):
        # The scheduler spike at 1m and another gauge at 4m keep the rolling
        # record high. Only the latter is inside the fast window at 6m.
        chart = os.path.join(HERE, "..", "..", "charts", "kconmon-ng")
        with tempfile.TemporaryDirectory() as tmp:
            rendered = gen.render_rules(chart, os.path.join(tmp, "render.yaml"), "1m", "30s")
            rules = [r for g in gen.RuleSet.load(rendered).doc["groups"] for r in g["rules"]]
            starving = next(r for r in rules if r.get("record") == "kconmon:agent_starving:bool")
            degraded = next(r["expr"] for r in rules if r.get("alert") == "NodeNetworkDegraded")
            probe = {"record": "test_degraded", "expr": degraded}
            with open(os.path.join(tmp, "rules.yaml"), "w") as f:
                yaml.safe_dump({"groups": [{"name": "cpu", "rules": [starving, probe]}]}, f)
            for gauge in ("pressure_some", "throttled"):
                for case, values, visible in [
                    ("sparse", "0 0 0 _ 0.9 stale _", True),
                    ("recovered", "0 0 0 0 0.9 0 0", True),
                    ("sustained", "0 0 0 0.9 0.9 0.9 0.9", False),
                ]:
                    with self.subTest(gauge=gauge, case=case):
                        series = [{"series": 'kconmon:node_degraded:ratio{node="n%d"}' % n,
                                   "values": "0.1x6" if n == 5 else "0x6"} for n in range(1, 6)]
                        series += [
                            {"series": 'kconmon_ng_agent_sched_latency_p99_seconds{source_node="n5"}',
                             "values": "0 0.2 0 0 0 0 0"},
                            {"series": 'kconmon_ng_agent_cpu_%s_ratio{source_node="n5"}' % gauge, "values": values},
                        ]
                        expected = [{"labels": 'test_degraded{node="n5"}', "value": 0.1}] if visible else []
                        check = {"expr": "test_degraded", "eval_time": "6m", "exp_samples": expected}
                        test = {"interval": "1m", "input_series": series, "promql_expr_test": [check]}
                        path = os.path.join(tmp, "cpu.test.yaml")
                        with open(path, "w") as f:
                            yaml.safe_dump({"rule_files": ["rules.yaml"], "evaluation_interval": "30s",
                                            "tests": [test]}, f)
                        rc, output = gen.run_tool("prometheus", path)
                        self.assertEqual(rc, 0, output)


class Engines(unittest.TestCase):
    series = {"x": {0: 1, 15: 2, 30: 3, 45: 4, 60: 5, 75: sim.STALE}}

    def test_prometheus_view_is_identity(self):
        self.assertEqual(sim.engine_view(self.series, "prometheus", dedup=60, eval_delay=30), self.series)

    def test_vm_dedup_keeps_the_last_sample_per_interval(self):
        v = sim.engine_view(self.series, "vmalert", dedup=60, eval_delay=0)
        self.assertEqual(v["x"], {0: 1, 60: 5, 75: sim.STALE})

    def test_vm_eval_delay_shifts_samples_later(self):
        v = sim.engine_view(self.series, "vmalert", dedup=0, eval_delay=30)
        self.assertEqual(v["x"][30], 1)
        self.assertEqual(v["x"][105], sim.STALE)


def expand(values):
    """Inverse of gen.encode for the subset promtool documents: a+bxN, axN, _xN, _, stale."""
    out = []
    for tok in values.split():
        if tok == "_":
            out.append(None)
        elif tok == "stale":
            out.append(sim.STALE)
        elif tok.startswith("_x"):
            out += [None] * int(tok[2:])
        elif "x" in tok:
            head, n = tok.rsplit("x", 1)
            n = int(n)
            for sep in ("+", "-"):
                idx = head.rfind(sep)
                if idx > 0:
                    a, b = float(head[:idx]), float(head[idx + 1:]) * (1 if sep == "+" else -1)
                    break
            else:
                a, b = float(head), 0.0
            out += [a + i * b for i in range(n + 1)]
        else:
            out.append(float(tok))
    return out


class Gen(unittest.TestCase):
    def test_encode_compresses_and_round_trips(self):
        vals = [None, None, None, 0, 3, 6, 9, 9, 9, sim.STALE, None, 0.25, 0.5, 1, 1, 1, 1]
        enc = gen.encode(vals)
        self.assertLess(len(enc.split()), len(vals))
        self.assertEqual(expand(enc), [v if v in (None, sim.STALE) else float(v) for v in vals])

    def test_tolerance_of_one_evaluation(self):
        e = gen.Expect("A", {"x": "1"}, 300, 600)
        plan = dict(((t, a), exp) for t, a, exp in gen.plan_assertions([e], ["A"], 30, 0, 900))
        self.assertEqual(plan[(240, "A")], [])
        self.assertNotIn((270, "A"), plan)
        self.assertNotIn((300, "A"), plan)
        self.assertEqual(plan[(330, "A")], [e])
        self.assertEqual(plan[(570, "A")], [e])
        self.assertNotIn((600, "A"), plan)
        self.assertNotIn((630, "A"), plan)
        self.assertEqual(plan[(660, "A")], [])

    def test_open_window_and_other_alerts(self):
        e = gen.Expect("A", {}, 300, None)
        plan = dict(((t, a), exp) for t, a, exp in gen.plan_assertions([e], ["A", "B"], 30, 0, 900))
        self.assertEqual(plan[(900, "A")], [e])
        self.assertEqual(plan[(300, "B")], [])

    def test_range_windows_widen_the_tolerance(self):
        """from: [2m, 4m] lets the onset land anywhere in 2m..4m (plus one evaluation each side)."""
        sc = sim.Scenario.from_dict({
            "name": "t", "model": "3.0", "cluster": {"nodes": 3, "warmup": "10m"},
            "expect": [{"alert": "A", "labels": {}, "from": ["2m", "4m"], "to": ["10m", "12m"]}]})
        e, = gen.expectations(sc, gen.RuleSet({"groups": []}), "prometheus")
        plan = dict(((t - sc.t0, a), exp) for t, a, exp in gen.plan_assertions([e], ["A"], 30, sc.t0, sc.t0 + 900))
        self.assertEqual(plan[(60, "A")], [])
        for t in (90, 120, 240):
            self.assertNotIn((t, "A"), plan)
        self.assertEqual(plan[(270, "A")], [e])
        self.assertEqual(plan[(570, "A")], [e])
        for t in (600, 720, 750):
            self.assertNotIn((t, "A"), plan)
        self.assertEqual(plan[(780, "A")], [])

    def test_label_lists_expand_without_self_pairs_and_zones_fill_in(self):
        sc = sim.Scenario.from_dict({
            "name": "t", "model": "2.5.2", "cluster": {"nodes": 4, "zones": 2},
            "expect": [{"alert": "PairWentSilent", "from": "1m", "to": "2m",
                        "labels": {"source_node": ["n1", "n2"], "destination_node": ["n1", "n3"],
                                   "source_zone": "auto"}}],
        })
        got = gen.expectations(sc, gen.RuleSet({"groups": []}), "prometheus")
        pairs = sorted((e.labels["source_node"], e.labels["destination_node"], e.labels["source_zone"]) for e in got)
        self.assertEqual(pairs, [("n1", "n3", "z1"), ("n2", "n1", "z1"), ("n2", "n3", "z1")])

    def test_pair_alerts_fold_onto_one_series_per_unordered_pair(self):
        """Card pair-identity: model 3.0 sorts the pair (zones with it) and merges the two directions into
        one episode, the earlier start and the later end; two entries of one direction stay two."""
        sc = sim.Scenario.from_dict({
            "name": "t", "model": "3.0", "cluster": {"nodes": 7, "zones": 2, "warmup": "10m"},
            "expect": [
                {"alert": "PairNetworkDown", "from": ["3m", "5m"], "to": ["10m", "12m"],
                 "labels": {"source_node": "n6", "destination_node": "n3", "source_zone": "auto",
                            "destination_zone": "auto"}},
                {"alert": "PairNetworkDown", "from": ["4m", "6m"], "to": ["9m", "13m"],
                 "labels": {"source_node": "n3", "destination_node": "n6", "source_zone": "auto",
                            "destination_zone": "auto"}},
                {"alert": "PairNetworkDown", "from": "20m", "to": "end",
                 "labels": {"source_node": "n3", "destination_node": "n6"}},
                {"alert": "ZonePathMTUBlackHole", "from": "1m", "to": "end",
                 "labels": {"source_zone": "z2", "destination_zone": "z1"}},
                {"alert": "ZonePathMTUBlackHole", "from": "1m", "to": "end",
                 "labels": {"source_zone": "z1", "destination_zone": "z2"}},
                {"alert": "NodesUnreachable", "from": "1m", "labels": {"source_node": "n6", "destination_node": "n3"}}]})
        got = gen.expectations(sc, gen.RuleSet({"groups": []}), "prometheus")
        rel = lambda e: (e.alert, e.labels, *(None if x is None else x - sc.t0 for x in (e.frm, e.frm_hi, e.to, e.to_hi)))  # noqa: E731
        z = sc.cluster.zone
        self.assertEqual(sorted(map(rel, got), key=lambda r: (r[0], r[2])), [
            ("NodesUnreachable", {"source_node": "n6", "destination_node": "n3"}, 60, 60, None, None),
            ("PairNetworkDown", {"source_node": "n3", "destination_node": "n6", "source_zone": z["n3"],
                                 "destination_zone": z["n6"]}, 180, 300, 600, 780),
            ("PairNetworkDown", {"source_node": "n3", "destination_node": "n6"}, 1200, 1200, None, None),
            ("ZonePathMTUBlackHole", {"source_zone": "z1", "destination_zone": "z2"}, 60, 60, None, None)])
        self.assertNotEqual(z["n3"], z["n6"])
        # An agent without pair_order keeps its direction, as the rules do (I10).
        sc.cluster.no_pair_order = {"n6": 0}
        got = gen.expectations(sc, gen.RuleSet({"groups": []}), "prometheus")
        self.assertIn(("n6", "n3"), {(e.labels["source_node"], e.labels["destination_node"])
                                     for e in got if e.alert == "PairNetworkDown"})

    def test_direction_ranges(self):
        sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "cluster": {"nodes": 3}, "expect": [
            {"alert": "PairNetworkDown", "from": "3m", "labels": {"source_node": "n1", "destination_node": "n2"},
             "direction": ["n1 → n2", ["6m", "8m"], "n1 ↔ n2"]}]})
        e, = gen.expectations(sc, gen.RuleSet({"groups": []}), "prometheus")
        at = lambda m: gen._directions_at(e.direction, sc.t0 + m * 60, 30)  # noqa: E731
        self.assertEqual(at(5), ["n1 → n2"])
        self.assertEqual(at(7), ["n1 → n2", "n1 ↔ n2"])
        self.assertEqual(at(9), ["n1 ↔ n2"])
        with self.assertRaises(sim.SpecError):
            gen.expectations(sim.Scenario.from_dict({"name": "t", "model": "3.0", "cluster": {"nodes": 3}, "expect": [
                {"alert": "NodeLost", "from": "3m", "labels": {"node": "n1"}, "direction": "n1"}]}),
                gen.RuleSet({"groups": []}), "prometheus")

    def test_record_expectations_expand_and_default(self):
        sc = sim.Scenario.from_dict({
            "name": "t", "model": "3.0", "cluster": {"nodes": 3, "zones": 2, "warmup": "10m"},
            "expect_records": [
                {"record": "r:x:bool", "labels": {"source_node": "all", "destination_node": "n3"}, "value": 1,
                 "from": "1m", "to": "2m"},
                {"record": "r:x:ratio", "labels": {"node": "n1"}, "value": [0.1, 0.2]},
                {"record": "r:x:bool", "labels": {"node": "n2"}, "max_over": ["0s", "3m"], "value": 1}]})
        self.assertFalse(sc.alerts_asserted)
        got = gen.record_expectations(sc, "prometheus")
        pairs = [(e.labels, e.value, e.other) for e in got if e.record == "r:x:bool" and not e.max_over]
        self.assertEqual(pairs, [
            ({"source_node": "n1", "destination_node": "n3", "source_zone": "z1", "destination_zone": "z2"}, 1.0, 0.0),
            ({"source_node": "n2", "destination_node": "n3", "source_zone": "z1", "destination_zone": "z2"}, 1.0, 0.0)])
        ratio, = [e for e in got if e.record == "r:x:ratio"]
        self.assertEqual((ratio.value, ratio.other, ratio.to), ((0.1, 0.2), "any", None))
        peak, = [e for e in got if e.max_over]
        self.assertEqual((peak.frm, peak.to), (sc.t0, sc.t0 + 180))

    def test_record_entries_are_checked(self):
        cl = {"nodes": 3, "warmup": "10m"}
        for bad in ({"record": "r", "labels": {}, "value": 1, "max_over": ["0s", "1m"], "from": "0s"},
                    {"record": "r", "labels": {}, "value": "high"},
                    {"record": "r", "labels": {}, "value": [2, 1]},
                    {"record": "r", "labels": {}, "value": 1, "frm": "1m"}):
            with self.subTest(entry=bad), self.assertRaises(sim.SpecError):
                gen.record_expectations(sim.Scenario.from_dict(
                    {"name": "t", "model": "3.0", "cluster": cl, "expect_records": [bad]}), "prometheus")
        sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "cluster": cl, "expect_records": [
            {"record": "r:bool", "labels": {"node": "n1"}, "value": 1, "from": "1m", "to": "2m"},
            {"record": "r:bool", "labels": {"node": "n1"}, "value": 1, "from": "4m", "to": "5m", "else": "any"}]})
        with self.assertRaises(sim.SpecError):
            gen.plan_record_assertions(gen.record_expectations(sc, "prometheus"), 30, sc.t0, sc.t0 + 600)

    def test_record_plan_tolerance_and_completeness(self):
        e1 = gen.RecExpect("r:bool", {"x": "1"}, 1.0, 0.0, 300, 300, 600, 600)
        e2 = gen.RecExpect("r:bool", {"x": "2"}, 0.0, 0.0, -sim.FOREVER, -sim.FOREVER, None, None)
        plan = {(t, lab["x"] if lab else None): v for t, rec, lab, v in gen.plan_record_assertions([e1, e2], 30, 0, 900)}
        self.assertEqual(plan[(240, "1")], 0.0)
        for t in (270, 300, 600, 630):
            self.assertNotIn((t, "1"), plan)
            self.assertNotIn((t, None), plan)
        self.assertEqual((plan[(330, "1")], plan[(570, "1")], plan[(660, "1")]), (1.0, 1.0, 0.0))
        self.assertEqual(plan[(330, None)], [{"x": "1"}])
        self.assertEqual(plan[(240, None)], [])
        self.assertEqual({v for (t, x), v in plan.items() if x == "2"}, {0.0})

    def test_record_tests_are_promtool_expression_tests(self):
        import yaml
        lines = gen.record_tests([(60, "r:bool", {"x": "1"}, 1.0), (60, "r:ratio", {"x": "1"}, (0.1, 0.2)),
                                  (60, "r:bool", {"x": "2"}, "absent"), (60, "r:bool", None, [{"x": "1"}]),
                                  (90, 'max_over_time(r:bool{x="1"}[1m:30s]) * 1', {"x": "1"}, 1.0)])
        cases = yaml.safe_load("\n".join(lines).replace("      - expr", "- expr").replace("\n        ", "\n  "))
        got = [(c["expr"], c["eval_time"], [(s["labels"], s["value"]) for s in c["exp_samples"]]) for c in cases]
        self.assertEqual(got, [
            ('r:bool{x="1"}', "60s", [('r:bool{x="1"}', 1)]),
            ('count(r:ratio{x="1"})', "60s", [("{}", 1)]),
            ('(r:ratio{x="1"}) < 0.1 or (r:ratio{x="1"}) > 0.2 or (r:ratio{x="1"}) != (r:ratio{x="1"})', "60s", []),
            ('r:bool{x="2"}', "60s", []),
            ("r:bool == 1", "60s", [('r:bool{x="1"}', 1)]),
            ('max_over_time(r:bool{x="1"}[1m:30s]) * 1', "90s", [('{x="1"}', 1)])])

    def test_expression_failures_parse_in_both_tools(self):
        prom = ('  FAILED:\n    expr: "r:bool{x=\\"1\\"}", time: 2m30s,\n'
                '        exp: {__name__="r:bool", x="1"} 1E+00\n        got: {__name__="r:bool", x="1"} 0E+00\n')
        vm = ('[\n    expr: "r:bool{x=\\"1\\"}", time: 2m30s,\n        exp: {__name__="r:bool", x="1"} 1E+00\n'
              '        got: {__name__="r:bool", x="1"} 0E+00]2026/10/26 unittest failed\n')
        for out in (prom, vm):
            self.assertEqual(gen.parse_expr_failures(out), [{"expr": 'r:bool{x="1"}', "t": 150,
                                                             "exp": '{__name__="r:bool", x="1"} 1E+00',
                                                             "got": '{__name__="r:bool", x="1"} 0E+00'}])

    def test_long_render_names_use_the_original_cache_key(self):
        prefix = "prometheusRule." + "a" * 250
        settings = ("15s", "30s", (prefix + "=X-Y",))
        other = ("15s", "30s", (prefix + "=x.y",))
        with patch.object(gen, "render_rules", side_effect=lambda chart, path, *args: path) as render:
            cache = {}
            path = gen.render_for("chart", "out", settings, cache)
            self.assertLessEqual(len(os.fsencode(os.path.basename(path))), 255)
            self.assertEqual(path, gen.render_for("chart", "out", settings, cache))
            render.assert_called_once()
            self.assertEqual(path, gen.render_for("chart", "out", settings, {}))
            self.assertNotEqual(path, gen.render_for("chart", "out", other, cache))
            console = (("Alert", "check", "2m"),)
            self.assertNotEqual(path, gen.render_for("chart", "out", settings, cache, console))
            self.assertEqual(os.path.basename(gen.render_for("chart", "out", ("15s", "30s", ()), cache)),
                             "prometheusrule-r15s-e30s.yaml")

    def test_render_settings_follow_the_scenario(self):
        sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "expect_silent": True, "cluster": {
            "nodes": 3, "scrape": "15s", "dedup": "1m", "warmup": "10m", "checkers": {"icmp": False}}})
        self.assertEqual(gen.render_settings(sc), ("1m", "30s", ("config.checkers.icmp.enabled=false",)))
        sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "expect_silent": True,
                                     "cluster": {"nodes": 3, "warmup": "10m", "detail": "counters-only"}})
        self.assertEqual(gen.render_settings(sc), ("15s", "30s", ("agent.metrics.detail=counters-only",)))
        sc = sim.Scenario.from_dict({"name": "t", "model": "3.0", "expect_silent": True,
                                     "cluster": {"nodes": 3, "warmup": "10m", "hostNetwork": True}})
        self.assertEqual(gen.render_settings(sc), ("15s", "30s", ("agent.hostNetwork=true",)))

    def test_scenario_values_reach_the_render(self):
        d = {"name": "t", "model": "3.0", "expect_silent": True, "cluster": {"nodes": 3, "warmup": "10m"},
             "values": {"prometheusRule.nodeNetworkDown.forWhenFlapping": "20m",
                        "prometheusRule.nodesUnreachable.enabled": False},
             "profiles": {"other": {"values": {"prometheusRule.zonePartition.threshold": 0.6}}}}
        sc = sim.Scenario.from_dict(d)
        self.assertEqual(gen.render_settings(sc)[2], ("prometheusRule.nodeNetworkDown.forWhenFlapping=20m",
                                                      "prometheusRule.nodesUnreachable.enabled=false"))
        self.assertEqual(gen.render_settings(sim.Scenario.from_dict(d, profile="other"))[2],
                         ("prometheusRule.zonePartition.threshold=0.6",))
        with self.assertRaises(sim.SpecError):
            sim.Scenario.from_dict({**d, "values": {"prometheusRule.x": [1, 2]}})
        with self.assertRaises(sim.SpecError):
            sim.Scenario.from_dict({**d, "values": ["prometheusRule.x=1"]})

    def test_disabled_rules_stay_disabled_in_the_render(self):
        sets = gen.render_sets({"prometheusRule": {"udpLossHigh": {"enabled": True},
                                                   "nodesUnreachable": {"enabled": True}}},
                               "15s", None, ("prometheusRule.nodesUnreachable.enabled=false",))
        self.assertIn("prometheusRule.udpLossHigh.enabled=true", sets)
        self.assertNotIn("prometheusRule.nodesUnreachable.enabled=true", sets)
        self.assertEqual(sets[-1], "prometheusRule.nodesUnreachable.enabled=false")

    def test_record_tests_read_through_dedup(self):
        plan = [(60, "t:x:bool", {"node": "n1"}, 1.0), (60, "t:x:bool", None, [{"node": "n1"}])]
        plain = "\n".join(gen.record_tests(plan))
        self.assertIn('expr: "t:x:bool{node=\\"n1\\"}"', plain)
        deduped = "\n".join(gen.record_tests(plan, "1m"))
        self.assertIn('expr: "last_over_time(t:x:bool{node=\\"n1\\"}[1m])"', deduped)
        self.assertIn('expr: "last_over_time(t:x:bool[1m]) == 1"', deduped)
        self.assertIn('labels: "t:x:bool{node=\\"n1\\"}"', deduped)

    def test_rejected_vmalert_input_is_detected(self):
        out = ('warn unittest.go:86 remoteAddr: "127.0.0.1:1"; requestURI: /api/v1/write; cannot read '
               'prometheus remote_write data from client in 0 seconds: cannot decompress snappy-encoded '
               'request with length 5733479: too big data size 35062367 exceeding 33554432 bytes')
        self.assertIn("too big data size 35062367", gen.input_lost(out))
        self.assertEqual(gen.input_lost("SUCCESS\n"), "")

    def test_series_no_rule_names_are_left_out(self):
        sc = scenario(duration="5m", warmup="5m")
        w = sim.simulate(sc)
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            only_up = gen.RuleSet({"groups": [{"name": "g", "rules": [{"alert": "A", "expr": "up == 0"}]}]})
            path, _ = gen.write_test(sc, w, only_up, "prometheus", tmp)
            text = read(path)
            self.assertIn('"up{', text)
            self.assertNotIn("kconmon_ng_tcp_results_total", text)
            by_regex = gen.RuleSet({"groups": [{"name": "g", "rules": [
                {"alert": "A", "expr": '{__name__=~"kconmon_ng_tcp.*"} < 0'}]}]})
            path, _ = gen.write_test(sc, w, by_regex, "prometheus", tmp)
            self.assertIn("kconmon_ng_tcp_results_total", read(path))
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_compact_folds_zoned_pairs(self):
        c = sim.Cluster({"nodes": 4, "zones": 2}, "2.5.2")
        labs = [{"source_node": s, "destination_node": "n3", "source_zone": c.zone[s], "destination_zone": "z2"}
                for s in ("n1", "n2", "n4")]
        got = gen._compact(labs, c)
        self.assertEqual(got, [{"destination_node": "n3", "destination_zone": "auto",
                                "source_node": ["n1", "n2", "n4"], "source_zone": "auto"}])

    def test_window_end_is_open_only_when_still_firing_at_the_end(self):
        self.assertEqual(gen.window_to(4470, 4500), "1h14m30s")
        self.assertEqual(gen.window_to(4500, 4500), "end")

    def test_rule_metric_names_are_extracted(self):
        rs = gen.RuleSet({"groups": [{"name": "g", "rules": [
            {"record": "kconmon:pair_down:bool", "expr": "max by (node) (rate(a_total{x=\"y z\"}[5m]))"},
            {"alert": "A", "expr": (
                'count by (destination_node, zone) (max_over_time(kconmon:pair_down:bool[1m:30s]) > 0.5) '
                'and on (node) group_left (zone) b_gauge offset 5m unless ignoring (pod) '
                'absent(c_info{job=~"x|y"}) or label_replace(d_seconds_bucket, "proto", "tcp", "", "") '
                '== bool 1e3 and sum without (instance) (ALERTS{alertstate="firing"}) > 2.5 '
                'and b_gauge < Inf and b_gauge != NaN and SUM(c_info) > -INF')}]}]})
        self.assertEqual(rs.metric_reads(), {"a_total", "b_gauge", "c_info", "d_seconds_bucket"})

    def test_model_family_lists_match_what_the_model_emits(self):
        for model in sim.MODELS:
            with self.subTest(model=model):
                # The reboot's Deregister is what node_agent_departed_since_seconds needs to exist.
                sc = scenario([{"at": 0, "event": "pmtu_hole", "node": "n2", "for": "3m"},
                               {"at": 0, "event": "tcp_block", "src": "n1", "dst": "n3", "for": "1m"},
                               {"at": 0, "event": "external_agent_unscraped", "agent": "e1", "for": "1m"},
                               {"at": 0, "event": "reboot", "node": "n4", "for": "2m"}],
                              model=model, warmup="5m", duration="5m", external_targets=["gw"], external_agents=["e1"])
                w = sim.simulate(sc)
                emitted = {sim.parse_key(k)[0] for k in w.series}
                self.assertEqual(emitted, sim.families(model))

    def test_a_rule_reading_an_unmodelled_family_is_an_error(self):
        rs = gen.RuleSet({"groups": [{"name": "g", "rules": [
            {"alert": "A", "expr": "kconmon_ng_icmp_packet_loss_ratio > 0.5"},
            {"alert": "B", "expr": "kconmon_ng_node_agent{state=\"lost\"} == 1"}]}]})
        self.assertEqual(gen.unmodelled(rs, "3.0", allow=set()), ["kconmon_ng_icmp_packet_loss_ratio"])
        self.assertEqual(gen.unmodelled(rs, "2.5.2", allow=set()),
                         ["kconmon_ng_icmp_packet_loss_ratio", "kconmon_ng_node_agent"])
        self.assertEqual(gen.unmodelled(rs, "3.0", allow={"kconmon_ng_icmp_packet_loss_ratio"}), [])
        res = gen.run_scenario(scenario(warmup="5m", duration="5m", model="3.0"), rs, ["prometheus"],
                               tempfile.mkdtemp(prefix="alert-sim-test-"))
        self.assertEqual(res["prometheus"].status, "ERROR")
        self.assertIn("kconmon_ng_icmp_packet_loss_ratio", res["prometheus"].note)

    def test_console_rules_may_read_a_chart_record_the_render_does_not_write(self):
        """The console template's switch: without the chart's rule its record is absent by design. Only
        a kconmon: record read by the console group alone is excused, never a family."""
        rs = gen.RuleSet({"groups": [
            {"name": "kconmon-alerts", "rules": [{"alert": "A", "expr": "kconmon:other:bool == 1"}]},
            {"name": gen.CONSOLE_GROUP, "rules": [
                {"alert": "C", "expr": "kconmon:agent_missing:bool == 1 or kconmon:other:bool == 1 "
                                       "or kconmon_ng_icmp_packet_loss_ratio > 0.5"}]}]})
        self.assertEqual(gen.unmodelled(rs, "3.0", allow=set()),
                         ["kconmon:other:bool", "kconmon_ng_icmp_packet_loss_ratio"])

    def test_console_key_adds_the_console_group_to_the_render(self):
        d = {"name": "t", "model": "3.0", "expect_silent": True, "cluster": {"nodes": 3, "warmup": "10m"},
             "console": {"ConsoleAgentMissing": {"template": "agent-missing", "for": "1m"}},
             "profiles": {"now": {"console": {"Now": {"template": "agent-missing"}}}}}
        sc = sim.Scenario.from_dict(d)
        self.assertEqual(sc.console, [("ConsoleAgentMissing", "agent-missing", "1m")])
        self.assertEqual(sim.Scenario.from_dict(d, profile="now").console, [("Now", "agent-missing", "0s")])
        for bad in ({"ConsoleAgentMissing": {"template": "agent-missing", "labels": {}}},
                    {"ConsoleAgentMissing": {"for": "1m"}}, {"Bad name": {"template": "agent-missing"}},
                    ["agent-missing"]):
            with self.assertRaises(sim.SpecError):
                sim.Scenario.from_dict({**d, "console": bad})
        text = ("apiVersion: monitoring.coreos.com/v1\nkind: PrometheusRule\nspec:\n  groups:\n"
                "    - name: kconmon-alerts\n      interval: 30s\n      rules: []\n")
        doc = yaml.safe_load(gen.with_console_group(text, sc.console))
        g = doc["spec"]["groups"][-1]
        self.assertEqual((g["name"], g["interval"], g["rules"][0]["alert"], g["rules"][0]["for"]),
                         (gen.CONSOLE_GROUP, "30s", "ConsoleAgentMissing", "1m"))
        self.assertEqual(g["rules"][0]["expr"], read(os.path.join(gen.CONSOLE_TEMPLATES, "agent-missing.promql")).strip())
        with self.assertRaises(sim.SpecError):
            gen.with_console_group(text, [("C", "no-such-template", "0s")])

    def test_readme_allow_list_parses(self):
        self.assertIsInstance(gen.not_modelled_allow_list(), set)

    def test_generated_files_carry_the_input_sentinel(self):
        sc = scenario(warmup="5m", duration="5m")
        w = sim.simulate(sc)
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            rs = gen.RuleSet({"groups": [{"name": "g", "rules": [{"alert": "A", "expr": "up == 0"}]}]})
            for engine, key in (("prometheus", "promql_expr_test"), ("vmalert", "metricsql_expr_test")):
                text = read(gen.write_test(sc, w, rs, engine, tmp)[0])
                self.assertIn(f'"{gen.SENTINEL}{{', text)
                self.assertIn(f"    {key}:", text)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_vmalert_external_labels_reach_the_tool_and_its_expected_alerts(self):
        base = {"name": "t", "model": "3.0", "cluster": {"nodes": 3, "warmup": "5m", "duration": "5m"},
                "expect": [{"alert": "A", "labels": {"x": "1"}, "from": "1m", "to": "2m"}]}
        self.assertEqual(sim.Scenario.from_dict(base).vm_external_labels, {})
        for bad in ({"cluster": 1}, ["cluster=x"]):
            with self.subTest(bad=bad), self.assertRaises(sim.SpecError):
                sim.Scenario.from_dict({**base, "vmalert": {"externalLabels": bad}})
        with self.assertRaises(sim.SpecError):
            sim.Scenario.from_dict({**base, "expect_records": [{"record": "r"}],
                                    "vmalert": {"externalLabels": {"cluster": "x"}}})
        sc = sim.Scenario.from_dict({**base, "vmalert": {"externalLabels": {"cluster": "x"}}})
        w = sim.simulate(sc)
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            rs = gen.RuleSet({"groups": [{"name": "g", "rules": [{"alert": "A", "expr": "up == 0"}]}]})
            self.assertIn('{"cluster": "x", "x": "1"}', read(gen.write_test(sc, w, rs, "vmalert", tmp)[0]))
            self.assertNotIn('"cluster"', read(gen.write_test(sc, w, rs, "prometheus", tmp)[0]))
            fake = os.path.join(tmp, "vmalert-tool")
            with open(fake, "w") as fh:
                fh.write('#!/bin/sh\necho "$@"\n')
            os.chmod(fake, 0o755)
            old = os.environ.get("VMALERT_TOOL")
            os.environ["VMALERT_TOOL"] = fake
            try:
                _, out = gen.run_tool("vmalert", "f.yaml", external_labels=sc.vm_external_labels)
            finally:
                if old is None:
                    del os.environ["VMALERT_TOOL"]
                else:
                    os.environ["VMALERT_TOOL"] = old
            self.assertIn("--external.label=cluster=x", out)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_phase_shift_moves_the_selectors_inside_subqueries(self):
        cases = {
            "max_over_time(a:b[1m:30s])": "max_over_time((a:b offset 20s)[1m:30s])",
            'min_over_time(x{k="v"}[2m:30s] offset 1m)': 'min_over_time((x{k="v"} offset 20s)[2m:30s] offset 1m)',
            "max_over_time((rate(x[1m]) > 0 and on (node) y offset 1m)[2m:30s])":
                "max_over_time((rate(x[1m] offset 20s) > 0 and on (node) y offset 1m20s)[2m:30s])",
            "sum by (z) (max_over_time((a * on (n) group_left (z) b)[1m:30s])) + c":
                "sum by (z) (max_over_time((a offset 20s * on (n) group_left (z) b offset 20s)[1m:30s])) + c",
            'max by (node) (last_over_time(x{s="lost"}[1m])) == bool 1': 'max by (node) (last_over_time(x{s="lost"}[1m])) == bool 1',
            'label_replace(max_over_time(x[1m:30s]), "node", "$1", "d", "(.*)")':
                'label_replace(max_over_time((x offset 20s)[1m:30s]), "node", "$1", "d", "(.*)")',
        }
        for expr, want in cases.items():
            self.assertEqual(gen.phase_shift(expr, 20), want)
            self.assertEqual(gen.phase_shift(expr, 0), expr)
        # Records of a group that evaluates later: one step more on a range outside a subquery only.
        self.assertEqual(gen.phase_shift("max_over_time(v:r[1m]) or max_over_time(v:r[1m:30s]) or w[1m]", 0, {"v:r"}),
                         "max_over_time(v:r[1m30s]) or max_over_time(v:r[1m:30s]) or w[1m]")

    @unittest.skipUnless(HAVE_TOOLS, "promtool not on PATH")
    def test_a_group_past_the_start_of_its_interval_reads_its_records_late(self):
        """Prometheus aligns subquery points to the epoch: a group evaluating at a phase past the start
        of its interval sees its own record through a subquery one evaluation late, through a range
        selector at once."""
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            rules = {"groups": [{"name": "g", "rules": [
                {"record": "r:x", "expr": "max(x)"},
                {"record": "r:sub", "expr": "last_over_time(r:x[1m:30s])"},
                {"record": "r:range", "expr": "last_over_time(r:x[1m])"}]}]}
            got = {}
            for phase in (0, 20):
                rp = os.path.join(tmp, f"r{phase}.yaml")
                gen.RuleSet(rules).write(rp, {}, False, phase=phase)
                test = {"rule_files": [rp], "evaluation_interval": "30s", "tests": [{
                    "interval": "15s", "input_series": [{"series": "x", "values": "0x3 1x8"}],
                    "promql_expr_test": [{"expr": f"{r} == 1", "eval_time": f"{t}s",
                                          "exp_samples": [{"labels": r, "value": 1}]}
                                         for r in ("r:sub", "r:range") for t in (60, 90)]}]}
                tp = os.path.join(tmp, f"t{phase}.yaml")
                with open(tp, "w") as f:
                    yaml.safe_dump(test, f)
                _, out = gen.run_tool("prometheus", tp)
                got[phase] = sorted((r["expr"].split(" ")[0], r["t"]) for r in gen.parse_expr_failures(out))
            self.assertEqual(got, {0: [], 20: [("r:sub", 60)]})
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_stand_constants_are_the_defaults(self):
        c = sim.Cluster({}, "3.0")
        self.assertEqual((c.node_grace, c.evict_grace, c.eval_phase),
                         (50, 0, {"kconmon-alerts": 21, "kconmon-records": 21, "kconmon-verdicts": 8}))
        # vmalert: kconmon-records after kconmon-alerts, and kconmon-slow still last.
        self.assertEqual(c.vmalert_phase, {"kconmon-records": 1, "kconmon-slow": 2})
        old = sim.Cluster({"node_grace": "40s", "evict_grace": "30s", "eval_phase": 0, "vmalert_phase": 0}, "3.0")
        self.assertEqual((old.node_grace, old.evict_grace, old.eval_phase, old.vmalert_phase),
                         (40, 30, {"default": 0}, {"default": 0}))
        self.assertEqual(sim.Cluster({"eval": "15s"}, "3.0").eval_phase,
                         {"kconmon-alerts": 6, "kconmon-records": 6, "kconmon-verdicts": 8})
        # A phase written for the alert path before the split puts kconmon-records with the alerts:
        # Prometheus at their phase (the file order runs the records first), vmalert just after them.
        c = sim.Cluster({"eval_phase": {"kconmon-alerts": "8s", "kconmon-verdicts": "21s"},
                         "vmalert_phase": {"kconmon-alerts": "8s", "kconmon-verdicts": "21s"}}, "3.0")
        self.assertEqual((c.eval_phase["kconmon-records"], c.vmalert_phase["kconmon-records"]), (8, 8.5))
        named = sim.Cluster({"eval_phase": {"kconmon-alerts": "8s", "kconmon-records": "25s"}}, "3.0")
        self.assertEqual(named.eval_phase["kconmon-records"], 25)
        with self.assertRaises(sim.SpecError):
            sim.Cluster({"eval_phase": "40s"}, "3.0")

    def test_hole_bridge_reads_a_holed_record_over_the_lookback(self):
        m = gen.rule_hole_marker("v") + ">0"
        cases = {
            "r:a > 0": f"(r:a or(last_over_time(r:a[5m])and on()({m}))) > 0",
            'max_over_time(r:a{n="x"}[2m:30s])':
                f'max_over_time((r:a{{n="x"}} or(last_over_time(r:a{{n="x"}}[5m])and on()({m})))[2m:30s])',
            "max_over_time(r:a[2m]) or r:b offset 20s":
                f"max_over_time(r:a[2m]) or (r:b offset 20s or(last_over_time(r:b[5m] offset 20s)and on()({m})))",
            "sum by (r:a) (x)": "sum by (r:a) (x)",
        }
        for expr, want in cases.items():
            self.assertEqual(gen.hole_bridge(expr, {"r:a": "v", "r:b": "v"}), want)

    def test_a_rule_hole_writes_no_records_and_freezes_the_alerts(self):
        rs = gen.RuleSet({"groups": [
            {"name": "v", "rules": [{"record": "r:a", "expr": "max(x)"}]},
            {"name": "a", "rules": [{"alert": "A", "expr": "r:a > 0", "for": "1m"}]}]})
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            p = os.path.join(tmp, "r.yaml")
            rs.write(p, {}, False, holes={"v"})
            doc = yaml.safe_load(read(p))
            rec, alert = doc["groups"][0]["rules"][0]["expr"], doc["groups"][1]["rules"][0]["expr"]
            self.assertIn(f'unless on () ({gen.rule_hole_marker("v")} > 0)', rec)
            self.assertIn("last_over_time(r:a[5m])", alert)
            self.assertNotIn("ALERTS_FOR_STATE", alert)
            rs.write(p, {}, False, holes={"a"})
            alert = yaml.safe_load(read(p))["groups"][1]["rules"][0]["expr"]
            self.assertIn('ALERTS_FOR_STATE{alertname="A"}', alert)
            self.assertIn(f'{gen.rule_hole_marker("a")} == 1', alert)
            rs.write(p, {}, False, order_phase={"v": 15})
            self.assertEqual([g["name"] for g in yaml.safe_load(read(p))["groups"]], ["a", "v"])
            # A reader held by its own hole whenever the writer's lasts takes no bridge: its result is
            # replaced then anyway, and the bridge only lengthens the copy.
            rs.write(p, {}, False, holes={"v", "a"}, held={"a": {"v"}})
            alert = yaml.safe_load(read(p))["groups"][1]["rules"][0]["expr"]
            self.assertNotIn("last_over_time(r:a[5m])", alert)
            self.assertIn('ALERTS_FOR_STATE{alertname="A"}', alert)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_held_readers_are_held_whenever_the_writer_is_in_its_hole(self):
        span = lambda a, b, v: (lambda t: v if a <= t < b else 0)  # noqa: E731
        times = range(0, 600, 30)
        self.assertEqual(gen.held_readers({"v": span(60, 180, 1), "a": span(60, 180, 1)}, times),
                         {"v": {"a"}, "a": {"v"}})
        # Restart holds too; a records-mode reader evaluates its alerts on, so it reads through the bridge.
        self.assertEqual(gen.held_readers({"v": span(60, 180, 1), "a": span(30, 210, 2)}, times), {"a": {"v"}})
        self.assertEqual(gen.held_readers({"v": span(60, 180, 1), "a": span(60, 180, 3)}, times), {"v": {"a"}})
        # A reader whose hole ends first reads the writer's last sample after it.
        self.assertEqual(gen.held_readers({"v": span(60, 180, 1), "a": span(60, 120, 1)}, times), {"v": {"a"}})

    def test_stall_preserves_last_published_annotations_until_first_evaluation(self):
        sc = sim.Scenario.from_dict({"name": "annotation-stall", "model": "3.0",
            "cluster": {"nodes": 2, "warmup": "2m", "duration": "8m"},
            "timeline": [{"at": "1m", "event": "rule_hole", "groups": ["paused"], "for": "2m"}],
            "expect_silent": True})
        rs = gen.RuleSet({"groups": [
            {"name": group, "rules": [{"alert": alert, "expr": "vector(1)"}]}
            for group, alert in [("paused", "A"), ("live", "B")]]})
        times = list(range(sc.t0, sc.t0 + 181, sc.cluster.eval))
        fired = {(alert, ()): times for alert in ("A", "B")}
        ann = {(alert, (), t): {"summary": str(t)} for alert in ("A", "B") for t in times}
        self.assertEqual(gen.visible_firings(fired, sc, rs, sim.simulate(sc), ann), fired)
        last = max(t for t in times if t < sc.t0 + 60)
        for t in times:
            expected = last if 60 <= t - sc.t0 < 180 else t
            self.assertEqual(ann["A", (), t]["summary"], str(expected))
            self.assertEqual(ann["B", (), t]["summary"], str(t))

    @unittest.skipUnless(HAVE_TOOLS and gen.find_vmalert_tool(), "promtool or vmalert-tool missing")
    def test_stalled_group_cannot_start_a_page_until_it_evaluates(self):
        # Both alerts go pending from the start. Only A is still true on the first fresh evaluation.
        sc = sim.Scenario.from_dict({"name": "pending-stall", "model": "3.0",
            "cluster": {"nodes": 2, "warmup": "2m", "duration": "8m"},
            "timeline": [{"at": "1m", "event": "rule_hole", "groups": ["paused"], "for": "2m"}],
            "assert": {"from": "-1m"}, "expect_silent": True})
        rs = gen.RuleSet({"groups": [
            {"name": "paused", "rules": [
                {"alert": "A", "expr": "max(up) > 0", "for": "4m"},
                {"alert": "B", "expr": "max(up) > 0 unless on () (up{job=\"stop-here\"} > 0)", "for": "4m"}]},
            {"name": "live", "rules": [{"alert": "C", "expr": "max(up) > 0", "for": "4m"}]}]})
        w = sim.simulate(sc)
        w.series["up{job=\"stop-here\"}"] = {t: int(t >= sc.t0 + 150) for t in range(0, sc.end + 1, 15)}
        with tempfile.TemporaryDirectory() as tmp:
            for engine in ("prometheus", "vmalert"):
                fired = gen.observe(sc, rs, engine, tmp, world=w)
                starts = {al: min(ts) - sc.t0 for (al, _), ts in fired.items()}
                self.assertEqual(starts.get("A"), 180, (engine, starts))
                self.assertNotIn("B", starts)
                self.assertLess(starts["C"], 180)

    @unittest.skipUnless(HAVE_TOOLS and gen.find_vmalert_tool(), "promtool or vmalert-tool missing")
    def test_rule_holes_in_both_engines(self):
        """A stalled alert group keeps its alert firing through the hole; a restarted one drops it and
        waits its `for` again; a stalled record group leaves its readers the last sample."""
        sc_tl = lambda groups, mode: [{"at": "2m", "event": "rule_hole", "groups": groups, "for": "2m", "mode": mode}]
        rs = gen.RuleSet({"groups": [
            {"name": "v", "rules": [{"record": "r:a", "expr": "max(up)"}]},
            {"name": "a", "rules": [{"alert": "A", "expr": "r:a > 0", "for": "1m"}]}]})
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            for groups, mode, gap in ((["a"], "stall", False), (["v"], "stall", False), (["a"], "restart", True)):
                sc = sim.Scenario.from_dict({"name": f"h-{groups[0]}-{mode}", "model": "3.0",
                                             "cluster": {"nodes": 2, "warmup": "2m", "duration": "8m"},
                                             "timeline": sc_tl(groups, mode), "assert": {"from": "-1m"},
                                             "expect_silent": True})
                w = sim.simulate(sc)
                for engine in ("prometheus", "vmalert"):
                    fired = gen.observe(sc, rs, engine, tmp, world=w)
                    ts = sorted(t - sc.t0 for (name, _), times in fired.items() if name == "A" for t in times)
                    self.assertTrue(ts, (groups, mode, engine))
                    gaps = [(x, y) for x, y in zip(ts, ts[1:]) if y - x > sc.cluster.eval]
                    self.assertEqual(bool(gaps), gap, (groups, mode, engine, gaps))
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_scrape_phase_puts_targets_off_the_grid(self):
        sc = scenario(model="3.0", warmup="5m", duration="5m", scrape_phase={"controller": "10s", "n3": "5s"})
        w = sim.simulate(sc)
        offs = {}
        for lab, p in w.select("up"):
            who = lab.get("node") or lab["pod"]
            offs[who] = {t % 15 for t in p}
        self.assertEqual(offs["n3"], {5})
        self.assertEqual(offs["n1"], {0})
        self.assertEqual({o for k, v in offs.items() if k.startswith("ctrl") for o in v}, {10})
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            rs = gen.RuleSet({"groups": [{"name": "g", "rules": [{"record": "r", "expr": "max(up)"}]}]})
            self.assertIn("  - interval: 5s\n", read(gen.write_test(sc, w, rs, "prometheus", tmp)[0]))
        finally:
            shutil.rmtree(tmp, ignore_errors=True)
        with self.assertRaises(sim.SpecError):
            scenario(model="3.0", scrape_phase={"n99": "5s"})

    def test_promtool_evaluates_the_groups_in_file_order(self):
        # Without group_eval_order promtool takes the groups of one timestamp in map order.
        sc = scenario(warmup="5m", duration="5m")
        w = sim.simulate(sc)
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            rs = gen.RuleSet({"groups": [{"name": n, "rules": [{"record": f"r:{n}", "expr": "vector(1)"}]}
                                         for n in ("verdicts", "alerts", "slow")]})
            self.assertIn('group_eval_order: ["verdicts", "alerts", "slow"]\n',
                          read(gen.write_test(sc, w, rs, "prometheus", tmp)[0]))
            self.assertNotIn("group_eval_order", read(gen.write_test(sc, w, rs, "vmalert", tmp)[0]))
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_frozen_252_rules_are_the_calibration_baseline(self):
        rs = gen.RuleSet.load(gen.BASELINE_RULES["2.5.2"])
        self.assertEqual(len(rs.alerts), 14)
        self.assertIn("PairWentSilent", rs.alerts)
        self.assertEqual(gen.rules_for("2.5.2", "live.yaml", gen.BASELINE_RULES), gen.BASELINE_RULES["2.5.2"])
        self.assertEqual(gen.rules_for("3.0", "live.yaml", gen.BASELINE_RULES), "live.yaml")

    def test_run_reads_rules_per_model(self):
        """A 2.5.2 scenario must not see the live render: with the live file firing an alert the
        silent 2.5.2 scenario fails, with the per-model override it passes."""
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            scen = os.path.join(tmp, "scen")
            os.makedirs(scen)
            with open(os.path.join(scen, "quiet.yaml"), "w") as fh:
                fh.write('name: quiet\nmodel: "2.5.2"\ncluster: {nodes: 3, warmup: 5m, duration: 5m}\n'
                         'expect_silent: true\n')
            live, frozen = os.path.join(tmp, "live.rules"), os.path.join(tmp, "frozen.rules")
            with open(live, "w") as fh:
                fh.write("groups:\n- name: g\n  rules:\n  - alert: Always\n    expr: vector(1)\n")
            with open(frozen, "w") as fh:
                fh.write("groups: []\n")
            base = ["run", "--rules", live, "--out", os.path.join(tmp, "out"), "--engines", "prometheus", "-j", "1"]
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(gen.main(base + [scen]), 1)
                self.assertEqual(gen.main(base + ["--rules-for", f"2.5.2={frozen}", scen]), 0)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_duplicate_scenario_names_are_rejected(self):
        tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        try:
            for f in ("a.yaml", "b.yaml"):
                with open(os.path.join(tmp, f), "w") as fh:
                    fh.write('name: same\nmodel: "3.0"\ncluster: {nodes: 3}\nexpect_silent: true\n')
            rules = os.path.join(tmp, "r.rules")
            with open(rules, "w") as fh:
                fh.write("groups: []\n")
            with self.assertRaises(SystemExit) as cm:
                gen.main(["run", "--rules", rules, "--out", os.path.join(tmp, "out"), "--engines", "prometheus", tmp])
            self.assertIn("same", str(cm.exception.code))
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def test_every_scenario_file_loads(self):
        files = sorted(glob.glob(os.path.join(HERE, "scenarios", "**", "*.yaml"), recursive=True))
        self.assertGreater(len(files), 20)
        names = []
        for f in gen.scenario_specs(files):
            with self.subTest(f=os.path.relpath(f, HERE)):
                sc = sim.Scenario.load(f)
                sim.Timeline(sc)
                names.append(sc.name)
        self.assertEqual(len(names), len(set(names)))


@unittest.skipUnless(HAVE_TOOLS, "promtool is needed")
class Episodes(unittest.TestCase):
    """The episode oracle (gen.py run --oracle episodes) on synthetic observations, no tools."""

    RULES = gen.RuleSet({"groups": [{"name": "kconmon-alerts", "rules": [
        {"alert": "NodeLost", "expr": "vector(1)", "labels": {"severity": "warning", "scope": "node"}},
        {"alert": "NodeNetworkDown", "expr": "vector(1)", "labels": {"severity": "critical", "scope": "node"}}]}]})

    def sc(self, **extra):
        d = {"name": "ep", "model": "3.0", "cluster": {"nodes": 7, "warmup": "10m", "duration": "30m"},
             "timeline": [{"at": 0, "event": "node_hang", "node": "n5", "for": "20m"}],
             "expect": [{"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["2m", "4m"], "to": ["20m", "22m"]}]}
        d.update(extra)
        return sim.Scenario.from_dict(d)

    def fired(self, sc, *eps, alert="NodeLost", node="n5", severity="warning"):
        key = (("node", node), ("scope", "node"), ("severity", severity))
        return {(alert, key): [sc.t0 + t for a, b in eps for t in range(a, b + 1, 30)]}

    def probs(self, sc, fired):
        return gen.episode_problems(sc, self.RULES, "prometheus", fired, {})

    def test_strict_bounds_do_not_admit_a_shifted_handover(self):
        entry = {"alert": "NodeLost", "labels": {"node": "n5"}, "from": "2m", "to": "20m",
                 "strict_bounds": True}
        sc = self.sc(expect=[entry])
        self.assertEqual(self.probs(sc, self.fired(sc, (120, 1200))), [])
        exps = gen.expectations(sc, self.RULES, "prometheus")
        plan = gen.plan_assertions(exps, ["NodeLost"], 30, sc.t0 + 90, sc.t0 + 1230)
        self.assertEqual([(t - sc.t0, bool(req)) for t, _, req in plan],
                         [(t, 120 <= t <= 1200) for t in range(90, 1231, 30)])
        for a, b in ((90, 1200), (150, 1200), (120, 1170), (120, 1230)):
            with self.subTest(a=a, b=b):
                self.assertTrue(self.probs(sc, self.fired(sc, (a, b))))
        with self.assertRaisesRegex(sim.SpecError, "strict_bounds"):
            gen.expectations(self.sc(expect=[dict(entry, strict_bounds="false")]), self.RULES, "prometheus")

    def test_cluster_node_list_tracks_partial_recovery(self):
        entry = {"alert": "ClusterNetworkDown", "from": "3m", "to": "4m", "strict_bounds": True,
                 "annotations": {"nodes": "n1, n2, n3"}, "nodes_steps": [["4m", "n2, n3"]]}
        sc = self.sc(expect=[entry])
        e, = gen.expectations(sc, self.RULES, "prometheus")
        self.assertEqual(e.annotations_at(sc.t0 + 210)["nodes"], "n1, n2, n3")
        self.assertEqual(e.annotations_at(sc.t0 + 240)["nodes"], "n2, n3")
        entry["nodes_steps"] = [["3m30s", "n3"], ["4m", ""]]
        e, = gen.expectations(self.sc(expect=[entry]), self.RULES, "prometheus")
        self.assertEqual(e.annotations_at(sc.t0 + 240), {"nodes": ""})
        with self.assertRaisesRegex(sim.SpecError, "nodes_steps"):
            bad = dict(entry, nodes_steps=[["3m30s", ""], ["4m", "n3"]])
            gen.expectations(self.sc(expect=[bad]), self.RULES, "prometheus")
        with self.assertRaisesRegex(sim.SpecError, "nodes_steps"):
            gen.expectations(self.sc(expect=[dict(entry, alert="NodeLost")]), self.RULES, "prometheus")

    def test_shifted_annotations_use_firing_evaluations(self):
        sc = self.sc(expect=[{"alert": "NodeLost", "labels": {"node": "n5"},
                              "from": ["2m", "4m15s"], "to": "20m", "annotations": {"summary": "lost"}}])
        fired = self.fired(sc, (180, 1200))
        (alert, key), times = next(iter(fired.items()))
        # 4m45s is between samples. Check every evaluation from 5m through 19m30s.
        annotations = {(alert, key, t): {"summary": "lost"} for t in times if sc.t0 + 300 <= t < sc.t0 + 1200}
        for engine in ("prometheus", "vmalert"):
            with self.subTest(engine=engine):
                self.assertEqual(gen.episode_problems(sc, self.RULES, engine, fired, annotations), [])
                for t in (300, 1170):
                    wrong = {**annotations, (alert, key, sc.t0 + t): {"summary": "wrong"}}
                    problems = gen.episode_problems(sc, self.RULES, engine, fired, wrong)
                    self.assertEqual(len(problems), 1)
                    self.assertIn(f"differ at {sim.fmt(t)}", problems[0])

    def test_repeated_locus_with_touching_windows(self):
        exp = {"alert": "NodeLost", "labels": {"node": "n5"}, "annotations": {"locus": "uplink of n5"}}
        sc = self.sc(expect=[dict(exp, **{"from": ["2m", "5m"], "to": ["5m", "8m"]}),
                             dict(exp, **{"from": ["12m", "15m"], "to": ["15m", "18m"]})])
        fired = self.fired(sc, (180, 360), (780, 960))
        (alert, key), times = next(iter(fired.items()))
        ann = {(alert, key, t): exp["annotations"] for t in times}
        for engine in ("prometheus", "vmalert"):
            self.assertEqual(gen.episode_problems(sc, self.RULES, engine, fired, ann), [])
            for t in (180, 330, 780, 930):
                bad = dict(ann)
                del bad[alert, key, sc.t0 + t]
                self.assertIn(f"differ at {sim.fmt(t)}", str(gen.episode_problems(sc, self.RULES, engine, fired, bad)))

    def test_one_episode_in_the_window_passes(self):
        sc = self.sc()
        self.assertEqual(self.probs(sc, self.fired(sc, (180, 1230))), [])

    def test_a_repage_inside_the_tolerance_zone_fails(self):
        sc = self.sc()
        # Fires at 2m, drops one evaluation, fires again: the tolerance oracle leaves 1m30s-4m30s unasserted.
        got = self.probs(sc, self.fired(sc, (120, 120), (180, 1230)))
        self.assertEqual(len(got), 1)
        self.assertIn("2 episodes, want 1", got[0])

    def test_late_start_early_end_extra_and_missing(self):
        sc = self.sc()
        got = self.probs(sc, self.fired(sc, (330, 1230)))
        self.assertTrue(any("starts at 5m30s" in p for p in got), got)
        got = self.probs(sc, self.fired(sc, (180, 1050)))
        self.assertTrue(any("ends at 17m30s" in p for p in got), got)
        extra = {**self.fired(sc, (180, 1230)),
                 **self.fired(sc, (600, 630), alert="NodeNetworkDown", node="n3", severity="critical")}
        self.assertTrue(any("NodeNetworkDown unexpected [node=n3]" in p for p in self.probs(sc, extra)))
        self.assertEqual(self.probs(sc, {}), ["NodeLost missing [node=n5]"])

    def test_rule_error_after_an_alert_mismatch_discards_partial_episodes(self):
        error = ("rule: kconmon:pair_loss:median15m, time: 1h32m0s, err: query processing "
                 "would load too many samples into memory in query execution")
        out = """  FAILED:
    alertname: NodeNetworkDown, time: 1h17m,
        exp:[],
        got:[
            0:
              Labels:{alertname="NodeNetworkDown", node="n09"}
              Annotations:{}
            ]

    """ + error
        self.assertTrue(gen.parse_output(out))
        self.assertEqual(gen.verdict(1, out), ("ERROR", [], error))
        result = gen.episode_verdict(1, out, self.sc(), self.RULES, "prometheus")
        self.assertEqual(result, ("ERROR", [], error, [], {}))

    def test_a_clean_tool_run_is_a_missing_page_unless_silence_is_expected(self):
        # Nothing fired, so promtool and vmalert-tool report success for the "no alert" plan.
        status, _, _, problems, _ = gen.episode_verdict(0, "SUCCESS", self.sc(), self.RULES, "prometheus")
        self.assertEqual((status, problems), ("FAIL", ["NodeLost missing [node=n5]"]))
        silent = self.sc(expect=[], expect_silent=True)
        self.assertEqual(gen.episode_verdict(0, "SUCCESS", silent, self.RULES, "prometheus")[0], "PASS")

    def test_two_entries_are_two_episodes(self):
        sc = self.sc(expect=[
            {"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["2m", "4m"], "to": ["8m", "9m"]},
            {"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["12m", "14m"], "to": ["20m", "22m"]}])
        self.assertEqual(self.probs(sc, self.fired(sc, (180, 510), (780, 1230))), [])
        self.assertIn("1 episodes, want 2", self.probs(sc, self.fired(sc, (180, 1230)))[0])

    def test_ignored_and_engine_pinned(self):
        sc = self.sc(ignore=["NodeNetworkDown"], row="T103")
        extra = {**self.fired(sc, (180, 1230)),
                 **self.fired(sc, (600, 630), alert="NodeNetworkDown", node="n3", severity="critical")}
        self.assertEqual(self.probs(sc, extra), [])
        sc = self.sc(expect=[{"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["2m", "4m"],
                              "to": ["20m", "22m"], "engine": "vmalert"}])
        self.assertTrue(self.probs(sc, self.fired(sc, (180, 1230)))[0].startswith("NodeLost unexpected"))

    def test_known_runs_as_pending_with_its_row(self):
        sc = self.sc(known="T5")
        self.assertTrue(sc.pending)
        self.assertEqual(sc.known, "T5")


class Handover(unittest.TestCase):
    """The episode oracle's cross-alert hand-over check (scenario key handover:)."""

    RULES = gen.RuleSet({"groups": [{"name": "kconmon-alerts", "rules": [
        {"alert": "NodeLost", "expr": "vector(1)", "labels": {"severity": "warning", "scope": "node"}},
        {"alert": "NodesUnreachable", "expr": "vector(1)", "labels": {"severity": "critical", "scope": "nodes"}}]}]})
    NL = ("NodeLost", (("node", "n5"), ("scope", "node"), ("severity", "warning")))
    NU = ("NodesUnreachable", (("scope", "nodes"), ("severity", "critical")))

    def sc(self, handover=None, expect=None, **extra):
        d = {"name": "ho", "model": "3.0", "cluster": {"nodes": 7, "warmup": "10m", "duration": "30m"},
             "timeline": [{"at": 0, "event": "node_hang", "node": "n5", "for": "25m"}],
             "expect": expect or [
                 {"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["2m", "4m"], "to": ["6m", "10m"]},
                 {"alert": "NodesUnreachable", "from": ["6m", "10m"], "to": ["25m", "27m"]}],
             "handover": [{"from": "NodeLost", "to": "NodesUnreachable"}] if handover is None else handover}
        d.update(extra)
        return sim.Scenario.from_dict(d)

    def probs(self, sc, nl, nu, engine="prometheus"):
        """nl, nu: (first, last) in seconds after the event, or None; every evaluation between fires."""
        fired = {}
        for key, ep in ((self.NL, nl), (self.NU, nu)):
            if ep:
                fired[key] = [sc.t0 + t for t in range(ep[0], ep[1] + 1, 30)]
        return gen.episode_problems(sc, self.RULES, engine, fired, {})

    def test_the_next_evaluation_passes_one_empty_evaluation_fails(self):
        sc = self.sc()
        self.assertEqual(self.probs(sc, (180, 480), (510, 1530)), [])
        got = self.probs(sc, (180, 480), (540, 1530))
        self.assertEqual(got, ["handover NodeLost -> NodesUnreachable: 2 evaluations from 8m to 9m, max 1"])
        self.assertEqual(self.probs(self.sc(handover=[{"from": "NodeLost", "to": "NodesUnreachable", "max_gap": "1m"}]),
                                    (180, 480), (540, 1530)), [])

    def test_only_the_second_incident_hands_over(self):
        expect = [{"alert": "NodeLost", "labels": {"node": "n5"}, "from": "3m", "to": "4m"},
                  {"alert": "NodeLost", "labels": {"node": "n5"}, "from": "12m", "to": "15m"},
                  {"alert": "NodesUnreachable", "from": "15m30s", "to": "25m"}]

        def check(after, earlier=180, successor=930):
            sc = self.sc(expect=expect, handover=[{"from": "NodeLost", "to": "NodesUnreachable", "after": after}])
            fired = {self.NL: [sc.t0 + t for t in (*range(earlier, 241, 30), *range(720, 901, 30))],
                     self.NU: [sc.t0 + t for t in range(successor, 1501, 30)]}
            return gen.episode_problems(sc, self.RULES, "prometheus", fired, {})

        self.assertEqual(check("10m"), [])
        self.assertTrue(check("10m", earlier=60))
        self.assertIn("2 evaluations", check("10m", successor=960)[-1])
        self.assertTrue(any("spans" in issue for issue in check("13m")))
        self.assertIn("no hand-over", check("17m")[-1])
        for bad in ("-20m", "30m", "bad", None):
            with self.assertRaises(sim.SpecError):
                check(bad)

    def test_an_overlap_of_one_evaluation_passes_two_fail(self):
        sc = self.sc()
        self.assertEqual(self.probs(sc, (180, 480), (480, 1530)), [])
        got = self.probs(sc, (180, 480), (450, 1530))
        self.assertEqual(got, ["handover NodeLost -> NodesUnreachable: both fire 2 evaluations, 7m30s..8m, max 1"])
        wide = self.sc(handover=[{"from": "NodeLost", "to": "NodesUnreachable",
                                  "max_overlap": {"prometheus": "1e", "vmalert": "3e"}}])
        self.assertEqual(len(self.probs(wide, (180, 480), (420, 1530))), 1)
        self.assertEqual(self.probs(wide, (180, 480), (420, 1530), engine="vmalert"), [])

    def test_downward_names_the_upper_alert_first_and_labels_select_series(self):
        expect = [{"alert": "NodesUnreachable", "from": ["2m", "4m"], "to": ["10m", "12m"]},
                  {"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["10m", "12m"], "to": ["25m", "27m"]}]
        down = [{"from": "NodesUnreachable", "to": "NodeLost", "to_labels": {"node": "n5"}}]
        sc = self.sc(handover=down, expect=expect)
        fired = lambda nu, nl: self.probs(sc, nl, nu)  # noqa: E731
        self.assertEqual(fired((150, 630), (660, 1530)), [])
        self.assertIn("3 evaluations from 10m30s to 12m", fired((150, 630), (720, 1530))[0])
        other = self.sc(handover=[{"from": "NodesUnreachable", "to": "NodeLost", "to_labels": {"node": "n4"}}],
                        expect=expect)
        self.assertIn("no hand-over", self.probs(other, (660, 1530), (150, 630))[-1])

    def test_a_missing_hand_over_fails_an_unexpected_pair_is_left_alone(self):
        sc = self.sc()
        got = self.probs(sc, (180, 1530), None)
        self.assertIn("handover NodeLost -> NodesUnreachable: no hand-over (no episode of NodeLost ends before "
                      "NodesUnreachable fires)", got)
        silent = self.sc(expect=[{"alert": "NodeLost", "labels": {"node": "n5"}, "from": ["2m", "4m"],
                                  "to": ["25m", "27m"]}])
        self.assertEqual(self.probs(silent, (180, 1530), None), [])

    def test_entries_are_checked_and_profiles_may_drop_them(self):
        for bad in ([{"from": "NodeLost"}], [{"from": "NodeLost", "to": "NodesUnreachable", "gap": 1}],
                    [{"from": "NodeLost", "to": "NodesUnreachable", "max_gap": "soon"}], ["NodeLost"]):
            with self.assertRaises(sim.SpecError):
                gen.handovers(self.sc(handover=bad))
        with self.assertRaises(sim.SpecError):
            gen.handovers(self.sc(ignore=["NodeLost"], row="T1"))
        typo = self.sc(handover=[{"from": "NodeLots", "to": "NodesUnreachable"}])
        self.assertIn("NodeLots not in the render", self.probs(typo, (180, 480), (510, 1530))[0])
        d = {"name": "p", "model": "3.0", "expect_silent": True, "handover": [{"from": "A", "to": "B"}],
             "profiles": {"off": {"handover": []}}}
        self.assertEqual(sim.Scenario.from_dict(d, profile="off").handover, [])
        self.assertEqual(len(sim.Scenario.from_dict(d).handover), 1)


class Rows(unittest.TestCase):
    def write(self, d):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp)
        path = os.path.join(tmp, "s.yaml")
        with open(path, "w") as f:
            yaml.safe_dump(d, f)
        bl = os.path.join(tmp, "backlog.yaml")
        with open(bl, "w") as f:
            yaml.safe_dump({"rows": {"T1": "x", "P5": "y"}}, f)
        return path, bl

    def test_pins_need_a_known_row(self):
        base = {"model": "3.0", "expect": [{"alert": "A", "from": "1m", "engine": "vmalert"}]}
        path, bl = self.write(base)
        self.assertEqual(len(gen.row_problems([path], bl)), 1)
        path, bl = self.write({**base, "row": "T1"})
        self.assertEqual(gen.row_problems([path], bl), [])
        path, bl = self.write({**base, "row": "T9"})
        self.assertIn("'T9' is not in", gen.row_problems([path], bl)[0])
        path, bl = self.write({"model": "3.0", "expect_silent": True, "profiles": {"60s": {"pending": True}}})
        self.assertIn("profiles.60s.", gen.row_problems([path], bl)[0])
        path, bl = self.write({"model": "3.0", "expect_silent": True, "known": "P5"})
        self.assertEqual(gen.row_problems([path], bl), [])

    def test_the_tree_names_a_row_for_every_pin(self):
        self.assertEqual(gen.row_problems(gen.scenario_files([os.path.join(HERE, "scenarios")])), [])


class Battery(unittest.TestCase):
    def test_node_battery_cells_load(self):
        import battery
        m = battery.load_manifest(os.path.join(HERE, "battery", "node.yaml"))
        for tier in (1, 2):
            cells, _, _ = battery.generate(m, tier)
            self.assertTrue(cells)
            names = [c.id for c in cells]
            self.assertEqual(len(names), len(set(names)))
            for c in cells:
                sc = sim.Scenario.from_dict(copy_dict(c.d))
                sim.Timeline(sc)

    def test_gap_cell_keeps_the_page_set_and_widens_late(self):
        import battery
        m = {"family": "node", "base": [{"spec": "catalogue/09-node-hang-1h.yaml", "subject": "n5"}],
             "operators": ["O1"]}
        cells, _, _ = battery.generate(m, 2)
        c = next(c for c in cells if c.id == "09-node-hang-1h.O1-gap5m.firing")
        self.assertEqual([e["alert"] for e in c.d["expect"]], ["NodeLost"])
        self.assertEqual(c.d["expect"][0]["from"], ["1m30s", "9m30s"])

    def test_joining_nodes_get_a_segment(self):
        import battery
        import types
        c = {"nodes": 7, "segments": {"a": ["n1", "n2", "n3"], "b": {"nodes": ["n4", "n5", "n6", "n7"]}}}
        mk = lambda cl, n: sim.Scenario.from_dict({"name": n, "model": "3.0", "cluster": cl, "timeline": [],
                                                    "expect_silent": True})
        base = types.SimpleNamespace(sc=mk(c, "x"), d={"cluster": c})
        out = battery.explicit_nodes(base, ["nb1"])
        self.assertEqual(out["segments"]["a"], ["n1", "n2", "n3", "nb1"])
        mk({**c, **out}, "y")

    def test_group_order_axis_runs_every_order_in_each_engine(self):
        # O9: the six orders of kconmon-verdicts, kconmon-records and kconmon-alerts, Prometheus by eval_phase
        # and vmalert by vmalert_phase, each order in some cell.
        import battery
        base = battery.Base({"spec": "catalogue/11-pod-net-down.yaml"}, None)
        cells = battery.operator_cells(base, "O9", battery.capabilities(), 2)
        seen = {"eval_phase": set(), "vmalert_phase": set()}
        for c in cells:
            cl = sim.Scenario.from_dict(copy_dict(c.d)).cluster
            for knob in seen:
                ph = getattr(cl, knob)
                order = sorted("VRA", key=lambda x: (gen.group_phase(ph, battery.GROUP_LETTERS[x]), "VRA".index(x)))
                seen[knob].add("".join(order))
        want = {"VRA", "VAR", "RVA", "RAV", "AVR", "ARV"}
        self.assertEqual(seen, {"eval_phase": want, "vmalert_phase": want})

    def test_stall_does_not_delay_an_already_firing_alert(self):
        import battery
        base = battery.Base({"spec": "stand/overload-1.yaml", "anchors": {"firing": "20m"}}, "60s")
        cells = battery.operator_cells(base, "O3", battery.capabilities(), 2)
        e = next(c.d["expect"][0] for c in cells if "hole5m" in c.id)
        self.assertEqual(e["from"], ["17m30s", "20m"])
        self.assertEqual(e["to"][0], "25m")

    def test_stall_tail_includes_the_first_fresh_evaluation(self):
        import battery
        base = battery.Base({"spec": "degraded/node-then-cluster-tcp.yaml", "anchors": {"tail": "32m30s"}}, "")
        cells = battery.operator_cells(base, "O3", battery.capabilities(), 2)
        d = next(c.d for c in cells if "hole5m.tail" in c.id)
        self.assertEqual(sim.dur(d["cluster"]["duration"]), 38 * 60)
        self.assertEqual(d["expect"][0]["to"][0], "37m30s")

    def test_pending_stall_keeps_original_recovery_floor(self):
        import battery
        import types
        base = types.SimpleNamespace(ev=30, res=60)
        d = {"expect": [{"alert": "NodeLost", "from": ["3m", "6m"], "to": ["10m", "14m"]}]}
        e = battery.widen(d, base, 300, stall=120)[0]
        self.assertEqual(e["from"], ["1m30s", "10m"])
        self.assertEqual(e["to"], ["10m", "20m30s"])

    def test_short_episode_end_window_never_opens_before_start_closes(self):
        import battery
        import types
        base = types.SimpleNamespace(ev=30, res=60)
        d = {"expect": [{"alert": "NodeLost", "from": ["3m", "4m"], "to": ["8m", "9m"]}]}
        e = battery.widen(d, base, 90)[0]
        frm_hi, to_lo = sim.dur(e["from"][1]), sim.dur(e["to"][0])
        self.assertEqual(e["from"][1], "7m")
        self.assertGreaterEqual(to_lo, frm_hi)


def load_gate():
    root_hack = os.path.dirname(HERE)
    if root_hack not in sys.path:
        sys.path.insert(0, root_hack)
    import gate
    return gate


class GateSteps(unittest.TestCase):
    """hack/gate.py's step selection (--step), with the runs stubbed: no tools, no git."""

    MANIFEST = {"family": "levels", "cells": [
        "group/plain.yaml",
        {"cell": "group/u2.yaml", "step": "L2"},
        {"cell": "group/u2.yaml@60s", "step": "L2"},
        {"cell": "node/d1.yaml", "step": "L3"}],
        "mutants": [{"id": "m-none", "file": "charts/kconmon-ng/x", "old": "a", "new": "b", "cell": "group/plain.yaml"},
                    {"id": "m-l2", "file": "charts/kconmon-ng/x", "old": "a", "new": "b", "cell": "group/u2.yaml@60s"},
                    {"id": "m-l3", "file": "charts/kconmon-ng/x", "old": "a", "new": "b", "cell": "node/d1.yaml@60s"},
                    {"id": "m-own", "file": "charts/kconmon-ng/x", "old": "a", "new": "b", "cell": "node/d1.yaml",
                     "step": "L2"}]}

    def gate(self, step=None, statuses=None, other=("pass", "0 green to red")):
        gate = load_gate()
        import argparse
        g = gate.Gate(argparse.Namespace(task="levels", base="HEAD", step=step, keep=False, tier1=False))
        self.addCleanup(shutil.rmtree, g.tmp, True)
        g.manifest = copy_dict(self.MANIFEST)
        g.families = ["levels"]
        g.rule_task = lambda: True
        self.runs, self.pairs = [], []
        sc = os.path.join(HERE, "scenarios") + os.sep
        statuses = statuses or {}

        def run_specs(specs, chart, tag):
            self.runs.append([s[len(sc):] for s in specs])
            return {s: {e: (statuses.get((s[len(sc):], e), "PASS"), "") for e in ("prometheus", "vmalert")}
                    for s in specs}, None

        def matrix_pair(manifest, tier, name, extra=()):
            self.pairs.append([s[len(sc):] for s in extra])
            return other
        g.run_specs, g.matrix_pair = run_specs, matrix_pair
        return g

    def test_card_entries_take_strings_and_steps(self):
        import battery
        self.assertEqual(battery.card_entries(self.MANIFEST)[:2], [("group/plain.yaml", None), ("group/u2.yaml", "L2")])
        with self.assertRaises(SystemExit):
            battery.card_entries({"cells": [{"file": "x.yaml"}]})

    def test_without_step_every_cell_must_pass(self):
        g = self.gate()
        self.assertEqual(g.s4_card(), "pass")
        self.assertEqual(self.runs, [["group/plain.yaml", "group/u2.yaml", "group/u2.yaml@60s", "node/d1.yaml"]])
        self.assertEqual(self.pairs, [])
        g = self.gate(statuses={("node/d1.yaml", "vmalert"): "KNOWN"})
        self.assertEqual(g.s4_card(), "fail")

    def test_step_requires_its_cells_and_holds_the_others_to_the_base(self):
        g = self.gate(step="L2", statuses={("node/d1.yaml", "vmalert"): "FAIL"})
        self.assertEqual(g.s4_card(), "pass")
        self.assertEqual(self.runs, [["group/plain.yaml", "group/u2.yaml", "group/u2.yaml@60s"]])
        self.assertEqual(self.pairs, [["node/d1.yaml"]])
        # A later step's cell that goes green to red against the base fails the step.
        g = self.gate(step="L2", other=("fail", "1 green to red"))
        self.assertEqual(g.s4_card(), "fail")
        # A cell of the step that is red fails; so does a cell without a step.
        g = self.gate(step="L2", statuses={("group/u2.yaml@60s", "prometheus"): "KNOWN"})
        self.assertEqual(g.s4_card(), "fail")
        g = self.gate(step="L2", statuses={("group/plain.yaml", "prometheus"): "FAIL"})
        self.assertEqual(g.s4_card(), "fail")
        self.assertEqual(self.gate(step="L9").s4_card(), "fail")

    def test_one_engine_skip_beside_a_pass_fails(self):
        g = self.gate(statuses={("group/plain.yaml", "prometheus"): "SKIP"})
        self.assertEqual(g.s4_card(), "fail")
        g = self.gate(statuses={("group/plain.yaml", "prometheus"): "SKIP", ("group/plain.yaml", "vmalert"): "SKIP"})
        self.assertEqual(g.s4_card(), "fail")

    def test_mutants_of_other_steps_do_not_run(self):
        g = self.gate(step="L2")
        self.assertEqual({m["id"]: g.mutant_step(m) for m in g.manifest["mutants"]},
                         {"m-none": None, "m-l2": "L2", "m-l3": "L3", "m-own": "L2"})
        g = self.gate(step="L3")
        g.manifest["mutants"] = [g.manifest["mutants"][1]]
        self.assertEqual(g.s7_mutants(), "fail")
        self.assertIn("m-l2: step L2, not run at --step L3", g.steps[-1]["detail"])
        self.assertIn("no mutant of steps L3", g.steps[-1]["detail"])

    def test_ownership_task_lines_name_known_families(self):
        fams, tasks, _, _ = load_gate().Gate.ownership(None)
        self.assertEqual({t: [f for f in fs if f not in fams] for t, fs in tasks.items() if set(fs) - set(fams)}, {})
        self.assertEqual(tasks["levels"], ["levels", "node", "group_nu", "group_cluster", "core"])
        with open(os.path.join(HERE, "backlog.yaml")) as f:
            rows = yaml.safe_load(f)["rows"]
        self.assertTrue({"L1", "L2", "L3", "L4", "L5", "L4-promtool-cap"} <= set(rows))

    def test_incomplete_card_and_mutant_evidence_fails(self):
        for status in ("SKIP", "XFAIL", "XPASS"):
            g = self.gate(statuses={("node/d1.yaml", "vmalert"): status})
            self.assertEqual(g.s4_card(), "fail", status)
        g = self.gate()
        original = g.run_specs
        g.run_specs = lambda specs, chart, tag: original(specs[:-1], chart, tag)
        self.assertEqual(g.s4_card(), "fail")

        gate = load_gate()
        mutant = dict(id="partial", file="charts/kconmon-ng/Chart.yaml", cell="group/plain.yaml",
                      old="description: Kubernetes Node Connectivity Monitor - Next Generation", new="x: y")
        both = {"prometheus": "PASS", "vmalert": "PASS"}
        for clean, changed in ((both, {"prometheus": "FAIL"}),
                               (both, {"prometheus": "FAIL", "vmalert": "SKIP"}),
                               (dict(both, vmalert="SKIP"), dict(both, prometheus="FAIL"))):
            g = self.gate()

            def run_specs(specs, chart, tag):
                statuses = clean if chart == gate.CHART else changed
                return {specs[0]: {e: (st, "") for e, st in statuses.items()}}, subprocess.CompletedProcess([], 1)
            g.run_specs = run_specs
            self.assertEqual(g.check_mutant(mutant, {})[0], "error", (clean, changed))

    def test_only_declared_engine_diagnostics_kill_a_mutant(self):
        gate = load_gate()
        old = "description: Kubernetes Node Connectivity Monitor - Next Generation"
        for mutated, verdict, line in (({"prometheus": "PASS", "vmalert": "ERROR"}, "pass", "m: killed-by-error by"),
                                       ({"prometheus": "ERROR", "vmalert": "ERROR"}, "pass", "m: killed-by-error by"),
                                       ({"prometheus": "FAIL", "vmalert": "ERROR"}, "pass", "m: killed-by-error by"),
                                       ({"prometheus": "PASS", "vmalert": "PASS"}, "fail", "m: SURVIVES"),
                                       ({}, "fail", "m: group/plain.yaml did not run")):
            g = self.gate()
            g.manifest["mutants"] = [{"id": "m", "file": "charts/kconmon-ng/Chart.yaml", "old": old, "new": "x: y",
                                      "cell": "group/plain.yaml"}]

            def run_specs(specs, chart, tag, mutated=mutated):
                st = {"prometheus": "PASS", "vmalert": "PASS"} if chart == gate.CHART else mutated
                return {s: {e: (v, "parse error" if v == "ERROR" else "") for e, v in st.items()} for s in specs} \
                    if st else {}, subprocess.CompletedProcess([], 1, "", "")
            g.run_specs = run_specs
            errors = {engine: "parse error" for engine, status in mutated.items() if status == "ERROR"}
            if errors:
                mutant = g.manifest["mutants"][0]
                self.assertEqual(g.check_mutant(mutant, {})[0], "error")
                mutant["engine_errors"] = {engine: "different error" for engine in errors}
                self.assertEqual(g.check_mutant(mutant, {})[0], "error")
                mutant["engine_errors"] = errors
            self.assertEqual(g.s7_mutants(), verdict, mutated)
            self.assertIn(line, g.steps[-1]["detail"])

    def test_a_capacity_mutant_requires_the_exact_stock_failure(self):
        gate = load_gate()
        g = self.gate()
        limit = {"rules": ["PairNetworkDown", "UDPLossHigh"], "time": "12m30s"}
        m = dict(id="cap", file="charts/kconmon-ng/Chart.yaml", cell="group/plain.yaml",
                 old="description: Kubernetes Node Connectivity Monitor - Next Generation", new="x: y",
                 stock_limit=limit)
        for observed, vm, rc, status in (
                (limit, "PASS", 1, "killed"), (limit, "ERROR", 1, "error"), (limit, "PASS", 2, "error"),
                (dict(limit, time="12m"), "PASS", 1, "error"),
                (dict(limit, rules=["UDPLossHigh"]), "PASS", 1, "error")):
            def run_specs(specs, chart, tag):
                states = {"prometheus": ("PASS", ""), "vmalert": ("PASS", "")}
                if chart != gate.CHART:
                    states = {"prometheus": ("ERROR", "stock sample limit: " + json.dumps(observed, sort_keys=True)),
                              "vmalert": (vm, "")}
                return {specs[0]: states}, subprocess.CompletedProcess([], rc)

            g.run_specs = run_specs
            self.assertEqual(g.check_mutant(m, {})[0], status)

    def test_a_resource_failure_cannot_kill_a_mutant(self):
        gate = load_gate()
        g = self.gate()
        m = dict(id="cap", file="charts/kconmon-ng/Chart.yaml", cell="group/plain.yaml",
                 old="description: Kubernetes Node Connectivity Monitor - Next Generation", new="x: y")
        for reason in ("query would load too many samples", "prometheus timed out", "server test failed"):
            def run_specs(specs, chart, tag):
                result = ("PASS", "") if chart == gate.CHART else ("ERROR", reason)
                return {specs[0]: {"prometheus": result}}, subprocess.CompletedProcess([], 1)

            g.run_specs = run_specs
            self.assertEqual(g.check_mutant(m, {})[0], "error", reason)

    def test_a_reader_family_without_a_battery_runs_its_directory(self):
        g = self.gate()
        g.manifest["readers"] = ["node", "group_nu", "group_cluster", "nosuch"]
        self.assertEqual(g.s6_readers(), "fail")
        # node has its battery; group_nu and group_cluster share group/, which runs once, base scenarios only.
        self.assertEqual(len(self.pairs), 2)
        self.assertEqual(self.pairs[0], [])
        self.assertTrue(self.pairs[1] and all(s.startswith("group/") and s.endswith(".yaml@") for s in self.pairs[1]))
        detail = g.steps[-1]["detail"]
        self.assertIn("group_cluster: no battery/group_cluster.yaml; hack/alert-sim/scenarios/group/ ran for group_nu",
                      detail)
        self.assertIn("nosuch: no battery/nosuch.yaml and no scenario directory", detail)
        specs, skipped = load_gate().Gate.dir_tier1("hack/alert-sim/scenarios/self/")
        self.assertTrue(specs)
        for s in specs:
            sc = sim.Scenario.load(s)
            self.assertEqual((sc.profile, sc.model, sc.cluster.scrape), (None, "3.0", 15))


def copy_dict(d):
    return json.loads(json.dumps(d))


class Calibration(unittest.TestCase):
    """The model against what 2.5.2 did in two real incidents (backtest and alert history), on the frozen
    2.5.2 rules: the chart moves on, the calibration target does not."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp(prefix="alert-sim-test-")
        cls.rules = gen.RuleSet.load(gen.BASELINE_RULES["2.5.2"])

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def observe(self, sc, engine="prometheus"):
        return gen.windows(gen.observe(sc, self.rules, engine, self.tmp), sc)

    def test_hang_59m_reproduces_252(self):
        """A 7-node worker hung 59m without cordon: AgentsMissing at ~11m, 6x PairWentSilent at ~14m30s, no critical."""
        nodes = [f"node-0{i}" for i in range(1, 8)]
        sc = sim.Scenario.from_dict({
            "name": "calib-hang-59m", "model": "2.5.2", "expect_silent": True,
            "cluster": {"nodes": nodes, "zones": 0, "controller": {"nodes": ["node-01"]},
                        "prometheus": "node-02", "coredns": ["node-01", "node-02"]},
            "timeline": [{"at": 0, "event": "node_hang", "node": "node-05", "for": "59m",
                          "restart_after": "60s"}],
        })
        w = self.observe(sc)
        am = {k: v for k, v in w.items() if k[0] == "KconmonAgentsMissing"}
        self.assertEqual(len(am), 1, w)
        self.assertLessEqual(abs(list(am.values())[0][0][0] - 660), 30, am)
        pws = {k: v for k, v in w.items() if k[0] == "PairWentSilent"}
        self.assertEqual(len(pws), 6, pws)
        for (alert, labels), eps in pws.items():
            self.assertEqual(dict(labels)["source_node"], "node-05")
            self.assertLessEqual(abs(eps[0][0] - 870), 30, eps)
        crit = [k for k in w if dict(k[1]).get("severity") == "critical"]
        self.assertEqual(crit, [])

    def test_planned_reboot_16m_reproduces_252(self):
        """A 6-node cluster, one node cordoned, drained and rebooted 16m with Deregister: 5x PairWentSilent, nothing else."""
        nodes = [f"node-0{i}" for i in range(1, 7)]
        sc = sim.Scenario.from_dict({
            "name": "calib-planned-reboot-16m", "model": "2.5.2", "expect_silent": True,
            "cluster": {"nodes": nodes, "zones": 0, "controller": {"nodes": ["node-01"]},
                        "prometheus": "node-02", "coredns": ["node-01", "node-02"]},
            "timeline": [{"at": "-2m", "event": "drain", "node": "node-03", "for": "20m"},
                         {"at": 0, "event": "reboot", "node": "node-03", "for": "16m"}],
        })
        w = self.observe(sc)
        self.assertEqual(sorted({k[0] for k in w}), ["PairWentSilent"], w)
        self.assertEqual(len(w), 5, w)
        self.assertEqual({dict(k[1])["source_node"] for k in w}, {"node-03"})

    def test_lost_input_is_an_error_whatever_the_tool_prints(self):
        """Inputs that never reach the engine fail the sentinel; that is ERROR, never PASS."""
        engines = ["prometheus"] + (["vmalert"] if gen.find_vmalert_tool() else [])
        sc = scenario(warmup="10m", duration="10m")
        w = sim.simulate(sc)
        for engine in engines:
            with self.subTest(engine=engine):
                path, _ = gen.write_test(sc, w, self.rules, engine, self.tmp, observe=False)
                text = read(path)
                head, rest = text.split("    input_series:\n", 1)
                tail = rest[rest.index("    alert_rule_test:"):]
                with open(path, "w") as fh:
                    fh.write(head + "    input_series:\n" + tail)
                rc, out = gen.run_tool(engine, path)
                status, _, note = gen.verdict(rc, out)
                self.assertEqual(status, "ERROR", out[-500:])
                self.assertIn("sentinel", note)

    def test_record_expectations_pass_and_fail(self):
        """A record expectation equal to what is recorded passes in every engine; a late onset fails,
        and so does an extra series at 1 that no entry names."""
        engines = ["prometheus"] + (["vmalert"] if gen.find_vmalert_tool() else [])
        rules = gen.RuleSet({"groups": [{"name": "kconmon-verdicts", "rules": [{
            "record": "t:pair_fail:bool",
            "expr": 'sum by (source_node, destination_node) '
                    '(increase(kconmon_ng_tcp_results_total{result="fail"}[1m])) > bool 0'}]}]})
        base = {"name": "rec-pass-fail", "model": "3.0", "cluster": {"nodes": 3, "warmup": "10m", "duration": "6m"},
                "timeline": [{"at": 0, "event": "tcp_block", "src": "n1", "dst": "n3", "for": "3m"}]}
        entry = {"record": "t:pair_fail:bool", "labels": {"source_node": "n1", "destination_node": "n3"}, "value": 1,
                 "from": ["0s", "1m"], "to": ["3m", "4m"]}
        cases = (("PASS", [entry]), ("FAIL", [dict(entry, **{"from": ["2m", "2m30s"]})]),
                 ("FAIL", [dict(entry, labels={"source_node": "n2", "destination_node": "n3"})]))
        for engine in engines:
            for want, recs in cases:
                with self.subTest(engine=engine, want=want, recs=recs):
                    res = gen.run_scenario(sim.Scenario.from_dict(dict(base, expect_records=recs)), rules,
                                           [engine], self.tmp)
                    self.assertEqual(res[engine].status, want, res[engine].summary())

    def test_vmalert_dedups_recorded_series_and_slow_records_lag(self):
        """Under dedup D a record written every E keeps one sample per (kD-D, kD], the newest; a
        kconmon-slow record with slow_lag reads its inputs that much later. Both engines run the same
        rewritten copy, so the expectations hold in each."""
        engines = ["prometheus"] + (["vmalert"] if gen.find_vmalert_tool() else [])
        rules = gen.RuleSet({"groups": [
            {"name": "kconmon-alerts", "rules": [{"record": "t:stamp", "expr": "vector(time())"}]},
            {"name": "kconmon-slow", "rules": [{"record": "t:slow", "expr": "vector(time())"}]}]})
        base = {"name": "rec-dedup", "model": "3.0", "cluster": {"nodes": 2, "warmup": "10m", "duration": "6m",
                                                                  "scrape": "30s", "dedup": "60s"},
                "slow_lag": "2m",
                "expect_records": [
                    {"record": "t:stamp", "labels": {}, "value": 0, "max_over": ["-1m", "-1m"]}]}
        sc = sim.Scenario.from_dict(base)
        for engine in engines:
            with self.subTest(engine=engine):
                path, _ = gen.write_test(sc, sim.simulate(sc), rules, engine, self.tmp)
                with open(path.replace(".test.yaml", ".rules.yaml")) as f:
                    rules_copy = yaml.safe_load(f)
                exprs = {r["record"]: r["expr"] for g in rules_copy["groups"] for r in g["rules"]}
                self.assertIn("offset 2m", exprs["t:slow"])
                self.assertEqual("ceil(vector(time() + 30) / 60)" in exprs["t:stamp"], engine == "vmalert")
        if "vmalert" in engines:
            res = gen.trace(sc, rules, "vmalert", self.tmp, "count_over_time(t:stamp[5m])")
            got = dict(res)
            self.assertIn("5E+00", got.get(120, ""), res[:8])
            res = dict(gen.trace(sc, rules, "vmalert", self.tmp, "t:slow - vector(time())"))
            self.assertIn("-1.2E+02", res.get(120, ""), res)

    def test_generated_tests_pass_and_fail(self):
        """A scenario whose expectation is what fires passes in every engine; a shifted one fails."""
        engines = ["prometheus"] + (["vmalert"] if gen.find_vmalert_tool() else [])
        base = {"name": "calib-ctrl-down", "model": "2.5.2",
                "cluster": {"nodes": 3, "zones": 0, "warmup": "10m", "duration": "25m"},
                "timeline": [{"at": 0, "event": "controller_down", "for": "15m"}]}
        good = dict(base, expect=[{"alert": "KconmonControllerDown", "labels": {}, "from": "5m", "to": "15m"}])
        bad = dict(base, expect=[{"alert": "KconmonControllerDown", "labels": {}, "from": "8m", "to": "15m"}])
        for engine in engines:
            with self.subTest(engine=engine):
                ok = gen.run_scenario(sim.Scenario.from_dict(good), self.rules, [engine], self.tmp)
                self.assertEqual(ok[engine].status, "PASS", ok[engine].summary())
                ko = gen.run_scenario(sim.Scenario.from_dict(bad), self.rules, [engine], self.tmp)
                self.assertEqual(ko[engine].status, "FAIL", ko[engine].summary())


if __name__ == "__main__":
    unittest.main()
