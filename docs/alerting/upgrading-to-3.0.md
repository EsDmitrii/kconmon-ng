# Upgrading to 3.0

3.0.0 is a major release because its alerts are a public interface:
Alertmanager routes, silences, inhibit rules, Grafana panels and runbooks key
on alert names, labels and severity, and 3.0.0 removes five alerts, renames the
labels of others, changes severities and changes probe defaults. A minor
version would have arrived silently through a `2.*` version range. The metrics
change by additions, apart from the three under
[Metrics that changed](#metrics-that-changed); dashboards and queries written
for 2.5 keep working otherwise.

Read this page top to bottom once, then use the [checklist](#checklist) for
every cluster.

## Checklist

1. [Search for the old alert names](#find-the-old-names-everywhere) in routes,
   silences, inhibit rules, Grafana and runbooks, and plan their replacements
   from the [table](#old-alerts-and-new-alerts).
2. [Check the values](#values-that-fail-the-render) against the render: a
   2.5.2 value whose meaning changed fails `helm template`, with the key to
   set instead.
3. With `prometheusRule.enabled` and without the chart's ServiceMonitor, set
   [`prometheusRule.resolution`](#the-data-resolution); on VictoriaMetrics with
   dedup, set it to at least the dedup interval in any case.
4. With `rbac.create: false`, grant the [new Role](#rbac) before upgrading.
5. Size the [rollout timeout](#rollout) to the DaemonSet, and pin the exact
   chart version.
6. Do not upgrade during an incident.
7. Upgrade the chart, then the [external agents](#external-agents).
8. Run `amtool config routes test` on [the new alerts](#test-the-routes).

## Old alerts and new alerts

Every 3.0 alert carries a `scope` label, and the ones keyed on a node use
`node`, the Kubernetes node name (as kube-state-metrics writes it), instead of
`source_node` or `destination_node`. Timings are from the start of the event
at a 15s scrape; [How alerting works](index.md#guarantees) has them for a 60s
resolution too.

### Removed

| 2.5.2 alert | Labels, severity, timing in 2.5.2 | Replaced in 3.0 by | Labels, severity, timing in 3.0 |
|---|---|---|---|
| `NodeUnreachable` | `destination_node`, `destination_zone`; critical; `for: 5m` over a 5m rate | `NodeLost`: the node is dead or cut off whole | `node`, `scope: node`; **warning**, 4-4.5 min |
| | | `NodeNetworkDown`: the node is up, its network is not | `node`, `scope: node`; critical, 6-7 min |
| | | `NodesUnreachable`: two or more nodes at once | `scope: nodes`, nodes in the summary and the `nodes` annotation; critical, 3-4.5 min |
| `NodeIsolated` | `source_node`, `source_zone`; critical; `for: 5m` over a 5m rate | `NodeNetworkDown`, either direction, the direction in the summary | `node`, `scope: node`; critical, 6-7 min |
| `PairWentSilent` | `source_node`, `destination_node`; warning; about 15 min of no results | `PairNetworkDown`: a pair whose probes fail on the network | `source_node`, `destination_node`, `scope: pair`; warning; `for: 3m` |
| | | `KconmonAgentsMissing`: an agent stopped while its node lives | `node`, `scope: agent`; warning |
| `ZoneChecksFailing` | `source_zone`, `destination_zone`; warning; 5% of zone checks failing for 5m | `ZonePartition`: most pairs between two zones down | one series per cluster, `scope: zones`, the zone pairs in the summary; **critical**, 2.5-4 min |
| `ZoneLossHigh` | `source_zone`, `destination_zone`; warning; 10% zone loss for 5m | `ZonePartition` | as above |
| | | `NodeNetworkDegraded`: a node's loss well above its zone pair's baseline | `node`, `scope: node`; warning |

There are no aliases: the old names never fire again. The runbook keeps an
anchor for each of them ([`NodeUnreachable`](../reference/alerts.md#nodeunreachable),
[`NodeIsolated`](../reference/alerts.md#nodeisolated),
[`PairWentSilent`](../reference/alerts.md#pairwentsilent),
[`ZoneChecksFailing`](../reference/alerts.md#zonechecksfailing),
[`ZoneLossHigh`](../reference/alerts.md#zonelosshigh)) that points to the
replacement, and the console keeps the five names reserved, so a console rule
cannot take one and be matched by a route written for the chart's alert.

### Kept, with changes

| Alert | What changes in 3.0 |
|---|---|
| `UDPLossHigh` | Loss is computed from packet counters over the fast window, not from the last probe's gauge; quiet when a level above explains the pair; `scope: pair` |
| `TCPChecksFailing` | Fires only for TCP failing while ping answers (a TCP filter, a listener). A pair that fails on the network is `PairNetworkDown`; `scope: pair` |
| `PathMTUBlackHole`, `ZonePathMTUBlackHole` | The pair alert stays quiet under `NodePathMTUBlackHole` or `ZonePathMTUBlackHole`; an unreachable pair keeps its verdict up to 30m instead of resolving and paging again; the value is the failed share, not bytes; `scope: pair` / `zones` |
| `DNSChecksFailing` | Keyed on `node` (was `source_node`), `host`, `resolver`; quiet under `DNSFailingClusterWide`; `scope: target` |
| `ExternalChecksFailing` | Keyed on `node` (was `source_node`) and `target`; quiet under `ExternalTargetDown`; `scope: target` |
| `KconmonAgentsMissing` | One series per node. A single series without `node` replaces them when the missing agents reach `clusterShare` (default 50% of expected agents, minimum two agents). The wait is now `podWindow` (15m) and `lostFor` (10m). The extra `for` (1m) filters brief changes. |
| `KconmonControllerDown` | **warning** (was critical); `scope: self` |
| `KconmonExternalAgentDown` | Fires when the controller holds the external agent `lost`, not on `up == 0`, and as one series without `node` once half the external agents or more are lost. A host that registers but is not scraped is `KconmonAgentNotReporting` |

### New

`ClusterNetworkDown`, `ClusterNetworkDegraded`, `ZonePartition`,
`NodesUnreachable`, `NodeLost`, `NodeNetworkDown`, `NodeNetworkDegraded`,
`NodeNetworkLossChronic`, `NodeNetworkFlapping`, `NodePathMTUBlackHole`,
`KconmonAgentUnresponsive`, `KconmonAgentStarved`,
`KconmonAgentNotReporting`, `PairNetworkDown`,
`TCPProbesFailingClusterWide`, `DNSFailingClusterWide`, `ExternalTargetDown`,
`KconmonControllerNotScraped`, `KconmonControllerDegraded`, `KconmonRecordsMissing`, and the
console's own alerts when the console runs. What each one means is in
[How alerting works](index.md#levels), what to do in the
[runbooks](../reference/alerts.md).

## Find the old names everywhere

```bash
OLD='NodeUnreachable|NodeIsolated|PairWentSilent|ZoneChecksFailing|ZoneLossHigh'

# Alertmanager config, Grafana provisioning, runbooks, on-call docs
grep -rnE "$OLD" path/to/alertmanager/ path/to/grafana/ path/to/runbooks/

# Live silences that name them
amtool --alertmanager.url=http://alertmanager:9093 silence query -o extended "alertname=~$OLD"
```

Silences and inhibit rules keyed on the 2.5.2 labels need a second look even
where the alert name survives: a silence on `source_node=worker-3` does not
match `DNSChecksFailing{node="worker-3"}`, and one on `destination_node` does
not match any node alert. Re-create them on `node`:

```bash
amtool --alertmanager.url=http://alertmanager:9093 silence add \
  alertname=NodeLost node=worker-3 --duration=4h --comment="host maintenance"
```

Inhibit rules **between kconmon-ng alerts** (for example `NodeUnreachable`
inhibiting `UDPLossHigh` on the same node) are dead weight in 3.0: every
alert's expression already stays quiet under the level that explains it,
pending included. Inhibitions from your other alerts keep working and get
easier: `node` is the label kube-state-metrics uses, so an inhibit rule such
as `KubeNodeNotReady` over `NodeLost` with `equal: [node]` now matches.

In Grafana, panels and alert rules on `ALERTS{alertname=~"..."}` need the new
names; panels on kconmon-ng metrics need nothing.

### Check both ends of a pair

`PairNetworkDown`, `TCPChecksFailing`, `UDPLossHigh` and `PathMTUBlackHole`
each produce one series per unordered node pair. The 2.5.2 label names
remain. `source_node` is the name that sorts first in byte order, even
when only the other node's probes fail. The zone labels follow their nodes.
For `ZonePathMTUBlackHole` the zone names themselves sort in byte order.
Read the [summary arrow](../reference/alerts.md#pair) for direction.

To match any pair involving `worker-3`, use separate routes or silences
for `source_node="worker-3"` and `destination_node="worker-3"`. Putting
both matchers in one silence requires both ends to be `worker-3`.
Check endpoint-specific inhibitions the same way. Matching on alert name,
`scope`, `severity` or `equal: [source_node, destination_node]` still works.

During rollout a probe from an older agent lacks `kconmon_ng_pair_order`
and keeps its original direction. A pair can still have two series.
When the agent upgrades, a reverse-order series can resolve once. If the
ordered series already fires it continues. Otherwise allow another `for`
plus the record read before the alert fires under the new labels.

## Test the routes

`amtool config routes test` prints the receiver an alert with the given labels
reaches; `--verify.receivers` makes it exit non-zero on a mismatch, so the
lines below can live in CI next to the Alertmanager config:

```bash
CFG=alertmanager.yml
amtool config routes show --config.file=$CFG

amtool config routes test --config.file=$CFG --verify.receivers=pager \
  alertname=NodeNetworkDown severity=critical scope=node node=worker-3 namespace=monitoring
amtool config routes test --config.file=$CFG --verify.receivers=pager \
  alertname=NodesUnreachable severity=critical scope=nodes namespace=monitoring
amtool config routes test --config.file=$CFG --verify.receivers=pager \
  alertname=ZonePartition severity=critical scope=zones namespace=monitoring
amtool config routes test --config.file=$CFG --verify.receivers=tickets \
  alertname=NodeLost severity=warning scope=node node=worker-3 namespace=monitoring
amtool config routes test --config.file=$CFG --verify.receivers=tickets \
  alertname=PairNetworkDown severity=warning scope=pair \
  source_node=worker-3 destination_node=worker-5 namespace=monitoring
```

Replace `pager` and `tickets` with your receivers, and add the labels you set
in `prometheusRule.additionalLabels`: a route that matches on them only
matches when the test passes them too. Under vmalert every alert also carries
`alertgroup` (`kconmon-alerts` for every alert of the chart), which the test
needs only if a route matches on it.

## Values that fail the render

If you reduced the console's PostgreSQL pool, check `database.maxConns`
before upgrading. Allow one connection per replica for queries, two more
for the scheduler and one more for alerting. Alerting with a webhook key
and a Prometheus URL needs one additional connection for the watcher.
With all four tasks enabled, five connections suffice. The default is ten.

`helm upgrade` merges values by path, so a key 3.0.0 no longer reads would be
dropped without a word. The chart refuses the render instead, wherever an old
value would have changed what the release does; values equal to their 2.5.2
defaults pass and are ignored. Try the render first:

```bash
helm template kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  --version 3.0.0 -f values.yaml > /dev/null
```

| Key (2.5.2) | Meaning in 3.0 | Render |
|---|---|---|
| `prometheusRule.nodeUnreachable`, `.nodeIsolated`, `.pairWentSilent`, `.zoneChecksFailing`, `.zoneLossHigh` | removed with their alerts | fails if the block differs from its 2.5.2 defaults, naming the successors and their keys (`nodeLost`, `nodeNetworkDown`, `pairNetworkDown`, `kconmonAgentsMissing`, `zonePartition`, `nodeNetworkDegraded`) |
| `config.checkers.udp.timeout` | removed: it was the wait per packet; a probe now sends `packets` packets `packetGap` apart (20ms) against one deadline for the burst, `probeTimeout` (1s) | fails unless `250ms` |
| `topology.sparse.ringDegree`, `.zoneChords` | removed: the sparse plan is `probersPerNode` (6) nodes per node, picked by hashing the node names | fails unless `2`; a controller config file with either key tuned refuses to start |
| `config.checkers.mtr.cooldown` | replaced by `targetCooldown` (15m per target) and per-node limits | only the old 60s default is accepted and ignored. Standalone agents accept the old key with a deprecation warning |
| `prometheusRule.kconmonAgentsMissing.for` | was the whole wait (10m); now smoothing after `podWindow` (15m) and `lostFor` (10m) | fails above half the shorter of the two (5m by default), so a reused `10m` fails |
| `config.checkers.tcp.timeout` | one deadline for the connect and `/readyz` together; default 3s | a timeout not below `interval` fails, so an `interval` of 3s or less needs an explicit, shorter timeout |
| `config.checkers.icmp.timeout` | unchanged | fails at or above `interval` |
| `config.checkers.pmtu.interval` | unchanged | fails at or below 4 x `timeout` |
| `config.checkers.udp.interval` | unchanged | fails unless above `packets` x `packetGap` + `probeTimeout` |
| `prometheusRule.resolution` | new: the data resolution every window is sized from | fails when empty with rules on and the chart's ServiceMonitor off |
| `prometheusRule.tcpChecksFailing.threshold` | removed: TCPChecksFailing reads the pair verdict, whose bar is `verdicts.tcpOnlyShare` | fails unless `0.05` |
| `prometheusRule.tcpChecksFailing.for`, `udpLossHigh.for`, `pairNetworkDown.for` | the pair verdict's own windows come first | fails under the floor a 60s break needs (3m for TCPChecksFailing, 2m30s for the others at 15s) |
| `prometheusRule.kconmonControllerDown.for` | waits a factBridge for a leader sample first | fails under 5m, so a Prometheus restart or a scrape gap up to 5 minutes pages nothing |
| `prometheusRule.externalAgentDown.for` | reads the controller's lost state | fails under 1m |
| `prometheusRule.pathMtuBlackHole.for` | also holds NodePathMTUBlackHole and PathMTUBlackHole under ZonePathMTUBlackHole at a hole's start | fails under `config.checkers.pmtu.interval` + resolution + `evaluationInterval`, at most 5m (1m45s at 15s), while per-pair series exist |

The message names the key to set. For example, a tuned 2.5.2
`nodeUnreachable.for`:

```text
prometheusRule.nodeUnreachable is removed in 3.0.0 with the NodeUnreachable
alert, and this block differs from its 2.5.2 defaults (for 10m), a choice that
would be dropped in silence. NodeUnreachable is replaced by NodeLost (the node
is dead or cut off whole, warning) and NodeNetworkDown (the node is up and its
network is not, critical): tune prometheusRule.nodeLost.* and
prometheusRule.nodeNetworkDown.* instead and delete
prometheusRule.nodeUnreachable; a block equal to the 2.5.2 defaults is
accepted and ignored.
```

There is no automatic translation: the new alerts measure different things,
so a 2.5.2 threshold has no 3.0 equivalent to carry over.

`controller.presence.departureBound` must be at least 20m30s. Where
both degradation settings are enabled, keep `nodeUplinkDegraded.for`
at least 1m above `nodeNetworkDegraded.for`. This lets NodeNetworkDegraded
page first when both alerts see the same loss.

The chart's topology default changed. It is now `topology.mode: sparse`
with `autoThreshold: 76` and `probersPerNode: 6`: full mesh through 75
nodes, sparse above. Fleets below 76 nodes that used the 2.5.2 defaults
stay on full mesh.

An upgrade without `--reuse-values` and without a `topology` block in your
own values takes these defaults. A fleet above 75 nodes that ran full mesh
on 2.5.2 moves to sparse, and the pairs the plan drops stop being probed.
The pair alerts only cover planned pairs, so
nothing pages for the dropped ones. To keep the old behaviour pin `topology.mode: full`
(experimental above 75 nodes). Otherwise accept sparse and check
[directed pair counts](../metrics.md#topology-support) first.

With `--reuse-values` the stored values win. 2.5.2 stored `mode: full` and
`autoThreshold: 0`, so the release stays full mesh and NOTES warns about it
above 75 nodes. A release that chose `sparse` keeps its mode and threshold.
It never stored `probersPerNode`, so it gets 6, and the 2.5.2 ring and
chords are gone whatever the default. Explicit values, including
`probersPerNode: 4`, keep working.

Under sparse topology, `probersPerNode` must meet each active `minPeers`
for the NodeLost network branch, NodeNetworkDown, NodeNetworkDegraded
and KconmonAgentUnresponsive. With two probers lower each floor to two
or disable the rule.

The check applies to a sparse release kept with `--reuse-values` too: a missing
`probersPerNode` counts as six, so enabled floors of five and six render
without an override. An explicit count below an enabled floor still fails.

Write `for` in descending units (`1m30s` or `90s`).
The schema rejects empty, fractional or reversed durations.

### Defaults that changed

| Key | 2.5.2 | 3.0 | To keep the old behaviour |
|---|---|---|---|
| `config.checkers.tcp.timeout` | `1s` | `3s` | Not advised: 1s equals the Linux initial SYN retransmission timeout, so one lost SYN failed the probe. In 3.0 the timeout bounds connect and `/readyz` together, so the closest to the 2.x behaviour is about `2s` |
| `config.checkers.dns.interval`, `timeout` | `5s`, `2s` | `1s`, `900ms` | Pin both for 12 lookups/minute. DNS alert timings assume 60 |
| `config.checkers.dns.hosts` | `[kubernetes.default.svc.cluster.local]` | `[]` selects `kubernetes.default.svc.<domain>.` | Keep the old explicit name for search expansion |
| `config.checkers.udp` | `timeout: 250ms` per packet | `probeTimeout: 1s` for the burst, `packetGap: 20ms` | no one-to-one equivalent; `probeTimeout` is the time the last echo may take |
| `controller.replicaCount` | `1` | empty: 2 with `leaderElection`, 1 without | `controller.replicaCount: 1` |
| `controller.affinity` | none | empty renders a preferred anti-affinity by hostname | `controller.affinity: {podAntiAffinity: {}}` |
| `controller.terminationGracePeriodSeconds` | Kubernetes default (30) | `45` | `30`, close to the leader's worst-case shutdown of about 28s |
| `prometheusRule.kconmonAgentsMissing` | `for: 10m` | `podWindow: 15m`, `lostFor: 10m`, `for: 1m` | set `lostFor` or `podWindow` |
| `prometheusRule.tcpChecksFailing.for`, `udpLossHigh.for` | `5m` | `3m` | `for: 5m` in a values file; a 2.5.2 block kept by `--reuse-values` reads its `5m` as the new `3m` |
| `prometheusRule.dnsChecksFailing.for`, `externalChecksFailing.for` | `5m` | `3m` (a hold inside the expression) | `for: 5m` |
| `prometheusRule.kconmonControllerDown.severity` | `critical` | `warning` | `severity: critical`; `--reuse-values` keeps it |
| `prometheusRule.externalAgentDown.enabled` | `false` | `true` | `enabled: false`; `--reuse-values` keeps it off |
| `topology.mode` | `full` | `sparse` | `topology.mode: full`; `--reuse-values` keeps it |
| `topology.sparse.autoThreshold` | `0` | `76` | `0` disables the size threshold in sparse mode. Full mode ignores it. |
| `topology.sparse` | `ringDegree: 2`, `zoneChords: 2` | `probersPerNode: 6` | `probersPerNode: 4` for the old observer count |

### `--reuse-values`

Only an old release missing `prometheusRule.verdicts` gets the pair
duration compatibility rule. It translates 5m to 3m and refuses other
values above 4m. With `-f`, 5m stays 5m. Reuse keeps the old DNS host
and cadence. Use `--set config.checkers.dns.hosts=null` for discovery
(`{}` produces a blank entry). Check filters on `host` for the final dot.
The checked list of differences is in `hack/rules-test/reuse-2.5.2.expected`.


`--reuse-values` renders the new chart over the old release's complete
values, so every key 2.5.2 already had keeps its 2.5.2 value: the controller
stays at one replica, the TCP timeout at 1s, `kconmonAgentsMissing.for` at 10m (which fails
the render), and with rules on and no ServiceMonitor the render fails until
`prometheusRule.resolution` is set. Prefer `--reset-then-reuse-values` (Helm
3.14+) or your values file with `-f`. If you must reuse the old values,
set the missing-agent delay explicitly and set the controller replica
count to null to adopt the new default. This example assumes a 15s data
resolution. Substitute the larger of your scrape and dedup intervals.

```bash
helm upgrade kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng --version 3.0.0 \
  --reuse-values --set controller.replicaCount=null \
  --set prometheusRule.kconmonAgentsMissing.for=1m \
  --set prometheusRule.resolution=15s
```

## The data resolution

The alert windows are sized from `prometheusRule.resolution`, max(scrape
interval, dedup interval). Empty, it takes `serviceMonitor.interval` while the
chart's ServiceMonitor is on. Set it yourself when you scrape the agents some
other way, and always on VictoriaMetrics with `-dedup.minScrapeInterval`,
which the chart cannot see. [How alerting works](index.md#windows-come-from-the-data-resolution)
explains what the windows are and what a 60s resolution costs.

## Rule groups and labels

Before rollout check vmalert's `-remoteWrite.url` for recording rules
and `-remoteRead.url` for restoring pending alerts. Missing writes can
disable network alerts. Route KconmonRecordsMissing as critical and
monitor the rule engine independently. If all groups stop, the alert
that reports missing records also stops. After recovery, check raw
probe counters for losses that ended before the alert could fire.

- The old `kconmon-ng` group becomes four groups with explicit intervals.
  `kconmon-verdicts` records verdicts, `kconmon-records` records alert
  conditions, `kconmon-alerts` holds every alert, and `kconmon-slow` covers
  24h and 7d windows. Under vmalert every alert now has
  `alertgroup="kconmon-alerts"`.
- If you ran a 3.0 pre-release, update dashboards and meta-alerts that track
  rule evaluation time or missed iterations. Queries using
  `prometheus_rule_group_*{rule_group=~".*kconmon-alerts"}` in Prometheus
  or `vmalert_iteration_*{group="kconmon-alerts"}` in vmalert now cover the
  alerts only. Include `kconmon-records` to track the recording rules that
  moved out of that group. The records retain their series names and labels,
  so existing queries and dashboards can still use their history. On reload,
  the moved records may skip one evaluation as the old group's series go
  stale and the new group writes at its own offset. The alert read window
  covers that gap. Existing vmalert Alertmanager routes using
  `alertgroup="kconmon-alerts"` still match.
- `prometheusRule.additionalRules` move into `kconmon-alerts` and evaluate
  every `evaluationInterval` (30s).
- Every built-in alert gains `scope`; `severity`, `scope` and `namespace` are
  refused in `additionalLabels` and in a rule's `labels`.
- **The agent targets gain a `node` label.** The chart's ServiceMonitor
  relabels `__meta_kubernetes_pod_node_name` to `node`, so every agent series
  starts a new label set once: the old series go stale, and for one retention
  period the TSDB keeps both. Routes and inhibitions keyed on `node` start
  seeing the agent alerts. If you scrape the agents with your own PodMonitor
  or scrape config, add the same relabel and keep it off the controller's
  targets ([the node label](../metrics.md#the-node-label-on-agent-targets)).

## Metrics that changed

Allow-list `kconmon_ng_pair_order` and `kconmon_ng_zone_pair_order` for
pair ordering, and move manual console scrapes to `config.metricsPort`.
The chart ServiceMonitor already uses it.


Everything else is an addition.

- The agent series gain the `node` label ([above](#rule-groups-and-labels)).
- `pmtu_bytes` goes absent as soon as a probe gives no verdict, instead of
  keeping its last size.
- `kconmon_ng_console_store_queries_total` counts a query whose caller gave
  up (a closed browser tab, a shutdown) under the new `result="canceled"`,
  no longer under `error`. A 2.5 error-rate panel or rule reads lower;
  `result=~"error|canceled"` gives the 2.5 number.

## RBAC

Before rollout check agent source NAT. The default `controller.callerBinding`
is `node` even on reuse. A controller sidecar forwarding from loopback
can prevent all registrations and make nodes read lost. Exclude the
controller from injection or restrict access and set `off`. Look for
`registration refused` and `caller=` in controller logs. Reserve `strict`
for pod IPs without NAT and finish the legacy agent rollout first.
See [caller addresses](../configuration.md#controller-presence-and-caller-addresses).


The controller now derives agent presence from the agent pods and keeps a
record of every planned departure in a ConfigMap the chart creates (with no
`data`: the controller owns it). `rbac.create: true` renders the grant. With
`rbac.create: false`, add it before the upgrade:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kconmon-ng-presence
  namespace: monitoring # the release namespace
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["configmaps"]
    # controller.stateConfigMap.name; empty means <fullname>-controller-state
    resourceNames: ["kconmon-ng-controller-state"]
    verbs: ["get", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: kconmon-ng-presence
  namespace: monitoring
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: kconmon-ng-presence
subjects:
  - kind: ServiceAccount
    name: kconmon-ng # the ServiceAccount the controller runs as
    namespace: monitoring
```

No `create` on ConfigMaps: the chart renders the object. The `nodes`
ClusterRole and the leader-election Role are as in 2.5.

The agent DaemonSet moves to a ServiceAccount of its own, `<fullname>-agent`
(`agent.serviceAccount.name`), which no role binds: a kubelet can get a
token for any account a pod on its node names, and the controller's account
now writes the departure records. The chart creates it, `--reuse-values`
included. Anything you granted the agent pods through their account, such
as an OpenShift SCC or a PodSecurityPolicy, has to be granted to the new one
before the upgrade, or the DaemonSet cannot create its pods. With
`serviceAccount.create: false`, create an account for the agent and set
`agent.serviceAccount.name`; left empty, the agent stays on
`serviceAccount.name` as in 2.5. Without the grant the
leader runs degraded (`kconmon_ng_controller_degraded{reason="forbidden"}`):
it serves peer lists from registrations as 2.5 did, except that a node whose
registration runs out without a `Deregister` stays listed (a hang keeps being
probed), the network verdicts keep working, `NodeLost` falls back to its
no-controller branch, the agent-presence alerts have nothing to read, and
`KconmonControllerDegraded` fires after 5m.
A fixed grant is picked up within a minute, without a restart.

## Rollout

Upgrade agents before tuning new uplink and MTR keys. The chart omits
default additions so older agents can parse the configuration. Check
[egress for gateway discovery and peer traces](../configuration.md#networkpolicy-and-cilium)
and choose anchors beyond the first router.


- **Timeout.** A DaemonSet rollout takes about N / `maxUnavailable` waves of
  an image pull plus a start. With the default `maxUnavailable: 1`, a hundred
  nodes at 30 seconds each is 50 minutes; on large fleets raise it to a
  percentage (10% is a good start) and give `helm upgrade --timeout` or the
  HelmRelease `spec.timeout` at least the rollout's length (10-20 minutes at
  10%). Pin the exact chart version, never a range.
- **Planned stops stay silent** only when the controller acknowledges the
  agent's Deregister. A stopping agent retries until 2 seconds before its
  `terminationGracePeriodSeconds` (30s), so with the controller unreachable an
  agent takes up to 28 seconds to stop: a rollout during an outage,
  `helm uninstall --wait`, `systemctl stop` of an external agent. A shorter
  grace imposed from outside (`kubectl delete --grace-period`, an eviction's
  DeleteOptions, the kubelet's `shutdownGracePeriod`) can kill the agent
  mid-retry; its stop then reads as a lost agent, as if it had crashed.
- **The controller runs two replicas** by default, spread by a preferred
  anti-affinity and covered by a PodDisruptionBudget, so a node that hangs
  with the leader costs a lease expiry, not the monitor.
- **After the upgrade.** Alert `for` timers start over (the rule groups are
  new). `NodeNetworkFlapping` counts episodes from the 3.0 records, so it has
  a clean 7-day slate, and `ClusterNetworkDegraded` builds its 24h baseline
  from scratch. Until the first usable half-hour step it uses the last
  hour at 5m steps. The fallback and pairs with under 12h of daily
  samples exclude steps under the cluster condition.
- **Not during an incident.** The rule set, the group names and the
  controller's presence all change at once: an alert firing under 2.5.2
  resolves under its old name and its 3.0 successor pages anew after its
  `for`.

## External agents

Upgrade the chart first, then the hosts. A 2.x external agent does not retry
its Deregister, so until it is upgraded a planned stop that lands in a 3.0
leader's sync window (seconds after a failover) or after the leader's last
shutdown write reads as lost. The node name an external agent registers with
must not be the name of a cluster node: zone, diagnostics and presence are
looked up by that name.

## Rollback

```bash
helm history kconmon-ng
helm rollback kconmon-ng <revision> --wait --timeout 20m
```

- `helm rollback` reuses the values stored with that revision. Upgrading back
  with `--version 2.5.2 -f values.yaml` fails if the file carries 3.0 keys: the
  2.5.2 schema refuses keys it does not know. Keep the 2.5.2 values (in Git)
  and revert chart version and values in one change; with Flux, revert the
  HelmRelease commit.
- The rollback deletes the presence Role and the state ConfigMap, which 2.5.2
  does not read. It holds the planned-departure records and the external-agent
  registry; a later 3.0 install starts without them and rebuilds the registry
  as the agents register.
- The old alert names come back and the new ones go: keep the 2.5.2 routes and
  silences until 3.0 has run for a while. Both sets can live in one
  Alertmanager config: the removed names and the new ones do not overlap.
- Dashboards need nothing either way beyond the
  [metrics that changed](#metrics-that-changed): 2.5.2 counts cancelled console
  store queries under `error` again.
