# Architecture

kconmon-ng is three components with one direction of trust: agents measure,
and everything else reads. Results never transit the controller: they go
straight from each agent's `/metrics` into your Prometheus.

## Components: agent, controller, console

```mermaid
flowchart TB
    subgraph nodes["Every node (DaemonSet)"]
        A1["Agent<br/>TCP · UDP · ICMP · path MTU · DNS · HTTP checkers<br/>Episode traces<br/>/metrics :8080 and :9091"]
        A2["Agent"]
        A3["Agent"]
    end
    C["Controller (Deployment)<br/>agent registry, TTL eviction<br/>node watcher (zones)<br/>topology API · diagnostics<br/>leader election"]
    P["Prometheus (yours)"]
    W["Console (optional Deployment)"]

    A1 <-. "probes between all pairs<br/>(data plane)" .-> A2
    A2 <-.-> A3
    A1 <-.-> A3
    A1 -- "gRPC :9090<br/>register · heartbeat 5s<br/>peer list pushed on change" --> C
    C -- "domain events (gRPC stream,<br/>when events.enabled)" --> W
    P -- "scrape :9091" --> nodes
    W -- "queries" --> P
    W -- "topology API" --> C
```

**The agent** is a DaemonSet: one pod per node, running the enabled checkers
(TCP, UDP, ICMP, path MTU, DNS, HTTP, external and uplink).
It traces selected paths during loss episodes and exports Prometheus
metrics. It needs no Kubernetes API access and never links client-go.

**The controller** is a Deployment: it keeps the agent registry (heartbeats,
TTL eviction), watches nodes to resolve each agent's zone label, serves the
topology API and an on-demand [diagnostics endpoint](../api.md), and streams
domain events to the console when `controller.events.enabled` is on. It is
outside the routine peer probe path. It relays diagnostics and trace reports.

**The console** is an optional web UI Deployment, off by default. It reads
your Prometheus and the controller's APIs; with a PostgreSQL DSN it adds
history, incidents, auth and managed alert rules. See
[Enable the console](../getting-started/enable-the-console.md).

## How a probe becomes a metric

1. A checker fires on its interval (5s for TCP/UDP/ICMP, 60s for path
   MTU) against each peer. DNS runs every second per host and resolver.
2. The result lands in the agent's local Prometheus registry: latency
   histograms, loss/jitter gauges, result counters, labelled with
   `source_node`, `destination_node`, `source_zone`, `destination_zone`.
3. Prometheus scrapes each agent (and the controller). The chart offers a
   `ServiceMonitor`, or you write [one scrape
   job](../getting-started/install-15-min.md#no-prometheus-operator); either
   way there is a dedicated `metrics` port (9091) separate from the API port.
4. Everything downstream is a Prometheus query over those series:
   dashboards, the Console's Matrix and Metrics pages, the alert rules.

Four design decisions matter at 3am, each on its own line:

- [Episode traces](../configuration.md#uplink-checks-and-episode-traces)
  share limits per node and a 15m cooldown per target.
- When a peer leaves the topology, its per-pair gauges are dropped at once
  instead of lingering as ghost readings for a node that no longer exists,
  and its counters and histograms 10 minutes later.
- An agent deregisters on shutdown, so a rolling restart of kconmon-ng does
  not write false loss into its own metrics.
- Config is parsed with unknown keys rejected, so a typo fails fast instead
  of being silently ignored, and it reloads on change: checker settings,
  `logLevel`, the topology and the agent TTL apply live, while ports,
  identity and the gateway wait for a restart and say so in the log
  ([what reloads](../configuration.md#what-reloads-and-what-does-not)).

## Peer discovery over gRPC

Agents register with the controller over gRPC (`config.grpcPort`, 9090) and
subscribe to a peer-list stream, with no polling and nothing to configure on
the agent side. The
controller pushes the full list on every change: an agent joining, leaving,
deregistering on shutdown, or being evicted after missing heartbeats for
`config.controllerAgentTtl`. Agents heartbeat every **5 seconds**; the TTL
defaults to 30s with a floor of 10s, so eviction takes at least two missed
heartbeats and by default six. At registration the controller reads the
node's `config.failureDomainLabel` (`topology.kubernetes.io/zone` by default)
and hands the zone back, so every metric carries zones without anyone writing
them down; see [Mesh and planes](mesh-and-planes.md). A 3.0.0 agent's registration replaces the
older ones on its node; an older pod's agent is refused (`FailedPrecondition`) while a newer pod's
agent holds the node, and keeps retrying. `Deregister` is leader-only and answers once the
departure is on record. An agent that falls silent while its pod stays (a hung or cut-off node) is
not dropped with its registration: its peers keep it in their lists, flagged lost, and keep probing
it until it comes back, departs by plan or its pod is gone. An external agent that falls silent is
lost the same way, and stays in the lists for a day
([External agents](../external-agents.md#presence-registered-lost-departed)).

The channel is plaintext and unauthenticated, safe only inside the cluster
boundary: the port is never exposed, and the optional NetworkPolicy pins it
further. Agents outside the cluster never dial it: since v2.3.0 they connect
to a separate TLS gateway on the controller, authenticated with a bootstrap
token or a client certificate. [External agents](../external-agents.md) covers
the setup and the trust model.

## Domain events

The stream the console's realtime features hang off carries five event types,
defined in `api/proto/kconmon.proto`:

- **TopologyChanged**: a refetch signal naming the subject of one change
  (`agent_registered`, `zone_updated`, `agent_deregistered`,
  `agent_evicted`); a live console refreshes Matrix and Topology on it
  instead of polling.
- **CheckObserved**: the outcome of a completed on-demand diagnostic check
  of any type but `mtr` (`pmtu` included), not the continuous background
  probes.
- **MTRTriggered** and **MTRCompleted**: an on-demand traceroute (a console
  run or `kubectl kconmon mtr`) was dispatched and finished. Episode reports travel
  separately as `TraceCompleted` to path history, outside the live feed.
- **DiagnosticProgress**: the progress of an on-demand check, such as a run
  started from [Run checks](../console/run-checks.md): `dispatched`, then
  `timeout` or `error` when it fails, and `undelivered` after a
  CheckObserved or MTRCompleted whose HTTP answer could not be written.

The [Events page](../console/events.md) is the live feed of all five; with a
database, the ingested history is what the
[Time Machine](../console/time-machine.md) folds past topology from.

## High availability

- **Controller**: two replicas with `controller.leaderElection: true` are
  the default since 3.0.0 (an empty `controller.replicaCount` means 2 with
  leader election and 1 without), so a node that hangs with the leader on it
  costs a lease expiry, not the monitor. Only the
  leader is active: it alone holds the registry and the departure records
  and serves topology; standbys wait on the lease. Every replica runs the
  node and agent pod informers, so a new leader starts with warm caches. The
  chart spreads the replicas with a preferred `podAntiAffinity` by
  `kubernetes.io/hostname` while `controller.affinity` is empty (a set
  affinity replaces it whole), and renders a PodDisruptionBudget
  (`minAvailable: 1`) at more than one replica. The pod's grace period,
  `controller.terminationGracePeriodSeconds` (45s), covers a leader's
  shutdown: state written, departures in flight answered, lease handed back,
  servers stopped, up to about 28s.
- **Failover is sized to beat the agent TTL.** The lease runs at a 15s
  duration with a 10s renew deadline and 2s retries, so a takeover completes
  well inside one 30s agent TTL. A leader that shuts down cleanly (a
  rolling restart) waits up to 3s to hand the lease back, so the standby
  takes over within about one 2s retry instead of waiting out the lease. The
  new leader does start with an empty registry: a standby holds no agents
  by design, and the topology API
  answers `503 not the leader` rather than reporting a fleet of zero. After a
  clean handover the gap closes fast: heartbeats are not leader-gated, so an
  agent's next 5s heartbeat gets `NotFound` from the new leader and triggers
  immediate re-registration, and topology is repopulated within a few
  heartbeat intervals. An agent whose redial lands on the standby gets `not
  the leader`, redials through the Service and retries about every second
  instead of backing off. When the leader's node hangs it takes longer: the
  agents learn of it when keepalive drops their streams (10s to 15s), and the
  Service keeps the dead pod as an endpoint until its node turns NotReady
  (40s to 50s), so a fresh connection reaches it about half the time. Such an
  attempt gives up at the agent's 3s connect timeout (5s once a connection is
  up and the call hangs), and the agent redials at once instead of backing
  off, so it gets several draws through the Service before the new leader's
  30s lost grace ends. An agent that loses every draw is read lost for a
  sample or two until it registers. For 30s after re-registering it only adds peers
  from the new leader's lists, which at first name only the agents already
  back, so pairs towards agents that have not re-registered yet keep being
  probed; after that the newest list applies as it is.
- **Presence is taken over, not guessed.** A new leader waits for its node
  and agent pod informers (up to 30s; a refused list is not waited out), reads
  the state ConfigMap, and only
  then decides which agents are lost and sends the fleet one FULL_SYNC; the
  30s lost grace runs from that moment. Until then a `Deregister` that names
  its pod, or comes from an external agent, answers `Unavailable` and the
  agent retries it. A leader that cannot get there (403 on pods or the
  ConfigMap, informers not synced in time, a
  ConfigMap missing or written by a newer controller) runs degraded: peer
  lists from registrations and departures acknowledged at once, as in 2.5,
  with `kconmon_ng_controller_degraded{reason}` set; so does a
  leader whose state writes are refused, or fail for 30s. Unlike 2.5, a node
  the leader planned with whose registration runs out without a
  `Deregister` stays in the lists, flagged lost, until it registers again,
  its Node object is deleted or the leader leaves degraded mode: a node that
  hangs meanwhile keeps being probed. The leader keeps that set on its Lease
  (an annotation, cleared once presence is back), so a leader that takes
  over meanwhile goes on with it.
  A node still silent when presence returns stays listed through the new
  sync grace, until presence calls it lost or gone. The departures it
  acknowledged meanwhile ride on the same annotation and go into the state
  ConfigMap once presence is back, so a node that rebooted gracefully and is
  still down can read departed until the bound expires. It looks
  again every minute and recovers in place once it can read the state and
  write it back. On SIGTERM the leader still takes departures for 2s (the
  agent on its own node stops with it on a reboot), then writes its queued
  state and the departures in progress; with leader election it then answers
  further departures that name their pod or come through the gateway `not
  the leader` (the agent takes them to the next leader) and only then hands
  the lease back, while without it, having no successor, it records them
  until it exits. A 2.x in-cluster agent's `Deregister` keeps the 2.5
  answer. A replica that loses the lease
  drops presence and every leader-only series at once.
  A 403 after watch sync puts the leader into `forbidden` at the next
  minute check. When presence resumes, the leader checks registered
  callers again, evicts failures and answers their next heartbeat with
  `NotFound` so they register again.
  [Metrics](../metrics.md#presence-leader-only) lists the gauges.
- **Maintenance order.** The state ConfigMap keeps `cordon` as `before`,
  `after` or `assumed` (first seen cordoned and NotReady without history).
  The order cannot improve until uncordon or removal clears it. Silence
  an already failed node in Alertmanager. Replicas timestamp a live
  container start locally and use the earlier of `startedAt` and first
  sight for a listed start.
- **Isolated leader.** After two agent TTLs without hearing any in-cluster
  agent while pods run, the leader returns the Lease and waits two lease
  durations to contend. For 30m from hand-back, or until it hears an agent
  while leading, that process keeps a Lease it wins again and warns once
  per affected term. Each replica can hand back once in that interval.
  Restart clears this memory.
- **Agents survive the controller being away.** Registration retries in the
  background while the agent's health endpoints are already up, and during a
  controller restart, upgrade or outage the probes keep running against the
  last known peer list: an incident at the coordinator does not blind the
  fleet at exactly the wrong moment. The peer list resumes updating on
  re-registration.
- **The monitor watches itself.** Two bundled alert rules,
  `KconmonAgentsMissing` and `KconmonControllerDown`, page you when agents or
  the controller leader go missing, so a kconmon-ng that goes quiet does not
  read as a healthy network. `expected_agents` is derived from the node
  informer, which every replica runs, so the first rule reads the leader's
  copy. Since 3.0.0 the informer runs with `controller.leaderElection: false`
  too, where the single replica reports itself leader.
- **Console**: stateless; run `console.replicas: 2` once
  `redis.existingSecret` points at a shared bus (sessions, rate limits and
  realtime fan-out live there).
