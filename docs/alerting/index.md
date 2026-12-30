# How alerting works

The chart's `PrometheusRule` (`prometheusRule.enabled: true`) is built around
one promise: **one trouble gives one alert**, at the level that explains it,
named after its cause. This page is the contract behind that promise: the
levels, which alert takes which event, the labels routes can key on, and the
numbers the rule tests hold the rules to. What to do when a given alert fires
is in the [alert runbooks](../reference/alerts.md); how to switch the rules on
and route them is in [Set up alerting](../scenarios/set-up-alerting.md).
Coming from 2.x, read [Upgrading to 3.0](upgrading-to-3.0.md) first.

## The contract

1. **One trouble, one alert.** Every alert lives on one level of scale:
   cluster, zones, a group of nodes, a node, a pair of nodes, a target (a DNS
   name, an external target), an agent, or kconmon-ng itself. A level
   suppresses the levels below it that it explains. The suppression is part
   of each expression (`unless`): it works while an alert is still pending,
   on vmalert as on Prometheus, and needs no inhibit rule in Alertmanager.
   Direction (inbound, outbound, both) goes into the summary, not into the
   alert's identity, so a symmetric failure is one alert, not two.
2. **Planned work is silent.** A rollout of the agents or the controller, a
   controller failover, a reboot with a graceful Deregister, cordon plus drain
   plus power-off, adding and removing nodes, a CNI agent restart, a
   Prometheus restart or a scrape gap up to 5 minutes, and a hot config
   reload page nothing.
3. **The cause is in the name.** A node that is dead or cut off whole
   (`NodeLost`), a node that is up with its network down (`NodeNetworkDown`),
   an agent that does not answer on a live node (`KconmonAgentUnresponsive`),
   a starved source (`KconmonAgentStarved`), a degradation, a flap: different
   alerts. A network verdict needs network evidence: lost pings together with
   TCP timeouts. TCP failing while ping answers is a verdict about the agent
   or a TCP filter, never about the network.
4. **Timings hold** (the [guarantees](#guarantees) below): a break up to 60
   seconds pages nothing, a sustained failure pages within minutes, an alert
   resolves within minutes of recovery and does not flap at its threshold.
5. **Severity follows impact.** `critical`: a live node with a dead network, a
   group of unreachable nodes, a zone split, a cluster-wide network outage,
   or missing verdict records (`KconmonRecordsMissing`).
   `warning`: a single unreachable node (a dead host already pages through
   `KubeNodeNotReady` or your node-down alert), a pair, an agent, a
   degradation, a flap, DNS, external targets, and the other kconmon-ng
   health alerts. Every severity is a value: `prometheusRule.<alertName>.severity`.

## Levels

| Level | Alerts | Fires when | Severity |
|---|---|---|---|
| cluster | `ClusterNetworkDown` | a large part of the cluster is unreachable: at least max(3, 30% of N) nodes with most inbound pairs down, or a large share of all pairs down; not explained by `ZonePartition` | critical |
| cluster | `ClusterNetworkDegraded` | probes fail across the cluster at 10% or more and 20 times their 24h baseline, at half the sources or more, or at least half the nodes show UDP degradation | warning |
| zones | `ZonePartition` | half or more of the cross-zone pairs of a zone pair are down; one series per cluster, the zone pairs in the summary | critical |
| nodes | `NodesUnreachable` | two or more nodes at once are lost or have their network down, below the cluster floor; the nodes in the summary and the `nodes` annotation | critical |
| node | `NodeNetworkDown` | the node is up and its network is not: most of its pairs fail on the network in either direction, or its pod network is dead while the node stays Ready | critical |
| node | `NodeLost` | the node is dead or cut off whole: its agent is lost and the node is NotReady; without controller data, its agent is not scraped and most peers cannot reach it | warning |
| node | `NodeNetworkDegraded`, `NodeNetworkLossChronic` | 15m UDP degradation or outbound TCP failures with working pings, and persistent UDP loss over 24h respectively | warning |
| node | `NodeUplinkDegraded` | loss to the gateway or anchors while peer traffic stays healthy, one series for shared egress loss | warning |
| node | `NodeNetworkFlapping` | three or more short episodes in 7 days | warning |
| node | `NodePathMTUBlackHole` | half or more of the node's pairs lose full-size packets, or its outbound paths carry less than usual for the source zone | warning |
| agent | `KconmonAgentUnresponsive`, `KconmonAgentsMissing`, `KconmonAgentStarved`, `KconmonAgentNotReporting` | the agent fails TCP while its node answers ping; its pod is missing, pending, not ready or crashlooping; it starves on CPU; it is registered but not scraped. Missing, starving or unscraped agents on half the nodes or more are one series | warning |
| pair | `PairNetworkDown`, `TCPChecksFailing`, `UDPLossHigh`, `PathMTUBlackHole`, `ZonePathMTUBlackHole` | one pair, not explained by a level above | warning |
| target | `TCPProbesFailingClusterWide`, `DNSFailingClusterWide`, `DNSChecksFailing`, `ExternalTargetDown`, `ExternalChecksFailing` | a TCP policy on the whole cluster; a name that half the nodes cannot resolve, or one node that cannot; an external target down for most sources, or for one | warning |
| self | `KconmonRecordsMissing` | missing network verdicts despite at least two healthy scrapes from distinct eligible agents throughout the window and two samples of a planned probe in the fast window | critical |
| self | `KconmonControllerDown`, `KconmonControllerNotScraped`, `KconmonControllerDegraded`, `KconmonExternalAgentDown` | no leader; the controller is not scraped; the leader runs without presence (no RBAC, informers not synced, state ConfigMap errors) for 5m; an external agent is lost, half of them or more as one series | warning |

The exact conditions, thresholds and `for` of each alert, and what to check
first, are in the [runbooks](../reference/alerts.md). Two rules of thumb
explain most of the table:

- **Who decides "lost".** The controller derives an agent's state from
  Kubernetes objects: the node, the agent pod and a record of every planned
  departure, kept in a ConfigMap. A silent node can read `lost` even
  without a started agent pod. A graceful stop reads `departed` for
  up to `controller.presence.departureBound` (30m) unless cordoned
  beforehand. Network verdicts can still run without controller data.
- **Attribution.** A node's verdict counts only pairs that nothing else
  explains: pairs whose other end is lost, in maintenance, down both ways or
  starving are left out, but only while those are fewer than half the nodes,
  or a large outage would explain itself away. A node verdict needs a strict
  majority and at least min(3, N-1) independent checkers; at N of 3 or less it
  needs every peer, and at N = 2 there are no node verdicts, only pair
  verdicts and `NodeLost` from the controller. The cluster and zone alerts
  count raw pairs, without attribution.

## Labels

| Label | On | Value |
|---|---|---|
| `severity` | every alert | `critical` or `warning`, from `prometheusRule.<alertName>.severity` |
| `scope` | every alert | `cluster`, `zones`, `nodes`, `node`, `pair`, `target`, `agent` or `self` |
| `namespace` | every alert | the release namespace |
| `node` | node and agent alerts, `DNSChecksFailing`, `ExternalChecksFailing`, `KconmonExternalAgentDown` | the Kubernetes node name, as kube-state-metrics writes it |
| `source_node`, `destination_node` | pair alerts | the two ends in byte order, with probe direction in the summary |
| `source_zone`, `destination_zone` | pair alerts and `ZonePathMTUBlackHole`, where nodes have zones | the zones follow their nodes, or sort in byte order for a zone pair |
| `host`, `resolver` / `target` | DNS / external target alerts | the name and resolver probed / the target |

`pod`, `instance` and `job` of an agent are never part of an alert's identity:
an agent pod that restarts or moves does not open a new alert. `severity`,
`scope` and `namespace` are the chart's and refused as user labels. Your own
labels go in two places: `prometheusRule.additionalLabels` on every built-in
alert (a paging flag, a team, `shadow: "true"` for a trial run) and
`prometheusRule.<alertName>.labels` on one.

```yaml
prometheusRule:
  enabled: true
  additionalLabels:
    team: platform
  nodeNetworkDown:
    labels:
      page: "true" # route only this one to the pager
```

Since suppression lives in the expressions, an Alertmanager config for
kconmon-ng needs no inhibit rules between its alerts. Route on `scope` and
`severity`, group by `alertname` plus the scale keys (`node`, or
`source_node` and `destination_node`), and let the upper levels keep the
lower ones quiet.

## Guarantees

The rule tests pin these numbers in both engines (`promtool test rules` and
`vmalert-tool unittest`), from the scenarios in
[`hack/alert-sim/scenarios`](https://github.com/EsDmitrii/kconmon-ng/tree/main/hack/alert-sim/scenarios),
which run the catalogue at both data resolutions below. Times are from the
start of the event, for clusters of 7 to 12 nodes with
`evaluationInterval: 30s`.

To check episode timing use `hack/alert-sim/run.sh --oracle episodes`.
The simulator uses 50s node grace, no extra grace after eviction, and
evaluation offsets of 8s for verdicts and 21s for alerts. It models
clean uplink data by default. Set `checkers: {uplink: false}` to omit it.
To reproduce the CI scenarios, set up the [pinned Prometheus tools](https://github.com/EsDmitrii/kconmon-ng/blob/main/hack/alert-sim/README.md#oversized-prometheus-scenarios-in-ci).
Run all three commands from the repository root. The last two verify
coverage on both engines and exact episode timing for the P1 cases.

```bash
export ALERT_SIM_SERVER_TEST="$(mktemp -d)"
hack/alert-sim/run.sh --slow --oracle episodes --json "$ALERT_SIM_SERVER_TEST/episodes.jsonl"
python3 hack/alert-sim/check_matrix.py "$ALERT_SIM_SERVER_TEST/episodes.jsonl"
python3 hack/alert-sim/check_p1.py "$ALERT_SIM_SERVER_TEST/episodes.jsonl"
```

For a rule review, `hack/gate.sh TASK BASE` also checks the
scenario battery and state budget. It expects a separate review note
as described in `hack/alert-sim/README.md`. Use
`hack/rules-test/deps.py readers` to identify dependent rules.

| | 15s scrape | 60s scrape, 60s dedup |
|---|---|---|
| Single short break without a down page | up to 60s (90s tested) | up to about 2m |
| Counted as an episode for `NodeNetworkFlapping` | from about 30s | a 90s stall can qualify |
| `NodeLost` (node dead or cut off) | 4-4.5 min | 4-5.5 min |
| `NodeNetworkDown` (node up, network down) | 6-7 min | 7-10.5 min |
| `NodesUnreachable` including the wait for a possible larger outage | 3-4.5 min | 4-9 min |
| `ZonePartition`, `ClusterNetworkDown` | 2.5-4 min | 3-8 min |
| `ClusterNetworkDown`, view from one node | 3-5 min | 4-9 min |
| `ClusterNetworkDegraded` (a few minutes of 15-20% failed probes) | 2-3.5 min | 4-6.5 min |
| Typical outage recovery | within 2 min | within 5 min |

The `NodeNetworkDown` times above describe a complete cut. Sustained
partial loss can take longer. In the seven-node scenario with 70% loss,
detection takes up to 16 minutes at 1m resolution. See the
[signal requirements](../reference/alerts.md#nodenetworkdown).

For partial DNS failures, MTU repairs and agent restarts see the
[per-alert recovery limits](../reference/alerts.md#timing).

- **Pairs.** A pair alert such as `PairNetworkDown` waits its `for` (3m) on
  top of the fast window: 3-5 minutes at a 15s scrape.
- **No flapping at a threshold.** Hysteresis is inside the expressions: an
  alert that has fired holds while the condition stays above a lower bar
  (the `hold*` values), so an outage that hovers around a threshold pages
  once, and nodes that recover one at a time do not page one by one.
- **Planned work.** Agent and controller rollouts, a controller failover,
  graceful reboots, cordon with drain and power-off, new and removed nodes, a
  CNI rollout and Prometheus restarts are scenarios of their own, in both
  profiles, and each expects no alert at all.
- **Scale.** N from 2 to 150 (the scenarios run 2 to 125 nodes),
  full mesh through 75 nodes and sparse above 75,
  `agent.metrics.detail` full and counters-only, Prometheus and
  vmalert on VictoriaMetrics. Under `zone-only` the node and pair verdicts are
  off (no per-pair series reach the TSDB) and the chart's NOTES say so.

## Windows come from the data resolution

`prometheusRule.resolution` is max(scrape interval, dedup interval). The
chart sizes every window from it: the fast window is max(1m, 4 x resolution),
the slow one twice that, and `evaluationInterval` (30s) may be at most half
the fast window. Empty, it takes `serviceMonitor.interval` while the chart's
ServiceMonitor is on; otherwise the render fails and asks for it.
**On VictoriaMetrics with `-dedup.minScrapeInterval`, set it to at least the
dedup interval:** the chart cannot see dedup, and windows sized for a 15s
scrape over 60s-deduplicated data would miss most samples.

```yaml
prometheusRule:
  enabled: true
  resolution: 1m # 60s scrape, or 15s scrape with 60s dedup
```

At 60s resolution, short breaks can fall between scrapes. A 90s stall can
still count toward `NodeNetworkFlapping` if enough checks fail in the
two-minute observation window. For better visibility into short breaks,
scrape every 15s without dedup.

## Rule groups and engines

Each of the four rule groups has an explicit `interval`. They appear in this order in the PrometheusRule and rule ConfigMap.

| Group | Interval | Holds |
|---|---|---|
| `kconmon-verdicts` | `evaluationInterval` (30s) | recording rules: pair and node verdicts and ratios, including a PMTU record that remembers earlier failures |
| `kconmon-records` | `evaluationInterval` | cluster and zone conditions and their hold thresholds, node and agent conditions, the alert that owns each node's failure, degraded, TCP-wide, PMTU, DNS and external records, and node episode edges |
| `kconmon-alerts` | `evaluationInterval` | alerts and `prometheusRule.additionalRules` |
| `kconmon-slow` | `slowInterval` (5m) | the 24h and 7d windows: flapping, chronic loss, baselines |

Dependent rules normally read verdicts over two evaluations to allow for
late writes. When the data resolution is coarser than `evaluationInterval`,
deduplication keeps one sample per resolution. If a two-evaluation read is
empty, it can fall back to a resolution plus one evaluation (90s at 60s
resolution and a 30s interval). The fallback is gated on the whole
`kconmon-verdicts` group. It opens when a verdict record has at most one
sample in a resolution plus two evaluations. The check uses
`kconmon:node_new:bool` where available, and readers of that mark itself
always use two evaluations. This avoids reviving verdicts from individual
sources that have just stopped being scraped. Reads that take the latest
verdict use the wider window directly at coarser resolutions.

Alerts read `kconmon-records` over the greater of two evaluations and a
resolution plus one evaluation. Prometheus and vmalert schedule each group
at its own offset, so either group can run first. At a coarser resolution,
a record built before `kconmon-verdicts` writes can trail the verdicts the
alert reads directly by the resolution minus the evaluation interval.
The TCP policy hold used by
[`KconmonAgentUnresponsive`](../reference/alerts.md#kconmonagentunresponsive)
accounts for this lag.
The rules are plain PromQL that MetricsQL accepts unchanged: every subquery
has an explicit step rendered from the group interval (vmalert would otherwise
take its `-datasource.queryStep`, 5m by default), no `changes()` or
`resets()`, and explicit windows for dependent records. On vmalert:

- Set `-remoteWrite.url` for recording rules.
- Keep `prometheusRule.evalDelay` equal to vmalert's `-rule.evalDelay` (30s by
  default, meant to match vmselect's `-search.latencyOffset`).
- vmalert restores the `for` state of pending alerts after a restart only
  with `-remoteRead.url`; without it, an alert pending at a restart starts its
  `for` again.
- Keep `-search.maxQueryLen` at its default (16,384 bytes) or above.
  Some built-in expressions exceed 15,000 bytes. The chart tests reserve
  512 bytes of headroom even with the longest allowed `metricsPrefix`.
- vmalert adds an `alertgroup` label to every alert. The chart's alerts all
  sit in `kconmon-alerts` (the other three groups hold only records), so a route
  or silence that matches it sees one group name.

With the VictoriaMetrics operator, the `PrometheusRule` is converted into a
`VMRule` like any other.

### Prometheus capacity when groups overlap

Prometheus uses the rule file path and group name to schedule evaluations.
After a rollout, `kconmon-records` and `kconmon-slow` can start within
milliseconds of each other. Check capacity with both groups running together
and at least seven days of history. A quiet run with staggered starts can
miss this peak. Keep the 30s and 5m intervals unchanged.

On a dedicated test instance, compare the default garbage collection target
with `runtime: {gogc: 200}` in the Prometheus configuration.
For kube-prometheus-stack the corresponding Helm value is
`prometheus.prometheusSpec.runtime.goGC`. This setting affects the entire
Prometheus process. The kconmon chart leaves it alone.

Raising the target can reduce collection work at the cost of more memory.
Check the memory limit and leave room for ingestion, queries and compaction.
Verify the effective target with `go_gc_gogc_percent`. Compare peak RSS,
CPU and per-group evaluation durations under the same load. Reject a profile
if memory headroom is insufficient, evaluations fail or iterations are missed.
Restore the previous target and verify the metric again after rollback.

## What the alerts do not cover

- **The rule stack on the failing node.** If the TSDB, vmalert or
  Alertmanager runs on the node that hangs, nothing is evaluated. Keep them
  out of a single node's failure domain and send the Watchdog to an external
  deadman.
- **The host-to-pod path** (node to a pod under a NetworkPolicy): the agents
  probe pod to pod.
- **Faults shorter than the data resolution.**
- **A pause in recording rules.** Scrapes can continue while the rule
  engine stalls. Even a pause confined to `kconmon-records` can delay
  detection. If the pause starts before the alert is pending,
  the remaining loss may be too short to rebuild the recording rules
  and complete the alert's `for` interval. Check the raw probe counters
  and missed rule iterations before concluding the path was healthy.
- **Closely spaced losses.** At 60s resolution a six-minute recovery
  between two bursts can still look like one long incident. Check the
  per-pair packet counters before using alert duration to estimate downtime.
- **A node that hangs right after its agent stopped cleanly.** An agent
  that deregistered before the hang can mask it until the departure
  bound expires. Use `KubeNodeNotReady` for independent coverage.
- **An independent node failure during a zone or cluster event.**
  A zone split can suppress a new failure in either affected zone.
  Nodes outside the split can still page, individually or through
  `NodesUnreachable`. A cluster outage can suppress new failures anywhere
  in the cluster. An independent node page already firing can continue.
- **A growing incident can change alerts.** The node alert continues
  until `NodesUnreachable` fires. The group can keep remaining members
  for 30 minutes after its condition last held.
- **New installs.** ClusterNetworkDegraded uses the last hour until
  daily samples arrive. Chronic loss needs 12h of coverage plus its 1h timer.
  If a zone pair's first hourly UDP loss sample is zero and a burst starts
  within the last half hour before the second sample, the rules defer the
  two-sample baseline until the next hourly boundary. If the third sample
  is missing, the median still uses the two available samples.
