# Metrics and alerting reference

All metric names use the configurable prefix (default `kconmon_ng`). The common
label set for peer metrics ("peer" below) is `source_node`,
`destination_node`, `source_zone`, `destination_zone`.

External checks use a **different** label set ("external" below):
`source_node`, `source_zone`, `target`, `target_kind`, `check_type`. There is
no `destination_node` or `destination_zone`, because the destination is not a
peer: `target` is the operator's NAME for it (never an address), `target_kind`
is the closed set `host|url` and `check_type` is the probe's own type
(`icmp|tcp|dns|http`). `check_type` is what keeps two checks on one target
apart. Everything that is not http collapses to `target_kind="host"`, so
without it an icmp and a tcp check on the same target would share one series
and average each other's failures away. **The two label sets never mix**: no
external metric carries the peer labels and no peer family carries a `target`
label, so a dashboard or recording rule keyed on peer labels never picks up an
external series.

Every histogram on this page uses the same 13-bucket scale, in seconds,
except the two TCP connect histograms:

```
0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0
```

plus the implicit `+Inf`, `_sum` and `_count`: 16 series per histogram.

From 3.0.0, `tcp_connect_duration_seconds` and `zone_tcp_connect_seconds`
add `2.0` and `3.0` to that scale, 15 buckets and 18 series per histogram:

```
0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0, 2.5, 3.0, 5.0
```

A lost SYN is resent after 1s and again 2s later, so a connect that needed
one retransmit lands in `(1, 2]` and one that needed two in `(3, 5]`. Every
older bound stays, so no existing `le` series goes away.

## Agent: TCP

| Metric                                    | Type      | Labels          | Description                        |
| ----------------------------------------- | --------- | --------------- | ---------------------------------- |
| `kconmon_ng_tcp_connect_duration_seconds` | histogram | peer            | TCP connect phase duration         |
| `kconmon_ng_tcp_total_duration_seconds`   | histogram | peer            | Total TCP probe RTT                |
| `kconmon_ng_tcp_results_total`            | counter   | peer + `result` | Probe outcomes: `success` / `fail` |
| `kconmon_ng_tcp_failures_total`           | counter   | peer + `reason` | Failed probes by reason (3.0.0+)   |

A probe is a TCP connect followed by `GET /readyz` on the peer's HTTP port.
The connect histograms (`tcp_connect_duration_seconds` and
`zone_tcp_connect_seconds`) observe every probe whose connect succeeded. Since
2.5.2 the total-duration ones (`tcp_total_duration_seconds` and
`zone_tcp_total_seconds`) observe only successful probes, a `/readyz` that
answered 200: a timeout, a reset or another status counts as `fail` and stays
out of them, so the time spent giving up does not land in the RTT quantiles.

From 3.0.0 every failed probe also counts once in `tcp_failures_total`, under
one `reason`, so the reasons of a pair add up to its `result="fail"`:

- `timeout`: the connect got no answer within `checkers.tcp.timeout`, the SYN
  and its retransmits lost or dropped by a filter.
- `refused`: the peer's host answered the SYN with a reset, or an ICMP port
  unreachable came back: nothing listens on the port, or a filter rejects.
- `reset`: the connection was reset or aborted, while connecting or during
  `/readyz`.
- `unreachable`: no route, or an ICMP host, network or administratively
  prohibited unreachable came back.
- `readiness_timeout`: the connect worked and `/readyz` did not answer before
  the probe's timeout ran out.
- `readiness_status`: `/readyz` answered, with something other than 200.
- `other`: anything else, such as a local permission error, a connection
  closed without a response or a cancelled probe.

The reason comes from the error number and the timeout flag of the error, not
from its text, so Linux and macOS land on the same reason. `/readyz` opens a
connection of its own, and a failure before it has one counts as a connect
failure. The counter is not created ahead of time: a pair gets a series for a
reason on its first failure with that reason and has none while healthy, so
`rate()` does not see that first failure. Use it to break failures down; for
a failure rate use `tcp_results_total`, whose series exist from the start.

## Agent: UDP

| Metric                                  | Type      | Labels          | Description                                                       |
| --------------------------------------- | --------- | --------------- | ----------------------------------------------------------------- |
| `kconmon_ng_udp_rtt_seconds`            | histogram | peer            | Mean UDP round-trip time                                          |
| `kconmon_ng_udp_jitter_seconds`         | gauge     | peer            | Inter-packet delay variation                                      |
| `kconmon_ng_udp_packet_loss_ratio`      | gauge     | peer            | Packet loss ratio (0.0–1.0) of the last probe                     |
| `kconmon_ng_udp_results_total`          | counter   | peer + `result` | Probe outcomes                                                    |
| `kconmon_ng_udp_packets_sent_total`     | counter   | peer            | Probe packets put on the wire (3.0.0+)                            |
| `kconmon_ng_udp_packets_received_total` | counter   | peer            | Echoes received before the probe's deadline (3.0.0+)              |

A probe is one burst: `checkers.udp.packets` datagrams `packetGap` apart, and
every echo that comes back within `probeTimeout` of the last send slot counts
as received; a later one is a loss. From 3.0.0 the loss of a pair over a
window comes from the two packet counters, which count every burst in the
window:

```promql
1 - rate(kconmon_ng_udp_packets_received_total[5m])
  / rate(kconmon_ng_udp_packets_sent_total[5m])
```

The loss gauge holds the last probe only and stays for dashboards; the 3.0.0
alert rules do not read it. Both counters exist at 0 from the moment a peer
is in the agent's plan. A probe that put nothing on the wire (every write
refused by the local kernel, or no socket at all) adds nothing to either
counter: it shows as a `fail` in `udp_results_total`, and the gauge reads 1
when writes were tried.

## Agent: ICMP

| Metric                              | Type      | Labels          | Description                 |
| ----------------------------------- | --------- | --------------- | --------------------------- |
| `kconmon_ng_icmp_rtt_seconds`       | histogram | peer            | ICMP round-trip time        |
| `kconmon_ng_icmp_packet_loss_ratio` | gauge     | peer            | Packet loss ratio (0.0–1.0) |
| `kconmon_ng_icmp_results_total`     | counter   | peer + `result` | Probe outcomes              |

An ICMP probe sends exactly one echo request, so `icmp_packet_loss_ratio` is
binary: `0` when the reply came back, `1` when it did not, held until the next
probe. For a loss rate over time, take the failure ratio of
`icmp_results_total` over a window, or the zone family's packet counters.

## Agent: Path MTU

Agents 2.5.0 and newer. Once a minute per peer, a small datagram and a full-size one with
Don't Fragment set go to the peer's UDP echo port; on a loss the agent bisects
the size and confirms a black hole before it reports one. The algorithm and
the direction each series covers are in
[The path MTU plane](concepts/mesh-and-planes.md#the-path-mtu-plane); the
failure itself in [Catch an MTU black hole](scenarios/mtu-black-hole.md).

| Metric                                | Type    | Labels          | Description |
| ------------------------------------- | ------- | --------------- | ----------- |
| `kconmon_ng_pmtu_bytes`               | gauge   | peer            | Largest IP datagram in bytes that crossed the pair on the last path MTU probe; written for ok, reduced and blackhole, absent while the last probe gave no verdict (since 3.0.0) |
| `kconmon_ng_pmtu_results_total`       | counter | peer + `result` | `result="success"` for ok and reduced, `fail` for a black hole; nothing for `unreachable` |
| `kconmon_ng_pmtu_probe_bytes`         | gauge   | peer            | The size the source probes this pair at: the MTU of its route to the peer (the route's `mtu`, never above the egress device's), or `checkers.pmtu.size`; written with `pmtu_bytes` |
| `kconmon_ng_agent_pmtu_probe_bytes`   | gauge   | `source_node`   | The largest `pmtu_probe_bytes` over this agent's pairs: the one probe-size series `agent.metrics.detail: zone-only` keeps. Compare a pair against its own `pmtu_probe_bytes` |

`unreachable` is the search ending without an MTU verdict: the 64-byte
datagram was lost twice, every size above 64 bytes was lost, the size the
bisection found was lost when sent again, or the time budget (half of
`checkers.pmtu.interval`) ran out before anything above 64 bytes crossed. It
writes no counter, so a lossy path is not counted as a black hole, and since
3.0.0 it deletes the pair's `pmtu_bytes`, as does a probe that could not send
at all: a pair whose echo port a policy closed reads as not measured rather
than as its last size. The next ok, reduced or blackhole verdict writes the
gauge again. Its loss shows on the UDP plane.

On Cilium the probe size, and with it every gauge on a healthy
path, is the MTU Cilium puts on the pod's routes: the underlay MTU minus the
encapsulation overhead, so 1450 with VXLAN on a 1500-byte underlay such as
kind, and 1400 with VXLAN on a Hetzner Cloud private network, whose NIC is
1450. Calico sets the MTU on the pod's `eth0` instead: with IPIP on a
1500-byte underlay that is 1480, and the probe and the gauge read 1480 on
every healthy pair.

The probe size is per pair because it comes from the route to each peer: a
hostNetwork or bare-host agent with a VPN route next to a 1500-byte LAN
probes its peers at different sizes. `agent_pmtu_probe_bytes` holds only the
largest of them, so a pair behind the smaller route would read as reduced
against it. `pmtu_probe_bytes` goes with `pmtu_bytes` when the peer leaves,
a zone changes, or a reload switches the pmtu plane off; a probe without a
verdict drops only `pmtu_bytes`, because the probe size comes from the
route, not from the path. The agent-level
series disappears once the agent has no pmtu pair left. Under
`agent.metrics.detail: zone-only` the per-pair gauge is dropped with every
other series that names a `destination_node`, and the agent-level one is the
probe size that remains.

### Telling a reduced path from a healthy one

A reduced path fails nothing, so no failure ratio shows it. Compare the size
that crossed with the size the source probes at:

    max by (source_node, destination_node) (kconmon_ng_pmtu_bytes)
      < on (source_node, destination_node)
    max by (source_node, destination_node) (kconmon_ng_pmtu_probe_bytes)

That reads the last probe. Behind ECMP the last probe may have crossed at
full size on a good next hop, so the bundled dashboards read the smallest size
in 10 minutes instead, as `PathMTUBlackHole` does:
`min by (source_node, destination_node) (min_over_time(kconmon_ng_pmtu_bytes[10m]))`
in place of the first operand.

A black hole is below the probe size too. To keep only the paths that say
so, drop the pairs with failed probes, as the Overview dashboard's reduced
path tile does:

    (min by (source_node, destination_node) (min_over_time(kconmon_ng_pmtu_bytes[10m]))
      < on (source_node, destination_node)
    max by (source_node, destination_node) (kconmon_ng_pmtu_probe_bytes))
      unless on (source_node, destination_node)
    (sum by (source_node, destination_node) (increase(kconmon_ng_pmtu_results_total{result="fail"}[15m])) > 0)

## Agent: DNS

The default `host="kubernetes.default.svc.cluster.local."` includes the
trailing dot (substitute your cluster domain). Each agent makes one lookup
per second per host and resolver. At 150 nodes the default A and AAAA
queries total 300 per second before caching. The counters and histogram
get five times as many observations as at 5s, with the same series count.


| Metric                            | Type      | Labels                                           | Description                              |
| --------------------------------- | --------- | ------------------------------------------------ | ---------------------------------------- |
| `kconmon_ng_dns_duration_seconds` | histogram | `host`, `resolver`, `source_node`, `source_zone` | Resolution duration per (host, resolver) |
| `kconmon_ng_dns_results_total`    | counter   | same + `result`                                  | Resolution outcomes                      |

## Agent: HTTP

| Metric                                     | Type      | Labels                                                                 | Description            |
| ------------------------------------------ | --------- | ---------------------------------------------------------------------- | ---------------------- |
| `kconmon_ng_http_dns_duration_seconds`     | histogram | `url`, `source_node`, `source_zone`                                    | DNS phase              |
| `kconmon_ng_http_connect_duration_seconds` | histogram | same                                                                   | TCP connect phase      |
| `kconmon_ng_http_tls_duration_seconds`     | histogram | same                                                                   | TLS handshake phase    |
| `kconmon_ng_http_ttfb_seconds`             | histogram | same                                                                   | Time to first byte     |
| `kconmon_ng_http_total_duration_seconds`   | histogram | same                                                                   | Total request duration |
| `kconmon_ng_http_results_total`            | counter   | `url`, `method`, `status_code`, `source_node`, `source_zone`, `result` | Request outcomes       |

The `url` label is the target URL as configured, except that a password in
its userinfo reads `xxxxx` (`https://probe:xxxxx@example.com/health`); the
agent's `check failed` log and on-demand results mask it the same way, and
so do the config errors about a target's `url` at startup and on a hot
reload. The query string is kept verbatim, so do not put tokens in it.

## Agent uplink

These series survive every detail level. The agent advertises `plane:uplink`.
The checker uses a fresh socket per burst. If a send or the end of the
reply wait slips by over five packet gaps the entire burst is discarded.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `kconmon_ng_uplink_packets_sent_total`, `kconmon_ng_uplink_packets_received_total` | counter | `source_node`, `source_zone`, `target`, `target_kind` | Counted echoes and replies. Kind is `gateway` or `anchor`, target is `gateway` or the anchor name |
| `kconmon_ng_peer_packets_sent_total`, `kconmon_ng_peer_packets_received_total` | counter | `source_node`, `source_zone`, `peer_scope` | Peer UDP and ICMP packets. `near` shares a known gateway, `far` includes unknown gateways. Lost peers are excluded |
| `kconmon_ng_uplink_target_info` | gauge | `source_node`, `target`, `target_kind`, `address`, `discovery`, `state` | 1 per target. Discovery is `route`, `trace`, `off` or `static` for anchors. State is `ok`, `undiscovered`, `socket_denied` or `never_answered` |
| `kconmon_ng_uplink_bursts_dropped_total` | counter | `source_node`, `reason` | Discarded bursts with `reason="late"` |
| `kconmon_ng_external_target_via` | gauge | `source_node`, `target`, `via` | 1 for a known path, `gateway` if its first router matches the uplink gateway, `local` otherwise. Absent for unknown paths |

An older controller cannot identify near peers. Disabling uplink removes
the peer buckets. A denied ping socket stops bursts, logs once and retries
after 10m. UDP discovery can still tell peers which segment this node uses.
See [uplink configuration](configuration.md#uplink-checks-and-episode-traces).

## Agent: MTR

These peer series come from episode traces, with mean RTT across cycles
per hop. Anchor reports have no destination node and stay out of them.


| Metric                           | Type    | Labels                                                    | Description                    |
| -------------------------------- | ------- | --------------------------------------------------------- | ------------------------------ |
| `kconmon_ng_mtr_triggered_total` | counter | peer                                                      | Peer traces counted when the agent processes the completed report, including traces that did not reach the destination |
| `kconmon_ng_mtr_hops`            | gauge   | peer                                                      | Hop count in the last trace    |
| `kconmon_ng_mtr_hop_rtt_seconds` | gauge   | `source_node`, `destination_node`, `hop_number`, `hop_ip` | Per-hop RTT                    |

## Agent: External

The probes of the Console's continuous external assignment: every external
target an agent checks on its own cadence. Gated on
`config.checkers.external.enabled`, which is **off by default**.

One-shot external diagnostics (`POST /api/v1/diagnostics` with
`destinationKind: external`) record no `kconmon_ng_external_*` series: their
target names are typed ad hoc, and nothing would ever retire a series minted
under one. They are counted by `kconmon_ng_controller_diagnostics_total` and
answered in the response and in the `CheckObserved` event (`MTRCompleted` for
`mtr`). A refused one-shot shows there as `success: false` with the refusal
text.

Every metric vector below stays empty until an external probe reports. A
"vec" in Prometheus client terms is a metric family whose series appear only
when a label combination is first written. An empty vec collects nothing, so
an agent with the feature off exposes a `/metrics` that is byte-identical to
the one it exposed before this family existed. That is also why the
`ExternalChecksFailing` rule stays inert instead of firing on an install that
never enabled the feature.

| Metric                                  | Type      | Labels              | Description                                             |
| --------------------------------------- | --------- | ------------------- | ------------------------------------------------------- |
| `kconmon_ng_external_duration_seconds`  | histogram | external            | Probe duration                                          |
| `kconmon_ng_external_rtt_seconds`       | histogram | external            | Round-trip time                                         |
| `kconmon_ng_external_packet_loss_ratio` | gauge     | external            | Packet loss ratio (0.0–1.0)                             |
| `kconmon_ng_external_results_total`     | counter   | external + `result` | Results that reached the network                        |
| `kconmon_ng_external_http_status_code`  | gauge     | external            | Last HTTP status code from an external `http` check     |
| `kconmon_ng_external_denied_total`      | counter   | external + `reason` | Probes refused by the allowlist: `cidr`/`resolve`/`disabled` |
| `kconmon_ng_external_specs_rejected_total` | counter | `source_node`, `check_type` | Assignment entries this agent could not parse (a definition no agent can run) |

`external_denied_total` is the one to alert on when a probe never happens:
a refused probe increments it and **not** `external_results_total`, so a
denied destination is a visible zero on the results counter, not a
failure rate. `reason=cidr` means the resolved address fell outside
`allowedCidrs` or inside `deniedCidrs`; `resolve` means the name did not
resolve; `disabled` means a spec arrived while `checkers.external.enabled`
was false.

When a target leaves the agent's assignment, every `kconmon_ng_external_*`
series of that target goes at once, counters and histograms included.

## Agent: Zone aggregates

The zone plane: every peer probe is recorded a second time under only
`source_zone` and `destination_zone` ("zone" below). Where the per-pair
families grow as N×(N−1) directed pairs, this family grows as N×Z (one set
per agent and destination zone), linear in N, and is what the `agent.metrics.detail: zone-only` scrape mode
keeps (see [Scaling and cardinality](#scaling-and-cardinality)). Each agent
exports its own zone view, so queries aggregate with
`sum by (source_zone, destination_zone)` exactly as they would across nodes.

!!! warning "The zone family comes from the agent image"
    The zone family is exported by the **agent binary**, from v2.3.0 on; a
    chart pointed at an older agent image gets none of it. Until the fleet
    runs an agent that exports it, the two zone alerts match no series and
    stay silent, the Zone Heatmap dashboard renders empty, and flipping
    `agent.metrics.detail: zone-only` drops the per-pair series with nothing
    replacing them: Prometheus goes dark on the mesh while the console keeps
    working. Upgrade the agent image first, flip the valve second.

| Metric                                        | Type      | Labels          | Description                        |
| --------------------------------------------- | --------- | --------------- | ---------------------------------- |
| `kconmon_ng_zone_tcp_connect_seconds`         | histogram | zone            | TCP connect phase duration         |
| `kconmon_ng_zone_tcp_total_seconds`           | histogram | zone            | Total TCP probe RTT                |
| `kconmon_ng_zone_udp_rtt_seconds`             | histogram | zone            | UDP round-trip time                |
| `kconmon_ng_zone_icmp_rtt_seconds`            | histogram | zone            | ICMP round-trip time               |
| `kconmon_ng_zone_tcp_results_total`           | counter   | zone + `result` | Probe outcomes: `success` / `fail` |
| `kconmon_ng_zone_udp_results_total`           | counter   | zone + `result` | Probe outcomes                     |
| `kconmon_ng_zone_icmp_results_total`          | counter   | zone + `result` | Probe outcomes                     |
| `kconmon_ng_zone_pmtu_results_total`          | counter   | zone + `result` | Path MTU probe outcomes            |
| `kconmon_ng_zone_pair_order` | gauge | `zone` | 1 if the source zone sorts before the destination in byte order, 0 otherwise (including ties). Kept per agent and destination zone |
| `kconmon_ng_zone_udp_packets_sent_total`      | counter   | zone            | UDP probe packets sent             |
| `kconmon_ng_zone_udp_packets_received_total`  | counter   | zone            | UDP probe packets received back    |
| `kconmon_ng_zone_icmp_packets_sent_total`     | counter   | zone            | ICMP probe packets sent            |
| `kconmon_ng_zone_icmp_packets_received_total` | counter   | zone            | ICMP probe packets received back   |

The histograms use the 13-bucket scale from the top of this page, except
`zone_tcp_connect_seconds`, which uses the TCP connect scale (3.0.0+).

Loss is counters here, on purpose: there is no zone loss-ratio gauge.
Averaging the per-pair `*_packet_loss_ratio` gauges into a zone would weight
an idle pair the same as a busy one and report a number no packet ever
experienced. The zone loss ratio worth trusting is packet-weighted:

```promql
(  sum by (source_zone, destination_zone) (rate(kconmon_ng_zone_udp_packets_sent_total[5m]))
 - sum by (source_zone, destination_zone) (rate(kconmon_ng_zone_udp_packets_received_total[5m])))
/  sum by (source_zone, destination_zone) (rate(kconmon_ng_zone_udp_packets_sent_total[5m]))
```

MTR has no zone family, also on purpose: a traceroute is evidence about one
concrete path, and folding hop counts across a zone would describe no path at
all.

## Agent: plan and self-monitoring

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_build_info` | gauge | `version`, `commit` | Build info; the value is always 1. The controller exports it too |
| `kconmon_ng_probe_intended` | gauge | `source_node`, `destination_node` | 1 for every directed pair the topology plan assigns this agent; absent means unplanned, never failing |
| `kconmon_ng_pair_order` | gauge | `source_node`, `destination_node`, `source_zone`, `destination_zone` | 1 if the source name sorts first in byte order, otherwise 0. One per planned direction, dropped at zone-only |
| `kconmon_ng_agent_peer_breaks_total` | counter | `source_node` | Breaks counted when they end |
| `kconmon_ng_agent_peer_breaks_long_total` | counter | `source_node` | Breaks counted as they reach `agent.flap.minBreakRounds` |
| `kconmon_ng_agent_probe_cycle_duration_seconds` | histogram | `checker` | Wall-clock duration of one checker's full round over all peers; buckets 0.05s to 60s |
| `kconmon_ng_agent_probe_cycle_overruns_total` | counter | `checker` | Rounds that took longer than the checker's configured interval |
| `kconmon_ng_agent_controller_reconnects_total` | counter | none | Times the agent lost its controller stream and registered again |
| `kconmon_ng_agent_peer_list_age_seconds` | gauge | none | Seconds since the last peer-list update from the controller (process age until the first one) |
| `kconmon_ng_agent_mtr_reactive_inflight` | gauge | none | Episode traces running now |
| `kconmon_ng_agent_mtr_reactive_coalesced_total` | counter | `reason` | Skipped starts due to `cooldown` per target, `saturated` concurrency or `hourly` quota |
| `kconmon_ng_agent_sched_latency_p99_seconds` | gauge | `source_node` | p99 time the agent's runnable goroutines waited for a CPU over the last 30s (3.0.0+) |
| `kconmon_ng_agent_cpu_throttled_ratio` | gauge | `source_node` | Share of CFS periods throttled in the agent's cgroup over the last 30s; 0 without a CPU limit (3.0.0+) |
| `kconmon_ng_agent_cpu_pressure_some_ratio` | gauge | `source_node` | PSI cpu `some avg10` of the agent's own cgroup, as a ratio (3.0.0+) |

PromQL cannot sort the two label values within a pair. The order gauges
expose a stable direction. The current pair alerts still use the
probing direction, including when older agents omit the gauges. A zone change at either end
retires the old pair gauge. Zone gauges persist.

A break lasts while more than half the peers probed fail TCP and, if on,
their latest ICMP check. ICMP sets the pace with TCP off. Gaps over two
intervals count missed rounds as broken, except across a TCP interval
change or disabling TCP. At 5s, five rounds take 25s. ICMP runs out of
phase, so 20s can give three or four rounds and 30s five or six. This
distinguishes a brief CNI restart from a longer stall between scrapes.
Both counters start at zero on every restart and survive all detail levels.

`probe_intended` is the plan made visible: under `topology.mode: sparse` it
names exactly the pairs this agent probes, which the console's matrix and
topology read. It costs one series per directed pair.

### CPU starvation of the source

A probe the agent could not run on time fails like a broken path. The three
starvation gauges say whether the *source* was short of CPU, so rules can set
aside the failures a starved agent took and page that agent instead. They are
per agent, labelled `source_node` like `agent_pmtu_probe_bytes` so they join
to pair series `on(source_node)`, and every `agent.metrics.detail` mode keeps
them. The agent samples them every 30s from what an unprivileged container
already sees, with no extra capability or mount:

- `agent_sched_latency_p99_seconds` comes from the Go runtime's
  `/sched/latencies:seconds` histogram, over the observations between two
  samples: the upper bound of the bucket holding the 99th percentile (the
  lower bound for the overflow bucket), 0 for a window without any. It
  appears with the second sample.
- `agent_cpu_throttled_ratio` is `nr_throttled / nr_periods` between two
  reads of the agent cgroup's `cpu.stat` (cgroup v2, or v1 under
  `cpu,cpuacct` or `cpu`), bounded 0 to 1. `throttled_usec` is not used:
  it adds up throttled time per CPU and passes 1 on a limit over several
  CPUs. Without a CPU limit no period elapses, and a cgroup without the cpu
  controller prints no counters at all; both read 0, since neither can be
  throttled. A counter going backwards (the kernel prints them as a signed
  int, so they wrap after 2^31 periods) starts a new window.
- `agent_cpu_pressure_some_ratio` is the `some avg10` line of the agent
  cgroup's own `cpu.pressure` (cgroup v2) divided by 100. Host-wide
  `/proc/pressure/cpu` is not read: a busy node shows pressure there while
  the agent still gets its CPU.

The cgroup is the one `/proc/self/cgroup` names (the v2 line, or the v1
`cpu` controller line joined onto its mount) when that directory exists, and
then only that one: a bare-host agent or a pod in the host cgroup namespace
sees the whole hierarchy, where the mount root is the host's own cgroup. In a
private cgroup namespace (the pod default on cgroup v2), and in a v1 pod whose
mount is a bind of its own cgroup, the named directory does not exist and the
mount root is the agent's. Each gauge is absent, never stale and never NaN,
while its source is unreadable: a runtime without the histogram, no readable
`cpu.stat` (one with a counter that does not parse spoils that sample only),
or no `cpu.pressure` (cgroup v1, PSI off with `psi=0`, or per-cgroup PSI off
with `cgroup.pressure` 0).

### When series go away

A peer that leaves the agent's peer list loses its per-pair gauges
(`udp_packet_loss_ratio`, `udp_jitter_seconds`, `icmp_packet_loss_ratio`,
`pmtu_bytes`, `mtr_hops`, `mtr_hop_rtt_seconds`, `probe_intended`, `pair_order`) at once.
Its counters and histograms (`tcp`, `udp`, `icmp` and `pmtu`
`_results_total`, `tcp_failures_total`, `udp_packets_sent_total`,
`udp_packets_received_total`,
the four per-pair histograms and `mtr_triggered_total`)
are deleted 10 minutes later, so a controller failover, which re-registers
the fleet one agent at a time, does not reset live pairs; a peer back within
those 10 minutes keeps its counters. For 30s after re-registering, an agent
also keeps the peers it had, so the new leader's first peer lists, which name
only the agents already back, do not drop the gauges of the others (see
[High availability](concepts/architecture.md#high-availability)). The zone family is never deleted. When
a node moves to another zone, or a peer does, the pair's series under the
old zone go at once: the per-pair gauges and, on agents 2.5.0 and newer,
the counters and histograms listed above too. The series under the new zone
start right away. A
checker switched off by a config reload drops its gauges at once; its
counters and histograms stop growing and stay until the restart.

## Controller

| Metric                                     | Type    | Labels             | Description                                |
| ------------------------------------------ | ------- | ------------------ | ------------------------------------------ |
| `kconmon_ng_controller_registered_agents`  | gauge   | none                | Currently registered agents, external ones included |
| `kconmon_ng_controller_expected_agents`    | gauge   | none                | Nodes expected to run an agent: schedulable ones, and cordoned ones while their agent is registered (before 2.5.2: schedulable nodes only) |
| `kconmon_ng_controller_external_agents`    | gauge   | none                | Registered agents running outside the cluster (through the external gateway); a subset of `registered_agents`, since 2.4.0 |
| `kconmon_ng_controller_grpc_connections`   | gauge   | none                | Active gRPC streaming connections          |
| `kconmon_ng_controller_peer_updates_total` | counter | none                | Peer-list updates broadcast to agents      |
| `kconmon_ng_controller_leader`             | gauge   | none                | `1` if this instance is the active leader  |
| `kconmon_ng_controller_diagnostics_total`  | counter | `type`, `result`   | On-demand diagnostics dispatched. `type` is the check type (`tcp`/`udp`/`icmp`/`pmtu`/`dns`/`http`/`mtr`); `result` is `ok`, `not_found`, `unsupported`, `timeout`, `error`, `undelivered` or `cancelled` (the caller's own connection to the controller closed first; a CLI interrupted through its port-forward is not seen and counts by its outcome) |
| `kconmon_ng_controller_event_subscribers`  | gauge   | none                | Open Console `WatchEvents` subscriptions on this replica |
| `kconmon_ng_controller_events_published_total` | counter | `type`         | Domain events published to `WatchEvents` subscribers: `topology_changed`, `check_observed`, `mtr_triggered`, `mtr_completed`, `diagnostic_progress`, `trace_completed` |
| `kconmon_ng_controller_external_subscribers` | gauge | none                | Active agent `WatchExternalChecks` subscriptions on this replica |
| `kconmon_ng_controller_external_assignments` | gauge | none                | Agents with a non-empty continuous external-check assignment |
| `kconmon_ng_node_ready`                    | gauge   | `node`, `zone`      | Every replica: `1` when the node's Ready condition is True, from the node informer |
| `kconmon_ng_node_schedulable`              | gauge   | `node`, `zone`      | Every replica: `1` unless the node is cordoned (`spec.unschedulable`) |
| `kconmon_ng_node_maintenance` | gauge | `node` | Leader only. Prior or assumed cordon and NotReady or departed. While degraded, cordoned and NotReady |
| `kconmon_ng_node_agent_departed_since_seconds` | gauge | `node` | Leader only. Unix time of deregistration or pod deletion, only while departed |
| `kconmon_ng_agent_container_started_seconds` | gauge | `node` | Leader only. Unix time of last known container start, absent before first start |
| `kconmon_ng_controller_callers_unbound_total` | counter | `call`, `reason` | Accepted `register` or `deregister` calls outside normal address binding. Absent until first use |
| `kconmon_ng_node_agent`                    | gauge   | `node`, `zone`, `state`, `external` | Leader only: the node's agent presence, one-hot over `state` (`registered`, `lost`, `departed`, `absent`, `not_expected`); `external` is `false` for cluster nodes and `true` for [external agents](external-agents.md#presence-registered-lost-departed), keyed by their `agent.nodeName` |
| `kconmon_ng_node_agent_pod`                | gauge   | `node`, `state`     | Leader only: the node's agent pod, one-hot over `state` (`ready`, `not_ready`, `crashloop`, `pending`, `none`) |
| `kconmon_ng_controller_informer_synced`    | gauge   | `informer`          | Leader only: `1` once the `nodes` or `pods` informer has its initial list, back to 0 after a 403 until it hears again |
| `kconmon_ng_controller_degraded`           | gauge   | `reason`            | Leader only: `1` for the reason the leader serves without presence (`forbidden`, `unsynced`, `store`), all `0` when it does not |
| `kconmon_ng_controller_state_store_errors_total` | counter | `op`        | Leader only: failed reads and writes (`read`, `write`) of the state ConfigMap |
| `kconmon_ng_controller_kept_overflow`      | gauge   | `kind`              | Leader only, with leader election: entries of the set a leader without presence keeps on its Lease (`departure`, `node`) that the annotation's 128 KiB cap leaves off; `0` normally |

All three external gauges are unlabelled by design. `external_assignments`
counts **agents, never specs**: a per-agent series would grow with the cluster
for no operational gain. `external_agents` is updated in the same registry
callback as `registered_agents` and zeroed with it when a replica loses the
lease; a fleet count of your own (a dashboard panel, a rule) subtracts it
to leave bare hosts out of the registered count, which `expected_agents`
(cluster nodes) never included.

### Presence and node facts { #presence-leader-only }

Every replica publishes `node_ready` and `node_schedulable` per node and
zone. A replica stops publishing them after a lease duration without a
Lease read. Use `min by (node)` to combine replicas. The presence states,
maintenance, start and departure times come from the leader.

The unbound caller counter distinguishes `first_use` (host network),
`first_use_pod` (pod UID behind NAT), `legacy` (an older pod without UID),
`unverified` (no synced informer and no address match) and `binding_off`
(a call that would fail binding). A registration checked again at sync
can count again under a first-use reason.

- **One-hot with explicit zeros.** `node_agent` carries all five `state`
  series of a node, exactly one at `1`; `node_agent_pod` carries all five of
  its own. A rule can then match `== 1` and see the state end, not wait for a
  series to go stale. `registered` is an agent that registered and
  heartbeats. A silent agent reads `lost` after registration expires.
  A node whose kubelet went silent (Ready Unknown after reporting) can
  read lost even without a started pod. `absent` requires a responding
  kubelet. `not_expected` covers nodes outside the DaemonSet plan.
  Acknowledged stops read `departed` until the departure bound expires
  unless cordoned beforehand. A first run and leader sync can withhold
  `node_agent` for up to 60s continuously outside degraded mode.
  A container restart in place preserves lost, or keeps departed for
  30s after a graceful stop. A successful registration ends the grace.
- **Series follow the nodes.** A node that leaves the informer takes all its
  series with it; a node whose zone label changes moves them to the new
  `zone`. Start and departure gauges appear only when known.
- **External agents.** Every host behind the gateway the leader knows gets
  its own five `node_agent` series with `external="true"`, `node` set to
  its `agent.nodeName` and `zone` to the zone it registered with, beside a
  cluster node of the same name if there is one. Only `registered`, `lost`
  and `departed` ever read `1`, and there is no `node_agent_pod`. Hosts that
  share a node name report the liveliest of their states. A host lost or
  departed for 7 days is forgotten and its series go
  ([External agents](external-agents.md#presence-registered-lost-departed)).
- **Degraded.** A leader that cannot list nodes or agent pods within 30s, has
  no right to them (403, degraded at once), or cannot use its state ConfigMap (403, missing,
  written by a newer controller, unreachable) serves peer lists from
  registrations, keeping a node whose registration ran out without a
  `Deregister` (flagged lost) until the mode ends, and acknowledges
  departures at once, keeping them (on its Lease, whose annotation is capped:
  `controller_kept_overflow`) until it can write them to the state ConfigMap.
  It sets
  `controller_degraded{reason}` (`forbidden`, `unsynced` or `store`, the
  others `0`) and looks again every minute; a fixed grant, a late sync or a
  repaired ConfigMap recovers without a failover. A leader with presence
  degrades the same way (`store`) when it can no longer write the state: at
  once on a refusal (403, a newer controller's state), after 30s of failing
  writes otherwise, since a departure it cannot record would turn a planned
  shutdown into a lost agent. To come back, the leader reads the state and
  writes it back unchanged: a grant that can read the ConfigMap but not
  update it stays degraded as `forbidden` instead of turning presence on
  every minute. While degraded nothing is written in the background, so
  `state_store_errors_total` grows by at most the minute's own attempt. While degraded,
  `node_ready` and `node_schedulable` stay (the informer knows them) and
  `node_agent` and `node_agent_pod` are not exported at all, external
  agents' included: presence is unknown, and a guessed state would page. A state document that is not
  JSON is not a reason: the leader goes on with an empty state, counts one
  `state_store_errors_total{op="read"}` and the next write replaces it.
- **Before the first decision.** A new leader exports `degraded` at all `0`
  and no `node_agent` while it waits for its informers and reads the state;
  they appear once presence is on.

### On a standby replica

A family appears on `/metrics` on its first write, and most of the table is
written only by the leader's work. A replica that has never held the lease
exports `kconmon_ng_build_info`, `expected_agents` (every replica runs the
node and agent pod informers), the two node facts, `leader` at `0` and the Go runtime and process
families, and nothing else from the table. A replica that lost the lease
deletes the leader-only presence families, `state_store_errors_total` included, the
moment it stops leading; of the rest it keeps what it wrote while leading:
`registered_agents`, `external_agents` and `external_assignments` drop to
`0`, the counters keep their totals. A panel or rule that wants the leader's
view joins on `kconmon_ng_controller_leader == 1`.

## Console

Scrape the console on `config.metricsPort`. The HTTP request counter and
duration histogram group methods outside GET, HEAD, POST, PUT, PATCH,
DELETE and OPTIONS under `other`.

The Console exposes its own families under the same prefix, namespaced
`_console_`, next to the Go runtime (`go_*`) and process (`process_*`)
families the agent and controller export too. What follows is the full
current registry, grouped by what each family watches.

A family appears on `/metrics` on its first write, not at `0` from startup,
and that includes the ones whose Labels column says `none`: they are vectors
with an empty label list. `ws_topics`, `ws_dropped_clients_total`,
`audit_dropped_total`, `runs_reaped_total` or
`webhook_maintenance_read_errors_total` stay absent until the first run,
drop or error, and a feature that is off never writes its families at all.
`build_info`, set at startup, and `ws_refused_total`, whose three series
exist at `0` from startup, are the exceptions. Read an absent family as zero
(`… or vector(0)`) rather than as a broken scrape.

### HTTP, realtime and the ingester

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_build_info` | gauge | `version`, `commit` | Build info; the value is always 1. The chart's ServiceMonitor adds `node`, the pod's node, to this series only |
| `kconmon_ng_console_http_requests_total` | counter | `method`, `path`, `status` | Console HTTP requests |
| `kconmon_ng_console_http_request_duration_seconds` | histogram | `method`, `path` | Request duration |
| `kconmon_ng_console_events_received_total` | counter | `type` | Controller domain events received by this replica's ingester |
| `kconmon_ng_console_events_deduped_total` | counter | none | Live events dropped by the WebSocket hub as duplicates another replica already ingested |
| `kconmon_ng_console_ingester_connected` | gauge | none | 1 while this replica holds an established `WatchEvents` stream to the controller, 0 otherwise from the start; absent when ingestion is off (no controller gRPC address) |
| `kconmon_ng_console_ingester_reconnects_total` | counter | `reason` | Reconnect attempts: `dial`, `stream`, `capability` |
| `kconmon_ng_console_ws_clients` | gauge | none | Currently connected WebSocket clients on this replica |
| `kconmon_ng_console_ws_messages_sent_total` | counter | `topic` | Envelopes handed to a client's send buffer |
| `kconmon_ng_console_ws_dropped_clients_total` | counter | none | Clients closed because their send buffer overflowed |
| `kconmon_ng_console_ws_refused_total` | counter | `limit` | `/ws` connections refused by a `websocket.*` cap: `total`, `address`, `subject`; all three series exist at 0 from startup (since 2.5.0) |
| `kconmon_ng_console_push_snapshots_total` | counter | `topic`, `result` | Server-side snapshot pushes: `ok`, `error` |
| `kconmon_ng_console_ws_topics` | gauge | none | Ephemeral `run:{id}` WebSocket topics currently registered |

### Store and retention

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_store_queries_total` | counter | `query`, `result` | Database queries by generated query name: `ok`, `conflict`, `error`, `canceled` (the caller gave up, a closed browser tab or a shutdown; a query past its deadline is an `error`) |
| `kconmon_ng_console_store_query_duration_seconds` | histogram | `query` | Query duration |
| `kconmon_ng_console_store_pool_conns` | gauge | `state` | Connection pool size: `acquired`, `idle`, `total` |
| `kconmon_ng_console_events_persisted_total` | counter | `result` | Controller events written to `topology_events`: `ok`, `conflict`, `error` |
| `kconmon_ng_console_retention_deleted_total` | counter | `table` | Rows deleted by the retention pruner, per swept table |

`retention_deleted_total{table}` deserves a proper introduction, since it is
the only visibility into the pruner. The `table` label is the pruner's sweep
list, a closed set of ten: `topology_events`, `audit_log`, `check_results`,
`check_runs`, `mtr_path_snapshots`, `mtr_hop_enrichment`, `annotations`,
`k8s_events`, `incidents`, `maintenance_windows`. `check_results` is the
highest-volume table of them, so a sweep falling behind shows there first.
There is no `webhooks` value on purpose: webhook
rows are configuration, not observation, and are never swept.

### Auth, RBAC and rate limits

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_auth_requests_total` | counter | `mode`, `result` | Authentication attempts: `ok`, `invalid`, `expired`, `error` |
| `kconmon_ng_console_authz_denied_total` | counter | `permission` | Requests denied by the authz policy |
| `kconmon_ng_console_audit_dropped_total` | counter | none | Audit entries dropped: the async write buffer (64 rows) was full, or a row found its share of it used up. Rows of failed requests and of anonymous or credential-less callers wait in an eighth of the buffer of their own on the RBAC, token, user, import, export and audit routes, and use at most half of the rest on other routes; one subject has at most 16 such rows waiting. Other rows stop at three quarters of the rest. What remains is kept for signed-in callers' successful requests on those routes and for successful sign-ins (local and OIDC) and password changes, which also wait up to 2 s for room. Also counts the failed rows of callers with no credential (a 401, a refused OIDC callback, a failed or rate-limited sign-in) past 120 a minute from one client address (/64 for IPv6), which are not stored |
| `kconmon_ng_console_rate_limited_total` | counter | `limit` | Requests refused with 429: `runs`, `login`, `promql` |
| `kconmon_ng_console_rate_limit_failopen_total` | counter | `limit` | Requests admitted because the KV backend was unreadable (fail-open) |
| `kconmon_ng_console_projection_guard_failopen_total` | counter | none | Definition writes admitted because the topology was unreadable (fail-open) |

The two `failopen` counters exist because the console deliberately fails open
in both places: a Valkey outage must not become a login outage, and a
controller outage must not become a config-write outage. Every admission they
count is a control that did not run, which is exactly why they are counted.

### Runs and the scheduler

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_runs_total` | counter | `type`, `status` | Diagnostics runs completed: `succeeded`, `partial`, `failed` |
| `kconmon_ng_console_run_pairs_total` | counter | `result` | Run pairs dispatched: `ok`, `failed`, `timeout` |
| `kconmon_ng_console_run_duration_seconds` | histogram | `type` | Run wall-clock duration |
| `kconmon_ng_console_scheduler_ticks_total` | counter | `result` | Schedule loop ticks: `ok`, `not-leader`, `error` |
| `kconmon_ng_console_scheduler_fired_total` | counter | `kind` | Runs started by the loop: `once`, `interval` |
| `kconmon_ng_console_scheduler_skipped_total` | counter | `reason` | Due schedules not fired: `overrun`, `disabled` |
| `kconmon_ng_console_runs_reaped_total` | counter | none | Runs force-finished as cancelled by the stuck-run reaper |
| `kconmon_ng_console_sweep_results_total` | counter | `source_zone`, `destination_zone`, `result` | Topology sweeper probes per zone pair: `ok`, `failed`, `timeout` |

`scheduler_ticks_total{result="not-leader"}` is the **normal** case on every
replica but one (the loop is a singleton on a PostgreSQL advisory lock), so
alerting on it is alerting on correct behavior.

### Continuous external checks

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_external_series_projected` | gauge | none | Prometheus series the assigned continuous external checks project |
| `kconmon_ng_console_external_reconciles_total` | counter | `result` | Reconcile ticks: `pushed`, `unchanged`, `not-leader`, `error`, `too-large` |
| `kconmon_ng_console_external_specs_skipped_total` | counter | `reason` | Definitions left out of the assignment: `check-type`, `destination-kind`, `unrunnable`, `over-budget` |

The skip reasons: `check-type` is a definition whose type cannot be a
continuous external check (udp, mtr; see
[External targets](scenarios/external-targets.md)); `destination-kind` is a
continuous check against cluster nodes, which is the agents' own peer mesh
already; `unrunnable` is the backstop for a definition no agent could parse
(http against a `host` target, dns without `params.query`) that a console
older than 2.5.0 stored, since the API refuses those at write time;
`over-budget` is a definition left out
so the assignment fits the controller's 8 MiB limit on
`PUT /api/v1/external-checks`. The reconciler sheds whole definitions, newest
first, so one added later never pushes out one already running, and logs one
WARN per skipped definition and reason, as for the other skips. `too-large` is
a tick the controller refused with 413 anyway, logged at ERROR: it refuses the whole assignment, and the agents keep the last one they
accepted until it shrinks.

### MTR path history and enrichment

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_mtr_snapshots_total` | counter | `result` | MTR traces projected into path history: `new-path`, `repeat`, `error` |
| `kconmon_ng_console_traces_persisted_total` | counter | `result` | Episode runs. `ok` recorded, `conflict` already stored, `invalid` unreadable report, `error` failed write. Check rising errors for missing history |
| `kconmon_ng_console_enrichment_cache_total` | counter | `result` | Hop addresses the TTL cache was asked about: `hit`, `miss` |
| `kconmon_ng_console_enrichment_lookups_total` | counter | `source`, `result` | Source lookups run for cache misses: `rdns\|asn\|city` × `ok\|miss\|error` |

`mtr_snapshots_total{result="new-path"}` is **the route-changed alerting
primitive**: it fires when a pair takes a route it has never taken before,
which is otherwise something an operator notices by diffing two traces by
hand. `repeat` is the steady state (a stable route re-confirmed) and is what
makes `new-path` meaningful: without it a silent projector and a stable
network look identical. `error` counts projections that never landed; a
projection failure never fails the pair (the `check_results` row is the
authority, the snapshot is a projection), so this counter is the only place
it is visible.

Enrichment is **two** counters instead of one, because a cache hit and a
source lookup are not the same event and cannot share a label set: one cached
row answers rdns, asn and city at once, so folding hits into a
`{source,result}` counter would mean attributing a hit to a source that never
ran. `enrichment_cache_total` increments once per requested IP, which makes
`hit/(hit+miss)` the cache hit ratio, the number that says whether
`mtr.enrichment.ttl` is doing its job. `enrichment_lookups_total` increments
once per source that actually ran for a missed IP: `ok` means the source
returned data, `miss` means it ran and knew nothing about the address (no PTR
record, or the address is not in the mmdb; an ordinary answer, not a
failure), `error` means the lookup itself failed. A source switched off in
config, or one whose file failed to open at boot, is never counted at all: a
series pinned at zero would read as "working and finding nothing".

### Kubernetes events and webhooks

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kconmon_ng_console_k8s_events_total` | counter | `result` | Kubernetes events the reader decided about: `stored`, `duplicate`, `filtered`, `error` |
| `kconmon_ng_console_webhook_deliveries_total` | counter | `result` | Webhook deliveries reaching a terminal decision: `ok`, `failed`, `filtered`; `ok` and `failed` are exported at 0 from the start |
| `kconmon_ng_console_webhook_suppressed_total` | counter | `event` | Alert edges a maintenance window held back: `alert.fired`, `alert.resolved` |
| `kconmon_ng_console_webhook_maintenance_read_errors_total` | counter | none | Alert watcher polls whose maintenance-window read failed |
| `kconmon_ng_console_webhook_endpoint_failing` | gauge | `endpoint` | 1 while an enabled endpoint's last delivery failed after all retries and none succeeded since, else 0; 0 for 10 minutes after the endpoint is disabled or deleted |
| `kconmon_ng_console_webhook_endpoint_last_delivery_timestamp_seconds` | gauge | `endpoint` | Unix time, whole seconds, of an enabled endpoint's last delivery outcome; no series before its first |

`k8s_events_total{result="duplicate"}` is the normal outcome of a relist, not
a failure: `kubernetesContext.resyncInterval` forces a periodic list, and
every already-stored row it returns costs one rejected INSERT and one
increment here. `filtered` is the fail-closed drop, a node event with no
topology to vouch for the node, and is the counter to watch if the timeline
looks quiet. A `filtered` rate that tracks the total usually means
`controller.url` is unset, not that the cluster is calm. Events for kinds the
reader does not handle are skipped uncounted, so `filtered` stays readable as
the one thing it means.

`webhook_deliveries_total` counts **one per delivery, never per HTTP
attempt**: a delivery that succeeds on the third rung of the retry ladder
(see [Set up alerting](scenarios/set-up-alerting.md#how-delivery-behaves)) is
one `ok`, not two `failed` and an `ok`. That is what makes
`failed/(ok+failed)` an endpoint-health ratio, not a retry-count
artefact. `filtered` is the steady state of an endpoint that does not
subscribe to the event (the equivalent of `repeat` above), and a disabled
endpoint is not counted at all, since a switched-off endpoint that kept
incrementing a series would read as a working one.

`webhook_endpoint_failing` and `webhook_endpoint_last_delivery_timestamp_seconds`
are the endpoint's row (`failures`, `last_attempt`) read back every 15s and
after each delivery outcome, one series per enabled endpoint keyed by its id;
a disabled or deleted endpoint reads 0 for 10 minutes, so a page on it
resolves at once although the rules hold a vanished series, then loses its
series. Every replica reads the same row, so the replicas agree whichever of
them delivered; a replica that cannot read the rows for a minute drops its
series rather than hold a stale value. They are what
`KconmonConsoleWebhookDeliveryFailing` reads. A delivery whose retries a
console shutdown cut short counts as `failed` in `webhook_deliveries_total`
and leaves the row as it was: the endpoint did not get to answer.

`webhook_suppressed_total` counts each edge once, when the window holds it: a
held `alert.fired` delivered after the window closes is not counted again.
The counter is per process, so a console restarted inside a window counts the
edges it still holds once more. `webhook_maintenance_read_errors_total` is the
alert watcher's own failed reads of the maintenance windows, apart from
`store_queries_total{query="ListMaintenanceWindows"}`, which the HTTP API
feeds too. On a failed read new alert edges go out unsuppressed and edges
already held stay held until a read succeeds.

### What the Console never puts in a label

No console metric carries a node name, pod name, namespace, event reason or
message, webhook name or URL, endpoint secret, incident title/scope/notes, an
IP, a hostname, an ASN, an organization, a country, a path hash, a
destination, or an annotation's text. The temptation is real in several
places (a `{node}`/`{reason}` breakdown of cluster events, a `{webhook}`
breakdown of deliveries, per-hop enrichment values that are sitting right
there in the resolved row), and each was rejected for the same two reasons:
unbounded cardinality fed by whatever the cluster (or an operator's keyboard)
decides to emit, and operator-typed strings landing in long-term storage.
Per-endpoint outcome lives on the `webhooks` row, where a bounded
per-endpoint fact belongs; the two `webhook_endpoint_*` gauges mirror that
row under the endpoint's id, a value the console generates, one series per
configured endpoint. Per-hop RTT already has an agent metric with
`hop_ip` in its label set (`kconmon_ng_mtr_hop_rtt_seconds`); the Console did
not add a second one, which is why the per-hop trend chart in the MTR
Explorer reads snapshot history, not Prometheus.

## The node label on agent targets

Since 3.0.0 every agent target carries `node`, the Kubernetes name of the
node the agent runs on, as a target label: it lands on the agent's `up` and
on every series the agent exports. A rule can then tie an agent that stopped
answering to its node without asking the controller, which is exactly the
case where the controller, or the node it ran on, is what failed. The value
is the agent's own `source_node` and the controller's `node` on the
[presence gauges](#presence-leader-only).

- **The chart's agent `ServiceMonitor`** (`serviceMonitor.enabled`) relabels
  `__meta_kubernetes_pod_node_name` to `node`, in every
  `agent.metrics.detail` mode.
- **External agents** get `node` from the controller's
  [SD target labels](external-agents.md#plain-prometheus), the node name
  the host registered with, together with `zone`, `external="true"` and
  `agent_id`. The chart's `ScrapeConfig` and a plain `http_sd_configs` job
  keep them as they come; there is nothing to add.
- **The controller's targets get no `node`.** Its `node_*` gauges carry their
  own; with Prometheus' default `honor_labels: false` a target label of the
  same name would move theirs to `exported_node`, and every presence rule
  would read the controller's own node. Keep the relabel off the controller
  in your own configs too.

Scraping the agents without the chart's `ServiceMonitor`, add the same
relabel. A `PodMonitor`:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: kconmon-ng-agent
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: kconmon-ng
      app.kubernetes.io/instance: kconmon-ng # the release name
      app.kubernetes.io/component: agent
  podMetricsEndpoints:
    - port: metrics
      path: /metrics
      relabelings:
        - sourceLabels: [__meta_kubernetes_pod_node_name]
          targetLabel: node
```

Plain Prometheus, a job for the agents alone:

```yaml
scrape_configs:
  - job_name: kconmon-ng-agent
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names: [kconmon-ng] # the release namespace
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_service_label_app_kubernetes_io_name
          - __meta_kubernetes_service_label_app_kubernetes_io_component
          - __meta_kubernetes_endpoint_port_name
        regex: kconmon-ng;agent;metrics
        action: keep
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
```

One job for the agents and the controller together, as in
[the install guide](getting-started/install-15-min.md#no-prometheus-operator),
writes `node` on the agent targets only:

```yaml
      - source_labels:
          - __meta_kubernetes_service_label_app_kubernetes_io_component
          - __meta_kubernetes_pod_node_name
        regex: agent;(.+)
        target_label: node
```

VictoriaMetrics: vm-operator's Prometheus converter turns the chart's
`ServiceMonitor` (or your `PodMonitor`) into a `VMServiceScrape`
(`VMPodScrape`) with the relabeling under `relabelConfigs`, so a converted
object needs nothing. Written by hand:

```yaml
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMServiceScrape
metadata:
  name: kconmon-ng-agent
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: kconmon-ng
      app.kubernetes.io/instance: kconmon-ng # the release name
      app.kubernetes.io/component: agent
  endpoints:
    - port: metrics
      path: /metrics
      relabelConfigs:
        - sourceLabels: [__meta_kubernetes_pod_node_name]
          targetLabel: node
```

A `VMPodScrape` takes the same `relabelConfigs` under
`podMetricsEndpoints`, and vmagent with `-promscrape.config` reads the plain
Prometheus job above as is. Whatever you write, keep `kconmon` in the job
name: the bundled dashboards filter on `job=~".*kconmon.*"`.

## Default alerting rules

Deployed when `prometheusRule.enabled: true`. The rules live in the chart
(`charts/kconmon-ng/templates/_rules_*.tpl`), not in Helm values: each alert has
`enabled`, `for`, `severity` and `labels` plus the thresholds it names under
`prometheusRule.<alertName>`, and extra rules are appended verbatim under
`prometheusRule.additionalRules`. Metric names in `expr` are printed from
`config.metricsPrefix` directly. Every built-in alert carries a `runbook_url`
to its section in [Alert runbooks](reference/alerts.md), which lists every
alert with its condition, what keeps it quiet and its timings, a `scope`
label with its level, and a `namespace` label with the release namespace.
[How alerting works](alerting/index.md) explains the contract and the
guarantees; the chart README's "Alerting rules" section documents the groups,
the records and the reasoning behind the expressions.

The Grafana dashboards in `dashboards/` get the same substitution: the chart
rewrites `kconmon_ng_` to `<config.metricsPrefix>_` in every panel as it
renders them (`templates/observability/dashboards.yaml`), so the shipped JSON
keeps the literal `kconmon_ng_` prefix and needs no hand-editing for a custom
prefix. Every surface the chart owns tracks the prefix; the only files that
keep the literal `kconmon_ng_` are the sources in the repo, which is what
makes the rewrite possible.

This static bundle is one of **two** rule layers: the Console's alerting
reconciler writes a separate, console-owned `PrometheusRule` from rules built
in the UI, and neither layer implies or touches the other. The two-layer
story, including how not to get paged twice, lives in
[Set up alerting](scenarios/set-up-alerting.md).

### Rule groups

The `PrometheusRule` holds [four rule groups](alerting/index.md#rule-groups-and-engines)
with explicit intervals. At each `evaluationInterval` (30s),
`kconmon-verdicts` turns raw probe counters into 0/1 verdicts and ratios per
pair and node, `kconmon-records` writes the records the alerts read, and
`kconmon-alerts` evaluates the alerts. The `kconmon-slow` group evaluates
flapping, chronic loss and baselines over 24h and 7d windows at each
`slowInterval` (5m). Some records depend on earlier samples
in their group, including their own prior state. Explicit read windows
allow for delayed writes. The windows
follow `prometheusRule.resolution`: the fast window is max(1m, 4 ×
resolution), so the rules see the same thing at a 15s scrape and at a 60s
scrape with VictoriaMetrics deduplication, only later.

Without the Prometheus Operator, let the chart render the groups as a
ConfigMap as well or instead (`prometheusRule.kinds: [ConfigMap]`: one key,
`kconmon-ng-rules.yaml`, to mount into vmalert's `-rule` or Prometheus's
`rule_files`), or take them out of the rendered object:

```bash
helm template kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng -f my-values.yaml \
  --set prometheusRule.enabled=true \
  --show-only templates/observability/prometheusrule.yaml | yq '.spec' > kconmon-rules.yaml
promtool check rules kconmon-rules.yaml
```

Render again on every chart upgrade: the rules change with the chart.

### Running them on VictoriaMetrics

vmalert evaluates the same rules; the chart's tests run every scenario in both
engines. Five settings matter:

- `prometheusRule.resolution`: set it to max(scrape interval,
  `-dedup.minScrapeInterval`). The chart cannot see the dedup interval, and
  windows sized for 15s on 60s data are too short.
- `prometheusRule.evalDelay`: keep it equal to vmalert's `-rule.evalDelay`
  (30s by default, meant to match vmselect's `-search.latencyOffset`).
- `-search.maxQueryLen` on vmselect (16384 bytes by default): the longest
  built-in rule stays under 15,872 bytes at the longest metric prefix the
  schema allows, so do not lower it.
- Set `-remoteWrite.url` on vmalert. Recording rules require a write
  destination. Check both recording groups if KconmonRecordsMissing fires.
- `-remoteRead.url` on vmalert: without it vmalert forgets on a restart how
  long each alert has been active, so a firing alert goes back to pending and
  waits its `for` again.

### What the rules cost

Most verdict records read each pair's counters over the fast window once
per evaluation. The node episode verdict (`kconmon:node_episode:bool`, the
fast per-node verdict NodeNetworkFlapping counts) is the expensive one: it
reads every pair of a node in both directions, about 1.25 million series
reads per evaluation at 150 nodes in full mesh and about 45 thousand at 125
nodes in sparse mode (estimates, not measured on a TSDB yet). Sparse mode
(`topology.mode`) is what keeps a large cluster cheap; see
[Scaling and cardinality](#scaling-and-cardinality).

## Scaling and cardinality

Per-pair, per-protocol measurement is the point of the tool, and it is also
the bill. This is the arithmetic, stated up front so nobody discovers it from
a Prometheus that stopped fitting in memory.

### What one pair costs

Every directed pair keeps these peer-labelled families
(`internal/metrics/prometheus.go`; the histograms use the scales from the top of this page):

| Families | Kind | Series per directed pair |
| --- | --- | --- |
| `tcp_connect_duration_seconds`, `tcp_total_duration_seconds`, `udp_rtt_seconds`, `icmp_rtt_seconds` | 4 histograms | 66: each is 13 buckets + `+Inf` + `_sum` + `_count` = 16, and `tcp_connect_duration_seconds` 18 with its 15 buckets (3.0.0+) |
| `udp_jitter_seconds`, `udp_packet_loss_ratio`, `icmp_packet_loss_ratio` | 3 gauges | 3 |
| `pmtu_bytes`, `pmtu_probe_bytes` | 2 gauges | 2 |
| `probe_intended` | 1 gauge | 1 |
| `pair_order` | 1 gauge | 1 |
| `tcp_results_total`, `udp_results_total`, `icmp_results_total`, `pmtu_results_total` | 4 counters | 8, two per family by `result` |
| `udp_packets_sent_total`, `udp_packets_received_total` | 2 counters | 2 (3.0.0+) |

That is **83 active series per directed pair** with the default checkers on
(`TestSeriesPerDirectedPair` in `internal/agent/series_budget_test.go` counts
them from a real registry). `tcp_failures_total` is not in the count: a pair
has one series per reason it has failed with, so none while it is healthy and
up to 7 more while it fails with every reason. Pairs are ordered
(node A probes B *and* B probes A), so N nodes make N×(N−1) directed pairs:

| Nodes | Directed pairs | Active series at 83/pair |
| --- | --- | --- |
| 10 | 90 | ~7.5k |
| 50 | 2,450 | ~203k |
| 100 | 9,900 | ~822k |

The MTR families (`mtr_triggered_total`, `mtr_hops`, `mtr_hop_rtt_seconds`)
appear for a pair only after the agent selects it for an episode trace. DNS and HTTP
scale differently (hosts × resolvers × nodes and URLs × nodes, linear in N)
and are negligible next to the mesh.

### Topology support

| Nodes | Full mesh | Sparse | Recommended plan |
|---|---|---|---|
| 2 to 75 | Supported | Supported, small fleets can fall back to full | Full |
| 76 to 150 | Experimental | Supported | Sparse |
| Above 150 | Outside the tested range | Outside the tested range | Measure before rollout |

The 75-node boundary is provisional. Helm does not know the fleet size.
Check the deployed topology during upgrades and preserve an explicit choice.
The chart ships `topology.mode: sparse`, `topology.sparse.autoThreshold: 76`
and `topology.sparse.probersPerNode: 6`. That is full mesh through 75 nodes and
sparse above. To keep full mesh for every fleet size, set
`topology.mode: full`. In sparse mode an explicit `autoThreshold` above
the fleet size also selects full mesh.

Count directed paths before adding any extra edges for missing zone pairs.
Full mesh uses N × (N − 1). Sparse uses N × min(k, N − 1) for k probers
when the size threshold does not force full mesh.

| Nodes | Full | Sparse, k = 4 | Sparse, k = 6 |
|---:|---:|---:|---:|
| 7 | 42 | 28 | 42 |
| 20 | 380 | 80 | 120 |
| 50 | 2450 | 200 | 300 |
| 68 | 4556 | 272 | 408 |
| 75 | 5550 | 300 | 450 |
| 76 | 5700 | 304 | 456 |
| 100 | 9900 | 400 | 600 |
| 125 | 15500 | 500 | 750 |
| 150 | 22350 | 600 | 900 |

Changing metric detail reduces stored series. Only topology changes how
many paths agents probe. At 125 sparse nodes, check group evaluation time
against the one-second target under representative load.

### Levers that exist today

- **The zone plane and the valve** (`agent.metrics.detail`). Every peer probe
  is also recorded into the [zone family](#agent-zone-aggregates), which
  grows as N×Z (one set per agent and destination zone) instead of N² node
  pairs, and the valve decides at
  scrape time how much of the per-pair detail Prometheus keeps:

  | `agent.metrics.detail` | Per directed pair | What remains |
  | --- | --- | --- |
  | `full` (default) | 83 series | everything |
  | `counters-only` | 17 series | drops the four per-pair histograms; gauges, result counters, the UDP packet counters and `tcp_failures_total` stay, every pair alert keeps firing |
  | `zone-only` | 0 series | drops every series naming a `destination_node`; the zone family (79 series per agent and destination zone), the per-agent `agent_pmtu_probe_bytes` and CPU starvation gauges, both break counters and the linear DNS/HTTP/external families stay |

  At 100 nodes: ~0.82M series at `full`, ~0.17M at `counters-only`, and at
  `zone-only` about 31k for the zone family in four zones, linear in N. Each
  agent exports its own view of the zone family (66 histogram series, 8
  result counters, 4 packet counters and 1 order gauge per destination zone), and Prometheus
  keeps one set per scraped agent. The valve renders as
  `metricRelabelings` on the agent `ServiceMonitor` and, since 2.4.0, on the
  external-agent `ScrapeConfig` as well (one shared template, so a bare host
  never returns detail the valve dropped for the pods); it needs
  `serviceMonitor.enabled` or `scrapeConfig.externalAgents.enabled`, and the
  chart refuses the valve without either. Plain-Prometheus equivalents, which
  the [external-agents scrape job](external-agents.md#plain-prometheus)
  carries verbatim:

  ```yaml
  metric_relabel_configs:
    # counters-only: drop the four per-pair histograms.
    - source_labels: [__name__]
      regex: kconmon_ng_(tcp_connect_duration|tcp_total_duration|udp_rtt|icmp_rtt)_seconds_(bucket|sum|count)
      action: drop
    # zone-only instead: a per-pair series is exactly one naming a destination node.
    # - source_labels: [destination_node]
    #   regex: .+
    #   action: drop
  ```

  Remember the version floor from the warning above: flip `zone-only` on a
  fleet of agents older than v2.3.0 and the per-pair series are dropped with
  nothing replacing them.

  Under `zone-only` the per-pair panels of the bundled dashboards go empty.
  The Overview dashboard's *Black-hole pairs (15m)* tile then counts zone
  pairs with a failed probe, from `zone_pmtu_results_total`, instead of
  reading 0.
- **Disable checkers you do not need** (`config.checkers.<type>.enabled`).
  Each protocol takes its whole per-pair family with it once the agents
  restart, which a `helm upgrade` does: TCP off saves 36 series/pair (it
  owns two of the four histograms), UDP off 22, ICMP off 19, path MTU off 4.
- **Drop only what you never query.** `counters-only` is the broad version of
  this; for something narrower (one histogram, one protocol) write your own
  `metric_relabel_configs` as above, or bring your own `ServiceMonitor` in
  place of `serviceMonitor.enabled`. Dropping a family's `_bucket` series
  costs you quantiles on that family and nothing else.
- **A longer scrape interval** (`serviceMonitor.interval`) cuts sample ingest
  and query cost, **not** series count; head cardinality stays the same.
- **Shorter retention or downsampling** on the backend bounds history cost;
  it does nothing for active series.

## Self-monitoring

kconmon-ng monitors itself so that degradation of the monitor raises an alert
instead of a silent gap. The controller derives
`kconmon_ng_controller_expected_agents` from its node informer and its
registry: every schedulable node, plus each cordoned node while its agent is
registered. The agent DaemonSet tolerates `node.kubernetes.io/unschedulable`,
so a cordoned node keeps its agent; before 2.5.2 the count left cordoned nodes
out while their agents still registered, so each cordoned node could hide one
missing agent elsewhere. A cordoned node whose agent is gone (drained and
powered off for maintenance) is not expected and does not fire.

Since 3.0.0 the agent alerts work per node from the presence gauges
(`kconmon_ng_node_agent`, `kconmon_ng_node_agent_pod`) and the scrape's `up{node}`, not from the
counts, and the controller watches itself through its own gauges:

- [KconmonAgentsMissing](reference/alerts.md#kconmonagentsmissing): a Ready
  node without a working agent (pod pending, crashlooping, not ready or
  absent, or the agent lost while the node is reachable).
- [KconmonAgentNotReporting](reference/alerts.md#kconmonagentnotreporting):
  an agent registered and probing that Prometheus does not scrape.
- [KconmonAgentUnresponsive](reference/alerts.md#kconmonagentunresponsive)
  and [KconmonAgentStarved](reference/alerts.md#kconmonagentstarved): an agent
  that does not answer its peers' TCP probes, or starves on CPU.
- [KconmonControllerDown](reference/alerts.md#kconmoncontrollerdown),
  [KconmonControllerNotScraped](reference/alerts.md#kconmoncontrollernotscraped)
  and [KconmonControllerDegraded](reference/alerts.md#kconmoncontrollerdegraded):
  no leader, no controller data, or a leader without its informers or its
  state ConfigMap. Agents keep probing the last peer list they received, so
  the network alerts still evaluate, but the presence facts are gone and the
  node alerts fall back to what Prometheus and the peers see.
- [KconmonExternalAgentDown](reference/alerts.md#kconmonexternalagentdown):
  an external agent the controller holds lost.
