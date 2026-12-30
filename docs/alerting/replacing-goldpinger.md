# Replacing goldpinger

goldpinger gives you a graph of HTTP pings between pods, and the alerts are
yours to write. Rules written that way tend to page once per peer: a dead node
shows up as every other node failing to reach it, on top of whatever already
pages for a node that is down. kconmon-ng 3.0 ships the alerts, one per
trouble at the level that explains it ([How alerting works](index.md)), so the
replacement is mostly a matter of sizing the install for each cluster, proving
it next to goldpinger, and then moving the pages over.

The order, per cluster:

1. Go through the [checklist](#per-cluster-checklist) and write the values.
2. Install with a `shadow` label and run it [next to goldpinger](#shadow-run)
   for at least 7 days.
3. [Switch the pages over](#switch-over) and
   [take goldpinger out](#decommission-goldpinger).

## What replaces what

| goldpinger rule you probably have | kconmon-ng alert |
|---|---|
| a node is unhealthy for most of its peers | `NodeLost` (dead or cut off whole, warning) or `NodeNetworkDown` (up with a dead network, critical) |
| several nodes unhealthy at once | `NodesUnreachable`, one series for the group |
| most of the cluster unhealthy | `ClusterNetworkDown`; across a zone boundary, `ZonePartition` |
| pings failing everywhere, far above normal (10% and more) | `ClusterNetworkDegraded` |
| one node's pings lossy | `NodeNetworkDegraded`, and over a day `NodeNetworkLossChronic` |
| a node that drops out for a minute every now and then | `NodeNetworkFlapping` |
| goldpinger itself not running | `KconmonAgentsMissing`, `KconmonAgentNotReporting`, `KconmonControllerDown` |
| DNS checks | `DNSFailingClusterWide`, `DNSChecksFailing` |

kconmon-ng 3.0 does not page on latency: latency and jitter are on the
dashboards and in the console, loss and failures page.

## Per-cluster checklist

Work through it once per cluster and keep the answers next to the values.

### Size and mode

- **N and `topology.mode`.** The full mesh probes N x (N - 1) directed pairs;
  `sparse` probes N x `probersPerNode` (6 by default) and every node is probed
  by as many. A default chart install is full mesh through 75 nodes and sparse
  above. Full mesh above 75 is experimental: it needs `topology.mode: full`.
- **The series budget.** A directed pair costs 83 series at
  `agent.metrics.detail: full` and 17 at `counters-only`, which keeps every
  pair alert working (3.0 adds the UDP packet counters and up to 7
  `tcp_failures_total` series while a pair fails). For 125 nodes:

  | | Directed pairs | `full` (83) | `counters-only` (17) |
  |---|---|---|---|
  | full mesh | 15,500 | ~1.29M | ~264k |
  | `sparse`, 4 per node | 500 | ~41.5k | ~8.5k |

  Use `counters-only` wherever the TSDB is already large; it needs the chart's
  ServiceMonitor (the valve is its `metricRelabelings`). Details in
  [Scaling and cardinality](../metrics.md#scaling-and-cardinality).

### Data resolution

- **Scrape interval and dedup.** Set `prometheusRule.resolution` to max(scrape
  interval, dedup interval): `1m` on VictoriaMetrics with a 60s
  `-dedup.minScrapeInterval`, whatever the scrape interval is. The chart
  cannot see dedup.
- **Know what 60s costs.** At 60s resolution, a short break can be missed
  or count toward `NodeNetworkFlapping` depending on how many checks fail.
  Down alerts can fire later than at 15s ([the numbers](index.md#guarantees)). If you need the short
  breaks, scrape the kconmon-ng agents at 15s without dedup.

### Zones

- **Where the zone comes from.** The controller reads the node label named by
  `config.failureDomainLabel` (default `topology.kubernetes.io/zone`). Nodes
  without topology labels have no zones: the node and pair alerts work, the
  zone alerts stay off. To get them, label the nodes with their site or rack
  through your node provisioning and point `failureDomainLabel` at that label.
- **Real zones only.** `ZonePartition` needs at least two nodes on each side;
  a "zone" of one node is a node, and its alerts are node alerts.
- **One zone for every agent** is `agent.zone`. Do not set the
  `kconmon-ng.zone` annotation through `agent.podAnnotations`: the chart owns
  that key, and a zone set there alone is not the one a new leader derives.

### ICMP

- **A cluster that drops ICMP between pods on purpose** must run with
  `config.checkers.icmp.enabled: false`. The network verdicts need lost pings
  together with TCP timeouts; with every ping lost, a dead agent reads as a
  dead path, and the agent alerts (TCP failing while ping answers) never
  fire. With ICMP off the chart builds the verdicts on TCP timeouts alone and
  the NOTES say what that gives up.

### Routing and severity

- **Route labels.** Put the label your pager routes on in
  `prometheusRule.additionalLabels` (after the shadow run; during it, only
  `shadow: "true"`), or on single alerts with `prometheusRule.<alertName>.labels`.
- **Severity against your priority map.** `critical` is a node up with a dead
  network, a group of nodes, a zone split, the cluster. A single dead node is
  `warning` because a dead host already pages through `KubeNodeNotReady` or
  your node-down alert. Change any of them with
  `prometheusRule.<alertName>.severity`.

### Path MTU

- **Expected path MTU by CNI.** Write down what the pod path should carry, so
  a `kconmon_ng_pmtu_bytes` reading and `NodePathMTUBlackHole` (a node whose
  outbound paths carry less than usual for the source zone) read right: an overlay takes its
  header off the link MTU, 20 bytes for IP-in-IP (1480 on a 1500 network), 50
  for VXLAN (1400 on a 1450 network). With `config.checkers.pmtu.size: 0` the
  agent probes at the MTU of the route to the peer.

### NetworkPolicy and placement

- **NetworkPolicy.** With `networkPolicy.enabled`, agents must reach each
  other's probe ports across nodes, and the scraper must reach the metrics
  port; on Calico and Antrea read
  [NetworkPolicy on Cilium, Calico and Antrea](../configuration.md#networkpolicy-and-cilium).
- **Agent priority.** On fleets where node pressure evicts pods, give the
  agents a priority class (`agent.priorityClassName: system-node-critical`):
  an evicted agent is a blind spot exactly when the node is in trouble.
- **The rule stack.** The TSDB, vmalert (or Prometheus) and Alertmanager must
  not share one node's failure domain: if they hang with the node, nothing is
  evaluated and nothing pages. Send the Watchdog to an external deadman.
- **Controller replicas.** Two by default, spread by anti-affinity; keep them.

### Rollout

- `agent.updateStrategy.rollingUpdate.maxUnavailable: 10%` on large fleets,
  a HelmRelease `timeout` that covers the rollout (10-20 minutes), and the
  exact chart version, never a range.
- Coming from kconmon-ng 2.x rather than a fresh install, read
  [Upgrading to 3.0](upgrading-to-3.0.md) as well.

### Example: 125 nodes on VictoriaMetrics

```yaml
topology:
  mode: sparse
agent:
  priorityClassName: system-node-critical
  metrics:
    detail: counters-only
  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 10%
config:
  failureDomainLabel: example.com/site # set by your node provisioning
serviceMonitor:
  enabled: true # converted to a VMServiceScrape by the VM operator
  interval: 60s
prometheusRule:
  enabled: true # converted to a VMRule by the VM operator
  resolution: 1m # 60s dedup
  additionalLabels:
    shadow: "true"
```

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: kconmon-ng
  namespace: monitoring
spec:
  interval: 30m
  timeout: 20m
  chartRef:
    kind: OCIRepository
    name: kconmon-ng # an OCIRepository on oci://ghcr.io/esdmitrii/charts/kconmon-ng, ref.tag: 3.0.0
  valuesFrom:
    - kind: ConfigMap
      name: kconmon-ng-values
```

## Shadow run

Run kconmon-ng next to goldpinger for **at least 7 days** before it pages
anyone, with every alert labelled `shadow: "true"` and routed apart:

```yaml
# Alertmanager: first route, so nothing below sees the shadow alerts
route:
  routes:
    - matchers: ['shadow="true"']
      receiver: kconmon-shadow # a chat channel, no pager
      continue: false
```

Run it on a cluster whose alerts are evaluated by vmalert on VictoriaMetrics
with the same dedup as production. A run on Prometheus proves the rules on
Prometheus; the windows, the evaluation delay and dedup differ enough that
it does not prove them on vmalert.

Each day, compare the two:

- **No false pages.** Every `critical` kconmon-ng alert has a real cause you
  can name; every `warning` either has one or is a threshold you have
  decided to tune.
- **Nothing missed.** Every real goldpinger episode is covered by a kconmon-ng
  alert at the right level: a dead node by `NodeLost`, a segment by
  `NodesUnreachable`, and so on. An episode goldpinger caught and kconmon-ng
  did not is a blocker, not a tuning item.

```promql
# Distinct alerts (label sets) the shadow run fired in the last 7 days
count by (alertname, severity) (
  max_over_time(ALERTS{shadow="true", alertstate="firing"}[7d])
)
```

`ALERTS` needs vmalert's `-remoteWrite.url` (it writes the series back to the
TSDB) or the Prometheus that evaluates the rules. To replay the rules over
the same history at once, use the [backtest tool](../operations/backtest.md).

## Switch over

1. Replace `shadow: "true"` in `prometheusRule.additionalLabels` with your
   routing labels.
2. Test the routes with `amtool config routes test`
   ([examples](upgrading-to-3.0.md#test-the-routes)).
3. Deploy, and watch the first real event end to end: page, runbook link,
   resolve.

## Decommission goldpinger

Once kconmon-ng pages on its own:

1. Take goldpinger's alerts off the pager first (drop the routing label from
   its rules), so there is never a window with neither.
2. Delete goldpinger's HelmRelease, its alert rules (`VMRule` or
   `PrometheusRule`), its scrape object (`VMServiceScrape` or
   `ServiceMonitor`) and its dashboards.
3. Remove the shadow route from Alertmanager.
