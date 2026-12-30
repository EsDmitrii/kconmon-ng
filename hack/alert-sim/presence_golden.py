"""The presence golden, testdata/presence-golden.json: one file the controller and the simulator both
check, so neither can drift from the other.

Two parts, one tick format (node, pods, registration, departure facts -> the exported node_agent or
"-" when withheld, reason, node_agent_pod, planned, departed_since, node_maintenance, stored cordon):

- `cases`: the lines of cards/presence.md section 2, written by internal/controller's
  TestPresenceGolden (go test ./internal/controller -run TestPresenceGolden -update-golden) from its
  hand-written cases. test_sim.py replays every tick through sim.presence_tick and must get the want.
- `sim`: for a fixed set of event sequences, what the simulator's leader decides for one node, a tick
  where the node's inputs or its export change and one second before each change. This file writes
  that part; TestPresenceGolden replays every tick through the controller and must get the same, and
  test_sim.py regenerates it and must get it unchanged.

Each writer replaces its own part and keeps the other's. Times are seconds from the scenario's start
(t0); a pod created before it has a negative time. The subject node is written as "n".

Run after a deliberate change to presence: python3 hack/alert-sim/presence_golden.py
"""
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import sim  # noqa: E402

GOLDEN = os.path.join(HERE, "testdata", "presence-golden.json")
CLUSTER = {"nodes": 4, "warmup": "2m", "duration": "16m"}
PODTIMES = ("created", "deletion", "started_at", "last_started_at", "start_seen", "prev_start_seen")

CASES = [
    {"name": "steady", "about": "nothing happens", "subject": "n3", "timeline": []},
    {"name": "agent-crash", "about": "the agent crashes and is back 10 s later",
     "subject": "n3", "timeline": [{"at": "1m", "event": "agent_crash", "node": "n3"}]},
    {"name": "crash-under-egress-cut", "about": "the agent restarts while its node cannot reach the controller: "
     "lost through the restart", "subject": "n3",
     "timeline": [{"at": 0, "event": "iptables", "node": "n3", "direction": "egress", "for": "8m"},
                  {"at": "3m", "event": "agent_crash", "node": "n3", "restart_after": "60s"}]},
    {"name": "crashloop-no-register", "about": "a crash loop whose runs never register: lost (restart) at "
     "every start", "subject": "n3",
     "timeline": [{"at": "1m", "event": "agent_crashloop", "node": "n3", "for": "6m", "registers": False}]},
    {"name": "graceful-reboot", "about": "a planned reboot with Deregister",
     "subject": "n3", "timeline": [{"at": "1m", "event": "reboot", "node": "n3", "for": "3m"}]},
    {"name": "reboot-never-returns", "about": "a planned reboot with Deregister; the node stays down and reads "
     "lost (departure_expired) once the fact is older than the bound", "subject": "n3",
     "cluster": {"duration": "36m"}, "timeline": [{"at": "1m", "event": "reboot", "node": "n3", "for": "1h"}]},
    {"name": "node-hang-reboot", "about": "the node hangs and is rebooted 5 m later",
     "subject": "n3", "timeline": [{"at": "1m", "event": "node_hang", "node": "n3", "for": "5m"}]},
    {"name": "hang-pod-force-deleted", "about": "the node hangs; its agent pod is force-deleted, the new one "
     "cannot start until the node is back: lost (node_silent), planned at the last registration",
     "subject": "n3",
     "timeline": [{"at": "1m", "event": "node_hang", "node": "n3", "for": "10m"},
                  {"at": "4m", "event": "agent_pending", "node": "n3", "for": "8m"}]},
    {"name": "pod-never-starts", "about": "a new agent pod on a healthy node never starts",
     "subject": "n3", "timeline": [{"at": "1m", "event": "agent_pending", "node": "n3"}]},
    {"name": "cordon-agent-removed", "about": "cordoned on a Ready node (order before), then the agent pod "
     "leaves for good", "subject": "n3",
     "timeline": [{"at": "1m", "event": "cordon", "node": "n3"},
                  {"at": "2m", "event": "agent_removed", "node": "n3"}]},
    {"name": "cordon-then-reboot", "about": "cordoned on a Ready node, then a graceful reboot: maintenance "
     "while it is down, no bound", "subject": "n3", "cluster": {"duration": "40m"},
     "timeline": [{"at": "1m", "event": "cordon", "node": "n3", "for": "38m"},
                  {"at": "2m", "event": "reboot", "node": "n3", "for": "35m"}]},
    {"name": "hang-then-cordon", "about": "the node hangs, then is cordoned (order after): no maintenance",
     "subject": "n3",
     "timeline": [{"at": "1m", "event": "node_hang", "node": "n3", "for": "10m"},
                  {"at": "4m", "event": "cordon", "node": "n3", "for": "10m"}]},
    {"name": "kubelet-down", "about": "only the kubelet dies; the agent keeps running",
     "subject": "n3", "timeline": [{"at": "1m", "event": "kubelet_down", "node": "n3", "for": "3m"}]},
    {"name": "crashloop-then-notready", "about": "a crash loop, then the node goes NotReady",
     "subject": "n3",
     "timeline": [{"at": "1m", "event": "agent_crashloop", "node": "n3", "for": "8m", "registers": False},
                  {"at": "4m", "event": "kubelet_down", "node": "n3", "for": "3m"}]},
    {"name": "leader-failover", "about": "the leader crashes, the standby takes over",
     "subject": "n3", "timeline": [{"at": "2m", "event": "controller_crash", "replica": "leader"}]},
    {"name": "leader-node-hang", "about": "the leader's node hangs; the new leader never hears from it",
     "subject": "n1", "timeline": [{"at": "1m", "event": "node_hang", "node": "n1", "for": "8m"}]},
    {"name": "rollout", "about": "the DaemonSet replaces every agent pod",
     "subject": "n3", "timeline": [{"at": "1m", "event": "rollout"}]},
    {"name": "node-remove", "about": "a drained node is removed", "subject": "n3",
     "timeline": [{"at": "6m", "event": "node_remove", "node": "n3"}]},
    {"name": "node-add", "about": "a node joins; its agent image takes 60 s to pull",
     "subject": "n4", "timeline": [{"at": "1m", "event": "node_add", "node": "n4"}]},
]


class Recorder(sim.World):
    """The world with the subject's presence inputs and export taken after each presence pass."""

    def __init__(self, sc, subject):
        super().__init__(sc)
        self.subject = subject
        self.ticks = []
        self.first_sync = None
        self._last = None
        self._leader = None

    def presence(self, t):
        super().presence(t)
        n = self.subject
        if not (self.leader is not None and self.synced(t) and self.tl.degraded_reason(t) is None
                and self.tl.node_exists(n, t) and n in self.np):
            return
        t0 = self.sc.t0
        failover = self._leader is not None and self.leader is not self._leader
        if self._leader is None:
            self.first_sync = self.synced_at - t0
        self._leader = self.leader
        reg = {v[0] for v in self.registry.values()}
        facts = {uid: at for uid, at in self.departed_rec.values()}
        pods = []
        for p in self.api_pods(n, t):
            pods.append({k: (v - t0 if k in PODTIMES and v is not None else v)
                         for k, v in p.items() if not (k == "ip" and v is None)})
        node = self.api_node(n, t)
        np = self.np[n]
        want = {"agent": np["agent"] or "-", "reason": np["reason"], "pod": np["pod"], "planned": np["planned"],
                "maintenance": np["maintenance"]}
        if np["departed_since"] is not None:
            want["departed_since"] = np["departed_since"] - t0
        if self.cordons.get(n):
            want["cordon"] = self.cordons[n]
        tick = {"t": t - t0, "node": node, "pods": pods, "want": want}
        if n in reg:
            tick["registered"] = self.reg_uid[n]
        f = {p["uid"]: facts[p["uid"]] - t0 for p in pods if p["uid"] in facts}
        if f:
            tick["facts"] = f
        key = json.dumps({**tick, "t": None, "leader": self.synced_at}, sort_keys=True)
        if failover:
            tick["failover"] = True
        last = self._last
        if last is None or last[0] != key:
            if last is not None and last[1]["t"] != t - t0 - 1 and last[2] is not None:
                self.ticks.append(last[2])
            self.ticks.append(tick)
            self._last = (key, tick, None)
        else:
            self._last = (key, last[1], tick)


def scenario(case):
    return sim.Scenario.from_dict({"name": case["name"], "model": "3.0",
                                   "cluster": {**CLUSTER, **case.get("cluster", {})},
                                   "timeline": case["timeline"], "expect_silent": True})


def run_case(case):
    w = Recorder(scenario(case), case["subject"]).run()
    return {"id": case["name"], "row": "sim", "doc": case["about"], "synced_at": w.first_sync,
            "timeline": case["timeline"], "ticks": w.ticks}


def sim_part():
    c = sim.Cluster(CLUSTER, "3.0")
    return {"doc": "written by hack/alert-sim/presence_golden.py from sim.py; subject node written as n",
            "cluster": CLUSTER, "grace_s": c.lost_grace, "bound_s": c.departure_bound,
            "cases": [run_case(c) for c in CASES]}


def load():
    with open(GOLDEN) as f:
        return json.load(f)


def dumps(doc):
    return json.dumps(doc, indent=1, sort_keys=True) + "\n"


def replay(case, grace, bound):
    """Every tick of a card case through sim.presence_tick, as TestPresenceGolden's goldenReplay runs
    it through the controller: one leader, a new one with an empty cache at a failover tick, the stored
    cordon orders kept. Returns the want of each tick in the golden's form."""
    synced, cordon, cached = case["synced_at"], None, None
    out = []
    for tk in case["ticks"]:
        if tk.get("failover"):
            synced, cached = tk["t"], None
        pods = [{"deletion": None, "started_at": None, "last_started_at": None, **p} for p in tk["pods"] or ()]
        np, cordon, cached = sim.presence_tick(
            tk["node"], pods, tk.get("registered") or None, tk.get("facts") or {}, synced, tk["t"], grace,
            case.get("bound_s") or bound, cordon, cached)
        w = {"agent": np["agent"] or "-", "reason": np["reason"], "pod": np["pod"], "planned": np["planned"],
             "maintenance": np["maintenance"]}
        if np["departed_since"] is not None:
            w["departed_since"] = np["departed_since"]
        if cordon:
            w["cordon"] = cordon
        out.append(w)
    return out


if __name__ == "__main__":
    doc = load() if os.path.exists(GOLDEN) else {}
    doc["sim"] = sim_part()
    with open(GOLDEN, "w") as f:
        f.write(dumps(doc))
    print(f"wrote the sim part of {GOLDEN}")
