"""Discrete-time model of kconmon-ng agents, controller and the metrics pipeline, for alert-rule tests.

The world ticks once a second. Agents probe on fixed phases (no jitter), heartbeat the controller
leader, get evicted by TTL and re-register with backoff; Prometheus scrapes every target once an interval
and writes staleness markers when a scrape fails or a target leaves service discovery. The result is
the set of series a TSDB would hold; gen.py turns it into promtool and vmalert-tool test files.

Two behaviour models:
  2.5.2  the released code: the plan is built from registered agents only, so an evicted agent
         drops out of every peer list and its probes stop.
  3.0    the 3.0 alerting design, sections 3.1-3.3: per-node agent state from Kubernetes objects (registered,
         lost, departed, absent, not_expected), lost nodes stay in the plan, Deregister is retried
         until ACK and persisted per pod UID, node-keyed registry, HA controller, the new series of
         the 3.0 metrics contract next to all 2.5.2 series.

Constants without a code or spec source are named defaults on Cluster, overridable per scenario.
README.md lists every constant with its source.
"""
from __future__ import annotations

import hashlib
import itertools
import math
import os
import re
from collections import defaultdict

import yaml

FOREVER = 10 ** 9
STALE = "stale"
MODELS = ("2.5.2", "3.0")

# 2.5.2 code constants (agent.go, controller.go, registry.go, grpc_client.go, election.go).
HB = 5
TTL = 30
SWEEP = 15
SWEEP_PHASE = 7
DEPARTED_GRACE = 600
REJOIN = 30
KEEPALIVE = 15
LEASE_GRACEFUL = 2
LEASE_CRASH = 17
LEADER_START = 2
READY_ANYWAY = 30
PROBE = 5
PMTU = 60
UDP_PACKETS = 5
EXTERNAL = 30
GRACEFUL_EXIT = 2
# 3.0 additions (spec 3.1); the numbers the spec leaves open are named here.
INFORMER_SYNC = 2
# informerSyncTimeout: how long a new leader waits for informers that do not sync (not refused ones).
INFORMER_SYNC_TIMEOUT = 30
# stepDownWindow: how long a leader goes on taking departures after SIGTERM.
STEPDOWN_WINDOW = 2
TERMINATION_GRACE = 30
KUBELET_READY_AFTER_BOOT = 10
# config.checkers.dns.interval since 3.0 (2.5.2 looked up every PROBE).
DNS = 1
# agent.flap.minBreakRounds: a break of the agent's peer probing this many rounds long counts long.
MIN_BREAK_ROUNDS = 5
# config.checkers.uplink (internal/checker/uplink): one burst of UPLINK_PACKETS echoes per target every
# UPLINK; the gateway is looked up again every GW_REDISCOVER, every GW_RETRY while there is none or
# while a new address waits for the second lookup that confirms it (discovery.go).
UPLINK = 5
UPLINK_PACKETS = 10
GW_REDISCOVER = 600
GW_RETRY = 60
# 3.0 controller: a leader that has heard no agent for two agent TTLs while agent pods run hands the Lease
# back (peerview.go agentsUnheard, owner call 3 of cards/presence.md) and rests 2 x leaseDuration before it
# contends again (election.go); a replica that handed back stays damped for HANDBACK_DAMPING until it hears
# an agent (handBackDamped, W1-g3). Off by default (Cluster lease_handback), see the README.
LEASE_DURATION = 15
HANDBACK_REST = 2 * LEASE_DURATION
HANDBACK_DAMPING = 1800
# The dead-endpoint dial of Fable Go review B1 (hack/alert-sim-dead probe): after a leader's node dies, the
# dead replica stays a Service endpoint until the node is NotReady + DEAD_ENDPOINT_LINGER; an attempt that
# lands on it costs the dial plus the backoff. F10's agent dial: 0.06% of the attempts, 6.5 s.
DEAD_ENDPOINT_LINGER = 5
DEAD_SHARE_F10 = 0.0006
DEAD_DIAL_F10 = 6.5

CHECKERS = ("tcp", "udp", "icmp")
# Checkers that are not pair probes: cluster.checkers takes them too, the pair logic never reads them.
LOCAL_CHECKERS = ("uplink",)
TCP_REASONS = ("timeout", "refused", "reset", "unreachable", "readiness_timeout", "readiness_status", "other")
AGENT_STATES = ("registered", "lost", "departed", "absent", "not_expected")
POD_STATES = ("ready", "not_ready", "crashloop", "pending", "none")
DEGRADED_REASONS = ("forbidden", "unsynced", "store")
PREFIX = "kconmon_ng"


FAMILIES_252 = frozenset({
    "up", "process_start_time_seconds",
    f"{PREFIX}_tcp_results_total", f"{PREFIX}_udp_results_total", f"{PREFIX}_icmp_results_total",
    f"{PREFIX}_pmtu_results_total", f"{PREFIX}_udp_packet_loss_ratio", f"{PREFIX}_pmtu_bytes",
    f"{PREFIX}_probe_intended", f"{PREFIX}_zone_tcp_results_total", f"{PREFIX}_zone_udp_results_total",
    f"{PREFIX}_zone_icmp_results_total", f"{PREFIX}_zone_pmtu_results_total",
    f"{PREFIX}_zone_udp_packets_sent_total", f"{PREFIX}_zone_udp_packets_received_total",
    f"{PREFIX}_zone_icmp_packets_sent_total", f"{PREFIX}_zone_icmp_packets_received_total",
    f"{PREFIX}_dns_results_total", f"{PREFIX}_external_results_total",
    f"{PREFIX}_controller_leader", f"{PREFIX}_controller_expected_agents",
    f"{PREFIX}_controller_registered_agents", f"{PREFIX}_controller_external_agents",
})
FAMILIES_30 = FAMILIES_252 | {
    f"{PREFIX}_udp_packets_sent_total", f"{PREFIX}_udp_packets_received_total", f"{PREFIX}_tcp_failures_total",
    f"{PREFIX}_agent_sched_latency_p99_seconds", f"{PREFIX}_agent_cpu_throttled_ratio",
    f"{PREFIX}_agent_cpu_pressure_some_ratio", f"{PREFIX}_node_ready", f"{PREFIX}_node_schedulable",
    f"{PREFIX}_node_agent", f"{PREFIX}_node_agent_pod", f"{PREFIX}_controller_informer_synced",
    f"{PREFIX}_controller_state_store_errors_total", f"{PREFIX}_controller_degraded",
    f"{PREFIX}_node_maintenance", f"{PREFIX}_node_agent_departed_since_seconds",
    f"{PREFIX}_agent_container_started_seconds", f"{PREFIX}_pair_order", f"{PREFIX}_zone_pair_order",
    f"{PREFIX}_agent_peer_breaks_total", f"{PREFIX}_agent_peer_breaks_long_total",
    f"{PREFIX}_pmtu_probe_bytes", f"{PREFIX}_agent_pmtu_probe_bytes",
    f"{PREFIX}_uplink_packets_sent_total", f"{PREFIX}_uplink_packets_received_total",
    f"{PREFIX}_peer_packets_sent_total", f"{PREFIX}_peer_packets_received_total",
    f"{PREFIX}_uplink_target_info", f"{PREFIX}_uplink_bursts_dropped_total",
    f"{PREFIX}_external_target_via",
}


def families(model):
    """Every metric name the model can emit. A rule reading anything else would be tested against
    silence; gen.py refuses that unless README allow-lists the family."""
    return {"2.5.2": FAMILIES_252, "3.0": FAMILIES_30}[model]


class SpecError(ValueError):
    pass


def h(*parts):
    return int(hashlib.md5("/".join(map(str, parts)).encode()).hexdigest()[:8], 16)


def prand(*parts):
    return (h(*parts) % 1000003) / 1000003.0


def dur(v):
    """Seconds from 45, '45s', '14m30s', '1h', '-2m', '1h10m0s' or '1d3h' (the forms promtool prints)."""
    if isinstance(v, bool):
        raise ValueError(f"bad duration {v!r}")
    if isinstance(v, (int, float)):
        return int(v)
    s = str(v).strip()
    neg = s.startswith("-")
    body = s.lstrip("+-")
    parts = re.findall(r"(\d+(?:\.\d+)?)(ms|d|h|m|s)", body)
    if not parts or "".join(a + b for a, b in parts) != body:
        raise ValueError(f"bad duration {v!r}")
    total = sum(float(a) * {"d": 86400, "h": 3600, "m": 60, "s": 1, "ms": 0.001}[b] for a, b in parts)
    return -int(round(total)) if neg else int(round(total))


def fmt(sec):
    sign = "-" if sec < 0 else ""
    sec = abs(int(sec))
    hrs, rest = divmod(sec, 3600)
    mins, secs = divmod(rest, 60)
    out = (f"{hrs}h" if hrs else "") + (f"{mins}m" if mins else "") + (f"{secs}s" if secs else "")
    return sign + (out or "0s")


def within(t, ivs):
    return any(a <= t < b for a, b in ivs)


def _until(at, p, key="for"):
    v = p.get(key)
    if v is None or v == "end":
        return FOREVER
    return at + dur(v)


def _as_list(v):
    if v is None:
        return []
    return [str(x) for x in v] if isinstance(v, (list, tuple)) else [str(v)]


def _check_keys(d, allowed, where):
    if not isinstance(d, dict):
        raise SpecError(f"{where}: expected a mapping, got {type(d).__name__}")
    extra = set(d) - set(allowed)
    if extra:
        raise SpecError(f"{where}: unknown keys {sorted(extra)} (allowed: {sorted(allowed)})")


# ---------------------------------------------------------------------------------------------
# Scenario DSL
# ---------------------------------------------------------------------------------------------

class Cluster:
    KEYS = {"nodes", "zones", "zone_layout", "topology", "hostNetwork", "detail", "scrape", "eval", "dedup",
            "warmup", "duration", "controller", "prometheus", "coredns", "mtu", "node_grace", "lost_grace",
            "evict_grace", "eval_phase", "external_targets", "external_interval", "external_agents", "probers_per_node",
            "auto_threshold", "sparse", "checkers", "scrape_phase", "vmalert_phase", "departure_bound",
            "no_pair_order", "node_mtu", "segments", "anchors", "lease_handback", "handback_damping",
            "dead_endpoint", "loss_seed_warmup"}
    # The e2e stand's measured numbers (Fable evidence review, rows 4-5): NotReady 53-67 s after a node
    # stops, lost at the eviction, and Prometheus groups that never evaluate at the start of their
    # interval. A scenario about the older calibration sets node_grace 40s, evict_grace 30s, eval_phase 0s.
    STAND_NODE_GRACE = "50s"
    STAND_EVICT_GRACE = "0s"
    # kconmon-records was split out of kconmon-alerts after the stand was measured. By default its records
    # reach the alerts as they did inside that group: Prometheus at the alerts' phase, first (the file order),
    # so at once; vmalert after the alerts, so an evaluation late, which its write-back gives in production in
    # any order. A phase that names kconmon-alerts and not kconmon-records was written for the alert path
    # before the split and keeps that meaning (RECORDS_AFTER). The O9 axis takes the other orders.
    STAND_EVAL_PHASE = {"kconmon-alerts": "21s", "kconmon-verdicts": "8s"}
    STAND_VMALERT_PHASE = {"kconmon-records": "1s", "kconmon-slow": "2s"}
    # How far after kconmon-alerts an inherited kconmon-records phase sits: Prometheus 0 (the same phase, and
    # the file order puts the records first), vmalert half a second (after the alerts, and before any other
    # group, whose phases are whole seconds).
    RECORDS_AFTER = {"eval_phase": 0, "vmalert_phase": 0.5}

    def __init__(self, spec, model):
        spec = dict(spec or {})
        _check_keys(spec, self.KEYS, "cluster")
        nodes = spec.get("nodes", 7)
        if isinstance(nodes, int):
            width = len(str(nodes))
            self.nodes = [f"n{i}" if nodes < 10 else f"n{i:0{width}d}" for i in range(1, nodes + 1)]
        else:
            self.nodes = [str(n) for n in nodes]
        if len(set(self.nodes)) != len(self.nodes) or len(self.nodes) < 2:
            raise SpecError("cluster.nodes: need at least 2 distinct nodes")
        self.index = {n: i for i, n in enumerate(self.nodes)}
        zones = spec.get("zones", 0)
        layout = spec.get("zone_layout", "block")
        if isinstance(zones, dict):
            self.zone = {}
            for z, members in zones.items():
                for n in _as_list(members):
                    if n not in self.index:
                        raise SpecError(f"cluster.zones: {n!r} is not a cluster node")
                    if n in self.zone:
                        raise SpecError(f"cluster.zones: {n!r} is in two zones")
                    self.zone[n] = str(z)
            missing = [n for n in self.nodes if n not in self.zone]
            if missing:
                raise SpecError(f"cluster.zones: nodes without a zone: {missing}")
        elif int(zones) <= 0:
            self.zone = {n: "" for n in self.nodes}
        else:
            z = int(zones)
            size = math.ceil(len(self.nodes) / z)
            if layout == "block":
                self.zone = {n: f"z{i // size + 1}" for i, n in enumerate(self.nodes)}
            elif layout == "interleave":
                self.zone = {n: f"z{i % z + 1}" for i, n in enumerate(self.nodes)}
            else:
                raise SpecError(f"cluster.zone_layout: {layout!r} is not block|interleave")
        self.topology = spec.get("topology", "full")
        if self.topology not in ("full", "sparse"):
            raise SpecError(f"cluster.topology: {self.topology!r} is not full|sparse")
        self.host_network = bool(spec.get("hostNetwork", False))
        self.plane = "host" if self.host_network else "pod"
        self.detail = spec.get("detail", "full")
        if self.detail not in ("full", "counters-only", "zone-only"):
            raise SpecError(f"cluster.detail: {self.detail!r}")
        self.scrape = dur(spec.get("scrape", "15s"))
        self.eval = dur(spec.get("eval", "30s"))
        self.dedup = dur(spec.get("dedup", 0))
        self.warmup = dur(spec.get("warmup", "70m"))
        # A young-history replay can keep the base scenario's random packet stream.
        # Only seeded loss draws use this clock. Real probes, events and scrapes still run at t.
        self.loss_seed_offset = dur(spec.get("loss_seed_warmup", self.warmup)) - self.warmup
        self.duration = dur(spec.get("duration", "75m"))
        for name, v in (("scrape", self.scrape), ("eval", self.eval)):
            if v <= 0 or self.warmup % v:
                raise SpecError(f"cluster.warmup must be a multiple of {name} ({fmt(v)})")
        # How far into its interval a rule group evaluates: one duration for every group, or
        # {kconmon-alerts: 21s, kconmon-verdicts: 8s, default: 0s}. Only Prometheus sees it: its subquery
        # points sit on multiples of the step since the epoch, so a group evaluating later than that
        # reads the newest point's records one evaluation late (gen.phase_shift), and a group reads the
        # records another group wrote in the same interval only if that one evaluates first. vmalert
        # aligns its query time to the interval and has no phase.
        # The stand's phase is the default; a phase past a shorter evaluation interval is taken modulo it.
        ph = spec.get("eval_phase", self.STAND_EVAL_PHASE if "eval_phase" not in spec else 0)
        self.eval_phase = self._phases(ph, "eval_phase", self.eval, wrap="eval_phase" not in spec)
        # vmalert: how far into its interval each group starts, the same shape. vmalert aligns its query
        # time to the interval, so only the order counts: a group reads the records of a group that starts
        # later in the interval one evaluation late, and its own group's records too (vmalert-tool runs the
        # groups in file order, and the rules copy puts them in this order). Default: STAND_VMALERT_PHASE, the
        # file order with kconmon-records moved after kconmon-alerts.
        self.vmalert_phase = self._phases(spec.get("vmalert_phase", self.STAND_VMALERT_PHASE), "vmalert_phase",
                                          self.eval)
        # When in its interval each target is scraped: one duration, or {default, agents, controller,
        # external, <node>} (a node's key is its agent's target). Default: every target at phase 0.
        sp = spec.get("scrape_phase", 0)
        sp = dict(sp) if isinstance(sp, dict) else {"default": sp}
        for k in sp:
            if k not in ("default", "agents", "controller", "external") and k not in self.index \
                    and k not in _as_list(spec.get("external_agents")):
                raise SpecError(f"cluster.scrape_phase: {k!r} is not default|agents|controller|external|<node>")
        self.scrape_phase = self._phases(sp, "scrape_phase", self.scrape)
        ctrl = dict(spec.get("controller") or {})
        _check_keys(ctrl, {"replicas", "nodes"}, "cluster.controller")
        default_replicas = 1 if model == "2.5.2" else 2
        raw = ctrl.get("replicas", default_replicas)
        try:
            replicas = int(raw)
        except (TypeError, ValueError, OverflowError):
            raise SpecError("cluster.controller.replicas: expected a positive integer") from None
        if replicas < 1 or isinstance(raw, bool) or (isinstance(raw, float) and not raw.is_integer()):
            raise SpecError("cluster.controller.replicas: expected a positive integer")
        if "nodes" in ctrl:
            self.ctrl_nodes = _as_list(ctrl["nodes"])
            if not self.ctrl_nodes:
                raise SpecError("cluster.controller.nodes: expected at least one node")
            if "replicas" in ctrl and replicas != len(self.ctrl_nodes):
                raise SpecError("cluster.controller: replicas and nodes disagree")
        else:
            if replicas > len(self.nodes):
                raise SpecError("cluster.controller.replicas: too many replicas for default placement")
            self.ctrl_nodes = self.nodes[:replicas]
        self.prom_node = str(spec.get("prometheus", self.nodes[1]))
        self.dns_nodes = _as_list(spec.get("coredns", self.nodes[:2]))
        for n in self.ctrl_nodes + [self.prom_node] + self.dns_nodes:
            if n not in self.index:
                raise SpecError(f"cluster: placement on unknown node {n!r}")
        self.mtu = int(spec.get("mtu", 1450))
        # The size a node probes its peers at (its route MTU) where it differs from the cluster's.
        self.node_mtu = {str(k): int(v) for k, v in (spec.get("node_mtu") or {}).items()}
        for n in self.node_mtu:
            if n not in self.index:
                raise SpecError(f"cluster.node_mtu: unknown node {n!r}")
        # NodeReady grace: one duration, or {default: 50s, n3: 40s} for nodes whose kubelet lease the
        # node controller times out at different moments (each node runs its own lease timer, so nodes
        # that stop together turn NotReady up to a lease period apart).
        ng = spec.get("node_grace", self.STAND_NODE_GRACE)
        if isinstance(ng, dict):
            ng = dict(ng)
            default = dur(ng.pop("default", self.STAND_NODE_GRACE))
            for n in ng:
                if n not in self.index:
                    raise SpecError(f"cluster.node_grace: {n!r} is not a cluster node")
            self.node_grace_of = {n: dur(ng.get(n, default)) for n in self.nodes}
        else:
            self.node_grace_of = {n: dur(ng) for n in self.nodes}
        self.node_grace = max(self.node_grace_of.values())
        self.lost_grace = dur(spec.get("lost_grace", "30s"))
        # controller.presence.departureBound: a departure fact holds this long outside ordered maintenance.
        self.departure_bound = dur(spec.get("departure_bound", "30m"))
        # The model's wait after an eviction before lost. The controller counts the grace only from its
        # own sync, the pod's creation and the container's start (spec 3.1), so a running agent that
        # stops is lost at its eviction: 0s is the controller and the default.
        self.evict_grace = dur(spec.get("evict_grace", self.STAND_EVICT_GRACE))
        # A name, or {name, via: gateway|local}: whether the agents reach the target through their uplink
        # gateway (kconmon_ng_external_target_via). Default gateway, as for anything outside the cluster.
        self.external_targets, self.external_via = [], {}
        for x in spec.get("external_targets") or []:
            if isinstance(x, dict):
                _check_keys(x, {"name", "via"}, "cluster.external_targets[]")
                name, via = str(x.get("name", "")), x.get("via", "gateway")
                if not name or via not in ("gateway", "local"):
                    raise SpecError(f"cluster.external_targets: {x!r} needs a name and via gateway|local")
            else:
                name, via = str(x), "gateway"
            self.external_targets.append(name)
            self.external_via[name] = via
        # An operator-defined external target sets its own interval: a sparse one sits past the fast window.
        # controller.leaseHandBack: the 3.0 leader that hears no agent while their pods run gives the Lease up.
        # Off unless a scenario asks, so the pins of scenarios made before the model had it stay as they are.
        self.lease_handback = spec.get("lease_handback", False)
        if not isinstance(self.lease_handback, bool):
            raise SpecError(f"cluster.lease_handback: true or false, got {self.lease_handback!r}")
        self.handback_damping = dur(spec.get("handback_damping", HANDBACK_DAMPING))
        # Fable Go B1: {share: 0.5, dial: 20s, old: 1.0}: the share of the register attempts of the agents on
        # the 2.x dial (`old` of the fleet; the rest dial as F10 does) that land on the dead replica while it is
        # still a Service endpoint, and what such an attempt costs. Off unless a scenario asks.
        de = spec.get("dead_endpoint")
        if de is not None:
            de = dict(de)
            _check_keys(de, {"share", "dial", "old"}, "cluster.dead_endpoint")
            de = {"share": float(de.get("share", 0.5)), "dial": dur(de.get("dial", "20s")),
                  "old": float(de.get("old", 1.0))}
            if not all(0 <= de[k] <= 1 for k in ("share", "old")):
                raise SpecError("cluster.dead_endpoint: share and old are fractions in [0, 1]")
        self.dead_endpoint = de
        self.external_interval = dur(spec.get("external_interval", EXTERNAL))
        if self.external_interval < EXTERNAL:
            raise SpecError(f"external_interval {self.external_interval}s is under the {EXTERNAL}s phase spread")
        self.external_agents = _as_list(spec.get("external_agents"))
        self.probers = int(spec.get("probers_per_node", DEFAULT_PROBERS_PER_NODE))
        # topology.sparse.autoThreshold: a sparse fleet smaller than this is full mesh (0: no floor).
        self.auto_threshold = int(spec.get("auto_threshold", 0))
        sparse = dict(spec.get("sparse") or {})
        _check_keys(sparse, {"ringDegree", "zoneChords"}, "cluster.sparse")
        self.ring = int(sparse.get("ringDegree", 2))
        self.chords = int(sparse.get("zoneChords", 2))
        checkers = dict(spec.get("checkers") or {})
        _check_keys(checkers, set(CHECKERS + LOCAL_CHECKERS), "cluster.checkers")
        for k, v in checkers.items():
            if not isinstance(v, bool):
                raise SpecError(f"cluster.checkers.{k}: true or false, got {v!r}")
        # config.checkers.<name>.enabled: a disabled checker writes none of its series.
        self.checkers = {k: checkers.get(k, True) for k in CHECKERS + LOCAL_CHECKERS}
        self._uplink(spec)
        # Agents without pair_order and zone_pair_order, as an agent older than 3.0: a list of nodes, or
        # {node: at} for the agent runs that started before `at` (a run started at or after it has them).
        npo = spec.get("no_pair_order") or {}
        if isinstance(npo, dict):
            self.no_pair_order = {str(n): self.warmup + dur(v) for n, v in npo.items()}
        else:
            self.no_pair_order = {n: FOREVER for n in _as_list(npo)}
        for n in self.no_pair_order:
            if n not in self.index:
                raise SpecError(f"cluster.no_pair_order: {n!r} is not a cluster node")

    def _uplink(self, spec):
        """Segments (the nodes behind one gateway) and anchors, for the uplink checker. Default: one
        segment s1 holding every node, no anchors (the chart's default)."""
        segs = spec.get("segments")
        if segs is None:
            segs = {"s1": list(self.nodes)}
        if not isinstance(segs, dict) or not segs:
            raise SpecError("cluster.segments: a map {segment: [nodes]} or {segment: {nodes, gateway}}")
        self.segment, self.segment_gateway = {}, {}
        for i, (s, v) in enumerate(segs.items()):
            s = str(s)
            if isinstance(v, dict):
                _check_keys(v, {"nodes", "gateway"}, f"cluster.segments.{s}")
                members, gw = _as_list(v.get("nodes")), str(v.get("gateway", f"198.51.100.{i + 1}"))
            else:
                members, gw = _as_list(v), f"198.51.100.{i + 1}"
            if gw in self.segment_gateway.values():
                raise SpecError(f"cluster.segments.{s}: gateway {gw} is another segment's")
            self.segment_gateway[s] = gw
            for n in members:
                if n not in self.index:
                    raise SpecError(f"cluster.segments: {n!r} is not a cluster node")
                if n in self.segment:
                    raise SpecError(f"cluster.segments: {n!r} is in two segments")
                self.segment[n] = s
        missing = [n for n in self.nodes if n not in self.segment]
        if missing:
            raise SpecError(f"cluster.segments: nodes without a segment: {missing}")
        anchors = spec.get("anchors") or []
        if isinstance(anchors, dict):
            self.anchors = {str(k): str(v) for k, v in anchors.items()}
        else:
            self.anchors = {str(a): f"203.0.113.{i + 1}" for i, a in enumerate(anchors)}
            if len(self.anchors) != len(anchors):
                raise SpecError("cluster.anchors: names must be unique")
        if "gateway" in self.anchors:
            raise SpecError("cluster.anchors: gateway is the gateway's own target name")
        # The discovery label of the gateway's info series: auto is route under hostNetwork, else a walk.
        self.gw_discovery = "route" if self.host_network else "trace"

    @staticmethod
    def _phases(ph, name, interval, wrap=False):
        out = {str(k): dur(v) for k, v in ph.items()} if isinstance(ph, dict) else {"default": dur(ph)}
        for g, v in out.items():
            if wrap:
                out[g] = v % interval
            elif not 0 <= v < interval:
                raise SpecError(f"cluster.{name}: {g} {fmt(v)} is not within [0, {fmt(interval)})")
        if "kconmon-alerts" in out and "kconmon-records" not in out:
            out["kconmon-records"] = out["kconmon-alerts"] + Cluster.RECORDS_AFTER[name]
        return out

    def target_phase(self, kind, node=None):
        """The scrape phase of one target: kind agent|controller|external, node its node (agent, external)."""
        p = self.scrape_phase
        group = {"agent": "agents", "ctrl": "controller", "ext": "external"}[kind]
        return p.get(node, p.get(group, p.get("default", 0))) if node is not None else p.get(group, p.get("default", 0))


class Scenario:
    KEYS = {"name", "description", "model", "pending", "source", "cluster", "timeline", "expect",
            "expect_silent", "expect_records", "ignore", "assert", "engines", "vmalert", "tags", "profiles",
            "slow_lag", "values", "console", "row", "known", "handover"}
    # What a profile may change. The expectation keys go together: a profile that names one of them
    # replaces all three, so a base expect_silent never meets a profile's expect.
    PROFILE_KEYS = KEYS - {"name", "model", "profiles", "source"}
    EXPECT_KEYS = {"expect", "expect_silent", "expect_records"}

    @classmethod
    def load(cls, spec):
        """A scenario file, or one of its profiles as FILE@PROFILE."""
        path, _, profile = spec.rpartition("@") if "@" in os.path.basename(spec) else (spec, "", "")
        with open(path) as f:
            d = yaml.safe_load(f)
        return cls.from_dict(d, path=path, profile=profile or None)

    @staticmethod
    def profiles_of(path):
        """The profile names a scenario file declares, in file order."""
        with open(path) as f:
            d = yaml.safe_load(f) or {}
        return list((d.get("profiles") or {}).keys())

    @classmethod
    def apply_profile(cls, d, profile, where):
        """The scenario dict d as its profile: cluster keys merge over the base cluster, every other
        key replaces the base one."""
        profiles = d.get("profiles") or {}
        if profile not in profiles:
            raise SpecError(f"{where}: no profile {profile!r} (profiles: {sorted(profiles)})")
        p = dict(profiles[profile] or {})
        _check_keys(p, cls.PROFILE_KEYS, f"{where}: profiles.{profile}")
        out = {k: v for k, v in d.items() if k != "profiles"}
        if cls.EXPECT_KEYS & set(p):
            for k in cls.EXPECT_KEYS:
                out.pop(k, None)
        for k, v in p.items():
            out[k] = {**(d.get("cluster") or {}), **(v or {})} if k == "cluster" else v
        return out

    @classmethod
    def from_dict(cls, d, path=None, profile=None):
        s = cls()
        _check_keys(d, cls.KEYS, path or "scenario")
        default_name = os.path.splitext(os.path.basename(path))[0] if path else None
        base_name = str(d.get("name") or default_name or "scenario")
        for name, p in (d.get("profiles") or {}).items():
            if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*", str(name)) or not isinstance(p, dict):
                raise SpecError(f"{base_name}: profiles.{name}: a name of letters, digits, '.', '_', '-' "
                                "mapping to the keys it changes")
        if profile is not None:
            d = cls.apply_profile(d, profile, base_name)
        s.path = path
        s.profile = profile
        s.name = base_name + (f"@{profile}" if profile else "")
        if "model" not in d:
            raise SpecError(f"{s.name}: model is required (2.5.2 or 3.0)")
        s.model = str(d["model"])
        if s.model not in MODELS:
            raise SpecError(f"{s.name}: model {s.model!r} is not one of {MODELS}")
        s.description = d.get("description", "")
        s.source = d.get("source", "")
        s.pending = bool(d.get("pending", False))
        # A known scenario states the right behaviour, which the rules do not have yet: it runs like a
        # pending one and names the backlog row that owns the gap.
        s.known = str(d["known"]) if d.get("known") else None
        if s.known:
            s.pending = True
        s.row = [str(r) for r in _as_list(d.get("row"))]
        s.cluster = Cluster(d.get("cluster"), s.model)
        s.t0 = s.cluster.warmup
        s.end = s.t0 + s.cluster.duration
        s.timeline = list(d.get("timeline") or [])
        s.expect = list(d.get("expect") or [])
        s.expect_silent = bool(d.get("expect_silent", False))
        s.expect_records = list(d.get("expect_records") or [])
        # Cross-alert hand-overs the episode oracle checks (gen.py handover_problems).
        s.handover = list(d.get("handover") or [])
        if s.expect_silent and s.expect:
            raise SpecError(f"{s.name}: expect_silent with a non-empty expect")
        # A scenario about recording rules may leave the alerts unasserted: without expect and
        # expect_silent no alert is checked at all.
        s.alerts_asserted = bool(s.expect_silent or s.expect)
        if not s.alerts_asserted and not s.expect_records:
            raise SpecError(f"{s.name}: declare expect, expect_silent: true or expect_records")
        s.ignore = _as_list(d.get("ignore"))
        a = dict(d.get("assert") or {})
        _check_keys(a, {"from", "to"}, f"{s.name}: assert")
        s.assert_from = s.t0 + dur(a.get("from", "-2m"))
        s.assert_to = s.end if a.get("to", "end") == "end" else s.t0 + dur(a["to"])
        s.engines = _as_list(d.get("engines")) or ["prometheus", "vmalert"]
        for e in s.engines:
            if e not in ("prometheus", "vmalert"):
                raise SpecError(f"{s.name}: unknown engine {e!r}")
        vm = dict(d.get("vmalert") or {})
        _check_keys(vm, {"evalDelay", "externalLabels"}, f"{s.name}: vmalert")
        s.vm_eval_delay = dur(vm.get("evalDelay", "30s"))
        # vmalert's -external.label: it lands on every record and alert vmalert writes, so a rule that
        # joins a record with a label-free vector can meet itself on one labelset.
        ext = vm.get("externalLabels") or {}
        if not isinstance(ext, dict) or not all(isinstance(k, str) and isinstance(v, str) for k, v in ext.items()):
            raise SpecError(f"{s.name}: vmalert.externalLabels maps label names to strings")
        if ext and s.expect_records:
            raise SpecError(f"{s.name}: vmalert.externalLabels with expect_records: the record "
                            "assertions do not carry the external labels")
        s.vm_external_labels = dict(ext)
        s.tags = _as_list(d.get("tags"))
        s.slow_lag = dur(d.get("slow_lag", 0))
        # Chart values the render of this scenario sets (dotted keys, as helm --set takes them), for the
        # properties of a non-default setting.
        vals = d.get("values") or {}
        if not isinstance(vals, dict):
            raise SpecError(f"{s.name}: values maps dotted chart keys to scalars")
        s.values = []
        for k, v in vals.items():
            if isinstance(v, (dict, list)) or v is None:
                raise SpecError(f"{s.name}: values.{k}: a scalar, got {v!r}")
            s.values.append(f"{k}={str(v).lower() if isinstance(v, bool) else v}")
        # Console rules beside the chart's, {alert: {template, for}}: gen.py adds them as the console's
        # own rule group, the template's expression read from testdata/console/<template>.promql.
        con = d.get("console") or {}
        if not isinstance(con, dict):
            raise SpecError(f"{s.name}: console maps alert names to {{template, for}}")
        s.console = []
        for name, spec in con.items():
            if not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", str(name)) or not isinstance(spec, dict):
                raise SpecError(f"{s.name}: console.{name}: an alert name mapping to {{template, for}}")
            _check_keys(spec, {"template", "for"}, f"{s.name}: console.{name}")
            if not re.fullmatch(r"[a-z][a-z0-9-]*", str(spec.get("template", ""))):
                raise SpecError(f"{s.name}: console.{name}.template: a console template kind, got "
                                f"{spec.get('template')!r}")
            s.console.append((str(name), str(spec["template"]), fmt(dur(spec.get("for", 0)))))
        return s


class Run:
    """One container run of an agent: one process, its counters live and die with it."""
    __slots__ = ("start", "end", "kind", "registers", "started", "dead", "began")

    def __init__(self, start, end=FOREVER, kind=None, registers=True):
        self.start, self.end, self.kind, self.registers = start, end, kind, registers
        self.started = False
        self.dead = False
        self.began = None   # when the process really started (the node may have been down at start)


class Pod:
    __slots__ = ("node", "name", "uid", "created", "deleted", "terminating", "runs")

    def __init__(self, node, name, created, runs):
        self.node, self.name, self.created = node, name, created
        self.uid = f"{name}@{created}"
        self.deleted = FOREVER
        self.terminating = FOREVER
        self.runs = runs


class CtrlRun:
    __slots__ = ("start", "end", "kind", "node", "name", "last_heard", "handed_at", "rest_until")

    def __init__(self, start, end, node, name, kind=None):
        self.start, self.end, self.node, self.name, self.kind = start, end, node, name, kind
        self.last_heard = None   # registry.LastHeard: the last Register or Heartbeat this replica took
        self.handed_at = None    # handedBackAt: when it last handed the Lease back
        self.rest_until = -1     # no contending before this (the pause after a hand-back)


class Timeline:
    """Compiles the scenario timeline into interval inputs and pod/controller run lists."""

    EVENTS = {
        "node_hang": ({"node"}, {"for", "recover", "restart_after"}),
        "node_isolate": ({"node"}, {"for", "except"}),
        "segment_isolate": ({"nodes"}, {"for"}),
        "pod_net_down": ({"node"}, {"for"}),
        "kubelet_down": ({"node"}, {"for"}),
        "iptables": ({"node", "direction"}, {"for", "scope", "established"}),
        "controller_cut": (set(), {"nodes", "for"}),
        "pair_block": ({"a", "b"}, {"for", "mode"}),
        "zone_partition": ({"zones"}, {"for"}),
        "loss": ({"pct"}, {"node", "pair", "src", "dst", "for", "protocols", "seed"}),
        "tcp_block": (set(), {"src", "dst", "for", "reason"}),
        "pmtu_hole": (set(), {"node", "pair", "zones", "mtu", "for", "both_directions"}),
        "pmtu_reduced": ({"mtu"}, {"node", "pair", "zones", "for", "both_directions"}),
        "node_mtu": ({"node", "mtu"}, {"for"}),
        "coredns_down": (set(), {"for"}),
        "dns_fail": ({"node"}, {"ratio", "for"}),
        "external_down": ({"target"}, {"nodes", "for"}),
        "controller_down": (set(), {"for"}),
        "controller_crash": (set(), {"replica", "restart_after"}),
        "controller_rollout": (set(), {"step"}),
        "controller_degraded": ({"reason"}, {"for"}),
        "agent_crash": ({"node"}, {"restart_after"}),
        "agent_crashloop": ({"node"}, {"for", "registers", "run"}),
        "agent_pending": ({"node"}, {"for"}),
        "agent_removed": ({"node"}, set()),
        "agent_overload": ({"node"}, {"for"}),
        "agent_hang": ({"node"}, {"for"}),
        "agent_starve": ({"node"}, {"for", "psi", "throttled", "sched", "probe_fail"}),
        "udp_send_fail": ({"src"}, {"dst", "for"}),
        "cordon": ({"node"}, {"for"}),
        "drain": ({"node"}, {"for"}),
        "reboot": ({"node"}, {"for", "deregister", "restart_after"}),
        "node_add": ({"node"}, {"pull", "cni_delay"}),
        "node_remove": ({"node"}, {"drained"}),
        "scrape_gap": (set(), {"for", "targets"}),
        "prometheus_down": (set(), {"for"}),
        "rule_hole": (set(), {"for", "groups", "mode"}),
        "rollout":(set(), {"maxUnavailable", "pull", "step"}),
        "external_agent_down": ({"agent"}, {"for"}),
        "external_agent_unscraped": ({"agent"}, {"for"}),
        "uplink_loss": ({"node", "pct"}, {"for", "pairs", "tcp_only_pairs", "anchor_pct", "seed", "seed_shift"}),
        "upstream_loss": ({"pct"}, {"nodes", "anchors", "for", "seed"}),
        "interseg_loss": ({"pct"}, {"segments", "protocols", "for", "seed"}),
        "anchor_down": ({"anchor"}, {"for"}),
        "anchor_blocked": (set(), {"anchors", "nodes", "for"}),
        "gateway_policed": ({"pct"}, {"node", "segment", "for", "seed"}),
        "gateway_silent": (set(), {"node", "segment", "for"}),
        "gateway_change": ({"address"}, {"node", "segment"}),
    }

    def __init__(self, sc):
        self.sc = sc
        c = self.c = sc.cluster
        self.exists = {n: [(0, FOREVER)] for n in c.nodes}
        self.down = defaultdict(list)          # node -> [(a, b, "off"|"freeze")]
        self.net_down = defaultdict(list)      # node -> [(a, b)]
        self.isolate = defaultdict(list)       # node -> [(a, b, except)]
        self.api_lost = defaultdict(list)      # node -> [(a, b)] kubelet cannot reach the API server
        self.links = defaultdict(list)         # frozenset(x, y) -> [(a, b)]
        self.rejects = defaultdict(list)       # frozenset(x, y) -> [(a, b)]: links cut with REJECT
        # node -> [(direction, scope, a, b, established)]: established says streams already open are cut too
        self.filters = defaultdict(list)
        self.ctrl_cut = []                     # (nodes|None, a, b): those agents cannot reach any controller replica
        self.tcp_block = []                    # (srcs|None, dsts|None, a, b, reason)
        self.loss = []                         # (nodes|None, pair|None, p, protocols, a, b, seed)
        self.pmtu = []                         # (src, dst, a, b, mtu)
        self.pmtu_red = []                     # (src, dst, a, b, mtu): ICMP frag-needed comes back
        self.node_mtu = []                     # (node, a, b, mtu): the node's probe size for a while
        self.dns_down = []
        self.dns_fail = defaultdict(list)      # node -> [(a, b, ratio)]
        self.ext_down = []                     # (target, nodes|None, a, b)
        self.cordon = defaultdict(list)
        self.scrape_fail = []                  # (targets, a, b)
        self.prom_down = []
        # (groups | "all", mode, a, b): rule groups the engines do not evaluate; gen.py writes the rules copy.
        self.rule_holes = []
        self.overload = defaultdict(list)
        self.hung = defaultdict(list)          # node -> [(a, b)]: the agent process stuck, its pod running
        # node -> [(a, b)]: a graceful shutdown (reboot) under way; a controller replica there steps down.
        self.shutting = defaultdict(list)
        self.starve = defaultdict(list)        # node -> [(a, b, params)]
        self.udp_send_fail = []                # (srcs, dsts|None, a, b)
        self.degraded = []                     # (reason, a, b)
        self.ext_agent_down = defaultdict(list)
        self.ext_agent_unscraped = defaultdict(list)
        # (nodes|None, kind gateway|anchor, anchors|None, p, a, b, seed, port): echo loss toward the uplink
        # targets; port marks a loss of the node's own port, which a gateway walk crosses too.
        self.uplink = []
        self.tcp_only = []                     # (nodes, ratio, a, b): TCP probes of these nodes' pairs fail
        self.gw_moves = []                     # (nodes, address, at): the gateway the route points at
        self.pods = {n: [Pod(n, f"agent-{n}", 0, [Run(0)])] for n in c.nodes}
        self.ctrl = [CtrlRun(0, FOREVER, n, f"ctrl-{i}") for i, n in enumerate(c.ctrl_nodes)]
        self._pod_seq = defaultdict(int)
        self._ctrl_seq = itertools.count(1)
        events = []
        for i, ev in enumerate(sc.timeline):
            if not isinstance(ev, dict) or "event" not in ev or "at" not in ev:
                raise SpecError(f"{sc.name}: timeline[{i}] needs at and event")
            name = ev["event"]
            if name not in self.EVENTS:
                raise SpecError(f"{sc.name}: timeline[{i}]: unknown event {name!r}")
            req, opt = self.EVENTS[name]
            params = {k: v for k, v in ev.items() if k not in ("at", "event")}
            _check_keys(params, req | opt, f"{sc.name}: timeline[{i}] {name}")
            if req - set(params):
                raise SpecError(f"{sc.name}: timeline[{i}] {name}: missing {sorted(req - set(params))}")
            self._validate(f"{sc.name}: timeline[{i}] {name}", name, params)
            events.append((sc.t0 + dur(ev["at"]), i, name, params))
        for at, _, name, params in sorted(events):
            getattr(self, "_ev_" + name)(at, params)

    def _validate(self, where, name, p):
        c = self.c
        for k in ("node", "nodes", "a", "b", "src", "dst", "pair", "except"):
            if k not in p:
                continue
            vals = _as_list(p[k])
            if k == "pair" and len(vals) != 2:
                raise SpecError(f"{where}: pair needs exactly two nodes, got {vals}")
            for n in vals:
                if n not in c.index:
                    raise SpecError(f"{where}: {k}: unknown node {n!r}")
        if "zones" in p:
            known = sorted({z for z in c.zone.values() if z})
            zones = _as_list(p["zones"])
            if not known:
                raise SpecError(f"{where}: zones given but the cluster has no zones")
            for z in zones:
                if z not in known:
                    raise SpecError(f"{where}: unknown zone {z!r} (zones: {known})")
            if len(set(zones)) < 2 or (name in ("pmtu_hole", "pmtu_reduced") and len(zones) != 2):
                raise SpecError(f"{where}: zones needs {'exactly ' if name in ('pmtu_hole', 'pmtu_reduced') else ''}two distinct zones")
        if "protocols" in p:
            bad = set(_as_list(p["protocols"])) - {"tcp", "udp", "icmp"}
            if bad:
                raise SpecError(f"{where}: unknown protocols {sorted(bad)}")
        if name == "scrape_gap" and isinstance(p.get("targets"), list):
            for n in _as_list(p["targets"]):
                if n not in c.index and n not in c.external_agents:
                    raise SpecError(f"{where}: targets: unknown node {n!r}")
        for k in ("anchor", "anchors"):
            for x in _as_list(p.get(k)) if k in p else ():
                if x not in c.anchors:
                    raise SpecError(f"{where}: {k}: {x!r} is not in cluster.anchors {sorted(c.anchors)}")
        for k in ("segment", "segments"):
            for x in _as_list(p.get(k)) if k in p else ():
                if x not in c.segment_gateway:
                    raise SpecError(f"{where}: {k}: unknown segment {x!r} (segments: {sorted(c.segment_gateway)})")
        if name in ("gateway_policed", "gateway_silent", "gateway_change") and ("node" in p) == ("segment" in p):
            raise SpecError(f"{where}: one of node or segment")
        if name == "interseg_loss" and "segments" in p and len(set(_as_list(p["segments"]))) < 2:
            raise SpecError(f"{where}: segments needs two distinct segments")
        if name == "uplink_loss":
            if p.get("tcp_only_pairs") is not None and p.get("pairs", True) is False:
                raise SpecError(f"{where}: tcp_only_pairs with pairs: false")
            r = p.get("tcp_only_pairs")
            if r is not None and (isinstance(r, bool) or not 0 < float(r) <= 1):
                raise SpecError(f"{where}: tcp_only_pairs is the share of TCP probes that fail, in (0, 1]")
            if not isinstance(p.get("pairs", True), bool):
                raise SpecError(f"{where}: pairs: true or false")

    # ---- queries
    def node_exists(self, n, t):
        return within(t, self.exists[n])

    def node_state(self, n, t):
        """gone | off (powered off, rebooting) | freeze (hung, state survives) | up."""
        if not within(t, self.exists[n]):
            return "gone"
        for a, b, kind in self.down.get(n, ()):
            if a <= t < b:
                return kind
        return "up"

    def node_ready(self, n, t):
        """Kubernetes NodeReady as the API server sees it."""
        g = self.c.node_grace_of.get(n, self.c.node_grace)
        for a, b, kind in self.down.get(n, ()):
            if a + g <= t < b + (KUBELET_READY_AFTER_BOOT if kind == "off" else 0):
                return False
        for a, b, _ in self.isolate.get(n, ()):
            if a + g <= t < b:
                return False
        for a, b in self.api_lost.get(n, ()):
            if a + g <= t < b:
                return False
        return True

    def node_silent(self, n, t):
        """NotReady because the kubelet stopped reaching the API server (Ready Unknown): the node is
        down or hung, isolated, or its kubelet cut off. A kubelet back from a boot that reports
        NotReady itself is not silent."""
        g = self.c.node_grace_of.get(n, self.c.node_grace)
        spans = [(a, b) for a, b, _ in self.down.get(n, ())] + [(a, b) for a, b, _ in self.isolate.get(n, ())]
        return any(a + g <= t < b for a, b in spans + list(self.api_lost.get(n, ())))

    def cordoned(self, n, t):
        return within(t, self.cordon.get(n, ()))

    def cordon_sight(self, n, t):
        """The node object in which a watcher first saw the cordon that holds at t: Ready in it, and
        whether the cordon was there before any watcher listed the node. None when not cordoned."""
        for a, b in self.cordon.get(n, ()):
            if a <= t < b:
                return {"cordon_ready": self.node_ready(n, a), "cordon_first_sight": a <= 0}
        return None

    def pod_at(self, n, t):
        for p in reversed(self.pods.get(n, ())):
            if p.created <= t < p.deleted:
                return p
        return None

    def scrape_failed(self, kind, node, t):
        for targets, a, b in self.scrape_fail:
            if a <= t < b and (targets == "all" or targets == kind or (isinstance(targets, list) and node in targets)):
                return True
        return False

    def tcp_blocked(self, s, d, t):
        for srcs, dsts, a, b, reason in self.tcp_block:
            if a <= t < b and (srcs is None or s in srcs) and (dsts is None or d in dsts):
                return reason
        return None

    def loss_p(self, s, d, t, proto):
        keep = 1.0
        for nodes, pair, p, protos, a, b, _ in self.loss:
            if not (a <= t < b) or proto not in protos:
                continue
            if isinstance(pair, tuple):
                if (s, d) == pair:
                    keep *= 1 - p
            elif pair is not None:
                if {s, d} == pair:
                    keep *= 1 - p
            else:
                for n in nodes:
                    if n in (s, d):
                        keep *= 1 - p
        return 1 - keep

    def loss_draw(self, seed, t):
        if isinstance(seed, tuple):
            seed, shift = seed
            t -= shift
        return seed, t + self.c.loss_seed_offset

    def loss_seed(self, s, d, t):
        for nodes, pair, p, protos, a, b, seed in self.loss:
            if a <= t < b:
                return seed
        return 0

    def pmtu_hole(self, s, d, t):
        for src, dst, a, b, mtu in self.pmtu:
            if a <= t < b and src == s and dst == d:
                return mtu
        return None

    def probe_size(self, n, t):
        for node, a, b, mtu in self.node_mtu:
            if a <= t < b and node == n:
                return mtu
        return None

    def pmtu_reduced(self, s, d, t):
        """The smallest size a reduction lets through the pair at t, None without one."""
        got = [mtu for src, dst, a, b, mtu in self.pmtu_red if a <= t < b and src == s and dst == d]
        return min(got) if got else None

    def dns_fail_ratio(self, n, t):
        r = 0.0
        for a, b, ratio in self.dns_fail.get(n, ()):
            if a <= t < b:
                r = max(r, ratio)
        return r

    def ext_failed(self, target, n, t):
        for tg, nodes, a, b in self.ext_down:
            if tg == target and a <= t < b and (nodes is None or n in nodes):
                return True
        return False

    def udp_unsent(self, s, d, t):
        """Every write of the UDP burst s -> d fails (EPERM from a local egress rule, a route gone):
        nothing goes on the wire, so neither packet counter moves and the probe still fails."""
        return any(a <= t < b and s in srcs and (dsts is None or d in dsts)
                   for srcs, dsts, a, b in self.udp_send_fail)

    def starved(self, n, t):
        for a, b, params in self.starve.get(n, ()):
            if a <= t < b:
                return params
        return None

    def degraded_reason(self, t):
        for reason, a, b in self.degraded:
            if a <= t < b:
                return reason
        return None

    def uplink_p(self, n, kind, name, t, port_only=False):
        """Round-trip loss of n's echoes to one uplink target: kind gateway or anchor, name the anchor's."""
        keep = 1.0
        for nodes, k, anchors, p, a, b, _, port in self.uplink:
            if a <= t < b and k == kind and (nodes is None or n in nodes) \
                    and (anchors is None or name in anchors) and (port or not port_only):
                keep *= 1 - p
        return 1 - keep

    def uplink_seed(self, n, t):
        for nodes, _, _, _, a, b, seed, _ in self.uplink:
            if a <= t < b and (nodes is None or n in nodes):
                return seed
        return 0

    def tcp_only_ratio(self, s, d, t):
        """The share of TCP probes between s and d that fail while their UDP and ICMP pass (uplink_loss
        with tcp_only_pairs: the TCP flows hash onto the lossy member of the node's link, the pings do not)."""
        r = 0.0
        for nodes, ratio, a, b in self.tcp_only:
            if a <= t < b and (s in nodes or d in nodes):
                r = 1 - (1 - r) * (1 - ratio)
        return r

    def gateway_of(self, n, t):
        """The address n's route points at: its segment's gateway, or the last gateway_change."""
        gw = self.c.segment_gateway[self.c.segment[n]]
        for nodes, addr, at in self.gw_moves:
            if at <= t and n in nodes:
                gw = addr
        return gw

    # ---- run bookkeeping
    def _cur_pod(self, n, at):
        p = self.pod_at(n, at)
        if p is None:
            raise SpecError(f"{self.sc.name}: no agent pod on {n} at {fmt(at - self.sc.t0)}")
        return p

    def _end_run(self, n, at, kind):
        p = self._cur_pod(n, at)
        for r in p.runs:
            if r.start <= at < r.end:
                r.end, r.kind = at, kind
                return p
        return p

    def _new_pod(self, n, created, runs):
        self._pod_seq[n] += 1
        p = Pod(n, f"agent-{n}-v{self._pod_seq[n] + 1}", created, runs)
        self.pods[n].append(p)
        return p

    def _replace_pod(self, n, at, start_after):
        old = self._end_run(n, at, "graceful")
        old.terminating = at
        old.deleted = at + GRACEFUL_EXIT
        self._new_pod(n, at + GRACEFUL_EXIT, [Run(at + GRACEFUL_EXIT + start_after)])

    def _leader_run(self, at):
        live = [r for r in self.ctrl if r.start <= at < r.end]
        return min(live, key=lambda r: (r.start, self.ctrl.index(r))) if live else None

    def _restart_ctrl(self, r, at, kind, back_at, node=None):
        r.end, r.kind = at, kind
        if back_at is not None:
            self.ctrl.append(CtrlRun(back_at, FOREVER, node or r.node, f"{r.name.split('~')[0]}~{next(self._ctrl_seq)}"))

    # ---- events
    def _ev_node_hang(self, at, p):
        n = str(p["node"])
        b = _until(at, p)
        recover = p.get("recover", "reboot")
        if recover == "resume":
            self.down[n].append((at, b, "freeze"))
            return
        if recover != "reboot":
            raise SpecError(f"node_hang.recover: {recover!r} is not reboot|resume")
        self.down[n].append((at, b, "off"))
        pod = self._end_run(n, at, "kill")
        if b < FOREVER:
            pod.runs.append(Run(b + dur(p.get("restart_after", "20s"))))

    def _ev_reboot(self, at, p):
        n = str(p["node"])
        b = at + dur(p.get("for", "3m"))
        if p.get("deregister", True):
            pod = self._end_run(n, at, "graceful")
            off = at + GRACEFUL_EXIT
            self.shutting[n].append((at, off))
        else:
            pod = self._end_run(n, at, "kill")
            off = at
        self.down[n].append((off, b, "off"))
        pod.runs.append(Run(b + dur(p.get("restart_after", "20s"))))

    def _ev_node_isolate(self, at, p):
        self.isolate[str(p["node"])].append((at, _until(at, p), set(_as_list(p.get("except")))))

    def _ev_segment_isolate(self, at, p):
        """A group of nodes cut from the rest of the cluster and from the API server; the members
        still reach each other (one switch or one provider segment)."""
        seg = set(_as_list(p["nodes"]))
        b = _until(at, p)
        for x in seg:
            self.api_lost[x].append((at, b))
            for y in self.c.nodes:
                if y not in seg:
                    self.links[frozenset((x, y))].append((at, b))

    def _ev_pod_net_down(self, at, p):
        self.net_down[str(p["node"])].append((at, _until(at, p)))

    def _ev_kubelet_down(self, at, p):
        """Only the kubelet dies: the node goes NotReady after the grace, its network and the agent
        keep working."""
        self.api_lost[str(p["node"])].append((at, _until(at, p)))

    def _ev_iptables(self, at, p):
        direction = p["direction"]
        scope = p.get("scope", "all")
        if direction not in ("ingress", "egress", "both") or scope not in ("all", "probes"):
            raise SpecError(f"iptables: direction {direction!r} / scope {scope!r}")
        established = p.get("established", False)
        if not isinstance(established, bool):
            raise SpecError(f"iptables.established: true or false, got {established!r}")
        self.filters[str(p["node"])].append((direction, scope, at, _until(at, p), established))

    def _ev_controller_cut(self, at, p):
        """The agents' route to the controller (Register, Heartbeat, Deregister and their open stream)
        is cut while probes between the nodes and Prometheus's scrapes work: a Service or NetworkPolicy
        that no replica answers through. nodes: the agents cut (default all)."""
        nodes = set(_as_list(p["nodes"])) if "nodes" in p else None
        self.ctrl_cut.append((nodes, at, _until(at, p)))

    def _ev_pair_block(self, at, p):
        mode = p.get("mode", "drop")
        if mode not in ("drop", "reject"):
            raise SpecError(f"pair_block.mode {mode!r} is not drop|reject")
        for x in _as_list(p["a"]):
            for y in _as_list(p["b"]):
                if x != y:
                    self.links[frozenset((x, y))].append((at, _until(at, p)))
                    if mode == "reject":
                        self.rejects[frozenset((x, y))].append((at, _until(at, p)))

    def _ev_zone_partition(self, at, p):
        zones = _as_list(p["zones"])
        b = _until(at, p)
        for x in self.c.nodes:
            for y in self.c.nodes:
                zx, zy = self.c.zone[x], self.c.zone[y]
                if x < y and zx != zy and zx in zones and zy in zones:
                    self.links[frozenset((x, y))].append((at, b))

    def _ev_loss(self, at, p):
        protos = set(_as_list(p.get("protocols")) or ["tcp", "udp", "icmp"])
        pct = float(p["pct"]) / 100.0
        seed = p.get("seed", 1)
        if "pair" in p:
            pair = _as_list(p["pair"])
            if len(pair) != 2:
                raise SpecError("loss.pair needs two nodes")
            self.loss.append((None, frozenset(pair), pct, protos, at, _until(at, p), seed))
        elif "src" in p or "dst" in p:
            if not ("src" in p and "dst" in p):
                raise SpecError("loss: src and dst go together (probes from src to dst)")
            self.loss.append((None, (str(p["src"]), str(p["dst"])), pct, protos, at, _until(at, p), seed))
        else:
            self.loss.append((_as_list(p.get("node")), None, pct, protos, at, _until(at, p), seed))

    def _ev_tcp_block(self, at, p):
        srcs = set(_as_list(p["src"])) if "src" in p else None
        dsts = set(_as_list(p["dst"])) if "dst" in p else None
        reason = p.get("reason", "timeout")
        if reason not in TCP_REASONS:
            raise SpecError(f"tcp_block.reason {reason!r}")
        self.tcp_block.append((srcs, dsts, at, _until(at, p), reason))

    def _ev_pmtu_hole(self, at, p, into=None):
        mtu = int(p.get("mtu", 1400))
        b = _until(at, p)
        both = bool(p.get("both_directions", False))
        pairs = []
        nodes = self.c.nodes
        if "node" in p:
            n = str(p["node"])
            pairs = [(n, x) for x in nodes if x != n] + ([(x, n) for x in nodes if x != n] if both else [])
        elif "pair" in p:
            x, y = _as_list(p["pair"])
            pairs = [(x, y)] + ([(y, x)] if both else [])
        elif "zones" in p:
            za, zb = _as_list(p["zones"])
            pairs = [(x, y) for x in nodes for y in nodes
                     if {self.c.zone[x], self.c.zone[y]} == {za, zb} and x != y]
        else:
            raise SpecError("pmtu_hole needs node, pair or zones")
        (self.pmtu if into is None else into).extend((x, y, at, b, mtu) for x, y in pairs)

    def _ev_pmtu_reduced(self, at, p):
        """A path that carries less than the source probes at, with ICMP frag-needed working: the probe
        succeeds and pmtu_bytes reads the size that crossed."""
        if not any(k in p for k in ("node", "pair", "zones")):
            raise SpecError("pmtu_reduced needs node, pair or zones")
        self._ev_pmtu_hole(at, p, into=self.pmtu_red)

    def _ev_node_mtu(self, at, p):
        """cluster.node_mtu with a start and an end: the node probes its peers at mtu meanwhile."""
        self.node_mtu.append((str(p["node"]), at, _until(at, p), int(p["mtu"])))

    def _ev_coredns_down(self, at, p):
        self.dns_down.append((at, _until(at, p)))

    def _ev_dns_fail(self, at, p):
        for n in _as_list(p["node"]):
            self.dns_fail[n].append((at, _until(at, p), float(p.get("ratio", 1.0))))

    def _ev_external_down(self, at, p):
        if str(p["target"]) not in self.c.external_targets:
            raise SpecError(f"external_down: {p['target']!r} is not in cluster.external_targets")
        nodes = set(_as_list(p["nodes"])) if "nodes" in p else None
        self.ext_down.append((str(p["target"]), nodes, at, _until(at, p)))

    def _ev_controller_down(self, at, p):
        b = _until(at, p)
        for r in [r for r in self.ctrl if r.start <= at < r.end]:
            self._restart_ctrl(r, at, "crash", b if b < FOREVER else None)

    def _ev_controller_crash(self, at, p):
        which = p.get("replica", "leader")
        live = [r for r in self.ctrl if r.start <= at < r.end]
        r = self._leader_run(at) if which == "leader" else next(
            (x for x in live if x.name.split("~")[0] == f"ctrl-{int(which)}"), None)
        if r is None:
            raise SpecError(f"controller_crash: no running replica {which!r}")
        back = p.get("restart_after", "10s")
        self._restart_ctrl(r, at, "crash", None if back == "end" else at + dur(back))

    def _ev_controller_rollout(self, at, p):
        step = dur(p.get("step", "20s"))
        live = [r for r in self.ctrl if r.start <= at < r.end]
        lead = self._leader_run(at)
        order = [r for r in live if r is not lead] + ([lead] if lead else [])
        for k, r in enumerate(order):
            t = at + k * step
            self.ctrl.append(CtrlRun(t, FOREVER, r.node, f"{r.name.split('~')[0]}~{next(self._ctrl_seq)}"))
            r.end, r.kind = t + 20, "graceful"

    def _ev_controller_degraded(self, at, p):
        if p["reason"] not in DEGRADED_REASONS:
            raise SpecError(f"controller_degraded.reason {p['reason']!r}")
        self.degraded.append((p["reason"], at, _until(at, p)))

    def _ev_agent_crash(self, at, p):
        n = str(p["node"])
        pod = self._cur_pod(n, at)
        if not any(run.start <= at < run.end for run in pod.runs):
            # A crash cannot start a pod that is still waiting for its image.
            return
        self._end_run(n, at, "crash")
        pod.runs.append(Run(at + dur(p.get("restart_after", "10s"))))

    def _ev_agent_crashloop(self, at, p):
        n = str(p["node"])
        registers = bool(p.get("registers", True))
        run_len = dur(p.get("run", "20s" if registers else "2s"))
        limit = _until(at, p, "for")
        pod = self._end_run(n, at, "crash")
        t = at
        backs = itertools.chain((10, 20, 40, 80, 160), itertools.repeat(300))
        while True:
            pod.runs.append(Run(t, t + run_len, "crash", registers))
            t = t + run_len + next(backs)
            if t > limit:
                break
        pod.runs.append(Run(t))

    def _ev_agent_pending(self, at, p):
        n = str(p["node"])
        self._replace_pod(n, at, _until(0, p) if "for" in p else FOREVER)

    def _ev_agent_removed(self, at, p):
        """The agent pod leaves for good (the DaemonSet no longer selects the node): graceful stop with
        Deregister, no replacement. Cordoned too, the node is not_expected."""
        n = str(p["node"])
        old = self._end_run(n, at, "graceful")
        old.terminating = at
        old.deleted = at + GRACEFUL_EXIT

    def _ev_agent_overload(self, at, p):
        self.overload[str(p["node"])].append((at, _until(at, p)))

    def _ev_agent_hang(self, at, p):
        """The agent process stops making progress (a deadlock): no heartbeats, probes or scrape
        answers; the kernel still accepts its connections, so peers get readiness timeouts while pings
        answer. The pod stays Running and goes not ready."""
        self.hung[str(p["node"])].append((at, _until(at, p)))

    def _ev_udp_send_fail(self, at, p):
        dsts = set(_as_list(p["dst"])) if "dst" in p else None
        self.udp_send_fail.append((set(_as_list(p["src"])), dsts, at, _until(at, p)))

    def _ev_agent_starve(self, at, p):
        params = {"psi": float(p.get("psi", 0.9)), "throttled": float(p.get("throttled", 0.5)),
                  "sched": float(p.get("sched", 0.2)), "probe_fail": float(p.get("probe_fail", 0.3))}
        self.starve[str(p["node"])].append((at, _until(at, p), params))

    def _ev_cordon(self, at, p):
        self.cordon[str(p["node"])].append((at, _until(at, p)))

    def _ev_drain(self, at, p):
        n = str(p["node"])
        self.cordon[n].append((at, _until(at, p)))
        for r in [r for r in self.ctrl if r.start <= at < r.end and r.node == n]:
            used = {x.node for x in self.ctrl if x.start <= at < x.end}
            target = next((x for x in self.c.nodes if x != n and x not in used), None)
            if target is None:
                raise SpecError(f"drain {n}: no node left for the controller replica")
            self._restart_ctrl(r, at + 1, "graceful", at + 6, node=target)

    def _ev_node_add(self, at, p):
        n = str(p["node"])
        start = at + dur(p.get("pull", "60s"))
        self.exists[n] = [(at, FOREVER)]
        self.pods[n] = [Pod(n, f"agent-{n}", at, [Run(start)])]
        delay = dur(p.get("cni_delay", 0))
        if delay:
            ctrl = {r.node for r in self.ctrl}
            for x in self.c.nodes:
                if x != n and x not in ctrl:
                    self.links[frozenset((n, x))].append((start, start + delay))

    def _ev_node_remove(self, at, p):
        n = str(p["node"])
        if p.get("drained", True):
            self.cordon[n].append((at - 300, FOREVER))
            self._end_run(n, at, "graceful")
            self.down[n].append((at + 5, FOREVER, "off"))
            gone = at + 60
        else:
            self._end_run(n, at, "kill")
            self.down[n].append((at, FOREVER, "off"))
            gone = at + 300
        self.exists[n] = [(a, min(b, gone)) for a, b in self.exists[n] if a < gone]
        for pod in self.pods[n]:
            pod.deleted = min(pod.deleted, gone)

    def _ev_scrape_gap(self, at, p):
        targets = p.get("targets", "all")
        if isinstance(targets, list):
            targets = [str(x) for x in targets]
        elif targets not in ("all", "agents", "controller"):
            raise SpecError(f"scrape_gap.targets {targets!r}")
        self.scrape_fail.append((targets, at, _until(at, p)))

    def _ev_prometheus_down(self, at, p):
        self.prom_down.append((at, _until(at, p)))

    def _ev_rule_hole(self, at, p):
        """The engines evaluate no rule of the named groups (all: every group) for the span; scraping
        goes on. stall: alerts keep the state they had (a rule manager that stops and resumes);
        restart: alerts start over after the hole (vmalert's restart, Prometheus past its for grace)."""
        groups = p.get("groups", "all")
        groups = "all" if groups == "all" else [str(g) for g in _as_list(groups)]
        mode = p.get("mode", "stall")
        if mode not in ("stall", "restart", "records"):
            raise SpecError(f"rule_hole.mode {mode!r} is not stall|restart|records")
        self.rule_holes.append((groups, mode, at, _until(at, p)))

    def _ev_rollout(self, at, p):
        pull = dur(p.get("pull", "2s"))
        step = dur(p.get("step", pull + 18))
        mu = p.get("maxUnavailable", 1)
        live = [n for n in self.c.nodes if self.node_exists(n, at)]
        size = max(1, math.ceil(len(live) * float(str(mu).rstrip("%")) / 100)) if str(mu).endswith("%") else int(mu)
        # The DaemonSet controller replaces a node as soon as one of its maxUnavailable slots frees,
        # so slots drift apart; staggering them inside a step keeps unavailability continuous.
        for i, n in enumerate(live):
            self._replace_pod(n, at + (i // size) * step + (i % size) * step // size, pull)

    def _ev_external_agent_down(self, at, p):
        self._ext(p).append((at, _until(at, p)))

    def _ev_external_agent_unscraped(self, at, p):
        if str(p["agent"]) not in self.c.external_agents:
            raise SpecError(f"external agent {p['agent']!r} is not in cluster.external_agents")
        self.ext_agent_unscraped[str(p["agent"])].append((at, _until(at, p)))

    def _ext(self, p):
        if str(p["agent"]) not in self.c.external_agents:
            raise SpecError(f"external agent {p['agent']!r} is not in cluster.external_agents")
        return self.ext_agent_down[str(p["agent"])]

    # ---- uplink events (uplink-trace card, section 2 and Amendment 1)
    def _nodes_of(self, p):
        """node (one or a list) or segment (one or a list): the nodes an uplink event names."""
        if "segment" in p:
            segs = set(_as_list(p["segment"]))
            return [n for n in self.c.nodes if self.c.segment[n] in segs]
        return _as_list(p["node"])

    def _ev_uplink_loss(self, at, p):
        """The node's own link (port, cable, uplink) loses pct both ways: its echoes to the gateway and
        the anchors, and with pairs (default) its pair traffic, which crosses the same port. pairs: false
        is a private network between the nodes; tcp_only_pairs: R keeps the pairs' UDP and ICMP clean and
        fails R of their TCP probes (30.11: TCP flows on the lossy member, one ping flow per pair beside it)."""
        nodes, b, seed = _as_list(p["node"]), _until(at, p), p.get("seed", 1)
        pct = float(p["pct"]) / 100.0
        anc = float(p.get("anchor_pct", p["pct"])) / 100.0
        if "seed_shift" in p:
            # Replay this event's draws at their original timestamps, for both pairs and uplink.
            seed = (seed, dur(p["seed_shift"]))
        self.uplink.append((nodes, "gateway", None, pct, at, b, seed, True))
        self.uplink.append((nodes, "anchor", None, anc, at, b, seed, True))
        if p.get("tcp_only_pairs") is not None:
            self.tcp_only.append((set(nodes), float(p["tcp_only_pairs"]), at, b))
        elif p.get("pairs", True):
            self.loss.append((nodes, None, pct, {"tcp", "udp", "icmp"}, at, b, seed))

    def _ev_upstream_loss(self, at, p):
        """Past the gateway: echoes to the anchors (all, or the ones named) lose pct; gateway and pairs clean."""
        nodes = _as_list(p["nodes"]) if "nodes" in p else None
        anchors = set(_as_list(p["anchors"])) if "anchors" in p else None
        self.uplink.append((nodes, "anchor", anchors, float(p["pct"]) / 100.0, at, _until(at, p),
                            p.get("seed", 1), False))

    def _ev_interseg_loss(self, at, p):
        """Pairs between nodes of different segments (of the ones named, default all) lose pct both
        ways; within a segment, the gateways and the anchors stay clean."""
        segs = set(_as_list(p["segments"])) if "segments" in p else set(self.c.segment_gateway)
        protos = set(_as_list(p.get("protocols")) or ["tcp", "udp", "icmp"])
        seg, b, pct = self.c.segment, _until(at, p), float(p["pct"]) / 100.0
        for x in self.c.nodes:
            for y in self.c.nodes:
                if x < y and seg[x] != seg[y] and seg[x] in segs and seg[y] in segs:
                    self.loss.append((None, frozenset((x, y)), pct, protos, at, b, p.get("seed", 1)))

    def _ev_anchor_down(self, at, p):
        """The anchor answers no node."""
        self.uplink.append((None, "anchor", {str(p["anchor"])}, 1.0, at, _until(at, p), 0, False))

    def _ev_anchor_blocked(self, at, p):
        """Egress to the anchors (all, or the ones named) dropped for the nodes named (default all). From
        before an agent's first probe the agent never hears the anchor and does not count it (state
        never_answered); an egress that worked and stops reads as loss."""
        nodes = _as_list(p["nodes"]) if "nodes" in p else None
        anchors = set(_as_list(p["anchors"])) if "anchors" in p else None
        self.uplink.append((nodes, "anchor", anchors, 1.0, at, _until(at, p), 0, False))

    def _ev_gateway_policed(self, at, p):
        """The gateway rate-limits echo to itself: pct of the named nodes' echoes to it go unanswered.
        Nothing else changes, the walk included (TTL exceeded is not echo)."""
        self.uplink.append((self._nodes_of(p), "gateway", None, float(p["pct"]) / 100.0, at, _until(at, p),
                            p.get("seed", 1), False))

    def _ev_gateway_silent(self, at, p):
        """The gateway stops answering echo altogether (a provider's policy); it still forwards and the
        walk still finds it."""
        self.uplink.append((self._nodes_of(p), "gateway", None, 1.0, at, _until(at, p), 0, False))

    def _ev_gateway_change(self, at, p):
        """The route now points at address (a route change): agents take it at their next lookup and
        confirm it a minute later (discovery.go)."""
        self.gw_moves.append((set(self._nodes_of(p)), str(p["address"]), at))


# ---------------------------------------------------------------------------------------------
# Probe plans
# ---------------------------------------------------------------------------------------------

M64 = (1 << 64) - 1


def _fnv(*parts):
    x = 0xcbf29ce484222325
    for p in parts:
        for byte in p.encode() + b"\0":
            x ^= byte
            x = (x * 0x100000001b3) & M64
    return x


def _pair_score(src, dst):
    x = src ^ ((dst * 0x9E3779B97F4A7C15) & M64)
    x ^= x >> 30
    x = (x * 0xBF58476D1CE4E5B9) & M64
    x ^= x >> 27
    x = (x * 0x94D049BB133111EB) & M64
    x ^= x >> 31
    return x


def sparse_plan_252(nodes, zone, ring=2, chords=2, ids=None):
    """Port of internal/controller/meshplan Build (2.5.2): ring by node name, HRW cross-zone chords,
    zone-pair repair. Agents are (ID, node); returns node -> sorted peer nodes."""
    ids = ids or {n: f"{n}-agent-{n}" for n in nodes}
    order = sorted(nodes, key=lambda n: (n, ids[n]))
    n_ = len(order)
    others = max(n_ - 1, 0)
    ring_deg, chord_n = min(ring, others), min(chords, others)
    adj = {n: set() for n in order}
    for i, n in enumerate(order):
        for d in range(1, ring_deg + 1):
            adj[n].add(order[(i + d) % n_])
    idh = [_fnv(ids[n]) for n in order]
    if chord_n:
        keep = chord_n + ring_deg
        for i, n in enumerate(order):
            cand = [(-_pair_score(idh[i], idh[j]), j) for j in range(n_) if zone[order[j]] != zone[n]]
            cand.sort()
            added = 0
            for _, j in cand[:keep]:
                if added == chord_n:
                    break
                if order[j] in adj[n]:
                    continue
                adj[n].add(order[j])
                added += 1
    zidx = defaultdict(list)
    for i, n in enumerate(order):
        zidx[zone[n]].append(i)
    if len(zidx) >= 2:
        covered = {(zone[s], zone[d]) for s in adj for d in adj[s]}
        for z1 in sorted(zidx):
            for z2 in sorted(zidx):
                if z1 == z2 or (z1, z2) in covered:
                    continue
                salt = _fnv("zone-pair-repair", z1, z2)
                src = min(zidx[z1], key=lambda i: (-_pair_score(salt, idh[i]), i))
                dst = min(zidx[z2], key=lambda i: (-_pair_score(salt, idh[i]), i))
                adj[order[src]].add(order[dst])
    return {n: sorted(adj[n]) for n in order}


def _splitmix64(x):
    z = (x + 0x9E3779B97F4A7C15) & M64
    z = ((z ^ (z >> 30)) * 0xBF58476D1CE4E5B9) & M64
    z = ((z ^ (z >> 27)) * 0x94D049BB133111EB) & M64
    return z ^ (z >> 31)


def ring_key(salt, name):
    """Sort key of a node in permutation `salt`: splitmix64 over FNV-1a 64 of "ring", the decimal
    salt and the name, NUL after each part. FNV-1a alone barely moves for n1..n12, which left a few
    dozen distinct permutations over thousands of salts."""
    return _splitmix64(_fnv("ring", str(salt), name))


SPARSE_SALTS = 2000
# topology.sparse.probersPerNode: config.DefaultProbersPerNode and the chart default.
DEFAULT_PROBERS_PER_NODE = 6


def sparse_plan_30(nodes, probers=DEFAULT_PROBERS_PER_NODE, tries=SPARSE_SALTS, zone=None):
    """Spec 3.3 plan, node -> sorted peer nodes; see sparse_plan_30_detail."""
    return sparse_plan_30_detail(nodes, probers, tries, zone)["plan"]


def sparse_plan_30_detail(nodes, probers=DEFAULT_PROBERS_PER_NODE, tries=SPARSE_SALTS, zone=None):
    """Spec 3.3: two independent hash permutations of the node names, probers/2 successors in each.
    The second permutation is re-salted until its edges are disjoint from the first, so in-degree
    equals out-degree. Above probers 4 (k > 2) a disjoint salt has a chance of about e^-(k*k), so the
    plan is permutation 0 with probers successors without a search; the same ring is the fallback
    when a search fails (a controller that cannot plan would probe nothing). Then every ordered pair
    of zones without an edge gets one. internal/controller/meshplan is the same function, pinned by
    testdata/.

    Returns {"plan", "shape": full-mesh|salted|ring|fallback, "salt", "repairs": [[src, dst], ...]}."""
    order = sorted(nodes)
    k = max(1, probers // 2)
    # 2k only matters for an odd or zero probers, which the controller refuses: the thick ring must not
    # wrap around to the node itself.
    if len(order) <= max(probers, 2 * k):
        return {"plan": {n: [m for m in order if m != n] for n in order}, "shape": "full-mesh", "salt": None,
                "repairs": []}

    def ring(salt, width):
        perm = sorted(order, key=lambda n: (ring_key(salt, n), n))
        pos = {n: i for i, n in enumerate(perm)}
        return {n: [perm[(pos[n] + d) % len(perm)] for d in range(1, width + 1)] for n in order}

    adj, shape, chosen = None, "ring", None
    if k <= 2:
        shape = "fallback"
        first = ring(0, k)
        edges = {(s, d) for s, ds in first.items() for d in ds}
        for salt in range(1, tries + 1):
            second = ring(salt, k)
            if all((s, d) not in edges for s, ds in second.items() for d in ds):
                adj = {n: set(first[n]) | set(second[n]) for n in order}
                shape, chosen = "salted", salt
                break
    if adj is None:
        adj = {n: set(ds) for n, ds in ring(0, 2 * k).items()}
    repairs = _repair_zone_pairs(order, adj, zone or {})
    return {"plan": {n: sorted(adj[n]) for n in order}, "shape": shape, "salt": chosen, "repairs": repairs}


def _repair_zone_pairs(order, adj, zone):
    """ZonePartition reads raw cross-zone shares, so every ordered pair of present zones needs a
    probe: one edge from the source zone's node with the lowest ring_key(0) to the target's."""
    members = defaultdict(list)
    for n in order:
        members[zone.get(n, "")].append(n)
    if len(members) < 2:
        return []
    covered = {(zone.get(s, ""), zone.get(d, "")) for s in order for d in adj[s]}
    lowest = {z: min(ns, key=lambda n: (ring_key(0, n), n)) for z, ns in members.items()}
    repairs = []
    for a in sorted(members):
        for b in sorted(members):
            if a != b and (a, b) not in covered:
                adj[lowest[a]].add(lowest[b])
                repairs.append([lowest[a], lowest[b]])
    return repairs


# ---------------------------------------------------------------------------------------------
# Presence: a port of internal/controller/presence.go (decide, decisionPod, agentPodState,
# DecideCordons), podwatcher.go (CurrentPod) and peerview.go's plan word. testdata/presence-golden.json
# pins the two together: TestPresenceGolden replays its sim part through the controller, test_sim.py
# replays its card cases through presence_tick.
# A pod is a dict: uid, name, created, deletion (None unless terminating), started_at, last_started_at
# (None when unset), restart_count, phase (Running|Pending), waiting_reason, ready, ip (None without
# one), optionally start_seen and prev_start_seen (the controller's stamps). Times in seconds.
# ---------------------------------------------------------------------------------------------

def _newer_pod(a, b):
    if (a["deletion"] is None) != (b["deletion"] is None):
        return a["deletion"] is None
    if a["created"] != b["created"]:
        return a["created"] > b["created"]
    return a["name"] > b["name"]


def current_pod(pods):
    best = None
    for p in pods:
        if best is None or _newer_pod(p, best):
            best = p
    return best


def never_started(p):
    return p["started_at"] is None and p["last_started_at"] is None and p["restart_count"] == 0


def latest_start(p):
    """The agent container's latest start, on the controller's clock (start_seen) when the pod watcher
    stamped it."""
    if p.get("start_seen") is not None:
        return p["start_seen"]
    ts = [x for x in (p["started_at"], p["last_started_at"]) if x is not None]
    return max(ts) if ts else None


def previous_start(p):
    """The start of the run before the latest one while the latest one runs; None when unknown."""
    if p["started_at"] is None:
        return None
    return p["prev_start_seen"] if p.get("prev_start_seen") is not None else p["last_started_at"]


def restarted(p):
    return p["restart_count"] > 0 or (p["started_at"] is not None and p["last_started_at"] is not None)


def decision_pod(pods):
    cur = current_pod(pods)
    if cur is None or cur["deletion"] is not None or not never_started(cur):
        return cur
    started = current_pod([p for p in pods if p["deletion"] is None and not never_started(p)])
    return started if started is not None else cur


def agent_pod_state(p):
    if p is None:
        return "none"
    if p["waiting_reason"] == "CrashLoopBackOff":
        return "crashloop"
    if p["phase"] == "Pending" or never_started(p):
        return "pending"
    return "ready" if p["ready"] else "not_ready"


DEPARTURE_BOUND = 1800
WITHHELD = ("leader_sync", "grace")
ORDERED = ("before", "assumed")


def decide(node, pod, registered, facts, synced_at, now, grace, bound=DEPARTURE_BOUND, ordered=False):
    """(state, reason, grace end) of one node, presence.go's decide with Scheduling nil (an agent is
    expected on every schedulable node). node: ready, schedulable, silent (Ready Unknown after the
    kubelet had reported). facts: pod uid -> when its departure was taken. ordered: the node is in
    ordered maintenance, where a departure has no bound. A withheld grace (WITHHELD) reads departed."""
    if registered:
        return "registered", "registered", None
    if pod is None:
        if not node["schedulable"]:
            return "not_expected", "not_eligible", None
        return ("lost", "node_silent", None) if node.get("silent") else ("absent", "no_pod", None)
    ls = latest_start(pod)
    fact = facts.get(pod["uid"])
    # Taken a full second after the latest start: startedAt has one-second resolution.
    held = fact is not None and (ls is None or fact >= ls + 1)
    current = fact is not None and (ordered or now < fact + bound)
    if held and current:
        return "departed", "deregistered", None
    if pod["deletion"] is not None and node["ready"] and now < pod["deletion"] + grace:
        return "departed", "terminating", pod["deletion"] + grace
    if node.get("silent") and never_started(pod):
        return "lost", "node_silent", None
    pod0 = max(pod["created"], ls if ls is not None else pod["created"])
    ends = max(synced_at, pod0) + grace
    if now < ends:
        if synced_at >= pod0:
            return "departed", "leader_sync", ends
        if not restarted(pod):
            return "departed", "grace", ends
        prev = previous_start(pod)
        if fact is not None and (prev is None or fact >= prev + 1) and current:
            return "departed", "restart", ends
        return "lost", "restart", ends
    if never_started(pod):
        return "absent", "never_started", ends
    if held:
        return "lost", "departure_expired", ends
    return "lost", "silent", ends


def node_presence(node, pods, reg_uid, facts, synced_at, now, grace, bound=DEPARTURE_BOUND, cordon=None):
    """What the leader decides and exports for one node: Presence, then publishNodeState's rule
    (nodeSeriesOf). cordon is the stored cordon order, None for none. agent is None when withheld."""
    pod = decision_pod(pods)
    ordered = not node["schedulable"] and cordon in ORDERED
    s, why, _ = decide(node, pod, reg_uid is not None, facts, synced_at, now, grace, bound, ordered)
    withheld = why in WITHHELD
    since = None
    if s == "departed" and not withheld and pod is not None:
        since = pod["deletion"] if why == "terminating" else facts.get(pod["uid"])
    return {"state": s, "reason": why, "agent": None if withheld else s, "pod": agent_pod_state(pod),
            "decision": pod, "departed_since": since,
            "maintenance": ordered and (not node["ready"] or (s == "departed" and not withheld)),
            "started": latest_start(pod) if pod is not None else None}


def cordon_order(node, state, stored):
    """DecideCordons for one node: the order kept after a presence computation, None for none. A
    cordon counts as placed before the trouble when the object that first showed it was Ready and the
    agent was not lost; first seen already cordoned and NotReady is assumed; anything else is after.
    The order never changes while the cordon stays."""
    if node["schedulable"]:
        return None
    if stored is not None:
        return stored
    if node.get("cordon_ready") and state != "lost":
        return "before"
    if not node.get("cordon_ready") and node.get("cordon_first_sight"):
        return "assumed"
    return "after"


def presence_tick(node, pods, reg_uid, facts, synced_at, now, grace, bound, cordon, cached, kept=False):
    """One leader's presence pass for one node, as goldenReplay runs it: Presence, keepCordons (and
    Presence again when the order changed), then the plan's word on the node (presencePeers, with the
    registration cache). cached: the pod uid of the node's cached registration, None for none.
    Returns (presence with planned, cordon, cached)."""
    np = node_presence(node, pods, reg_uid, facts, synced_at, now, grace, bound, cordon)
    order = cordon_order(node, np["state"], cordon)
    if order != cordon:
        np = node_presence(node, pods, reg_uid, facts, synced_at, now, grace, bound, order)
    if reg_uid:
        cached = reg_uid
    if cached is not None and not any(p["uid"] == cached for p in pods) \
            and any(p["uid"] != cached and not never_started(p) for p in pods):
        cached = None
    pod = np["decision"]
    held = np["reason"] == "leader_sync" and kept
    if np["state"] == "registered":
        planned = True
    elif np["reason"] == "node_silent":
        planned = cached is not None or (pod is not None and bool(pod.get("ip")))
    else:
        planned = (np["state"] == "lost" or held) and pod is not None and bool(pod.get("ip"))
    return {**np, "planned": planned}, order, cached


# ---------------------------------------------------------------------------------------------
# The world
# ---------------------------------------------------------------------------------------------

class BreakTracker:
    """agent_peer_breaks_total and agent_peer_breaks_long_total as internal/agent/breaks.go counts them;
    testdata/breaks-golden.json, written by the Go test, pins the two together. A round of the deciding
    checker (tcp, or icmp while tcp is off) is broken when more than half of the peers it probed failed
    it and, with both on, their latest icmp probe; a gap of more than two intervals between its rounds
    holds gap // interval - 1 rounds the agent could not run, broken too. Both counters rise when a run
    of broken rounds ends, long only for a run of min_rounds or more."""

    def __init__(self, min_rounds=MIN_BREAK_ROUNDS):
        self.min_rounds = max(int(min_rounds), 1)
        self.breaks = 0
        self.long = 0
        self.icmp_failed = set()
        self.last = None                # (done, check, interval) of the deciding checker's last round
        self.run = 0

    def round(self, check, interval, done, ok, tcp_on, icmp_on):
        """One completed round: ok maps each peer probed to whether its probe succeeded."""
        decider = "tcp" if tcp_on else "icmp"
        if check == "icmp" and decider == "tcp":
            self.icmp_failed = {p for p, good in ok.items() if not good}
            return
        if check != decider or not (tcp_on or icmp_on):
            return
        # A changed checker or interval (a reload) starts the gap over, as in breaks.go.
        if self.last is not None and interval > 0 and self.last[1:] == (check, interval) \
                and done - self.last[0] > 2 * interval:
            self.run += int((done - self.last[0]) // interval) - 1
        self.last = (done, check, interval)
        failed = sum(1 for p, good in ok.items()
                     if not good and (decider == "icmp" or not icmp_on or p in self.icmp_failed))
        if 2 * failed > len(ok):
            self.run += 1
            return
        if self.run:
            self.breaks += 1
            if self.run >= self.min_rounds:
                self.long += 1
            self.run = 0


class Agent:
    def __init__(self, node, pod, run, gen, start):
        self.node, self.pod, self.run, self.gen = node, pod, run, gen
        self.id = f"{node}-{pod.name}"
        self.inst = None
        self.start = start
        self.counters = defaultdict(float)   # (family, peer, result|reason|"")
        self.zc = defaultdict(float)         # (family, zone, result|"")
        self.gauges = {}                      # (family, peer) -> value
        self.intended = set()
        self.order_zones = set()              # destination zones of zone_pair_order, never dropped
        self.breaks = BreakTracker()          # a restart starts both counters over
        self.peers = []
        self.departed = {}
        self.dns = defaultdict(float)
        self.ext = defaultdict(float)
        self.ready = False
        self.probing = False
        self.registered_once = False
        self.connected = False
        self.connected_at = None
        self.next_attempt = start + 1 if run.registers else FOREVER
        self.wait = 1
        self.unreach_since = None
        self.rejoin_until = -1
        self.ctrl_peers = None
        self.ctrl_inst = None
        self.phase = h(node, "p") % PROBE
        self.pphase = h(node, "pm") % PMTU
        self.hbphase = h(node, "hb") % HB
        self.ephase = h(node, "ext") % EXTERNAL
        self.uphase = h(node, "up") % UPLINK
        # The uplink checker of this run (internal/checker/uplink): the gateway it uses and the pending
        # candidate, the next lookup, the anchors that answered since start, the counters by target,
        # the info labels by target, the peer buckets, the late-dropped bursts (None before the first
        # round, which creates the series at 0) and the external targets with a known path.
        self.gw = None
        self.gw_candidate = None
        self.gw_next = start
        self.answered = set()
        self.up = {}                          # target -> [kind, sent, received]
        self.up_info = {}                     # target -> labels
        self.peer_pk = {}                     # near|far -> [sent, received]
        self.up_late = None
        self.ext_seen = set()
        self.stopping = None
        self.exit_at = None
        self.acked = False


class World:
    def __init__(self, sc):
        self.sc = sc
        self.c = sc.cluster
        self.tl = Timeline(sc)
        self.v3 = sc.model == "3.0"
        self.agents = {}
        self.registry = {}          # agent id -> [node, lastSeen]
        # Nodes a 3.0 leader without presence still plans with: the presence plan's, then every
        # registration; kept on the Lease across a leader change while degraded.
        self.kept = set()
        self.was_degraded = False
        self.leader = None
        self.leader_since = None
        self.synced_at = None
        self.free_at = 0
        self.dirty = False
        self.series = defaultdict(dict)
        self.last_scraped = {}
        self.events = []
        self.sandbox = {}           # node -> (pod, gen)
        self.gen = defaultdict(int)
        self.pod_ip = {}            # pod uid -> gen of its current IP
        self.started_at = {}        # pod uid -> start of its latest agent process
        self.departed_rec = {}      # node -> (pod uid, t)
        # Departures a degraded leader acknowledged: on the Lease until presence writes them to the state.
        self.pending_departed = {}  # node -> (pod uid, t)
        self.unreg_since = {}
        self.state = {}
        self.withheld = set()       # nodes whose state a leader in its sync grace does not export
        self.state_changes = []     # (t, node, state) on every transition, for tests
        # pod uid -> the agent container's status as the kubelet last reported it to the API server.
        self.pod_status = {}
        self.reason = {}            # node -> the presence reason of its state (presence.go's)
        self.np = {}                # node -> the leader's last presence_tick for it
        self.reg_uid = {}           # node -> the pod uid its latest registration named
        self.reg_cache = {}         # node -> pod uid of the leader's cached registration (peerview.go)
        # node -> stored cordon order (the state ConfigMap's, so a failover keeps it)
        self.cordons = {}
        self.plan_nodes = None
        self.store_errors = defaultdict(float)
        self.ext_registry = {}      # name -> lastSeen
        self.prom_was_down = False
        # node -> the uplink gateway its agent last reported (Register, Heartbeat), as the controller
        # relays it to the peers in FULL_SYNC (AgentMeta.uplink_gateway); kept across agent restarts.
        self.gw_reg = {}
        self.now = 0
        self.dead_ep_until = -1     # the dead replica of a failed-over leader is a Service endpoint until then
        self.attempts = defaultdict(int)
        self._parsed = {}

    # ---- reachability
    def flow_ok(self, src, splane, dst, dplane, t, kind, est=None):
        """Can a flow initiated by src reach dst and get its answers back. kind: probe | control.
        est: when the flow is an already established stream, the time it was set up (stateful
        iptables only drop flows they see starting)."""
        tl = self.tl
        if tl.node_state(src, t) != "up" or tl.node_state(dst, t) != "up":
            return False
        if splane == "pod" or dplane == "pod":
            if within(t, tl.net_down.get(src, ())) or within(t, tl.net_down.get(dst, ())):
                return False
        if src == dst:
            return True
        for n, other in ((src, dst), (dst, src)):
            for a, b, exc in tl.isolate.get(n, ()):
                if a <= t < b and other not in exc:
                    return False
        if within(t, tl.links.get(frozenset((src, dst)), ())):
            return False
        for n, dirs in ((src, ("egress", "both")), (dst, ("ingress", "both"))):
            for direction, scope, a, b, kill in tl.filters.get(n, ()):
                if not (a <= t < b) or direction not in dirs:
                    continue
                if scope == "probes" and kind != "probe":
                    continue
                if est is not None and a > est and not kill:
                    continue
                return False
        return True

    def ctrl_ok(self, a, t, est=None):
        L = self.leader
        return L is not None and not self.cut_from_ctrl(a.node, t) \
            and self.flow_ok(a.node, self.c.plane, L.node, "pod", t, "control", est)

    def cut_from_ctrl(self, node, t):
        return any(a <= t < b and (nodes is None or node in nodes) for nodes, a, b in self.tl.ctrl_cut)

    def ctrl_running(self, t):
        return [r for r in self.tl.ctrl if r.start <= t < r.end and self.tl.node_state(r.node, t) == "up"]

    # ---- election
    def election(self, t):
        L = self.leader
        # A controller pod without a datapath cannot renew the API Lease.
        # Its host still reports Ready and can continue running the kubelet.
        def isolated(r):
            return self.v3 and within(t, self.tl.net_down.get(r.node, ()))

        if L is not None:
            if isolated(L) or t >= L.end or self.tl.node_state(L.node, t) != "up":
                graceful = t >= L.end and L.kind == "graceful"
                gone = L.end if t >= L.end else t
                self.free_at = gone + (LEASE_GRACEFUL if graceful else LEASE_CRASH)
                if not graceful and self.tl.node_state(L.node, t) != "up":
                    self.dead_ep_until = gone + self.c.node_grace_of.get(L.node, self.c.node_grace) + DEAD_ENDPOINT_LINGER
                self.set_leader(None, t)
        if self.leader is None:
            for r in self.tl.ctrl:
                if r.start <= t < r.end and self.tl.node_state(r.node, t) == "up" \
                        and not isolated(r) and t >= r.start + LEADER_START and t >= self.free_at and t >= r.rest_until:
                    self.set_leader(r, t)
                    break

    def set_leader(self, r, t):
        if self.leader is not None or r is not None:
            self.events.append((t, f"leader {getattr(self.leader, 'name', None)} -> {getattr(r, 'name', None)}"))
        self.registry = {}
        self.ext_registry = {}
        self.reg_cache = {}
        if self.tl.degraded_reason(t) is None:
            self.kept = set()
        self.leader = r
        self.leader_since = t if r else None
        self.synced_at = (t + (INFORMER_SYNC if self.v3 else 0)) if r else None
        self.dirty = True

    def synced(self, t):
        return self.leader is not None and t >= self.synced_at

    # ---- plan
    def plan(self, t):
        if self.v3 and self.tl.degraded_reason(t) is None:
            # presencePeers: every registration, and the nodes presence lists as lost (a lost pod with
            # an address, a silent node at its cached registration, a kept node in the sync grace).
            nodes = {v[0] for v in self.registry.values()} | {
                n for n, s in self.state.items() if s == "registered" and self.has_ip(n, t)}
            nodes |= {n for n, np in self.np.items() if np["planned"] and np["state"] != "registered"
                      and self.tl.node_exists(n, t)}
        else:
            nodes = {v[0] for v in self.registry.values()}
            if self.v3:
                # A node whose registration ran out without a Deregister stays planned (lost) while
                # its Node object does.
                nodes |= {n for n in self.kept if self.tl.node_exists(n, t)}
        nodes = sorted(nodes)
        if self.c.topology == "full" or len(nodes) < self.c.auto_threshold:
            return {n: [m for m in nodes if m != n] for n in nodes}
        if self.v3:
            return sparse_plan_30(nodes, self.c.probers, zone=self.c.zone)
        ids = {}
        for aid, (n, _) in sorted(self.registry.items()):
            ids.setdefault(n, aid)
        return sparse_plan_252(nodes, self.c.zone, self.c.ring, self.c.chords, ids)

    def has_ip(self, n, t):
        p = self.tl.pod_at(n, t)
        return p is not None and p.uid in self.pod_ip

    # ---- agent peer bookkeeping
    def apply_peers(self, a, peers, t):
        if t < a.rejoin_until and a.peers:
            peers = sorted(set(peers) | set(a.peers))
        new = set(peers)
        zone = self.c.zone
        for p in a.peers:
            if p not in new:
                a.gauges.pop(("udp_loss", p), None)
                a.gauges.pop(("pmtu_bytes", p), None)
                a.gauges.pop(("pmtu_probe_bytes", p), None)
                a.intended.discard(p)
                a.departed.setdefault(p, t)
        on = self.c.checkers
        for p in peers:
            a.departed.pop(p, None)
            for fam in ("tcp", "pmtu", "icmp", "udp"):
                if on.get(fam, True):
                    for r in ("success", "fail"):
                        a.counters[(fam, p, r)] += 0
                        a.zc[("z_" + fam, zone[p], r)] += 0
            for proto in ("udp", "icmp"):
                if on[proto]:
                    for fam in (f"z_{proto}_sent", f"z_{proto}_recv"):
                        a.zc[(fam, zone[p], "")] += 0
            if self.v3 and on["udp"]:
                a.counters[("udp_sent", p, "")] += 0
                a.counters[("udp_recv", p, "")] += 0
            a.intended.add(p)
            a.order_zones.add(zone[p])
        a.peers = sorted(peers)
        self.sweep_departed(a, t)

    def sweep_departed(self, a, t):
        for p, at in list(a.departed.items()):
            if t - at >= DEPARTED_GRACE:
                for k in [k for k in a.counters if k[1] == p]:
                    del a.counters[k]
                del a.departed[p]

    def register(self, a, t, rejoin):
        if self.v3:
            for aid in [k for k, v in self.registry.items() if v[0] == a.node and k != a.id]:
                del self.registry[aid]
            rec = self.departed_rec.get(a.node)
            if rec and rec[0] == a.pod.uid:
                del self.departed_rec[a.node]
            self.set_state(t, a.node, "registered")
            self.unreg_since.pop(a.node, None)
            self.kept.add(a.node)
            self.pending_departed.pop(a.node, None)
        self.registry[a.id] = [a.node, t]
        self.leader.last_heard = t
        self.reg_uid[a.node] = a.pod.uid
        self.dirty = True
        a.connected = True
        a.connected_at = t
        a.ctrl_inst = self.leader
        a.unreach_since = None
        a.registered_once = True
        if rejoin:
            a.rejoin_until = t + REJOIN
            self.events.append((t, f"{a.node} re-registered"))
        else:
            self.events.append((t, f"{a.node} registered"))
        a.ctrl_peers = self.plan(t).get(a.node, [])
        self.apply_peers(a, a.ctrl_peers, t)

    def lose(self, a, t, why):
        a.connected = False
        a.wait = 2
        a.next_attempt = t + 2
        if a.registered_once:
            a.rejoin_until = FOREVER
        self.events.append((t, f"{a.node} lost controller ({why})"))

    def broadcast(self, t):
        pl = self.plan(t)
        for a in self.agents.values():
            if a.connected and a.id in self.registry and self.ctrl_ok(a, t, a.connected_at):
                a.ctrl_peers = pl.get(a.node, [])
                self.apply_peers(a, a.ctrl_peers, t)

    def departure_refused(self, node, t):
        """Why the 3.0 leader turns a Deregister away at t (the agent retries), None when it takes it."""
        reason = self.tl.degraded_reason(t)
        # SIGTERM reached the leader with the node it runs on: past its step-down window it closed
        # its departures.
        if self.leader.node == node:
            for a, b in self.tl.shutting.get(node, ()):
                if a + STEPDOWN_WINDOW <= t < b:
                    return "stepping down"
        # A new leader whose informers do not sync waits them out before it degrades; until then a
        # departure that names its pod is "state not loaded". A refused list (forbidden) degrades it
        # at once.
        if reason == "unsynced" and t < self.leader_since + INFORMER_SYNC_TIMEOUT:
            return "state not loaded"
        return None

    def deregister(self, a, t):
        """Graceful stop. 2.5.2 tries once; 3.0 retries until the leader ACKs (spec 3.1)."""
        if not self.ctrl_ok(a, t, a.connected_at if a.connected else None):
            return False
        if self.v3 and not self.synced(t):
            return False
        if self.v3 and self.departure_refused(a.node, t):
            return False
        if self.v3:
            if self.tl.degraded_reason(t) is None:
                self.departed_rec[a.node] = (a.pod.uid, t)
            else:
                self.pending_departed[a.node] = (a.pod.uid, t)
            for aid in [k for k, v in self.registry.items() if v[0] == a.node]:
                del self.registry[aid]
            self.kept.discard(a.node)
            self.set_state(t, a.node, "departed")
        elif a.id in self.registry:
            del self.registry[a.id]
        else:
            return False
        self.dirty = True
        self.events.append((t, f"{a.node} deregistered"))
        return True

    # ---- lifecycle
    def lifecycle(self, t):
        tl = self.tl
        for n in self.c.nodes:
            st = tl.node_state(n, t)
            pod = tl.pod_at(n, t)
            if st in ("off", "gone") or pod is None:
                self.sandbox.pop(n, None)
            elif st == "up" and (n not in self.sandbox or self.sandbox[n][0] is not pod):
                self.gen[n] += 1
                self.sandbox[n] = (pod, self.gen[n])
                self.pod_ip[pod.uid] = self.gen[n]
            a = self.agents.get(n)
            if a is not None:
                if st in ("off", "gone") or a.pod is not pod:
                    self.agents.pop(n)
                    a.run.dead = True
                    self.events.append((t, f"{n} agent gone ({'node ' + st if st != 'up' else 'pod deleted'})"))
                    a = None
                elif t == a.run.end and a.stopping is None:
                    if a.run.kind == "graceful":
                        a.ready = False
                        a.probing = False
                        a.stopping = t
                        a.acked = self.deregister(a, t)
                        a.exit_at = t + GRACEFUL_EXIT if (a.acked or not self.v3) else t + TERMINATION_GRACE
                    else:
                        self.agents.pop(n)
                        a.run.dead = True
                        self.events.append((t, f"{n} agent {a.run.kind}"))
                        a = None
                elif a.stopping is not None:
                    if self.v3 and not a.acked and st == "up":
                        a.acked = self.deregister(a, t)
                        if a.acked:
                            a.exit_at = min(a.exit_at, t + GRACEFUL_EXIT)
                    if t >= a.exit_at:
                        self.agents.pop(n)
                        a.run.dead = True
                        a = None
            if a is None and pod is not None and st == "up" and n not in self.agents:
                for r in pod.runs:
                    if r.start <= t < r.end and not r.started and not r.dead:
                        r.started = True
                        r.began = t
                        na = Agent(n, pod, r, self.sandbox[n][1], t)
                        na.inst = f"10.244.{self.c.index[n]}.{na.gen}:9091"
                        self.agents[n] = na
                        self.started_at[pod.uid] = t
                        break

    # ---- controller
    def sweep(self, t):
        if self.leader is None or t % SWEEP != SWEEP_PHASE:
            return
        gone = [i for i, (nn, ls) in self.registry.items() if ls < t - TTL]
        for i in gone:
            nn = self.registry.pop(i)[0]
            if not any(v[0] == nn for v in self.registry.values()):
                self.unreg_since[nn] = t
            self.events.append((t, f"evicted {i}"))
        for name, ls in list(self.ext_registry.items()):
            if ls < t - TTL:
                del self.ext_registry[name]
                self.events.append((t, f"evicted external {name}"))
                gone.append(name)
        if gone:
            self.dirty = True

    def presence(self, t):
        """3.0 per-node agent state from Node, Pod, registration and the departed record."""
        tl = self.tl
        degraded = tl.degraded_reason(t) is not None
        if degraded != self.was_degraded:
            self.was_degraded = degraded
            self.dirty = True
            if not degraded and self.leader is not None:
                # Presence on again: the leader's sync grace starts over, as at a takeover.
                self.synced_at = t
        # A pending departure goes with its Node object, as the controller's does.
        self.pending_departed = {n: v for n, v in self.pending_departed.items() if tl.node_exists(n, t)}
        if not degraded and self.leader is not None and self.pending_departed:
            self.departed_rec.update(self.pending_departed)
            self.pending_departed = {}
        if self.leader is None or not self.synced(t):
            return
        reg = {v[0] for v in self.registry.values()}
        facts = {uid: at for uid, at in self.departed_rec.values()}
        withheld = set()
        for n in self.c.nodes:
            if not tl.node_exists(n, t):
                for d in (self.state, self.reason, self.np, self.reg_cache, self.cordons):
                    d.pop(n, None)
                continue
            prev = self.state.get(n)
            if n in reg:
                self.unreg_since.pop(n, None)
            else:
                self.unreg_since.setdefault(n, t)
            np, self.cordons[n], self.reg_cache[n] = presence_tick(
                self.api_node(n, t), self.api_pods(n, t), self.reg_uid.get(n) if n in reg else None, facts,
                self.synced_at, t, self.c.lost_grace, self.c.departure_bound, self.cordons.get(n),
                self.reg_cache.get(n), kept=n in self.kept)
            s = np["state"]
            # evict_grace is the model's old calibration, not the controller's: lost only that long after
            # the eviction, the previous word until then.
            if s == "lost" and t - self.unreg_since.get(n, t) < self.c.evict_grace:
                s = prev if prev in ("registered", "lost", "departed") else "absent"
                np = {**np, "state": s, "agent": s, "planned": np["planned"] and s in ("registered", "lost")}
            if np["agent"] is None:
                withheld.add(n)
            self.np[n] = np
            self.reason[n] = np["reason"]
            self.set_state(t, n, s)
        self.withheld = withheld
        pn = frozenset(n for n, np in self.np.items() if np["planned"])
        if pn != self.plan_nodes:
            self.plan_nodes = pn
            self.dirty = True
        if not degraded and self.leader is not None:
            self.kept = set(pn)

    def handback(self, t):
        """The leader that has heard no agent for two TTLs (counted from when it began leading at the
        earliest) while an agent pod runs gives the Lease up and rests; the other replica takes it. Damped:
        a replica that handed back keeps the Lease until it hears an agent or HANDBACK_DAMPING passes."""
        r = self.leader
        if r is None or not self.synced(t) or t % 5 or self.tl.degraded_reason(t) is not None:
            return
        since = max(r.last_heard if r.last_heard is not None else -FOREVER, self.leader_since)
        if t - since < 2 * TTL:
            return
        if r.handed_at is not None and not (r.last_heard is not None and r.last_heard > r.handed_at) \
                and t - r.handed_at < self.c.handback_damping:
            return
        if not any(p["phase"] == "Running" and p["deletion"] is None
                   for n in self.c.nodes if self.tl.node_exists(n, t) for p in self.api_pods(n, t)):
            return
        r.handed_at = t
        r.rest_until = t + HANDBACK_REST
        self.free_at = t + LEASE_GRACEFUL
        self.events.append((t, f"{r.name} hands the lease back (no agent heard)"))
        self.set_leader(None, t)

    def set_state(self, t, n, s):
        if self.state.get(n) != s:
            self.state_changes.append((t, n, s))
        self.state[n] = s

    # ---- the API server's view, what the controller decides on
    def api_node(self, n, t):
        node = {"ready": self.tl.node_ready(n, t), "schedulable": not self.tl.cordoned(n, t),
                "silent": self.tl.node_silent(n, t)}
        return {**node, **(self.tl.cordon_sight(n, t) or {})}

    def kubelet_reports(self, n, t):
        """The kubelet runs and reaches the API server, so pod statuses are current."""
        tl = self.tl
        if tl.node_state(n, t) != "up" or within(t, tl.api_lost.get(n, ())):
            return False
        return not any(a <= t < b for a, b, _ in tl.isolate.get(n, ()))

    def container_status(self, n, pod, t):
        """The agent container's status as the kubelet sees it at t (podwatcher.go's fields)."""
        tl = self.tl
        a = self.agents.get(n)
        running = a is not None and a.pod is pod
        started = sorted((r for r in pod.runs if r.started), key=lambda r: r.began)
        ended = [r for r in started if not (running and r is a.run)]
        # kubelet probes the same /readyz the peers do (timeoutSeconds 3): a hung or overloaded agent
        # fails it and its pod goes not ready.
        ready = (running and a.ready and a.stopping is None and not within(t, tl.hung.get(n, ()))
                 and not within(t, tl.overload.get(n, ())))
        return {
            "started_at": a.start if running else None,
            "last_started_at": ended[-1].began if ended else None,
            "restart_count": max(len(started) - 1, 0),
            "phase": "Running" if started else "Pending",
            "waiting_reason": "CrashLoopBackOff" if not running and started and started[-1].kind == "crash" else "",
            "ready": bool(ready),
        }

    def api_pods(self, n, t):
        """The node's agent pods as the pod informer holds them: the status the kubelet last reported,
        Ready cleared by the node controller once the node is NotReady, the deletion stamped at once."""
        out = []
        reports = self.kubelet_reports(n, t)
        node_ready = self.tl.node_ready(n, t)
        for p in self.tl.pods.get(n, ()):
            if not (p.created <= t < p.deleted):
                continue
            if reports or p.uid not in self.pod_status:
                self.pod_status[p.uid] = self.container_status(n, p, t)
            st = dict(self.pod_status[p.uid])
            st["ready"] = st["ready"] and node_ready
            ip = f"10.{self.pod_ip[p.uid]}.0.{self.c.nodes.index(n) + 1}" if p.uid in self.pod_ip else None
            out.append({"uid": p.uid, "name": p.name, "created": p.created,
                        "deletion": p.terminating if t >= p.terminating else None, **st, "ip": ip})
        return out

    def pod_state(self, n, t):
        return agent_pod_state(decision_pod(self.api_pods(n, t)))

    def external_heartbeats(self, t):
        if not self.synced(t):
            return
        for name in self.c.external_agents:
            if within(t, self.tl.ext_agent_down.get(name, ())):
                continue
            if name not in self.ext_registry:
                self.ext_registry[name] = t
                self.dirty = True
                self.events.append((t, f"external {name} registered"))
            elif (t - h(name, "hb") % HB) % HB == 0:
                self.ext_registry[name] = t

    def talk(self, t):
        for a in list(self.agents.values()):
            if a.stopping is not None or self.tl.node_state(a.node, t) != "up" \
                    or within(t, self.tl.hung.get(a.node, ())):
                continue
            if a.connected:
                if a.ctrl_inst is not None and a.ctrl_inst is not self.leader:
                    if a.ctrl_inst not in self.ctrl_running(t) or self.leader is None:
                        self.lose(a, t, "stream closed")
                        continue
                if not self.ctrl_ok(a, t, a.connected_at):
                    if a.unreach_since is None:
                        a.unreach_since = t
                    if t - a.unreach_since >= KEEPALIVE:
                        self.lose(a, t, "keepalive")
                    continue
                a.unreach_since = None
                if (t - a.hbphase) % HB == 0:
                    if a.id in self.registry:
                        self.registry[a.id][1] = t
                        self.leader.last_heard = t
                    else:
                        self.lose(a, t, "heartbeat NotFound")
                continue
            if t >= a.next_attempt:
                if self.dials_dead_replica(a, t):
                    continue
                if self.ctrl_ok(a, t) and self.synced(t):
                    self.register(a, t, rejoin=a.registered_once)
                    if not a.ready:
                        a.ready = True
                        a.probing = True
                else:
                    standby = self.leader is None or not self.synced(t)
                    standby = standby and not self.cut_from_ctrl(a.node, t) and any(
                        self.flow_ok(a.node, self.c.plane, r.node, "pod", t, "control") for r in self.ctrl_running(t))
                    if a.registered_once:
                        a.wait = 1 if standby else min(max(a.wait * 2, 2), 30)
                    else:
                        a.wait = 1 if standby else min(a.wait * 2, 15)
                    a.next_attempt = t + a.wait + (a.wait // 8)
            if not a.ready and t - a.start >= READY_ANYWAY:
                a.ready = True
                a.probing = True

    def dials_dead_replica(self, a, t):
        """Fable Go B1: an attempt before the dead replica leaves the Service lands on it and costs the dial
        plus the backoff; the agent tries again after that."""
        de = self.c.dead_endpoint
        if de is None or t >= self.dead_ep_until:
            return False
        self.attempts[a.node] += 1
        old = h(a.node, "old") % 100000 < de["old"] * 100000
        share, dial = (de["share"], de["dial"]) if old else (DEAD_SHARE_F10, DEAD_DIAL_F10)
        if h(a.node, f"pick{self.attempts[a.node]}") % 100000 >= share * 100000:
            return False
        a.wait = min(max(a.wait * 2, 2), 20)
        a.next_attempt = t + math.ceil(dial) + a.wait + a.wait // 4
        self.events.append((t, f"{a.node} dialled the dead replica"))
        return True

    # ---- probes
    def outcome(self, a, d, t):
        tl, c = self.tl, self.c
        b = self.agents.get(d)
        flow = self.flow_ok(a.node, c.plane, d, c.plane, t, "probe")
        sandbox = c.host_network or d in self.sandbox
        alive = b is not None and b.stopping is None and tl.node_state(d, t) == "up"
        if not flow:
            # iptables -j REJECT answers with port unreachable: connect() fails at once, ECONNREFUSED.
            tcp = "refused" if within(t, tl.rejects.get(frozenset((a.node, d)), ())) else "timeout"
        elif not sandbox:
            tcp = "unreachable"
        elif b is None:
            tcp = "refused"
        elif b.stopping is not None or not b.ready:
            tcp = "readiness_status"
        elif within(t, tl.overload.get(d, ())) or within(t, tl.hung.get(d, ())):
            tcp = "readiness_timeout"
        else:
            tcp = None
        if tcp is None:
            tcp = tl.tcp_blocked(a.node, d, t)
        seed, seed_time = tl.loss_draw(tl.loss_seed(a.node, d, t), t)
        if tcp is None:
            p = tl.loss_p(a.node, d, t, "tcp")
            if p and prand("tcp", seed, a.node, d, seed_time) < (p * p if self.v3 else p):
                tcp = "timeout"
        if tcp is None and tl.tcp_only:
            r = tl.tcp_only_ratio(a.node, d, t)
            if r and prand("tcp-only", seed, a.node, d, seed_time) < r:
                tcp = "timeout"
        starve = tl.starved(a.node, t)
        if tcp is None and starve and prand("st-tcp", a.node, d, t) < starve["probe_fail"]:
            tcp = "timeout"
        if flow and alive and sandbox:
            p = tl.loss_p(a.node, d, t, "udp")
            recv = sum(1 for i in range(UDP_PACKETS)
                       if not (p and prand("udp", seed, a.node, d, seed_time, i) < p)
                       and not (starve and prand("st-udp", a.node, d, t, i) < starve["probe_fail"]))
        else:
            recv = 0
        icmp = flow and sandbox
        if icmp:
            p = tl.loss_p(a.node, d, t, "icmp")
            if p and prand("icmp", seed, a.node, d, seed_time) < p:
                icmp = False
            elif starve and prand("st-icmp", a.node, d, t) < starve["probe_fail"]:
                icmp = False
        return tcp, recv, icmp, flow and alive

    def probe(self, a, t):
        c, tl = self.c, self.tl
        zone = c.zone
        on = c.checkers
        uplink = self.v3 and on["uplink"]
        if uplink and (t - a.uphase) % UPLINK == 0:
            self.uplink_round(a, t)
        if (t - a.phase) % PROBE == 0:
            tcp_ok, icmp_ok = {}, {}
            for p in a.peers:
                tcp, recv, icmp, _ = self.outcome(a, p, t)
                tcp_ok[p], icmp_ok[p] = tcp is None, bool(icmp)
                zp = zone[p]
                # agent/uplink.go countPeerPackets: a lost peer is in neither bucket; a peer without a
                # relayed gateway, and every peer while this node has none, is far.
                scope = None
                if uplink and self.state.get(p) != "lost":
                    scope = "near" if a.gw is not None and self.gw_reg.get(p) == a.gw else "far"
                if on["tcp"]:
                    res = "success" if tcp is None else "fail"
                    a.counters[("tcp", p, res)] += 1
                    a.zc[("z_tcp", zp, res)] += 1
                    # The agent creates a reason's series on its first failure, not in advance.
                    if self.v3 and tcp is not None:
                        a.counters[("tcp_fail", p, tcp)] += 1
                if on["udp"]:
                    sent = 0 if tl.udp_unsent(a.node, p, t) else UDP_PACKETS
                    recv = min(recv, sent)
                    a.gauges[("udp_loss", p)] = (UDP_PACKETS - recv) / UDP_PACKETS
                    ures = "success" if recv > 0 else "fail"
                    a.zc[("z_udp", zp, ures)] += 1
                    a.zc[("z_udp_sent", zp, "")] += sent
                    a.zc[("z_udp_recv", zp, "")] += recv
                    a.counters[("udp", p, ures)] += 1
                    if self.v3:
                        a.counters[("udp_sent", p, "")] += sent
                        a.counters[("udp_recv", p, "")] += recv
                    if scope is not None and sent:
                        bucket = a.peer_pk.setdefault(scope, [0, 0])
                        bucket[0] += sent
                        bucket[1] += recv
                if on["icmp"]:
                    ires = "success" if icmp else "fail"
                    a.counters[("icmp", p, ires)] += 1
                    a.zc[("z_icmp", zp, ires)] += 1
                    a.zc[("z_icmp_sent", zp, "")] += 1
                    a.zc[("z_icmp_recv", zp, "")] += 1 if icmp else 0
                    if scope is not None:
                        bucket = a.peer_pk.setdefault(scope, [0, 0])
                        bucket[0] += 1
                        bucket[1] += 1 if icmp else 0
            # Both rounds of a tick run at once here, so the tcp round reads this tick's pings: the agent's
            # icmp round runs on its own phase and may lose a break's first round (breaks.go).
            for check, ok in (("icmp", icmp_ok), ("tcp", tcp_ok)):
                if on[check]:
                    a.breaks.round(check, PROBE, t, ok, on["tcp"], on["icmp"])
        if (t - a.phase) % (DNS if self.v3 else PROBE) == 0:
            dns_ok = (any(self.flow_ok(a.node, c.plane, d, "pod", t, "control") for d in c.dns_nodes)
                      and not within(t, tl.dns_down))
            r = tl.dns_fail_ratio(a.node, t)
            if dns_ok and r and prand("dns", a.node, t) < r:
                dns_ok = False
            a.dns["success" if dns_ok else "fail"] += 1
        if (t - a.pphase) % PMTU == 0:
            for p in a.peers:
                _, _, _, alive = self.outcome(a, p, t)
                if not alive:
                    continue
                hole = tl.pmtu_hole(a.node, p, t)
                res = "fail" if hole else "success"
                a.counters[("pmtu", p, res)] += 1
                a.zc[("z_pmtu", zone[p], res)] += 1
                size = tl.probe_size(a.node, t) or c.node_mtu.get(a.node, c.mtu)
                red = tl.pmtu_reduced(a.node, p, t)
                a.gauges[("pmtu_bytes", p)] = hole or (min(size, red) if red else size)
                if self.v3:
                    a.gauges[("pmtu_probe_bytes", p)] = size
        if c.external_targets and (t - a.ephase) % c.external_interval == 0:
            for target in c.external_targets:
                a.ext[(target, "fail" if tl.ext_failed(target, a.node, t) else "success")] += 1
                a.ext[(target, "success")] += 0
                a.ext[(target, "fail")] += 0
                a.ext_seen.add(target)

    def uplink_ok(self, n, t):
        """Can n's agent get an echo past its node at all: not under node_isolate, no iptables egress
        filter (stateful: an ingress filter lets the answers of n's own echoes in), and in the pod
        network a live pod datapath."""
        tl = self.tl
        if any(a <= t < b for a, b, _ in tl.isolate.get(n, ())):
            return False
        if self.c.plane == "pod" and within(t, tl.net_down.get(n, ())):
            return False
        return not any(a <= t < b and d in ("egress", "both") for d, _, a, b, _k in tl.filters.get(n, ()))

    def uplink_round(self, a, t):
        """One round of internal/checker/uplink for a's agent: the gateway lookup when due, then one
        burst per target. A burst counts only when it ran in time (a starved agent drops it whole,
        reason late) and, for an anchor, once the anchor answered this run at least once."""
        tl, c, n = self.tl, self.c, a.node
        ok = self.uplink_ok(n, t)
        if t >= a.gw_next:
            # Under hostNetwork the route table always answers; the pod's walk hears nothing while the
            # node's own port drops everything.
            heard = c.host_network or (ok and tl.uplink_p(n, "gateway", None, t, port_only=True) < 1)
            found = tl.gateway_of(n, t)
            if not heard:
                pass
            elif a.gw is None or found == a.gw_candidate:
                a.gw, a.gw_candidate = found, None
            elif found == a.gw:
                a.gw_candidate = None
            else:
                a.gw_candidate = found
            a.gw_next = t + (GW_RETRY if a.gw is None or a.gw_candidate else GW_REDISCOVER)
            if a.gw is not None:
                self.gw_reg[n] = a.gw
        starve = tl.starved(n, t)
        seed, seed_time = tl.loss_draw(tl.uplink_seed(n, t), t)
        if a.up_late is None:
            a.up_late = 0
        targets = [("gateway", "gateway", a.gw, c.gw_discovery)]
        targets += [(name, "anchor", addr, "static") for name, addr in c.anchors.items()]
        for name, kind, addr, disc in targets:
            info = {"source_node": n, "target": name, "target_kind": kind, "address": addr or "",
                    "discovery": disc, "state": "ok"}
            a.up_info[name] = info
            if addr is None:
                info["state"] = "undiscovered"
                continue
            if starve and prand("up-late", n, name, t) < starve["probe_fail"]:
                a.up_late += 1
                continue
            p = 1.0 if not ok else tl.uplink_p(n, kind, name, t)
            got = UPLINK_PACKETS if not p else sum(
                1 for i in range(UPLINK_PACKETS) if not prand("up", seed, n, name, seed_time, i) < p)
            if kind == "anchor":
                if got:
                    a.answered.add(name)
                if name not in a.answered:
                    info["state"] = "never_answered"
                    continue
            cnt = a.up.setdefault(name, [kind, 0, 0])
            cnt[1] += UPLINK_PACKETS
            cnt[2] += got

    # ---- series
    def agent_series(self, a, t):
        c = self.c
        n = a.node
        zone = c.zone
        base = {"pod": a.pod.name, "instance": a.inst, "job": "kconmon-ng-agent"}
        if self.v3:
            base["node"] = n
        out = {}
        pair_only = c.detail == "zone-only"
        ordered = self.v3 and a.start >= c.no_pair_order.get(n, -FOREVER)
        names = {"tcp": "tcp_results_total", "udp": "udp_results_total", "icmp": "icmp_results_total",
                 "pmtu": "pmtu_results_total", "udp_sent": "udp_packets_sent_total",
                 "udp_recv": "udp_packets_received_total", "tcp_fail": "tcp_failures_total"}

        def pair(d):
            return {"source_node": n, "destination_node": d, "source_zone": zone[n], "destination_zone": zone[d]}

        if not pair_only:
            for (fam, d, r), v in a.counters.items():
                lab = pair(d)
                if fam == "tcp_fail":
                    lab["reason"] = r
                elif r:
                    lab["result"] = r
                out[key(f"{PREFIX}_{names[fam]}", {**lab, **base})] = v
            for (fam, d), v in a.gauges.items():
                name = "udp_packet_loss_ratio" if fam == "udp_loss" else fam
                out[key(f"{PREFIX}_{name}", {**pair(d), **base})] = v
            for d in a.intended:
                out[key(f"{PREFIX}_probe_intended", {"source_node": n, "destination_node": d, **base})] = 1
                if ordered:
                    # Python compares str by code point, which is UTF-8 byte order, as Go's < is.
                    out[key(f"{PREFIX}_pair_order", {**pair(d), **base})] = 1 if n < d else 0
        sizes = [v for (fam, _), v in a.gauges.items() if fam == "pmtu_probe_bytes"]
        if sizes:
            out[key(f"{PREFIX}_agent_pmtu_probe_bytes", {"source_node": n, **base})] = max(sizes)
        if ordered:
            for dz in a.order_zones:
                out[key(f"{PREFIX}_zone_pair_order", {"source_zone": zone[n], "destination_zone": dz, **base})] = \
                    1 if zone[n] < dz else 0
        for (fam, dz, r), v in a.zc.items():
            lab = {"source_zone": zone[n], "destination_zone": dz}
            if fam in ("z_tcp", "z_udp", "z_icmp", "z_pmtu"):
                name = f"{PREFIX}_zone_{fam[2:]}_results_total"
                lab["result"] = r
            else:
                proto, kind = fam[2:].split("_")
                name = f"{PREFIX}_zone_{proto}_packets_{'sent' if kind == 'sent' else 'received'}_total"
            out[key(name, {**lab, **base})] = v
        for r, v in a.dns.items():
            out[key(f"{PREFIX}_dns_results_total", {
                "host": "kubernetes.default.svc.cluster.local", "resolver": "system",
                "source_node": n, "source_zone": zone[n], "result": r, **base})] = v
        for (target, r), v in a.ext.items():
            out[key(f"{PREFIX}_external_results_total", {
                "source_node": n, "source_zone": zone[n], "target": target, "target_kind": "host",
                "check_type": "tcp", "result": r, **base})] = v
        out[key("process_start_time_seconds", base)] = a.start
        if self.v3:
            # Labelled source_node like the agent's other per-agent gauges, so rules join them to pairs.
            starve = self.tl.starved(n, t)
            own = {"source_node": n, **base}
            out[key(f"{PREFIX}_agent_sched_latency_p99_seconds", own)] = starve["sched"] if starve else 0.0004
            out[key(f"{PREFIX}_agent_cpu_throttled_ratio", own)] = starve["throttled"] if starve else 0
            out[key(f"{PREFIX}_agent_cpu_pressure_some_ratio", own)] = starve["psi"] if starve else 0.02
            out[key(f"{PREFIX}_agent_peer_breaks_total", own)] = a.breaks.breaks
            out[key(f"{PREFIX}_agent_peer_breaks_long_total", own)] = a.breaks.long
            if c.checkers["uplink"]:
                out.update(self.uplink_series(a, base))
        return out

    def uplink_series(self, a, base):
        """internal/metrics/uplink.go: per agent, whatever the metrics detail (the same-DC view is meant
        to survive counters-only and zone-only). Counters appear at their first counted burst or peer
        packet, as WithLabelValues creates them; bursts_dropped_total{reason=late} at the first round."""
        n, z = a.node, self.c.zone[a.node]
        out = {}
        for name, (kind, sent, recv) in a.up.items():
            lab = {"source_node": n, "source_zone": z, "target": name, "target_kind": kind, **base}
            out[key(f"{PREFIX}_uplink_packets_sent_total", lab)] = sent
            out[key(f"{PREFIX}_uplink_packets_received_total", lab)] = recv
        for scope, (sent, recv) in a.peer_pk.items():
            lab = {"source_node": n, "source_zone": z, "peer_scope": scope, **base}
            out[key(f"{PREFIX}_peer_packets_sent_total", lab)] = sent
            out[key(f"{PREFIX}_peer_packets_received_total", lab)] = recv
        for info in a.up_info.values():
            out[key(f"{PREFIX}_uplink_target_info", {**info, **base})] = 1
        if a.up_late is not None:
            out[key(f"{PREFIX}_uplink_bursts_dropped_total", {"source_node": n, "reason": "late", **base})] = a.up_late
        if a.gw is not None:
            for target in sorted(a.ext_seen):
                lab = {"source_node": n, "target": target, "via": self.c.external_via[target], **base}
                out[key(f"{PREFIX}_external_target_via", lab)] = 1
        return out

    def ctrl_series(self, r, t):
        c, tl = self.c, self.tl
        base = {"pod": r.name, "instance": f"{r.name}:9091", "job": "kconmon-ng-controller"}
        is_leader = self.leader is r
        reg_nodes = {v[0] for v in self.registry.values()} if is_leader else set()
        exp = 0
        for n in c.nodes:
            if tl.node_exists(n, t) and (not tl.cordoned(n, t) or n in reg_nodes):
                exp += 1
        ext = len(self.ext_registry) if is_leader else 0
        out = {
            key(f"{PREFIX}_controller_leader", base): 1 if is_leader else 0,
            key(f"{PREFIX}_controller_expected_agents", base): exp,
            key(f"{PREFIX}_controller_registered_agents", base): (len(self.registry) + ext) if is_leader else 0,
            key(f"{PREFIX}_controller_external_agents", base): ext,
        }
        if self.v3 and t >= r.start + INFORMER_SYNC:
            # Every replica exports the node facts from its own node informer (F2).
            for n in c.nodes:
                if tl.node_exists(n, t):
                    zl = {"node": n, "zone": c.zone[n]}
                    out[key(f"{PREFIX}_node_ready", {**zl, **base})] = 1 if tl.node_ready(n, t) else 0
                    out[key(f"{PREFIX}_node_schedulable", {**zl, **base})] = 0 if tl.cordoned(n, t) else 1
        if not (self.v3 and is_leader and self.synced(t)):
            return out
        reason = tl.degraded_reason(t)
        for n in c.nodes:
            if not tl.node_exists(n, t):
                continue
            zl = {"node": n, "zone": c.zone[n]}
            np = self.np.get(n) if reason is None else None
            # Degraded, presence is unknown: no node_agent at all, and the cordon's order is unknown,
            # so maintenance is cordoned and NotReady as before 3.0.
            maint = np["maintenance"] if np is not None else (tl.cordoned(n, t) and not tl.node_ready(n, t))
            out[key(f"{PREFIX}_node_maintenance", {"node": n, **base})] = 1 if maint else 0
            st = None if n in self.withheld or reason is not None else self.state.get(n)
            if st is not None:
                for s in AGENT_STATES:
                    out[key(f"{PREFIX}_node_agent", {**zl, "state": s, "external": "false", **base})] = 1 if s == st else 0
            if np is not None and np["departed_since"] is not None and st == "departed":
                out[key(f"{PREFIX}_node_agent_departed_since_seconds", {"node": n, **base})] = np["departed_since"]
            if np is not None and np["started"] is not None:
                out[key(f"{PREFIX}_agent_container_started_seconds", {"node": n, **base})] = np["started"]
            if reason is None:
                ps = self.pod_state(n, t)
                for s in POD_STATES:
                    out[key(f"{PREFIX}_node_agent_pod", {"node": n, "state": s, **base})] = 1 if s == ps else 0
        for name in c.external_agents if reason is None else ():
            st = "registered" if name in self.ext_registry else "lost"
            for s in AGENT_STATES:
                out[key(f"{PREFIX}_node_agent", {"node": name, "zone": "external", "state": s,
                                                 "external": "true", **base})] = 1 if s == st else 0
        for inf in ("nodes", "pods"):
            synced = not (reason in ("unsynced", "forbidden") and inf == "pods")
            out[key(f"{PREFIX}_controller_informer_synced", {"informer": inf, **base})] = 1 if synced else 0
        if reason == "store" and t % 60 == 0:
            self.store_errors["write"] += 1
        for op in ("read", "write"):
            out[key(f"{PREFIX}_controller_state_store_errors_total", {"op": op, **base})] = self.store_errors[op]
        for rs in DEGRADED_REASONS:
            out[key(f"{PREFIX}_controller_degraded", {"reason": rs, **base})] = 1 if rs == reason else 0
        return out

    def scrape(self, t):
        c, tl = self.c, self.tl
        if within(t, tl.prom_down):
            self.prom_was_down = True
            return
        if self.prom_was_down:
            # A restarted Prometheus has no scrape cache: series that vanished meanwhile get no marker.
            self.last_scraped = {}
            self.prom_was_down = False
        prom = c.prom_node
        # Each target is scraped at its own phase (cluster.scrape_phase); a target that left service
        # discovery gets its markers at the next scrape it would have had.
        off = t % c.scrape
        targets = {}
        for n in c.nodes:
            if c.target_phase("agent", n) != off:
                continue
            pod = tl.pod_at(n, t)
            if pod is None or pod.uid not in self.pod_ip:
                continue
            gen = self.pod_ip[pod.uid]
            a = self.agents.get(n)
            up = {"pod": pod.name, "instance": f"10.244.{c.index[n]}.{gen}:9091", "job": "kconmon-ng-agent"}
            if self.v3:
                up["node"] = n
            ok = (a is not None and a.pod is pod and a.gen == gen and tl.node_state(n, t) == "up"
                  and not within(t, tl.hung.get(n, ()))
                  and self.flow_ok(prom, "pod", n, c.plane, t, "control")
                  and not tl.scrape_failed("agents", n, t))
            targets[("agent", pod.uid, gen)] = (up, self.agent_series(a, t) if ok else None)
        for r in tl.ctrl:
            if not (r.start <= t < r.end) or c.target_phase("ctrl") != off:
                continue
            up = {"pod": r.name, "instance": f"{r.name}:9091", "job": "kconmon-ng-controller"}
            ok = (tl.node_state(r.node, t) == "up" and self.flow_ok(prom, "pod", r.node, "pod", t, "control")
                  and not tl.scrape_failed("controller", r.node, t))
            targets[("ctrl", r.name)] = (up, self.ctrl_series(r, t) if ok else None)
        for name in c.external_agents:
            if name not in self.ext_registry or c.target_phase("ext", name) != off:
                continue
            up = {"job": "kconmon-ng-agent-external", "instance": f"{name}:9091", "node": name,
                  "zone": "external", "external": "true", "agent_id": f"{name}-{name}"}
            ok = not within(t, tl.ext_agent_unscraped.get(name, ())) and not tl.scrape_failed("agents", name, t)
            targets[("ext", name)] = (up, {} if ok else None)
        for tgt in list(self.last_scraped):
            if tgt not in targets and self.last_scraped[tgt][2] == off:
                up_key, prev, _ = self.last_scraped.pop(tgt)
                for k in prev:
                    self.series[k][t] = STALE
                self.series[up_key][t] = STALE
        for tgt, (up, ser) in targets.items():
            up_key = key("up", up)
            prev = self.last_scraped.get(tgt, (up_key, set(), off))[1]
            if ser is None:
                for k in prev:
                    self.series[k][t] = STALE
                self.series[up_key][t] = 0
                self.last_scraped[tgt] = (up_key, set(), off)
                continue
            for k, v in ser.items():
                self.series[k][t] = v
            for k in prev - set(ser):
                self.series[k][t] = STALE
            self.series[up_key][t] = 1
            self.last_scraped[tgt] = (up_key, set(ser), off)

    # ---- main loop
    def run(self):
        c = self.c
        offs = set(c.scrape_phase.values()) | {c.scrape_phase.get("default", 0)}
        for t in range(0, self.sc.end + 1):
            self.now = t
            self.lifecycle(t)
            self.election(t)
            self.sweep(t)
            self.external_heartbeats(t)
            self.talk(t)
            if self.v3:
                self.presence(t)
                if c.lease_handback:
                    self.handback(t)
            if self.dirty:
                self.broadcast(t)
                self.dirty = False
            for a in self.agents.values():
                if a.rejoin_until == t and a.ctrl_peers is not None:
                    a.rejoin_until = -1
                    self.apply_peers(a, a.ctrl_peers, t)
                if t % 60 == 0:
                    self.sweep_departed(a, t)
            for a in self.agents.values():
                if a.probing and a.stopping is None and self.tl.node_state(a.node, t) == "up" \
                        and not within(t, self.tl.hung.get(a.node, ())):
                    self.probe(a, t)
            if t % c.scrape in offs:
                self.scrape(t)
        return self

    # ---- queries for tests and tools
    def select(self, name, **labels):
        out = []
        for k, pts in self.series.items():
            if k not in self._parsed:
                self._parsed[k] = parse_key(k)
            nm, lab = self._parsed[k]
            if nm == name and all(lab.get(x) == str(v) for x, v in labels.items()):
                out.append((lab, pts))
        return out


def key(name, labels):
    return name + "{" + ",".join(f'{k}="{v}"' for k, v in labels.items() if v != "") + "}"


_KEY = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)\{(.*)\}$')
_LABEL = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"')


def parse_key(k):
    m = _KEY.match(k)
    if not m:
        return k, {}
    return m.group(1), dict(_LABEL.findall(m.group(2)))


def simulate(sc):
    return World(sc).run()


def engine_view(series, engine, scrape=None, dedup=0, eval_delay=0):
    """What the rule engine reads. Prometheus: the samples as scraped. vmalert over VictoriaMetrics:
    -dedup.minScrapeInterval keeps the last sample of every (k*D-D, k*D] interval, and
    -rule.evalDelay makes the rule at wall time t see data up to t-evalDelay, which the test files
    express by moving every sample evalDelay later."""
    if engine == "prometheus":
        return series
    out = {}
    for k, pts in series.items():
        ts = sorted(pts)
        if dedup:
            last = {}
            for x in ts:
                last[-(-x // dedup)] = x
            ts = sorted(last.values())
        out[k] = {x + eval_delay: pts[x] for x in ts}
    return out
