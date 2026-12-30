# Alert runbooks

One section per built-in alert of the chart's `PrometheusRule`
(`prometheusRule.enabled: true`). Every alert carries a `runbook_url` that
points at its section here, a `scope` label with its level and a `namespace`
label with the release namespace. The knobs are
`prometheusRule.<alertName>.{enabled,for,severity,labels}` plus the
thresholds named in each section, listed in the [Helm values](helm-values.md);
how the rules are built is in [Metrics and alerting](../metrics.md#default-alerting-rules).

[How alerting works](../alerting/index.md) explains the contract behind them,
and [Upgrading to 3.0](../alerting/upgrading-to-3.0.md) maps the 2.5.2 alerts
to these. The rules are evaluated by Prometheus or vmalert and delivered by
Alertmanager whether or not the console runs. The console's own alerting
(`console.alerting.enabled`) is a separate layer for rules built in its UI;
see [Set up alerting](../scenarios/set-up-alerting.md), which also has a Slack
template for these alerts.

## How to read an alert

- **`summary`** names the object and the size of the trouble in one line:
  `n4: agent fails TCP while pinged, 100% of checkers`,
  `3 nodes unreachable: n08, n09, n10`.
  Up to five names go inline. For a longer list, check the count and the
  `nodes` or `zones` annotation. [ClusterNetworkDegraded](#clusternetworkdegraded)
  has no `nodes` annotation. Its runbook gives the query for the full list.
- **`description`** is one line, the same for every series of the alert: what
  it means and where to look first. A grouped notification prints it once.
- **This page** has the rest: the exact condition, what keeps the alert quiet,
  and the limits with numbers.
- **The dashboards** are the first place to look for every network alert.
  "kconmon-ng / Overview", panel *Alerts and node state*, shows the firing set
  at each level and, per node, Ready, cordon, agent presence and pod; a DOWN
  row without an alert is pending or held back by a group alert.
  "kconmon-ng / Node Detail", panel *State of &lt;node&gt;*, shows one node's
  condition, the alerts on it and its pairs, and the group alerts holding it
  back. The node rows need the controller's leader: they are empty during a
  handover gap or when the controller is not scraped. A node that has just
  joined can read DOWN for its join window without paging.

**Where loss appears.** With uplink checks on, NodeNetworkDegraded,
NodeNetworkDown, NodeNetworkFlapping, KconmonAgentUnresponsive,
PairNetworkDown, TCPChecksFailing, UDPLossHigh and ClusterNetworkDegraded
carry three more annotations. They can be empty.

- `locus` gives the last location within 15m. For pairs a gateway or
  anchor diagnosis (1 or 2) wins. On a tie or without either diagnosis,
  read the node that sorts first. The cluster alert counts nodes with code 6.
  For a fault between segments, the alert names the current gateway.
  If the target disappears, it uses the last 15m of data only when
  they identify a single gateway address. Otherwise it says
  `between segments` without naming a gateway.
- `locus_detail` gives peak fast loss over 15m for the gateway, anchors,
  same segment and other segments. The cluster shows median anchor loss.
- `trace` opens Investigation for the node or cluster. Set
  `prometheusRule.consoleURL` or `console.webhooks.externalURL`. Without
  either, run the supplied `kubectl kconmon traces --node <node>` or
  `kubectl kconmon traces --since 1h`.

`kconmon:uplink_locus:code` uses peak loss over two fast windows
(2m or 8m). Loss must exceed 2% and three times the daily median
when available. A kind is widespread at half the nodes reporting it.

Before the baseline forms, a gateway that rate-limits 3% of ICMP echoes
can produce code 1 without triggering an alert. Check whether traffic
through the gateway also loses packets. Once 3% is the daily median,
that same policing falls below the threshold.

Read the first matching row.

| Code | Evidence | Look first |
|---|---|---|
| 1 | Gateway loss on fewer than half the reporting nodes | Node uplink |
| 2 | Anchor loss on fewer than half the reporting nodes without gateway loss | Past the gateway |
| 6 | Widespread anchor loss, local gateway clear, gateway loss on fewer than half the reporting nodes | Shared upstream |
| 3 | Far loss with a measured clean near group | Between segments |
| 4 | Near loss | Inside the cluster at this node |
| 5 | Far loss without near peers | Beyond the uplink, no local comparison |

The last three require no gateway or anchor loss. Without anchors there
is no code 2 or 6. Before 12h of history, echo policing above 2% can
look like uplink loss. A hung peer can briefly give its neighbours code
4 until they stop counting it. A short anchor loss can also produce
code 2 while the gateway is clear. On the first evaluation it can look
identical to a continuing upstream loss. Check the next evaluation and
the probe counters before assigning the incident. A code alone never pages.

Severity follows impact: `critical` for a live node whose network is dead, a
group of unreachable nodes, a zone split, a cluster outage and missing
network records, `warning` for
everything else, a single dead node included (a dead host also pages through
`KubeNodeNotReady` and the usual host-down alerts).

### One trouble, one page

Each trouble pages once, at the level that explains it. The upper level
silences the lower ones inside the expressions (`unless`), so this works in
pending, in vmalert and without Alertmanager inhibit rules.

| Level (`scope`) | Alerts | Quiet while |
| --- | --- | --- |
| `cluster` | [ClusterNetworkDown](#clusternetworkdown), [ClusterNetworkDegraded](#clusternetworkdegraded) | ZonePartition explains the event |
| `zones` | [ZonePartition](#zonepartition) | ClusterNetworkDown holds within the zones too |
| `nodes` | [NodesUnreachable](#nodesunreachable) | a cluster or zone alert |
| `node` | [NodeNetworkDown](#nodenetworkdown), [NodeLost](#nodelost), [NodeNetworkDegraded](#nodenetworkdegraded), [NodeUplinkDegraded](#nodeuplinkdegraded), [NodePathMTUBlackHole](#nodepathmtublackhole) | a cluster or zone alert for new node incidents, or a handover to NodesUnreachable, NodeNetworkDegraded also a node outage. PMTU can continue alongside NodeLost |
| `node`, 24h and 7d | [NodeNetworkLossChronic](#nodenetworklosschronic), [NodeNetworkFlapping](#nodenetworkflapping) | nothing: they report history, not a running trouble |
| `agent` | [KconmonAgentUnresponsive](#kconmonagentunresponsive), [KconmonAgentsMissing](#kconmonagentsmissing), [KconmonAgentStarved](#kconmonagentstarved), [KconmonAgentNotReporting](#kconmonagentnotreporting) | the node is NodeLost or NodeNetworkDown; a cluster or zone alert |
| `pair` | [PairNetworkDown](#pairnetworkdown), [TCPChecksFailing](#tcpchecksfailing), [UDPLossHigh](#udplosshigh), [PathMTUBlackHole](#pathmtublackhole) | a cluster or zone outage, or a more specific explanation at either end. PMTU pairs only defer to group outages and node or zone PMTU conditions |
| `zones` (path MTU) | [ZonePathMTUBlackHole](#zonepathmtublackhole) | a cluster or zone alert |
| `target` | [TCPProbesFailingClusterWide](#tcpprobesfailingclusterwide), [DNSFailingClusterWide](#dnsfailingclusterwide), [DNSChecksFailing](#dnschecksfailing), [ExternalTargetDown](#externaltargetdown), [ExternalChecksFailing](#externalchecksfailing) | the cluster-wide form of the same target |
| `self` | [KconmonControllerDown](#kconmoncontrollerdown), [KconmonControllerNotScraped](#kconmoncontrollernotscraped), [KconmonControllerDegraded](#kconmoncontrollerdegraded), [KconmonRecordsMissing](#kconmonrecordsmissing), [KconmonExternalAgentDown](#kconmonexternalagentdown), the [console alerts](#console) | |

ClusterNetworkDown suppresses new node pages across the cluster.
ZonePartition covers only nodes in the affected zones. An independent
NodeLost or NodeNetworkDown already firing can continue in either zone.
See [handovers](#handovers-when-one-trouble-changes-level) for the group rules.

#### Disabled node alerts

Disabling a node alert removes its suppression of lower-level alerts.
Group alerts still count nodes that meet the disabled alert's condition.

- With NodeNetworkDown off, a cut can raise PairNetworkDown after 3–5 minutes.
  A complete ingress cut can also block scrapes and raise
  KconmonAgentNotReporting after 10–13 minutes. An egress cut can raise
  DNSChecksFailing. Each alert runs its own timer.
- With NodeLost off, one hung node can go unreported by kconmon. Its lost
  agent explains its failed pairs, and the agent alerts require a Ready node.
  Keep KubeNodeNotReady or host monitoring enabled for this case. Two hung
  nodes can still raise NodesUnreachable.

#### Planned work and restarts

Planned work stays silent: agent and controller rollouts, controller
failover, a graceful reboot within the departure bound, cordon with drain and
shutdown, nodes added and removed, a CNI agent restart, a Prometheus restart
and scrape gaps up to 5 minutes, a configuration reload.

**Restarting the rule engine.** To keep an existing page through a restart,
set `--rules.alert.for-grace-period=0s` on Prometheus and retain its TSDB.
The default `10m` skips restoration for shorter `for` timers, so even a
firing alert can return to pending. On vmalert set `-remoteRead.url` to
query the store and tenant receiving `-remoteWrite.url`. At startup it
needs the saved `ALERTS_FOR_STATE` series to recover the elapsed time.
See [Preserve alert timers across restarts](../scenarios/set-up-alerting.md#preserve-alert-timers-across-restarts).

### Timing

The windows grow with the data resolution, `prometheusRule.resolution` =
max(scrape interval, dedup interval): the fast window is max(1m, 4 ×
resolution). A short break can count toward
[NodeNetworkFlapping](#nodenetworkflapping) even if it ends before a down
alert fires. At 60s resolution, a 90s stall can cross the threshold in the
two-minute observation window. The table shows the time from the start of
the trouble to the first page with the default `for` on Prometheus and vmalert.

| Alert | 15s scrape | 60s scrape, 60s dedup |
| --- | --- | --- |
| ClusterNetworkDown, ZonePartition | 2m30s-4m | 3m-8m |
| ClusterNetworkDown, view from one node | 3m-5m | 4m-9m |
| ClusterNetworkDegraded | 2m-3m30s | 4m-6m30s |
| NodesUnreachable | 3m-4m; 4m-4m30s when an upper alert was plausible | 4m-5m30s; 7m-9m when plausible |
| NodeLost | 4m-4m30s | 4m-5m30s |
| NodeNetworkDown | 6m-7m | 7m-10m30s |
| NodeNetworkDegraded (4% loss falling to 1.8%) | 12-16m | 12-16m |
| NodePathMTUBlackHole, PathMTUBlackHole | about 9m | about 9m |
| PairNetworkDown | about 4m | 5m-7m |
| KconmonAgentUnresponsive | 3m30s-5m | 4m-8m |
| KconmonAgentsMissing | 8m-9m30s pending, 8m-11m crashloop, 11m-13m lost | 8m-11m, 8m-13m, 11m-15m |
| KconmonAgentNotReporting | 10m-12m | 10m-13m |
| KconmonControllerDown | 6m | 7m30s |

Recovery depends on the evidence window. See [crashloops](#kconmonagentsmissing),
[pair outages](#pairnetworkdown), [path MTU](#pathmtublackhole) and
[intermittent DNS failure](#dnschecksfailing) for longer holds.
vmalert can read the previous evaluation's records. The delay for
`NodesUnreachable` depends on scrape timing and rule group order. On
VictoriaMetrics set `prometheusRule.resolution` yourself: the chart cannot
see `-dedup.minScrapeInterval`.

### What the checkers and the detail level change

A network verdict needs two signs: TCP timeouts (or unreachables, or refused
with the pings failing too) and lost pings. TCP failing while pings pass is
a verdict about the agent or a TCP filter, not the network.

- **A cluster that drops ICMP on purpose** must run with
  `config.checkers.icmp.enabled=false`. With every ping lost, a dead agent
  (connection refused) reads as a down pair, and the agent verdicts never
  fire.
- **ICMP off**: the verdicts rest on TCP timeouts and unreachables alone. A
  TCP filter that drops reads as a dead path, a REJECT cut (refused) reads as
  nothing, KconmonAgentUnresponsive is not rendered, and NodeNetworkDown loses
  its dead-pod-network branch.
- **TCP off**: the verdicts rest on lost pings alone, and the agent verdicts
  are off.
- **`agent.metrics.detail=zone-only`**: no per-pair series reach Prometheus,
  so the pair and node verdicts are not recorded, and every alert built on
  them never fires: NodeNetworkDown, NodeNetworkDegraded,
  NodePathMTUBlackHole, NodeNetworkLossChronic, NodeNetworkFlapping,
  ClusterNetworkDown, ZonePartition, ClusterNetworkDegraded,
  KconmonAgentUnresponsive, TCPProbesFailingClusterWide and the pair alerts.
  NodeLost from the controller, NodesUnreachable over it,
  KconmonAgentsMissing, KconmonAgentNotReporting, ZonePathMTUBlackHole (from
  the zone family), the target and the self alerts except KconmonRecordsMissing remain. `counters-only`
  keeps every verdict.

The install notes (`helm status`) repeat whichever of these applies.

### Handovers: when one trouble changes level

An event that grows or shrinks moves its page to the level that explains it.
The move is a resolve of one alert and a new page of another, not an update
of the first; read them together.

- **Two nodes fail close together.** NodeLost waits an extra evaluation
  or one resolution, whichever is longer. Hangs 30 to 90 seconds apart
  normally produce only NodesUnreachable. A short stall beside a pending
  NodeLost leaves its timer running. If the first node has already paged,
  its alert continues until NodesUnreachable fires.
- **The outage spreads.** A firing NodesUnreachable continues until a
  cluster or zone alert takes over. A node that paged independently before
  a cluster or zone incident keeps its own page through that incident.
  At 60s a third failure 90s after the first two can produce a brief
  NodesUnreachable before ClusterNetworkDown.
- **One node is still down.** A group keeps the nodes it took while they
  still count, for up to 30m after its condition last held. Watch the
  remaining names in `nodes`. When the hold expires a lone node can page
  after a gap of one evaluation. With several nodes left the upper alert
  can continue until NodesUnreachable takes them.
- **Nodes join during an outage.** An active ClusterNetworkDown can use the
  earlier, smaller fleet size after the new nodes become eligible. The
  number of nodes still above `holdInboundShare` must reach the original
  cluster threshold minus one, with a minimum of two nodes. The strict
  cluster condition must also have been true within the last 30 minutes.
  Joining nodes alone do not hand the outage over to NodesUnreachable while
  this hold applies. A later outage uses the then-current eligible fleet.
  With the defaults, three failures among ten nodes trigger ClusterNetworkDown.
  It stays active if four healthy nodes join. Once all fourteen nodes count,
  three failures in a new outage trigger NodesUnreachable.
- **A split spreads within zones.** If both conditions start together,
  ClusterNetworkDown wins when the within-zone failure share exceeds
  `pairsShare` or enough nodes are down from all their local checkers
  to meet the cluster floor. Otherwise ZonePartition wins. The winner
  keeps the event while either condition holds. A split can transfer to
  ClusterNetworkDown above `pairsShare + 0.1` (60% by default), when
  that alert fires. A cluster outage that becomes a split stays with
  ClusterNetworkDown.
- **Custom timers.** Enabled cluster and zone outage timers must match.
  No enabled upper outage timer may exceed a lower one it suppresses.
  NodeLost and NodeNetworkDown hold their configured durations inside
  the expression and render a final `for` of one evaluation (30s).
  Shorter settings stay on the rule and skip the additional wait.
  A gap in rule evaluation beyond the owner read window (6m30s at
  15s, 8m at 60s) can lose the handover state.
- **The controller dies during an incident.** Without controller data a node
  can only be NodeLost through the network branch (agent not scraped, peers
  cannot reach it), so the name can change and the page can pause. Measured
  on an ingress cut at 15s: the controller down from 2m to 17m gives NodeLost
  at 5m for one evaluation, nothing from 5m30s to 9m30s, NodeLost 9m30s-17m,
  NodeNetworkDown from 22m30s; the controller dying at 6m gives
  NodeNetworkDown 6m-11m, nothing to 13m30s, NodeLost 13m30s-21m.
  KconmonControllerDown or KconmonControllerNotScraped pages for the
  controller itself.
- **Agents go missing one at a time.** KconmonAgentsMissing and
  KconmonAgentNotReporting page per node until half the expected agents are
  affected, then the per-node series resolve into one series for the
  cluster. On the way back the cluster series stays until the last node
  recovers, so a staggered recovery does not page per node.

## Cluster

### ClusterNetworkDown

`critical` · scope `cluster` · one series · `for` 2m · `prometheusRule.clusterNetworkDown`

**Meaning.** A large part of the cluster is unreachable on the network, from
raw pair verdicts with no attribution (lost and cordoned nodes count). Any of:

- at least max(`minNodes` 3, `nodesShare` 30% of N) nodes each have more than
  `inboundShare` (50%) of their inbound pairs down, each seen by two
  checkers or more;
- more than `pairsShare` (50%) of the pairs from nodes that are not down
  themselves are down, with two such nodes;
- at least `spreadShare` (30%) of the pairs touching no such node are down,
  from three sources or more: a failure spread over pairs, such as a route
  reflector losing part of its routes.

N is the nodes with inbound pair verdicts; nodes the controller has known
for less than 7m (10m at 60s) are left out, so a scale-up whose pod network
lags does not page. For an outage hovering at the threshold, the hold uses
two fast windows plus one evaluation and requires one fewer node than the
floor, with a minimum of two, to stay past `holdInboundShare` (40%). A
[scale-up during an outage](#handovers-when-one-trouble-changes-level) can
retain the earlier fleet size after this hold would otherwise expire.
The summary names up to five nodes, the `nodes` annotation all of them.
As nodes recover, the list shrinks. It can be empty during the last
evaluations while the group alert is still firing.

**View from one node.** The alert also pages when Prometheus reaches one
agent only and that agent sees most of the cluster down, while the controller
holds the other agents lost on nodes that stay Ready. Two faults give this
picture and the rules cannot tell them apart: the pod network is down on every
node but the one Prometheus runs on, or only that node is cut off from the
others. Both page the same alert. Exactly:

- the pair verdicts come from one source and more than `pairsShare` (50%) of
  its pairs are down;
- at least max(`minNodes`, `nodesShare` × N) agents are lost, N being the nodes
  the controller expects an agent on, not the nodes with pair verdicts (one
  source probes only part of the cluster under `topology.mode=sparse`);
- an agent counts when the controller reported it lost, and its node Ready, at
  every sample of the last 1m at 15s or 2m30s at 60s. A short `lost` after a
  leader change does not count. New nodes are out.

With two measured sources or more the raw shares decide, as before. The
summary then reads `Cluster network down, view from one node, start with n2:
100% of its pairs, 6 nodes`, and `nodes` lists the lost agents' nodes. "Start
with" names the one node Prometheus still reaches: it is the culprit when it
alone is cut off, and the place to look from when the pod network died
elsewhere. When the other agents are scraped again the summary goes back to the
raw wording for any remaining tail. The description carries the same
sentence.

**Look first.** What every node shares: the CNI and its last rollout, the
overlay, the core switches, the cloud network.

**Quiet while.** ZonePartition owns the event. See
[handovers](#handovers-when-one-trouble-changes-level).

**It silences.** New node and group pages, ClusterNetworkDegraded and
agent alerts. An active NodesUnreachable hands over when this alert fires.
The view from one node silences the same things: that node's
NodeNetworkDown and the fleet's KconmonAgentsMissing stay quiet, where
without the view this picture paged those two.

**Limits.**

- Nodes dead before the pair verdicts show the cluster picture (up to two
  minutes at 60s on VictoriaMetrics) make NodesUnreachable wait for it; see
  [NodesUnreachable](#nodesunreachable).
- At 60s the alert pages within 3 to 8 minutes of the onset and resolves within
  4m30s of the recovery. The view from one node pages 3 to 5 minutes after the
  pod network dies at 15s and 4 to 9 at 60s: the agents read lost 30 to 50s
  after their streams die and the arm waits a full 1m (2m30s) of it. It
  resolves 1m30s to 2m after the pod networks come back at 15s, 3m to 4m at 60s.
  With two controller replicas and the leader on a dead node, the leader hands
  the Lease back first: 4m to 5m at 15s, unchanged at 60s.
- At a resolution up to the evaluation interval (15s) the pair verdicts the
  group alerts count are read as the newest verdict of the last two
  evaluations, not the largest. A recovery is seen up to an evaluation sooner;
  an onset no later. A verdict that dips for one evaluation still ends or
  restarts nothing.
- The view from one node leaves alone a fleet-wide agent crashloop or a
  controller no agent reaches (the network is fine, so the one source, if any,
  sees its pairs up: KconmonAgentsMissing pages), nodes that hang (NotReady:
  NodesUnreachable or NodeLost), a cluster of three nodes (two lost agents are
  under the floor of three: NodeNetworkDown on the measured node and
  KconmonAgentsMissing) and a Prometheus with no controller in reach
  (KconmonControllerNotScraped and NodeNetworkDown).
- Through a scrape gap of every target the last verdicts hold for 5m plus two
  resolutions, so a 2m gap during an outage keeps one page.

### ClusterNetworkDegraded

`warning` · scope `cluster` · one series · `for` 2m · `prometheusRule.clusterNetworkDegraded`

**Meaning.** Probes fail across the cluster at a level that is not an
outage: at `sourcesShare` (50%) of the sources or more, two at least, the
source's median pair failed at least `failShare` (10%) of its probes over the
fast window and at least `baselineFactor` (20) times the cluster's 24h
baseline (`kconmon:cluster_fail:baseline24h`, the median source's failure
share from each pair's median of the day). Down pairs, pairs failing TCP
alone, and the pairs of a node in a short break of its own (a fast episode,
a failed scrape of its agent) are left out: those are node, pair or agent
alerts, or a rollout. A source whose agent missed a scrape in that window,
and whose node had no fast episode, has no say either way: it is out of the
count of sources too, so a third of the agents unscraped during a partial
fault does not raise the bar for the rest. The summary gives the median
failure share and how many sources see it.

The alert also fires when at least half the nodes in the UDP degradation
record show loss, even below the probe failure threshold. After the
condition lasts `for`, the cluster alert takes the affected nodes. It
stays open until they recover or 30m after the last cluster condition.
Persistent nodes take over at the cap. A rule evaluation gap up to 5m
preserves this hold.

When the summary says `held by`, it shows the count and up to five node
names. To get every name, run the summary's instant query against the
same cluster at the rule evaluation timestamp. Read the `node` label
of each result.

```promql
last_over_time(kconmon:node_degraded_owner:state[1m]) == 2
unless on () kconmon:cluster_degraded:bool == 1
```

With 30s evaluations, use `[1m]` at 15s resolution and `[1m30s]` at 60s
resolution. For other settings, use the longer of two evaluation intervals
and the data resolution plus one evaluation interval. The query returns
no nodes while the cluster condition itself is active. In that case the
summary reports probe failures and sources.

The sources arm can fire before the node medians qualify. With dense
records and evaluations every 30s or faster, the alert can wait up to
three group reads (at most 3m) for those nodes. This requires two armed
evaluations with no degraded node and at least two nodes showing
sustained fast loss to every measured peer in both directions. Only
those nodes can join the hold during this interval.
During escalation a short cluster burst can leave one evaluation between
the node and cluster pages.

With 60s scrapes and 30s evaluations, the first positive node verdict
can arrive as the cluster condition clears. To continue the same page
across minute writes, the rule checks eight consecutive armed samples
with zero node verdicts and ten minutes of fast loss to every measured
peer in both directions. The armed sample must still be visible within
150s. This handover keeps the original 30m cap.

At 60s resolution a TCP policy can clear before the combined failure
ratio drops to zero. A recently blocked pair stays out of the median
while that ratio is positive only if the cluster saw a widespread TCP
failure, the latest TCP probes succeeded without new failures, and the
other enabled protocols show no failures over the full window. A pair
that returns to zero counts in the median again.

After a gap in agent scrapes, the rule can also use the last TCP pair
and cluster verdicts if both were positive during the gap. This requires 2m
without a successful agent scrape three minutes back. Both TCP result
counters must have at least two samples in the last 2m. The success
counter must advance and the failure counter must stay flat across
the recovery window.

A five-minute gap can hide real UDP loss too. At 60s resolution a
cluster alert already covering at least half the nodes (at least two)
can stay active if a majority of recent directed pairs show loss above
`lossFloor` and below 50% across the gap. The rule needs a successful
agent scrape at each end and no successful scrape in between. This
check preserves the existing cluster page without adding new nodes.

At 60s resolution with 30s evaluations, a gradual TCP recovery can bring
the source median below threshold before the UDP node medians qualify.
If the cluster saw widespread TCP failure in the last 4m, the page can
stay open for up to 3m after a fully armed reading. The agent names in
`up` over 10m must match both the UDP sources and the UDP destinations
seen in the last 90s. Every directed UDP pair seen over 10m (at least
`minPeers × (minPeers + 1)` pairs) must have at least four fast readings
in the last 4m. All those readings and the latest counter delta must show
loss above `lossFloor` and below 50%. This keeps the cluster alert active
without assigning any new nodes to it.

With the default thresholds, 60s scrapes and 30s evaluations, a receiver
can restart between scrapes while the cluster alert is waiting for recovery.
The rule checks whether the process start time advanced on the same target
and whether the last two minutes of inbound loss readings were clear.
It then excludes those fast windows from the inbound average used to keep
the alert active. In the staggered recovery test the 10s restart delays
recovery by up to 3m. Ongoing loss can still keep the alert active.

**Look first.** A partial fault of something every node uses: the CNI
datapath, the MTU, a shared link or switch, conntrack or an overloaded
firewall.

**Quiet while.** ClusterNetworkDown or ZonePartition holds, and for a tail
after either was last strict: fast window plus the gap bridge, 6m30s at 15s and
11m at 60s. Only the two node arms stay quiet then (half the nodes in the node
record, and the hold); the failing-probe arm does not wait. A loss that is new
after the repair enters the node record over minutes and pages once the tail
has passed, a loss that goes on past the repair pages on the failing-probe arm
as before. The records are unchanged: `kconmon:cluster_degraded:bool` stays 1
through the tail, and the node alerts stay under the cluster.

**Limits.**

- Until the first usable 30m step, the last hour sampled every 5m
  supplies the baseline. With fewer than 24 half-hour samples for a
  pair, the daily calculation excludes steps under the cluster condition.
  The hourly fallback also excludes them.
- The median per source keeps one node whose pairs all fail for a moment
  from moving the others; a fault on fewer than half the sources pages
  nothing here (two lossy nodes of seven), the node and pair alerts own it.

## Zones

### ZonePartition

`critical` · scope `zones` · one series · `for` 2m · `prometheusRule.zonePartition`

**Meaning.** Nodes in two zones cannot reach each other: at least `threshold`
(50%) of the cross-zone pairs of a zone pair are down, from two sources or
more towards two destinations or more, and the other way is down too or not
measured. Only real zones count (`config.failureDomainLabel`,
`topology.kubernetes.io/zone` by default), and lost nodes are not left out. Once a zone pair has held
for `for`, it keeps going for two fast windows while `holdThreshold` (40%)
stays down both ways. The summary names three zone pairs, the `zones`
annotation all of them; the value is the largest share.

When scrapes are slower than rule evaluations, old successes can make the
reverse path look healthy after the far side stops answering. The rule
disregards that stale verdict only if every reverse source has at least
three failed scrapes and no successful scrape in the preceding three
scrape intervals. A fresh successful scrape with a healthy pair verdict
restores the reverse check. Missing scrape data alone cannot establish
a split.

After repair, the zone alert can clear while `kconmon:cluster_down:bool`
still reflects earlier failures. This early release requires fresh scrapes
of the affected nodes, cross-zone measurements in both directions and
successful probes on previously measured pairs for each enabled protocol.
If a series disappears, check the scrape targets before assuming the link
has recovered.

**Look first.** The links, routes and firewalls between the zones, and where
Prometheus and the controller sit: the far side is usually the one that is
not scraped.

**Quiet while.** ClusterNetworkDown owns the event. The initial
decision persists even if within-zone loss hovers near the threshold.

**It silences.** Competing cluster outage pages and ClusterNetworkDegraded.
NodesUnreachable excludes nodes in the affected zones and can fire for
other nodes during the split. A new node failure outside the split can
page immediately after its own timer expires.

PairNetworkDown, TCPChecksFailing and UDPLossHigh check the zones at both
ends of each path. A split between A and B explains A–B traffic in either
direction. A separate A–C failure can still page. For example, with
[NodeNetworkDown disabled](#disabled-node-alerts), a complete ingress cut
in C can raise both PairNetworkDown and KconmonAgentNotReporting.
[PathMTUBlackHole](#pathmtublackhole) has its own suppression rules.

**Limits.**

- One node cut off in a small zone is one source or one destination, not a
  split: NodeNetworkDown for that node.
- Pairs within one zone never count; a cut inside a zone is a node or group
  alert.
- A three-minute split can clear before the timer completes or page once
  around repair. At 60s, evaluation order can delay a sustained split
  beyond the typical window.

## Nodes

### NodesUnreachable

`critical` · scope `nodes` · one series · `for` 2m · `prometheusRule.nodesUnreachable`

**Meaning.** `minNodes` (2) nodes or more at once meet the NodeLost or
NodeNetworkDown condition, below the cluster threshold. It counts the
conditions even with those two alerts disabled. Nodes the controller has
known for less than 7m (10m at 60s) are not counted. An agent restart does
not take a node out of NodeNetworkDown's condition once it was in it, so a
restart is no recovery and the lists keep naming it. A node it counted stays
counted while its cut holds above NodeNetworkDown's `holdThreshold` (the hold
NodeNetworkDown keeps for a node it paged) and the count stays at `minNodes`:
two cuts that settle at half of the pairs page once, NodesUnreachable for as
long as they last, not a resolve and a NodeNetworkDown per node after it. A
node held that way before the event began is not counted, nor is one left over
once the count fell under `minNodes`. The summary names up to
five nodes, the `nodes` annotation all of them. If a rule group stalls,
the last published list stays visible until the group runs again. While
an individual node's verdict is missing, the alert can still name that
node if it owns the incident. A recovery verdict or resumed agent
scrapes remove the node from this fallback independently of its peers.

When the resolution exceeds the evaluation interval and ClusterNetworkDown
uses pair verdicts, a monitoring gap can hide the first evidence of a
cluster outage. If both agent scrapes and controller verdicts disappear,
the lower alert can wait one extra record read and one evaluation before
paging. This delay is bounded even if gaps recur. Failed scrapes with
a current controller verdict do not count as a monitoring gap.

A disabled upper alert silences nothing: with NodesUnreachable off, a group
of dead nodes pages once per node.

**Look first.** What the nodes share: a switch, a rack, a provider segment,
a hypervisor, a CNI version.

**Quiet while.** ClusterNetworkDown or ZonePartition owns the nodes.
Nodes held by either alert do not count toward another group page.

**It silences.** NodeLost and NodeNetworkDown for the nodes it takes.
It also suppresses pair, agent and per-node target alerts for those nodes
even if the node alert is disabled. A firing group hands over only when the
larger outage pages.

**Limits.**

- Where its own count makes an upper alert plausible, it waits its `for` plus
  L (1m at 15s, 3m at 60s) so ClusterNetworkDown or ZonePartition takes the
  event first, and pages after that wait if neither does. Plausible: the
  counted nodes with inbound cuts or lost agents reach the cluster floor or
  the pairs arm, two or more counted nodes make up a whole zone, or
  either upper condition holds. Lost agents on both Ready and NotReady
  nodes can trigger the wait. For example, when three of four nodes hang
  and only one source remains, the NotReady nodes cannot confirm the
  one-source ClusterNetworkDown condition. At 15s resolution with 30s
  evaluations, NodesUnreachable fired at 4m30s on both engines in this
  case. Three dead nodes and one egress cut at N=12
  (floor-sized, never confirmed) page at 4m-4m30s at 15s and 7m30s-9m at
  60s. Half a zone dead does not wait.
- With 15s scrapes and 30s evaluations, a growing outage can keep the
  group timer running when it reaches the cluster threshold. This requires
  a member that stayed eligible and down throughout the timer. If the
  fourth node recovers quickly in a 13-node cluster, the other three can
  still trigger NodesUnreachable. If the outage persists, the group can
  page first and hand over to ClusterNetworkDown.
- Over-approximations wait L for nothing: two of four nodes at once, a
  crashlooping agent beside two dead nodes.
- vmalert reads the node record one evaluation late: +30s at 15s, +1m at 60s
  against Prometheus.
- A short isolation is seen differently by the two resolutions. At 15s both
  engines page the two 5-minute isolations of a 2, 5, 3, 5 minute sequence and
  neither the 2- nor the 3-minute one. At 60s an isolation of three nodes for
  5 minutes may page NodesUnreachable for its last minute in Prometheus (23m30s
  to 24m30s of a 20m to 25m isolation) or, in vmalert, for its last half
  minute and the minute after the recovery (24m30s to 26m);
  NodeNetworkFlapping counts the flaps in both engines. In the 15s sequence,
  all three members page NodeNetworkFlapping from 45m30s. Simultaneous Ready
  returns release the recovered nodes on the same condition as individual returns.
- A zone split plus two independent hangs in other zones can page
  NodesUnreachable for one evaluation before ZonePartition in vmalert at 60s
  when the controller sees the hangs 15s sooner (4m30s-5m, then
  ZonePartition at 6m30s). A double fault.
- `for` may not be 0 while an upper alert is on: at 30s it would page before
  anything can be plausible. A short nonzero `for` keeps thin margins.

## Node

### Host counters for the node alerts

kconmon-ng sees loss from the outside: packets that did not come back. Whether the node's own NIC or kernel
dropped them, node_exporter says. Check these before blaming the network or the provider. `<sel>` is the
node's node_exporter selector: `instance="<node>"` where the scrape relabels `instance` to the node name,
`instance="<node IP>:9100"` where it keeps the address. `<nic>` is `<sel>` with the physical uplinks only:
`<sel>, device!~"lo|veth.+|cali.+|lxc.+|cilium.+|flannel.+|vxlan.+|tunl.+|kube-ipvs.+"`.

| counter | query | moved means |
| --- | --- | --- |
| NIC errors | `rate(node_network_receive_errs_total{<nic>}[5m]) > 0`, the same for `node_network_transmit_errs_total` | CRC and frame errors: cable, optic, NIC, the switch port |
| NIC drops | `rate(node_network_receive_drop_total{<nic>}[5m]) > 0`, the same for `_transmit_drop_total` | the ring or the driver dropped: ring size, IRQ load, a busy NIC |
| carrier | `increase(node_network_carrier_changes_total{<nic>}[1h]) > 0`; `node_network_carrier{<nic>} == 0` now | the link went down and up: cable, optic, the switch port, a bond member |
| softnet | `rate(node_softnet_dropped_total{<sel>}[5m]) > 0`; `rate(node_softnet_times_squeezed_total{<sel>}[5m])` | the kernel's backlog overflowed before the stack saw the packet: CPU, IRQ affinity, RPS |
| conntrack | `node_nf_conntrack_entries{<sel>} / node_nf_conntrack_entries_limit{<sel>} > 0.9`; `rate(node_nf_conntrack_stat_drop{<sel>}[5m]) > 0` | the table is full and new flows are dropped: TCP probes fail while pings pass |

Any of them moving over the alert's window puts the trouble on the host, not the path past it. All flat
with the alert firing: the loss is past the NIC.

### NodeNetworkDown

`critical` · scope `node` · per `node` · configured hold 5m · `prometheusRule.nodeNetworkDown`

**Meaning.** The node is up and its network is down. Either:

- (a) its agent is registered or scraped, and more than `threshold` (50%) of
  its unexplained pairs in one direction fail on the network (TCP timeouts or
  unreachables together with lost pings), seen by at least min(`minPeers` 3,
  N-1) checkers and never fewer than two;
- (b) its agent is lost while the node stays Ready all the window, its pod
  Running with a pod IP, and its peers cannot reach it: a dead pod network.

**Sustained partial loss.** With TCP, ICMP and UDP enabled, a pair can
alternate between up and down during a single incident. It still counts
towards (a) if earlier samples show both up and down and its median
fast UDP loss exceeds two thirds. At the default 15s resolution the
rule looks back 10m30s for the down sample and 5m30s for the up
sample. This keeps a healthy reading before a long outage from
extending the page after recovery. The history check excludes the
two latest evaluations so the first recovery sample after a complete
cut cannot extend the outage. With very slow evaluation intervals,
the rule uses the full window if fewer than two earlier evaluations fit.
The latest UDP loss must exceed half. The rule also requires a recent
pair verdict. In the fast window, TCP failures for any one reason
(`timeout`, `unreachable` or `refused`) and ICMP failures must each
exceed 20% of the expected probes for that
protocol on the same path and in the same zones. The expected count
is the window duration divided by the configured probe interval.
The peer minimum and directional threshold still apply. The median
keeps some history, so loss falling from 100% to 60% can keep a page
active longer than a steady 60% loss would suggest.

A monitoring gap can preserve an existing verdict. A pending alert
can still finish its hold during that gap. Check the most recent probe
timestamps before treating the page as a new failure.

Detection times for a complete cut do not apply to partial loss.
At 1m resolution, a 70% loss on one of seven nodes can take 16m to
page. A continuous loss held by hysteresis counts as one incident,
even when the share of failing pairs crosses the threshold repeatedly.
If traffic has already recovered, compare the last fast window
with current probes before taking action.

Pairs whose other end explains them (lost, cordoned while NotReady,
starving, down both ways) are left out until explained nodes are half the cluster. Once the
strict verdict has held for `for` (`forWhenFlapping` on a flapping node, the
time it needs there to page), the alert holds while more than
`holdThreshold` (40%) of the node's pairs in one direction stay down, however
long: a share hovering at half pages once, and a cut that settles at half of
the pairs pages once for as long as it lasts. The hold counts every pair of
the node, those with an explained peer too, and a pair that was down when
one of its two nodes departed or went into maintenance stays down until that
node is back: a cut peer's planned reboot, however long, does not take its
pairs out of the share and end the hold. A scrape gap of every target up to
5 minutes ends nothing. At or under `holdThreshold` it
resolves, and the pairs still down page as PairNetworkDown on their own time.
A NodeLost condition (agent lost on a NotReady node, or not scraped while the
controller is silent) arms none of this: a node back from a hang with half
its pairs cut is not held. A dead pod network (agent lost on a Ready node)
is this alert's own and holds like a cut. During controller silence, a last
reported NotReady still excludes the lost-agent branch of NodeNetworkDown,
so a hang stays with NodeLost.
An agent that restarts during an egress cut cannot register again through
it, and then nothing measures the node's outbound side: a node whose agent
restarted inside the condition keeps the alert (egress) while Prometheus
still scrapes the agent and the controller holds it lost, until it registers
again, however long that takes. An agent lost without a restart (a block
towards the controller) does not hold it: that is KconmonAgentsMissing's.
The `direction` annotation says which way fails: ingress (peers cannot reach
it), egress (it cannot reach peers), both, or a dead pod network.

**Look first.** Ingress: the node's firewall and the CNI agent on it.
Egress: its routes and the CNI's outbound path. A dead pod network: the CNI
agent, the pod routes and the veth devices on the node. Then the
[host counters](#host-counters-for-the-node-alerts): carrier
(`increase(node_network_carrier_changes_total{<nic>}[1h])`) for a link that went down, conntrack
(`node_nf_conntrack_entries / node_nf_conntrack_entries_limit` near 1) for new flows dropped, softnet
(`rate(node_softnet_dropped_total{<sel>}[5m])`) for a kernel that drops before the stack.

**Quiet while.** The node was cordoned and NotReady or its
agent departed (graceful Deregister), within 4m
(7m at 60s); its agent restarted within that time and the condition did not
hold before the restart (a crash that is the trouble is
KconmonAgentsMissing's). A group can suppress a new page or take it
over as described under [handovers](#handovers-when-one-trouble-changes-level). A cordon on a live node
with a live agent silences nothing, and a restart during the outage is no
recovery. A node held by a zone or cluster outage stays quiet through the
heal, even if ZonePartition or ClusterNetworkDown fired after the node was
scraped again. A node that reboots during the outage and comes back with a
broken pod network is excluded from new group ownership. It pages
NodeNetworkDown once the group condition ends and its own `for` runs. For
example, after a reboot at 22m during a 20m to 25m split, with the pod
network broken until 37m, it pages from 30m at 15s and from 30m30s in
Prometheus or 31m in vmalert at 60s. The page ends at 38m at 15s or 39m30s
at 60s.

**Limits.**

- On a node with `nodeNetworkFlapping.episodes` (3) fast episodes in 7d an
  episode pages only after `forWhenFlapping` (15m). An episode that has
  already paged before the node counted as flapping keeps paging. A shorter
  majority cut there pages nothing and holds nothing: the half of the pairs
  it leaves cut page as PairNetworkDown.
- With the ICMP checker off branch (b) is not rendered: a lost agent on a
  Ready node then pages NodeLost or KconmonAgentsMissing. Without pings the
  ambiguous case is the missing-agent alert's.
- A cut is retained through controller silence and pod replacement while the
  strict share holds; the controller reporting the node NotReady releases it. A
  standby replica can confirm Ready while the leader is unreachable. After a
  reboot into a broken pod network allow 5m to 8m from the node's return
  (7m to 11m at 60s) before the page.
- At N=2 there is no node verdict, only pair alerts and NodeLost from the
  controller; at N=3 both peers must see it.
- During a recording outage the peer quorum uses the last available node
  roster, and a fresh roster replaces the fallback. A five-minute vmalert write
  interruption during a sustained ingress failure leaves one NodeNetworkDown
  episode, 60s dedup and alerts-first ordering included.
- When the CNI dies on every node except the one Prometheus runs on, only
  that node's pairs are measured and it reads as that node's NodeNetworkDown;
  KconmonAgentsMissing gives one series for the rest.
- A pod whose IP answers ICMP unreachable and RST at once (a REJECT rule)
  reads as a dead path: refused counts as a network failure while pings fail
  too.

### NodeLost

`warning` · scope `node` · per `node` · configured hold 2m plus cascade wait · `prometheusRule.nodeLost`

**Meaning.** The node is dead or cut off whole: the controller holds its
agent lost and the node NotReady. `kconmon:node_explained:bool` combines
Ready and schedulable facts with `min by (node)` across replicas. Where the controller says nothing about the
node (no leader, not scraped, degraded), its agent is not scraped and more
than `threshold` (50%) of its checkers, at least min(`minPeers` 3, N-1),
cannot reach it on the network.

**Look first.** The host from its console or the provider, then its uplink.
In the controller branch Kubernetes already says NotReady. If node_exporter on the node is still scraped
(`up{<sel>} == 1`), the host lives and its pod network or uplink does not: read the
[host counters](#host-counters-for-the-node-alerts), carrier first
(`increase(node_network_carrier_changes_total{<nic>}[1h])`, `node_network_carrier{<nic>} == 0`), then NIC
errors (`rate(node_network_receive_errs_total{<nic>}[5m])`). Not scraped either: the whole host, go to its
console.

A graceful restart invalidates the previous departure. A subsequent
hang can page. Without a prior cordon, even a liveness stop followed
by a hang runs out of departure protection after the configured bound.

**Quiet while.** The agent is scraped, maintenance or a departure was
seen within 4m (7m at 60s), a second node is in a node condition
(NodesUnreachable), or a cluster or zone alert holds. Maintenance is what the
leader recorded: a cordon that began before the incident. A cordon issued
after the hang does not establish it and leaves NodeLost firing until the node
recovers; a hung member cordoned after the failure pages NodeLost once the
group's hold ends at its 30m cap. With only standby facts and no recent leader
observation the rule needs both cordon and NotReady for the whole window. The
controller's explicit lost transition ends a departure's quiet. A node that
has not paged on its own yet stays quiet from
the evaluation a second node enters a node condition or a cluster or zone
record holds: nodes that stop together turn NotReady up to a scrape apart,
and the group alert takes them. A node whose agent was lost and answers again
(a stall that ended) does not count as the second node while its pair
verdicts age out. A node in a zone split or a cluster outage also stays
quiet through the heal and the ageing of its inbound verdicts when
ZonePartition or ClusterNetworkDown fires only after the node is scraped
again: a small zone split off for about 5 minutes pages ZonePartition only,
not NodeNetworkDown on each of its nodes. A node that hangs after the event
pages NodeLost in its own window, and a node that hangs inside the split is
ZonePartition's.

**Limits.**

- When the controller stops reporting a removed node and continues to report
  other nodes, the removed node leaves the NodeLost condition and the
  NodesUnreachable count within about a minute.
- Warning on purpose: one dead host also pages through `KubeNodeNotReady`.
  Raise `severity` if kconmon is your only node monitor.
- For both NodeLost and NodeNetworkDown, a new registration after expiry
  can hide a hung node while it heartbeats. An unlisted address can claim
  first use for host networking or, under `node`, with the pod UID.
  Check `kconmon_ng_controller_callers_unbound_total` for `first_use`,
  `first_use_pod` or `binding_off` (any caller with binding disabled).
- The default expression waits 2m30s at 15s and 3m at 60s before the
  final rule timer. A second node can bring the incident into
  NodesUnreachable during that wait.
- A hang while the controller is degraded pages through the network branch
  and holds, across a leader change and the end of degraded mode: the leader
  keeps the node in the peer lists
  ([KconmonControllerDegraded](#kconmoncontrollerdegraded)).
- See [the controller outage handover](#handovers-when-one-trouble-changes-level).

### NodeNetworkDegraded

`warning` · scope `node` · per `node` · `for` 2m (1m at resolution ≥1m) · `prometheusRule.nodeNetworkDegraded`

**Meaning.** Check the summary for UDP loss or failed outbound TCP.
Each direction needs at least min(`minPeers` 3, N-1) measured pairs,
with a minimum of two.

For UDP, compare the 15m median fast-window loss with the larger of
`lossFloor` (2%) and five times the zone pair's 7d baseline. Ignore
outage steps losing at least half. Loss must continue and, when chronic
tracking supplies a covered 24h median, exceed twice that too
(`ownBaselineFactor`, 0 disables this comparison).

At 1m resolution with ClusterNetworkDegraded enabled, a single node
can clear its own warning before the long window expires. When fast
records lag, the rule checks seven consecutive one-minute increments
on all expected UDP paths. Sent and received counts must rise by the
same positive amount each minute. A missing sample, a counter reset
or incomplete coverage prevents this shortcut. Check the raw UDP
counters in both directions if the warning persists.

With the default thresholds, 60s scrapes and 30s evaluations, several
nodes can own separate warnings during a segment fault. A minute series
can retain the old median through a six-minute pause. The rule separates
the episodes when enough distinct peers in one direction show six clean
increments followed by renewed loss above the floor. For up to 10m, two
successive loss readings or a fast majority must confirm that renewed
loss. A handover to the cluster cancels this continuation.

A separate check prevents an old cluster incident from briefly reopening
a node warning. With the same settings, if the cluster held the alert in
the last 10m and the node now has no owner, the rule sets aside the old
verdict for 5m on renewed loss. The same paths must show clean fast readings
for three minutes before loss returns above 2% and below 100%. The check
requires a reading each minute from at least three peers and at least
half the peers in one direction. In a seven-node test, fresh loss on one
node started at 27m and the warning first fired at 38m30s on both engines.

With uplink checks, cluster alerting, a resolution of 15s or finer and
30s evaluations, a five-minute gap in recording rules can interrupt
detection before the first positive verdict. Evidence from the gateway,
anchors and both peer directions can start the pending timer for one
previously quiet node. This can cover at most 90s of a hold of 2m or
longer. The normal verdict must take over before the alert fires.

After a rule evaluation gap, the last degraded verdict alone cannot
keep a node alert active. The fallback also needs recent loss in
`kconmon:node_fast_loss:ratio` on that node. Check both records when
investigating an alert that ended during a monitoring interruption.
With coarse recording intervals, the first sample after a gap can
make a single lossy peer look like widespread loss. If no node was
previously degraded, one of two peers is insufficient to enter on
that first sample at the default threshold.

| UDP condition | Pair loss must exceed | Share of pairs must exceed |
|---|---|---|
| Enter | 1.2 × baseline or floor, whichever is higher | 50% |
| Stay | 0.8 × the same bar | 40% |
| Enter during widespread loss | 0.8 × the bar | 40%, excluding losses into existing members |
| Stay during widespread loss | 0.8 × the bar | 50% |

Once the median fast loss across pairs exceeds the floor, existing members
need the strict share. Three newly lossy peers out of six cannot keep a
recovered node in the group. A steady 1.8% on one node misses entry.

At resolutions of a minute or more, a gap across the fleet can leave a
degraded node with exactly half its pairs above the threshold. The 40%
stay threshold can still apply when fewer than half the nodes are affected,
the earlier history shows widespread loss and at least three successful
scrapes, and no agent has three successful scrapes in the current fast
window. The exception ends as soon as one agent has three. It does not
lower the entry threshold for a new node.

The cluster band has two typical-pair tests. The entry bar, 0.8 × the bar
for every node, engages when the typical pair loses more than 0.8 ×
`lossFloor` (1.6% by default) over a group read and an evaluation: a loss on
most pairs just over the floor then fills the node record at once and
ClusterNetworkDegraded takes it, one cluster page and no node pages. The
member share (relaxed 40% for an isolated loss, 50% beside a wide one) and the
exclusion of a non-member's pairs into members engage on `lossFloor` itself.
A single lossy node does not move the typical pair, and three lossy nodes of
seven still page as three nodes. In vmalert and Prometheus the same loss reads
a little differently (extrapolated or not), so the cluster page can start
2m30s apart at 15s.

An established page can bridge bursts while enough pairs still lose
packets on average over 6m at 15s or 7m30s at 60s with 30s evaluations.
At 60s with 30s evaluations, cluster alerting and default thresholds,
a pair showing fresh loss in the latest counter increments uses 8m
if the cluster held no node in the last 15m. This covers a burst that
has started before the fast verdict updates. Each counted pair needs
positive fast loss within 5m or 5m30s respectively, at least the group read
window. After 8% loss stops, allow about 5m at 15s or 8 to 9m at 60s for
recovery. The node component of ClusterNetworkDegraded follows this hold.
At 60s resolution with cluster alerting, default thresholds and 15s,
30s or 60s evaluations, the rule checks for recovery between bursts.
It looks for sustained earlier loss, a drop in the fast loss signal and
a clean majority of peers in both directions. Missing records can
prevent a split. After a confirmed recovery the old median alone cannot
reopen the page for ten minutes. Sustained fresh loss can reopen it sooner.
At one evaluation per minute, the two directions can report recovery
one tick apart. In the seven-node test with 35% loss for 20 minutes,
six clean minutes separate two sustained incidents. A 30-second burst
after the same recovery does not reopen the page. A shorter gap of
5m30s keeps the two sustained losses in one episode. These timings
depend on the loss pattern and available samples. Use the raw probe
counters to locate the quiet interval.

For TCP, more than half the outbound pairs must fail TCP with pings
answering for over half the last 15m. Their current fast-window failure
share must still exceed half of `tcpOnlyShare`. Check conntrack if
both directions fail. KconmonAgentUnresponsive takes that case when
its verdict holds, and TCPProbesFailingClusterWide takes a fleet fault.

**Look first.** The node's NIC counters (drops, errors, `rx_missed`), the
link and the switch port, qdisc drops, a saturated uplink; the console Matrix
shows which peers. The [host counters](#host-counters-for-the-node-alerts) with queries: NIC errors and
drops (`rate(node_network_receive_errs_total{<nic>}[5m])`, `rate(node_network_receive_drop_total{<nic>}[5m])`
and their transmit pair), softnet (`rate(node_softnet_dropped_total{<sel>}[5m])`), conntrack
(`node_nf_conntrack_entries / node_nf_conntrack_entries_limit`). `locus` says whether the uplink loses
too (`uplink of <node>`); then the trace in `trace` is the one to
[hand to the provider](#handing-a-trace-to-the-provider).

**Quiet while.** A node outage explains loss for 4m at 15s or 8m at 60s.
For UDP, planned maintenance silences the affected node through the same
window after it returns. A cordon alone leaves a live node's alert active.
A missing, pending or crashlooping pod or KconmonAgentsMissing counts
for 15m. A single scrape showing a crash loop can therefore close this
node's network alert. A restart entirely between scrapes can reset the
probe counters without triggering that suppression.

When KconmonAgentStarved is enabled, sustained starvation across the
scrape-gap bridge can explain failed probes before the agent reaches that
alert's count. At 60s resolution with 30s evaluations, the UDP check can
recognize starvation after 5m30s, before the full 7m window. It requires
the starvation record to stay positive. At least one CPU or scheduling
metric must have three or more samples in the last 4m, all above its
threshold. This early check leaves the TCP condition
unchanged. The held per-node record `kconmon:agent_starved:bool` then
keeps the node quiet through the explanation window (4m at 15s or 8m at 60s).

On a node without a scrape from a full 15m ago, a failed agent scrape in the recent
fact window can delay a new diagnosis of inbound UDP loss.
The first notification can arrive after loss stops, or the pending timer can
reset before it fires. In the five-node startup test with 10% inbound loss
for 10m and one minute of missed destination scrapes from minute 5, Prometheus
fires at 12m30s with 15s scrapes. vmalert sees only three positive evaluations
and stays quiet. With 12m of loss both fire. Check the scrape timestamps and
`kconmon:node_degraded:ratio` to distinguish a short pending interval from
missing loss measurements.
Outbound loss can still trigger a page. Established degraded nodes keep their
usual recovery behavior. A lost agent in a fast episode stays quiet.
Repeated process changes on the same scrape target can explain
loss before the controller samples a back-off. Three start advances in
15m with a recent change in 6m can mask an unrelated fault. A new pod
target starts a fresh count. ClusterNetworkDown and ZonePartition suppress the page.
New UDP pages wait while half the nodes qualify or the cluster condition
lasts the shorter `for`. At fine resolution the pending-node check includes
one evaluation of cluster record delay and at least one group read.
At 1m resolution, while typical loss exceeds
half the floor, new nodes wait the cluster timer before their shorter
timer. Existing pages hand over to [ClusterNetworkDegraded](#clusternetworkdegraded).
A scrape gap up to 5m preserves the last loss.

**Limits.** Onset depends on measured steps. At 15s, loss near twice
the floor can take 12-16m to page. A chronic node can also
page here if its loss jumps sharply. At 60s with cluster alerting,
default thresholds and 15s, 30s or 60s evaluations, the first usable
median can still be dominated by a short burst. Until the cluster has
5m of node verdict history, the rule excludes pairs whose latest
positive sent and received increments match. In the stand test the
second burst starts the page. Compare the Prometheus rule evaluation
phase with the probe timestamps when checking the timing.

Heavy loss across a node can fall between alerts. UDP samples with at
least 50% loss drop out of the degradation median. If enough TCP probes
still succeed, the node may never meet the outage criteria. At the same
time, loss across most peers can suppress individual pair alerts. Check
the Matrix and raw packet counters even if no node alert fired.

### NodeUplinkDegraded

`warning` · scope `node` · per `node`, or one series without `node` for the cluster's egress · `for` 3m ·
`prometheusRule.nodeUplinkDegraded`

**Meaning.** The node loses packets to its own gateway or past it (the anchors) while its traffic to the
other nodes does not: the provider side of this node (port, cable, switch, router). The 15m median loss of
the gateway or the anchors is past `floor` (2%) and `baselineFactor` (3) times the node's own 24h median,
`youngFloor` (6%) before the node has 12h of uplink history. Without `node`, at least half the reporting nodes, two or more,
qualify for one egress page.

Two arms, each the 15m median of the fast loss over the steps it was measured (half the 15m at least), and
the loss now still past half the floor:

- gateway: the first router past the node, found by the agent (`checkers.uplink.gateway.discovery`).
  Over `gatewaySilent` (90%) it says nothing: a gateway that stops answering echo is a policy, not a loss.
- anchors: `checkers.uplink.anchors`, the second-highest anchor loss (two must lose; one anchor alone counts
  with one configured). An anchor that never answered the agent since it started is not used.

An arm takes the node in past 1.2 times its bar and keeps it down to 0.8 times, so a steady loss just under
1.2 times the bar pages nothing and one that sinks back towards the bar after the page keeps that one page.
The cluster form holds while any node still has the verdict, up to 15m + `for` after the share last held:
nodes that recover one by one stay one page. Its `nodes` annotation lists them.

**Look first.**

1. Rule out the host: the [host counters](#host-counters-for-the-node-alerts) on this node.
   `rate(node_network_receive_errs_total{<nic>}[5m])`, `increase(node_network_carrier_changes_total{<nic>}[1h])`,
   `rate(node_softnet_dropped_total{<sel>}[5m])`, `node_nf_conntrack_entries{<sel>} /
   node_nf_conntrack_entries_limit{<sel>}`. If they moved, it is the NIC or the kernel, not the provider.
2. Same segment: `kconmon_ng_uplink_target_info{target="gateway"}` gives each node's gateway `address`;
   the nodes with this node's address share its router. Their loss to it:
   `1 - sum by (source_node) (rate(kconmon_ng_uplink_packets_received_total{target="gateway"}[5m]))
   / sum by (source_node) (rate(kconmon_ng_uplink_packets_sent_total{target="gateway"}[5m]))`. Clean
   neighbours point at this node's port or cable; lossy neighbours at the segment's router.
3. Gateway or beyond: `locus_detail` (`gateway up to 4.0%, anchors 3.7%, ...`). Gateway lossy: port, cable,
   switch. Gateway clean and anchors lossy: past the first router.
4. The traces: the `trace` annotation is the console's Investigation for the node, or without
   `prometheusRule.consoleURL` the command. [Hand both directions to the provider](#handing-a-trace-to-the-provider).
5. The ticket, 5-10 lines: the server's id, the episode's times in UTC, the loss to the gateway and the
   anchors from `locus_detail`, "host NIC counters clean", the two traces attached, and the request (check
   the port, the cable, the uplink).

While the provider works on it, silence this alert for this node with the ticket id in the comment. Never
silence the cluster form that way.

Cluster form (no `node`): the cluster's egress. The anchors' own status pages, recent firewall, NAT or
NetworkPolicy changes, the egress gateway if there is one.

**Quiet while.** The node's own pair packets (the agent's `near` and `far` buckets)
lose at least `pairsShare` (half) of the uplink loss and at least half the floor.
The pair-based alerts apply their own thresholds. For example, with 2.5% uplink
loss and 1.5% pair loss, the pair loss suppresses NodeUplinkDegraded but stays
below the 2% NodeNetworkDegraded floor. Check `kconmon:uplink_locus:code`
even when neither alert fires.

NodeNetworkDegraded pending or firing also suppresses the uplink alert, as do
NodeLost, NodeNetworkDown, ClusterNetworkDown and ZonePartition. The cluster
alert takes over when half the reporting nodes show the loss.

**Agent restarts.** A new incident needs a full fast window after the agent starts. An established
incident can survive a missed scrape and the replacement agent's first fast window. A long reboot
can still end the page. If the loss continues after the reboot, the alert must meet `for` again.
During a rollout, the rule combines counters from agents on the same node. While a mature agent
is present, that combined loss can sustain an existing page even if only the new agent sees loss.

**Early evidence.** `kconmon:uplink_degraded:bool` reads 0.5 for fast
evidence alone, 1 for the sustained verdict and 0 for other reporting
nodes. The fast check uses at least 2m and 1.2 times the entry baseline.
It can suppress symptoms before the 15m median crosses the threshold.

**Explains.** While the node's verdict (or its fast form) holds, these stay quiet: KconmonAgentUnresponsive
on the node and on inbound pairs from it, TCPChecksFailing on pairs with either end on it,
DNSChecksFailing and ExternalChecksFailing on it, TCPProbesFailingClusterWide while the pairs off such nodes
stay under its bar, and under the cluster form only ExternalTargetDown for targets the agents reach through
their gateway (`kconmon_ng_external_target_via{via="gateway"}`).
A failed local target can still page. Disabling the uplink checker or
this alert removes its record and these suppression terms.

**Limits.**

- Without anchors a cut uplink cannot page here: the gateway reads silent, which is not proof of a loss.
  The public chart ships no anchors; set them (e.g. 1.1.1.1, 8.8.8.8, the provider's resolver).
- No internet egress (anchors never answered) pages nothing, ever.
- An uplink loss of about 2-3% beside pair loss of 1-2% pages neither this alert nor NodeNetworkDegraded;
  `locus` on other alerts still names it.
- On a fresh install (under 12h of uplink history) the bar is 6% (7.2% to enter): a real 4% loss waits for
  the base.
- About 120 echoes a minute per target leave the median about 0.6 points of noise at 15s: a loss just past
  1.2 times the bar pages late, one right at it may not page.
- Where `net.ipv4.ping_group_range` excludes the agent's group (`state="socket_denied"` on the info series)
  the node has no uplink data and this alert cannot fire for it.
- With `checkers.uplink.enabled: false` or `prometheusRule.nodeUplinkDegraded.enabled: false` the alert, its
  record and the terms above do not render.

### Handing a trace to the provider

Loss on a gateway, anchor or peer can start an
[episode](../configuration.md#uplink-checks-and-episode-traces). The agent
selects anchor and peer paths and uses mtr's report algorithm with
1000-byte probes, 200 cycles at 1s (`mtr -s 1000 -r -c 200`, what
Hetzner asks for), about 3m20s, without any capability. A peer is traced at its node address, not its pod
IP. When a gateway- or anchor-triggered trace reaches the controller, it asks an agent on another node
(another gateway when one is known) for the reverse: a trace toward this node's address, trigger
`reverse of <id>`. That is the inbound direction a provider wants and that clean pairs would never trigger.

Get both:

- CLI (Kubernetes): `kubectl kconmon traces --node <node> --since 2h` lists the node's traces (STARTED,
  SOURCE, DESTINATION, MODE, TRIGGER, LOSS, ID). The reverse is listed under the other node:
  `kubectl kconmon traces --since 2h` and look for `reverse of <id>` with this node's address as the
  destination. `--text` prints each report ready to attach (`-o json` for scripts). The controller keeps
  the recent traces in memory; a controller restart starts the list over, and the agents send theirs again
  on reconnect (each keeps its last 32 for 24h).
- Console: the `trace` link opens Investigation for the node; its Traces source lists the episode traces
  whose source or destination is the node, the reverse one included. On the MTR page an episode trace
  carries an `episode` badge, and expanded, "Copy as mtr report" copies the report exactly as rendered. The
  run detail of an episode run has the same button.

Take the trace whose `Trigger:` falls inside the alert and its reverse. Each is three header lines (mode,
size and cycles, network; trigger; start in UTC) over `mtr -r` byte for byte. Attach both as they are, do not
retype them. A pod-network trace says `hops past the node silent` in its header when the routers answered
nobody but the node: the CNI did not SNAT the pod toward that destination, so those hops read 100% without
being lossy; trace from a hostNetwork agent (or the host) for that path instead.

### NodeNetworkLossChronic

`warning` · scope `node` · per `node` · `for` 1h · `prometheusRule.nodeNetworkLossChronic`

**Meaning.** A node that loses a little all the time: more than half of its
pairs (both directions together, `minPairs` 3 at least) lost more than
`floor` (0.25%) of their UDP packets over the day and more than
`baselineFactor` (3) times the usual loss of their zone pair. A pair's daily
loss is the median of its 96 quarter-hour windows that lost less than half,
so an outage or a burst does not count and the loss has to be there most of
the day. The summary gives the median daily loss of the counting pairs.

**Look first.** NIC error and drop counters (`ethtool -S`, `ip -s link`),
the cable or optic, the switch port (CRC errors, duplex), the node's bond
members. Compare the zone pair's baseline
(`kconmon:zone_pair_loss:baseline24h`) with the node's pairs
(`kconmon:pair_loss:ratio_24h`).

**Quiet while.** The zone pair's usual loss is as high: a steady 1% between
two sites pages nothing. Once chronic, the node stays so while more than 0.4
of its pairs stay above 0.8 x `floor` (0.2%): a node at the bar does not
flap. It resolves about 10m30s (the slow read) after that bar fails, which
takes more than half a day of clean windows, up to about 12h after a fix, by
design. `kconmon:node_loss:chronic24h{node="..."}` shows where it stands.

**Limits.**

- Needs the UDP checker and per-pair series (not `zone-only`).
- Loss on less than half of the day is not chronic. A one-node zone is its
  own baseline. Between two zones with a high cross-zone baseline, extra loss
  under (`baselineFactor` - 1) × the baseline on cross-zone pairs does not
  count those pairs.
- Each pair needs `minCoverage` (12h, 48 quarter-hour samples by
  default, rounded up). Only covered pairs build the zone baseline.
  Below `minPairs` covered pairs there is no verdict. Allow about 13h
  from first data on a new install or node, including `for` and subject
  to grid alignment and the slow evaluation interval.

### NodeNetworkFlapping

`warning` · scope `node` · per `node` · `for` 0s · `prometheusRule.nodeNetworkFlapping`

**Meaning.** The node had `episodes` (3) fast network episodes or more in
7d. More than half of its pairs in one direction must cross the failure
thresholds over the episode window (30s at a 15s resolution, 2m at 60s).
The node's agent must survive the episode. Once an episode has lasted NodeNetworkDown's `for`
(its hysteresis is armed), the episode lasts as long as the node stays in the
NodeLost or NodeNetworkDown condition and counts once when it leaves it,
whether the node recovers or stays at a partial cut until the hysteresis runs
out (5m30s after the episode at 15s, 7m at 60s): a node hovering at the
threshold, whose fast episode drops and returns while that hysteresis holds
one incident, is one episode. Short episodes, which never arm it, count one
by one. The summary counts them (`n4: network flapping, 3
episodes in 7d`). It holds while the episodes stay in the 7d window, then
resolves by itself.

For example, three stalls at 15-minute intervals can raise this warning
if the node recovers between them and each stall lasts long enough to
count. A continuous 20-minute loss held by `NodeNetworkDown` counts once,
even if individual probes alternate between success and failure.

**Look first.** The node's NIC and link counters (`ethtool -S`,
`ip -s link`), the switch port log, the kernel log around the episode times
(soft lockups and hung tasks: a stalled node flaps too), the CNI agent's
restarts. The episode times: `kconmon:node_episode_fall:bool{node="..."} == 1`
over 7d.

**Quiet while.** Nothing but time. A reboot, an agent crash or a rollout
never counts: an episode that ends with the agent younger than 6m30s (11m at
60s) is left out. An episode within ClusterNetworkDown's or ZonePartition's
strict condition (from 3m before the episode's end at 15s, 7m30s at 60s), or
with more than half of the cluster's nodes in an episode at the same time,
never counts either. NodesUnreachable does not hold it back: its members' own
flaps count.
`enabled: false` turns the alert off and leaves NodeNetworkDown's flapping
hold working.

**Limits.**

- A stall can occupy only part of the window and still cross the thresholds.
  At 60s resolution a 90s stall can count if enough checks fail in the
  two-minute window. Scrape timing and the engine's treatment of the first
  sample can change whether consecutive stalls register separately.
- An edge is dropped when the node's own agent counted a peer break that
  ended (`kconmon_ng_agent_peer_breaks_total` rose) and none that reached
  `agent.flap.minBreakRounds` (`kconmon_ng_agent_peer_breaks_long_total` did
  not), within the window the edge compares plus the fast window and the group
  read (3m at 15s, 7m30s at 60s). A CNI rollout is a break under 25s at the
  default interval, so it adds no episode, on the rise as on the fall. A node
  whose agent is not scraped, was restarted or is dead gives no word, and its
  edges count as before: the exclusion needs the agent's positive statement.
- In a small cluster a node's own flap while most nodes are in an episode for
  another reason (N=3 with one peer lost) does not count.
- Episodes less than one evaluation bucket apart merge into one.
  The bucket is the longer of `resolution` and `evaluationInterval`.
  At 45s resolution with 30s evaluations, consecutive bucket boundaries
  fall one or two evaluations apart. The rule reads each intervening
  evaluation once. A recovery still counts once if NodeNetworkDown holds
  the incident open after the fast episode ends.
- An episode that ends while Prometheus cannot scrape the agent counts even
  if the agent restarted.
- NodeNetworkDown's flapping hold reads the same completed episodes
  (`kconmon:node_flaps:count7d`), so a node is flapping for the one alert when
  it is for the other. `kconmon:node_episodes:count7d` is gone;
  `kconmon:node_episode_rise:bool`, the rising edge, stays for diagnosis. A
  short break the agent reports as completed does not count, and the
  controller's container start stamp covers an agent that is not scraped.
- A stall of the node that runs Prometheus or vmalert is invisible.

### NodePathMTUBlackHole

`warning` · scope `node` · per `node` · `for` 5m · `prometheusRule.pathMtuBlackHole`

**Meaning.** At least `nodeShare` (half) of the node's probed paths as a
source, two at least, lose full-size probes without an ICMP "fragmentation
needed" coming back. Paths of a zone pair in a black hole, now or within the
last 10m, are left out. One
alert for the node instead of one PathMTUBlackHole per pair.

With `sizeOutlier: true` (default), even successful probes count if the
path carries less than usual for the source zone. Compare the largest
`pmtu_bytes` over three probe intervals plus resolution and one evaluation
with the median of each source's largest `pmtu_probe_bytes` in that zone.
Require three probes in the longer of 10m and that window. Across a scrape
gap the rule can use the last size within the gap bridge. It applies the
same node share and two-path minimum, excluding zone pairs where at least
`zoneShare` are below the reference.

This catches a smaller local MTU and reduced outbound paths. It skips
inbound-only and zone-wide reductions. A singleton source site (the only node
of its zone) can legitimately reach only the lower MTU of a remote site, so
the comparison excludes it when all its paths reach the destination zones'
reference sizes; paths below those sizes can still page. This does not touch
the failed-probe arm. For deliberately mixed sizes in a
zone set `prometheusRule.pathMtuBlackHole.sizeOutlier: false`.
Excluding a zone pair requires the configured share and at least two
sources each seeing a majority of smaller paths. One affected source
can page in a two-node zone or a three-node cluster. The summary
gives the smallest size, zone reference and affected path count unless
the failure condition holds, when it gives the failed share. A reduction
turning into a black hole can stay on the same page.

**Look first.** The node's interface and CNI route MTU against the overlay
overhead (see [PathMTUBlackHole](#pathmtublackhole)), and a recent NIC,
driver or kernel change on that node.

**Quiet while.** ClusterNetworkDown or ZonePartition holds. Either
node condition suppresses PathMTUBlackHole on its outbound paths.

**Limits.** Allow about 9m for onset at one probe per minute. A size
reduction can clear on the first full-size probe. For a hole see
[recovery](#pathmtublackhole). The render refuses a `for` under `config.checkers.pmtu.interval` +
resolution + `evaluationInterval`, at most 5m (1m45s at 15s): at a hole between zones the
first source's pairs fail up to a probe interval before the second's, and
until then they read as this node's hole. With less than 30m of history the
long-memory share counts the missing history as passed probes, as for
[PathMTUBlackHole](#pathmtublackhole).

## Agent

KconmonAgentsMissing, KconmonAgentNotReporting, KconmonAgentStarved
and KconmonExternalAgentDown keep per-node pages through rule evaluation
gaps up to 5m. If the series disappears, the last record can delay
resolution by 6m30s at 15s or 8m at 60s. Fleet timers are separate.


### KconmonAgentUnresponsive

`warning` · scope `agent` · per `node` · `for` 3m · `prometheusRule.kconmonAgentUnresponsive`

**Meaning.** Peers reach the node by ping, but at least `threshold` (50%) of
its checkers, at least min(`minPeers` 3, N-1) and never fewer than two, fail
their TCP probes to its agent. The agent does not answer in time, or a filter
on the node drops TCP to its port. The value is the share of checkers.

**Look first.** The agent pod's CPU and readiness (`kubectl top pod`,
throttling), then the node's firewall for the agent port.

The rule and its restart check use the latest TCP-only verdict from
each checker over 5m30s at 15s or 7m at 60s. Fresh zeros clear stale
failures. A five-minute scrape gap can preserve a pending or firing page.
This alert goes quiet once the cluster-wide TCP policy record has held for
the shorter of the two alerts' `for` durations, reduced by
max(0, resolution − evaluationInterval), with a minimum of two evaluations.
With the default interval and holds, that is 2m at 15s or 30s resolution
and 1m30s at 60s. The adjustment
accounts for the policy record lagging behind the pair verdicts this alert
reads directly. A policy that reaches the whole cluster a minute after the
first agents fail pages once as TCPProbesFailingClusterWide. With pings
intact and both TCP directions failing, check this alert before treating the
event as outbound network loss.

**Quiet while.** The agent's pod is pending, crashlooping or gone, its agent
lost, absent or departed, within 4m (7m at 60s), unless the alert had
already held for `for` before (KconmonAgentsMissing owns those; a liveness
kill of an overloaded agent that paged is no recovery); KconmonAgentsMissing
holds the node (an overload whose kills turn into a crashloop hands over);
its node starves on CPU (KconmonAgentStarved); the node is NodeLost or
NodeNetworkDown; a
cluster or zone alert holds; the cluster-wide TCP policy has held for the
duration above (TCPProbesFailingClusterWide). Destinations covered by the
[cluster TCP alert](#tcpprobesfailingclusterwide) stay quiet during a gradual policy lift.

**Limits.**

- Not rendered with the ICMP checker off: without pings it cannot tell the
  agent from the network.
- `for` may not be below 1.5 × `config.controllerAgentTtl` + 30s (1m15s by
  default): a hung agent reads as unresponsive until the controller calls it
  lost and as KconmonAgentsMissing after, two pages for one hang.

### KconmonAgentsMissing

`warning` · scope `agent` · per `node`, or one series · `for` 1m · `prometheusRule.kconmonAgentsMissing`

**Meaning.** A Ready node has no working agent. Either its agent pod is
pending, crashlooping, not ready with the agent unregistered, or absent for
more than half of `podWindow` (15m), counting only Ready evaluations
with the node Ready now, or its agent
has been lost for `lostFor` (10m) while the node stays Ready and reachable.
From `clusterShare` (50%) of the nodes that should run an agent, two at
least, the alert is one series for the cluster with the nodes listed; it
stays one series until the last node recovers.

**Look first.** The agent DaemonSet: pods that cannot schedule (taints,
resources), image pulls, crashloops (`kubectl logs --previous`), gRPC from
the agents to the controller.

**Quiet while.** The node is NotReady, NodeLost or NodeNetworkDown (its hold
over a cut that settled at half of the pairs included); a
cluster or zone alert holds; the node is cordoned without an agent
(maintenance). A rollout passes through absent and pending for less than the
window.

**Limits.**

- Recovery clears the alert but keeps earlier observations in the rolling
  window. After 30 minutes Pending and six healthy minutes on a Ready node,
  about nine of the last 15 minutes still count as bad. A new interruption
  can page again within a few minutes, even if the pod has recovered by
  the time the alert fires. Check the pod events and registration history
  for the whole window. With one scrape per minute, a 30-second interruption
  and a one-minute interruption can look identical.
- The controller can miss short back-offs. On a Ready node, a process
  change within 6m on the same target can count toward a confirmed loop
  when the pod is unready and registration was lost within 6m. Five
  replacements in the pod window plus three observations of lost and
  unready also confirm a loop. A current bad pod or a sampled back-off
  within 6m is still required. Without agent samples only controller
  evidence remains. CPU starvation alone can page KconmonAgentStarved
  without an agent failure.
- A crashloop is one page and resolves about 6 minutes after the last
  restart: the kubelet's back-off caps at 5m, so only then is the loop known
  to be over. It counts so once its CrashLoopBackOff has been seen for
  max(1m, 3 x resolution) within `podWindow`, and for 6 minutes after that
  last held, so its first short back-offs leaving the window do not split
  the page; a single restart's short back-off is out of service only while
  it lasts, so two restarts minutes apart page nothing.
- A brief excursion across half the fleet does not replace the sustained
  per-node pages. One fleet series takes over only once the extra agent
  qualifies. A later isolated relapse after recovery pages under its own
  node. At 60s resolution a fleet page for missing pods clears about three
  minutes after the pods return. A confirmed crashloop can page even when
  the pod runs four minutes between restarts.
- The windows are in the expression and `for` only smooths after them. A
  `for` above half the shorter of `podWindow` and `lostFor` fails the render:
  in 2.5.2 `for: 10m` was the whole wait, and `--reuse-values` would add it
  on top. Set `for: 1m` and size the windows instead.
- NotReady time adds nothing and does not reset the window. A pod
  stuck after reboot can page 8-10m after return. The last Ready
  and pod facts bridge scrape gaps up to 5m.
- Nodes the agent is kept off on purpose (`agent.nodeSelector`, narrowed
  `agent.tolerations`) are not expected and do not count.
- The console's `agent-missing` template pages this alert's per-node
  condition, `kconmon:agent_missing:bool`, one series per node and with the
  operator's `for`. Without this rule the template computes the same
  condition, crashloop hold and the quiet under the cluster and zone alerts
  included, from the controller's gauges at the default windows.

### KconmonAgentStarved

`warning` · scope `agent` · per `node`, or one series · configured hold 10m (final `for` 1m) · `prometheusRule.kconmonAgentStarved`

**Meaning.** The agent on the node starves on CPU: within every fast window
(1m at 15s, 4m at 60s, at most max(4m, resolution + 30s)) one of its gauges
is above its threshold: Go scheduling latency p99 above `schedLatencyP99`
(100ms), cgroup throttling above `throttledRatio` (50%), CPU pressure above
`pressureRatio` (50%). Its own probes are left out of every network verdict
meanwhile, so a busy node does not read as a broken network; this alert is
the page for that blind spot. From `clusterShare` (50%) of the agents that
report their gauges, two at least, the alert is one series for the cluster
with the nodes listed.

The chart splits the configured `kconmonAgentStarved.for` between the
agent record and the alert. The record waits the configured duration
minus 1m (9m by default). Once this
wait is complete, a fresh high reading can count on the current evaluation.
A healthy reading at that point keeps a recovered agent out of the count
even if an earlier peak remains in the fast window. At one-minute
resolution, two healthy scrapes before the current fast window separate
short bursts. A missing scrape alone does not establish recovery.

The alert waits the final minute. In a continuous CPU squeeze with the
default thresholds and 30s evaluations, Prometheus first fired at 10m30s
at both 15s and 60s resolution. In the same tests vmalert first fired at
11m and 11m30s respectively. Scrape and evaluation timing can shift these
times.

Switching between a node and a cluster series takes the final minute
again. Once the share has held a minute, a single cluster page covers
agents recovering one by one while any counted agent still starves.
The limit from the last time the share held is twice the configured
duration plus the fast window minus 1m (20m at 15s, 23m at 60s).
An agent still starving beyond that limit can page on its own.

**Look first.** `kubectl top pod` for the agent, its CPU limit and requests
(`agent.resources`), the node's load and its noisy neighbours; set
`agent.priorityClassName` if the node is overcommitted.

**Quiet while.** The node is NodeLost or NodeNetworkDown; ClusterNetworkDown
or ZonePartition holds.

**Limits.**

- A starvation under a minute never pages: the render refuses a `for` under
  1m30s + the window (2m30s at 15s).
- Resolves a window after the last starving sample (up to 4m at 60s). The page
  holds while the agent is starved and not scraped: a CPU quota of a few
  milliseconds a period leaves the agent answering `/metrics` in runs (up for
  seconds, down for up to 7m). A source with no scheduling-latency sample in the
  last starved window (4m at 60s) keeps its starved reading for the last
  max(`for`, gap bridge), 10m by default; one sample in the window and the window
  rules again, so the page ends about one window after the quota lifts, as before.
  Without this a page of a 20m quota ended after 30s at 60s in vmalert.
- The per-node record behind the page is `kconmon:agent_starved:bool` (starving
  for the alert's lag, then held), built on `kconmon:agent_starving:bool`.
  NodeNetworkDegraded uses the held record and also checks sustained
  starvation across the scrape-gap bridge. TCPChecksFailing can use
  `kconmon:agent_starving:bool` from the first starving reading.

### KconmonAgentNotReporting

`warning` · scope `agent` · per `node`, or one series · `for` 1m · `prometheusRule.kconmonAgentNotReporting`

**Meaning.** The controller holds the agent registered, so it runs and
probes, but Prometheus has not scraped it once in `notScrapedFor` (10m,
never under 5m + 2 × resolution). External agents count too. From
`clusterShare` (50%) of the registered agents, one series for the cluster.

**Look first.** The agent's scrape target in Prometheus, its ServiceMonitor or
service discovery, and NetworkPolicy towards the metrics port.

**Quiet while.** The node had a fast episode within the window (a flapping
node's held-back outage); the node is NodeLost or NodeNetworkDown (its hold
over a cut that settled at half of the pairs included); a cluster
or zone alert holds. A target that left service discovery counts as not
scraped.

When PairNetworkDown is enabled, an otherwise unexplained cut suppresses both ends
once it lasts PairNetworkDown's `for` (at least two evaluations).
Shorter blips do nothing. Suppression lasts `notScrapedFor` after
the cut, so an independent scrape fault can page late.

**Limits.** With no controller data nothing is registered and this alert is
silent; KconmonControllerDown and KconmonControllerNotScraped own that.

## Pair

Each built-in pair alert has one series per unordered pair. A fault in both
directions counts once per affected node on Overview and Node Detail.
`source_node` sorts first in byte order and the zone labels follow the
nodes. Use the summary to choose which end to check first.

- `b → a` means only probes from b to a had the relevant verdict in the
  slow window (2m at 15s resolution, 8m at 60s). `a → b` is the reverse.
- `a ↔ b` means both directions had that verdict or neither did while
  the page held. After one side recovers the arrow can take a slow window
  to change. Check the probe counters before assuming a two-way fault.
  The arrow uses verdicts before per-direction suppression.

The following suppression rules cover PairNetworkDown, TCPChecksFailing
and UDPLossHigh. They are quiet while
either end explains the pair: the end is in the NodeLost or NodeNetworkDown
condition (pending included) or had a fast episode within the hold (so a
flapping node's episode that NodeNetworkDown holds back pages nothing per
pair either), its agent is lost or departed, it is cordoned while NotReady or
newly joined (a cordoned live node's pairs page). ClusterNetworkDown also
suppresses these alerts. ZonePartition suppresses them on paths across
the split. PairNetworkDown and UDPLossHigh
are also quiet for the pairs of a node whose loss is the node's: in
NodeNetworkDegraded's record, or, before its 15m median forms, more than half
of the node's pairs in one direction losing over half of UDPLossHigh's
`threshold` in the fast window (while NodeNetworkDegraded renders). An agent pod replaced or
restarted mid-fault does not end a pair alert; a node departed for 2m does.
PairNetworkDown is also quiet for the down pairs of a node NodeNetworkDown
holds through its band (above `holdThreshold`, see NodeNetworkDown).
TCP-only or UDP loss on another pair can still page, subject to the
suppression rules above. For example, three down paths out of six plus
UDP loss on a fourth can cross the majority threshold. The fourth path
then has no separate UDP alert. Check all paths in the Matrix.

When a node alert or episode ends with a pair still down (a cut
that drops under `holdThreshold`, a node that came back from a hang with a
pair cut, a flapping node's majority cut that ends before `forWhenFlapping`),
PairNetworkDown pages its `for` after the end on the fast verdict, about 4m
at 15s; its slow hold, and TCPChecksFailing and UDPLossHigh, stay quiet for
4m more at 15s (8m at 60s), so a pair that recovered with its node does not
page on the slow verdict's tail. A lost agent keeps the pair quiet for
`factWindow` (4m at 15s, 7m at 60s) after it registers again.
The render refuses a pair alert `for` under 60s + three evaluations (2m30s by
default), so a break under 60s never pages.

### PairNetworkDown

`warning` · scope `pair` · per `source_node`, `destination_node` · `for` 3m · `prometheusRule.pairNetworkDown`

**Meaning.** In one or both directions, TCP probes time out (or are
refused or unreachable) and pings are lost, for 3m, and neither node, its
group nor the cluster explains it. Once it has fired it holds on the slow
pair verdict (`kconmon:pair_down_slow:bool`). The summary uses the fast
`kconmon:pair_down:bool` verdict, for example `b → a: network down, TCP and pings fail`.

When a node joins during a cut, its pairs start their timer after the
new-node suppression ends. The slow verdict cannot use time spent under
that suppression to open a first page once the fast verdict has cleared.
Pairs between existing nodes keep their own timers. This protection relies
on the controller reporting that the node is new. With a gap in membership
history, an earlier fast verdict can still contribute to the slow hold.

**Look first.** The path between those two nodes only: routes, security
groups, the host firewall, a NetworkPolicy that names one of them, an
overlay tunnel between the two hosts. The console Investigate page and its
MTR show where the path stops; compare the reverse direction.

**Limits.**

- If scrapes stop or Prometheus goes down, the fast condition keeps the
  last verdict for `gapBridge` (5m plus two resolution intervals) only
  after about 2m of positive evidence within the default timer window,
  with at least two evaluations. One minute of loss followed by missing
  samples cannot finish the timer on its own. A 5m
  gap can then pass without a second page. The first fresh verdict
  replaces that fallback. The arrow uses only the slow window of fast
  verdicts, so it can show `a ↔ b` once those samples expire.
  A process restart also needs [timer restoration](../scenarios/set-up-alerting.md#preserve-alert-timers-across-restarts).
- Fires about 4m after the start at 15s, 5-7m at 60s.
- Resolves within 2m at 15s and 3-7m at 60s: the slow verdict holds it.

### TCPChecksFailing

`warning` · scope `pair` · per `source_node`, `destination_node` · `for` 3m · `prometheusRule.tcpChecksFailing`

**Meaning.** TCP probes fail in one or both directions while
the pings answer (`kconmon:pair_tcp_only_down:bool`), for 3m: a filter on the
probe port, or the destination agent refusing this one source. For
`b → a: TCP probes fail, pings answer`, check the listener on a first.
The bar is
`prometheusRule.verdicts.tcpOnlyShare`; the 2.5.2 `threshold` is gone, and a
value other than its old default 0.05 fails the render with the key to set.

**Look first.** NetworkPolicies and host firewalls on the destination's agent
port, then the source's egress rules. The `reason` label of
`kconmon_ng_tcp_failures_total` (`refused`, `timeout`, `reset`) tells a
rejecting filter from a dropping one.

**Quiet while.** The destination agent is down (pod pending or crashlooping,
agent not registered) or KconmonAgentUnresponsive's verdict holds on it
(half its checkers and three at least); the destination's agent is starved
(`kconmon:agent_starving:bool`, from the first starved reading and without the
alert's `for`, held 4m, 8m at 60s): a starved agent cannot accept or answer a
probe in time, so its peers fail on it one at a time, under
KconmonAgentUnresponsive's quorum, and this alert would page them before
KconmonAgentStarved's `for` ran out. The term renders only while
KconmonAgentStarved is on. PairNetworkDown and UDPLossHigh toward a starved
destination are not changed. TCPProbesFailingClusterWide holds,
including pending. A destination covered by its tail stays quiet for
4m (8m at 60s) after leaving, delaying a new pair timer. A source in the TCP degradation record or with
over half its outbound pairs TCP-only down during the explanation
window also suppresses individual pair pages. The end and group
exclusions above still apply.

**Limits.**

- Once the verdict has been up a fifth of the last 10m, it holds while more
  than half of `tcpOnlyShare` of the pair's TCP probes fail over max(2m, fast)
  (2m at 15s, 4m at 60s) with pings answering: a pair hovering at the
  bar pages once, and resolves about a minute after the failures stop at 15s.
  At 60s a one-way block clears 2-4m after the fix.
  A share just under the bar (40-50% of probes) can raise the verdict often
  enough to page once, late. It may also stay silent. Compare failed TCP
  probes with completed TCP probes. Packet loss can be higher because
  retransmissions can save a connection. Its `for` floor is 3m at 15s and
  30s resolution.
- An agent restart's refused window is far under the 3m `for`. Not rendered
  with the ICMP checker off.

### UDPLossHigh

`warning` · scope `pair` · per `source_node`, `destination_node` · `for` 3m · `prometheusRule.udpLossHigh`

**Meaning.** More than `threshold` (50%) of UDP echoes lost over the fast
window in one or both directions, from the packet counters, for 3m, while
the pair is not down and TCP works. Once the loss averaged over `for` has
been above `threshold`, it holds while the loss stays above `holdThreshold`
(40%, at most `threshold`). The arrow marks directions where
`kconmon:pair_udp_loss:ratio_fast` exceeded `holdThreshold`. The value
is the larger loss among firing directions, as in `a ↔ b: UDP loss 70%`.

**Look first.** UDP-specific treatment on the path: rate limits, conntrack,
a UDP filter, a lossy link that TCP's retransmits hide. Compare ICMP loss on
the same pair, and whether the source loses to every peer (the source node)
or to this one (the link or the destination).

**Quiet while.** The pair was down or failed TCP alone within the last 4m
(8m at 60s); the node, agent and group explanations of TCPChecksFailing; an
end in NodeNetworkDegraded or with most of its pairs lossy (above).

**Limits.** Moderate loss (10-40%) is NodeNetworkDegraded's, not this
alert's. A pair whose every send fails has no loss ratio: it is a failed
probe, seen by the other pair verdicts. A 2.5.2 `threshold` kept by
`--reuse-values` keeps its meaning, with `holdThreshold` at 0.8 of it.

### PathMTUBlackHole

`warning` · scope `pair` · per `source_node`, `destination_node` · `for` 5m · `prometheusRule.pathMtuBlackHole`

**Meaning.** One or both directions lose full-size probes, with no ICMP
"fragmentation needed" coming back: more than `threshold` (50%) of path MTU
probes failed over 10m, or more than `sustainedThreshold` (10%) over 30m
with at least two failures and one in the last 10m. The second arm is a
black hole on one of several ECMP next hops, which fails only the probes
hashed onto it. Pings and TCP handshakes still pass, so the other pair
alerts stay quiet while large transfers and big UDP datagrams (large DNS
responses, QUIC) stall. The value is the failed share of the probes (2.5.2
printed the path MTU in bytes). The summary uses positive
`kconmon:pair_pmtu_blackhole:ratio` samples. For `b → a: path MTU black hole, 100% of probes`,
start with b as the probing node.

**Look first.**

- Compare the MTU the source pod uses with what the path carries. On the
  source node: the MTU of the CNI's devices (`ip link` on the host:
  `cilium_*`, `vxlan.calico`, `flannel.1`, the pod's `lxc*`/`cali*` veth)
  against the physical or private NIC minus the encapsulation overhead
  (VXLAN and Geneve take 50 bytes, WireGuard 60 to 80).
- A single source node failing to all its peers is NodePathMTUBlackHole:
  usually that node's CNI picked a different MTU, for example because the
  interface it was told to use (`devices` in Cilium) has a different name
  there.
- Check whether ICMP type 3 code 4 is filtered on the path: with it allowed,
  the kernel learns the path MTU instead of losing the packets.

**Quiet while.** Its source is in NodePathMTUBlackHole, its zone pair in
ZonePathMTUBlackHole now or within 10m, or ClusterNetworkDown or
ZonePartition holds.

**Limits.**

- Allow about 9m to page. After a full hole lasting 10m, allow 3-5m
  after repair at 15s resolution or 3-7m at 60s. The clear needs at
  least three probes without failure in 3m45s or 4m30s respectively,
  and a peak failed ratio of at least 95% within 10m, or within 30m
  if the last 10m have fewer than three failures. A single stray
  failure after repair does not page again. Zone-only uses the same
  check on zone counters.
- A younger hole may take 10m to drain. Partial ECMP loss normally
  stays open through clean runs. Ten consecutive failures followed
  by three passes can mimic repair and cause a second page.
- NodeLost and NodeNetworkDown can fire alongside a hole. Unreachable
  probes add no result. After about 28m without results the two failures
  age out of the 30m window. The node pair keeps its ordering evidence
  for 30m. A source seen within 30m clears when the controller has shown
  neither registered nor lost for 5m30s or 7m. A long planned reboot
  can therefore end the page. A silent or degraded controller supplies
  no removal evidence.
  A source departure already reported stays in effect through later
  controller silence for the 30m lifetime of the retained results; silence
  alone never establishes a departure, and a registered or lost source, a hung
  one included, keeps its verdict.
  A pair whose destination Node was deleted leaves the verdict gapBridge after
  the Node is gone (5m30s at 15s, 7m at 60s); a destination that only reboots
  keeps its Node and its pairs keep the verdict through a 20m reboot. A
  returning hole can page again in 6-8m.
- With less than 30m of history the long-memory share counts the missing
  history as passed probes: a pair younger than 30m divides by the probes of a
  full window, so two failures after 6m of history do not page 1m to 2m early.
  A pair that existed 30m ago, a hung source included, is read as it is, so
  the 28-minute hold of a hung node does not move. The same holds in
  `zone-only` mode: the zone pair's probes are floored at the last 10m's probe
  rate over 30m, and ZonePathMTUBlackHole pages 8m to 10m after a hole on 6m of
  history instead of at 6m. A rollout that adds nodes inside the 30m can raise
  the floor above the window's count for a while and the page then comes a
  minute or two later, never earlier.
- A starved agent counts no path MTU result, so starvation neither builds nor
  breaks the verdict.

### ZonePathMTUBlackHole

`warning` · scope `zones` · per `source_zone`, `destination_zone` · `for` 5m · `prometheusRule.pathMtuBlackHole`

**Meaning.** At least `zoneShare` (half) of a zone pair's probed paths lose
full-size probes, from two sources or more towards two destinations or more:
one node's hole is never a zone's. With `agent.metrics.detail=zone-only`,
where no per-pair series exist, it reads the zone family's failure ratio
with the PathMTUBlackHole arms instead.

**Look first.** The MTU of the links and tunnels between the zones. The
console Matrix and Investigate pages show which node pairs fail; then follow
PathMTUBlackHole.

**Quiet while.** ClusterNetworkDown or ZonePartition holds. It silences
PathMTUBlackHole and NodePathMTUBlackHole for the paths inside it.

**Limits.** One series covers both directions. `source_zone` sorts first
in byte order. The `investigateUrl` scope keeps that order (`z1->z2`)
even for `z2 → z1: path MTU black hole, 100%`. The arrow uses the presence
of `kconmon:pmtu_zone_blackhole:ratio` in each direction. With `zone-only`
that record is absent, so the summary reads the directional zone counters
instead and a one-way hole shows its direction. The zone order stays the
same through a scrape gap while the path MTU evidence still qualifies, and
is kept for up to 30m. That does not hold the alert open after recovery.
Timing as PathMTUBlackHole, the young-history rule included.

## Target

### TCPProbesFailingClusterWide

`warning` · scope `target` · one series · `for` 2m · `prometheusRule.tcpProbesFailingClusterWide`

**Meaning.** At least half of all probed pairs fail TCP while the pings
answer, from two sources and towards two destinations at least, for 2m: a
policy on the probe port over the whole cluster (a new default-deny, a
changed port, a CNI policy engine fault). Pairs towards a down agent are left
out, so a crashlooping half of the fleet is KconmonAgentsMissing's, not
this.

**Look first.** NetworkPolicies and cluster-wide firewall changes of the last
hour, the `networkPolicy.*` values of the release, the CNI's policy
enforcement mode.

**It silences.** KconmonAgentUnresponsive, TCPChecksFailing and UDPLossHigh,
its pending included.

**Limits.**

- After firing it holds at 40% for up to two fast windows plus one
  evaluation after the 50% condition. It also follows each covered
  destination still failing to at least half its checkers (or the lower
  agent threshold). A gradual policy lift can stay one page until the
  last destination recovers. `nodes` lists destinations and the summary
  names up to five.
- Scrape and evaluation gaps bridge 5m30s at 15s or 7m at 60s.
  While the fleet latch is active, a restart can carry a destination last
  measured failing below the cluster firing threshold. Once the latch
  expires, a new carry requires a measurement below the cluster hold
  threshold. During a rollout the carry ends when the failed share drops below
  the destination threshold and two distinct checkers report fresh successes.
  A prolonged crashloop drops it 9m30s or 14m after last measured
  failure. A simultaneous fix may take another 4m or 7m to show.
  A remaining block can page KconmonAgentUnresponsive on return.
- Not rendered with the ICMP checker off.

The DNS and external alerts hold their verdict in the expression: a node or
source counts when its failure share passed the threshold at half the
evaluations of the hold and half the threshold at all of them. The hold is
`for`, never under fast window + 60s + resolution (2m15s at 15s, 6m at 60s),
so a 60s outage never pages. The rule's own `for` is one evaluation.
For DNS, a flat failure counter across two or more samples in the fast
window breaks the streak. One sample after a scrape gap is inconclusive. While
the cluster form is on, a node's hold is the cluster hold + a resolution + an
evaluation (3m at 15s, 7m30s at 60s by default).

For DNS and external checks, a running failure survives a scrape or
evaluation gap up to 5m30s (7m at 60s) without new observations.
A missing sample supplies no failure share. A sampled external counter
with no probes contributes zero. ClusterNetworkDown and ZonePartition
suppress these alerts while firing. Their pending conditions suppress
new pages but a short spike need not interrupt an established page.
Node alerts also wait through the cluster condition and its recovery
hold extended by one fast window and one evaluation, so trailing evidence
alone does not start a node page.

### DNSFailingClusterWide

`warning` · scope `target` · per `host`, `resolver` · hold 2m15s · `prometheusRule.dnsFailingClusterWide`

**Meaning.** At least half of the nodes with a registered agent, two at
least, fail to resolve one name through one resolver for the hold (2m15s at
15s, 6m at 60s). Nodes in NodeLost or NodeNetworkDown are left out of the
count. The cluster counts its own hold or the DNS failure record.
The summary gives the count and up to five names. `nodes` lists all
in sorted order. The recovery hold follows nodes still failing the
dense check. A persistent low-rate failure can then page locally.

**Look first.** The DNS pods and their Service endpoints, then the nodes
hosting them: a hung node with a DNS replica shows as NodeLost beside this
alert.

**Quiet while.** ClusterNetworkDown or ZonePartition holds: the pod network
explains it. It silences DNSChecksFailing for the same name and resolver.

**Limits.**

- Once it has held, it keeps going while any node still fails, for up to a
  node's hold + the fast window + an evaluation after the share last held
  (4m30s at 15s, 12m at 60s); a node still failing after that pages
  DNSChecksFailing.
- Resolves within about a fast window of recovery (1m30s at 15s, 4-5m at
  60s).
- While the controller exports nothing, the count falls back to the nodes
  reporting DNS, so a controller outage does not turn one DNS outage into a
  page per node.

### DNSChecksFailing

`warning` · scope `target` · per `node`, `host`, `resolver` · hold 3m · `prometheusRule.dnsChecksFailing`

**Meaning.** One node failed more than `threshold` (5%) of its lookups of a
name through a resolver over the fast window, at half the evaluations of the
hold and more than 2.5% at all of them, and the cluster-wide form does not
explain it. The labels are `node`, `host` and `resolver`; 2.5.2's
`source_node` and `source_zone` are gone.

The rule also detects intermittent failures outside outage bursts and
adjacent intervals. They must exceed 5% of all lookups over 10m (15m
at 60s), with history that far back, failures in at least five scrape
intervals and one in the last two. A mixed interval with successes and
failures in the last 5m, away from fully failed intervals, keeps the
page while 5m failures exceed 2.5%.
During a gap the displayed share can be zero. A clean final interval
can prevent carrying a recovering failure.

**Look first.** Start with pending or firing NodeNetworkDegraded on
this node. A lossy uplink can drop DNS too. Then check the node's
`resolv.conf`, NodeLocal DNSCache on that node if you run it, and its egress
to the DNS Service (NetworkPolicy, iptables, conntrack). Against an explicit
resolver a relative name fails; use a fully qualified name in
`checkers.dns.hosts`.

**Quiet while.** DNSFailingClusterWide's own condition holds for the same
name and resolver (only while that alert is enabled); the node was NodeLost
or NodeNetworkDown within 4m (7m at 60s); a cluster or zone alert holds; the
node has just joined; its agent starves.

**Limits.**

- The hold is 3m at 15s and 7m30s at 60s by default (6m with
  DNSFailingClusterWide disabled).
- The failing state (2) of `kconmon:dns_failing:state` counts for this alert
  only while a lookup of that node, host and resolver arrived within the gap
  bridge (5m30s at 15s, 7m at 60s), the bound the record's own carry uses. A
  node whose agent stops after its lookups failed (a crashloop, no
  registration) stops paging once the record ends, and KconmonAgentsMissing
  takes the node as before. A single agent restart of a few seconds no longer
  splits a running DNS page in two. At 60s the DNS health history uses the
  same sampling step as preliminary loss attribution. A ten-second restart
  at 4m during ten minutes of resolver failure leaves a single page from
  9m through 13m in Prometheus or 14m in vmalert. DNSFailingClusterWide keeps
  the plain read of the record.
- At one lookup per second a complete outage typically pages in 3-5m
  at 15s, clearing within 2m (allow 5m to clear at 60s). Intermittent
  failures can take up to 6m30s or 7m30s respectively to clear.
  At 6% loss the same test starts a page after 4m at 15s and
  26m30s-27m at 60s. Between half and 1.2 times the threshold a steady loss may
  stay silent. The steady-loss tests expect silence below a quarter of
  the threshold and a page from twice the threshold. A low-rate tail starting before recovery can keep one
  page open. A later tail can start a second.
- With the cluster alert enabled, intermittent evidence alone waits
  when at least `nodesShare` of resolving nodes, minimum two, exceed
  half the threshold over 5m. A dense failure still uses its own timer.

**Loss on the source.** DNSChecksFailing and ExternalChecksFailing defer
to a positive UDP degradation record within 6m (7m at 60s). When
NodeNetworkDegraded is enabled, both also check inbound and outbound loss
separately: whether over half of the node's pairs in either direction
exceeded the loss floor throughout max(2m, fast), the record
`kconmon:node_fast_loss:ratio` (one series per direction, with `source_node`
or `destination_node` kept). Either direction can explain a failure that starts
together with it, before the node median rises, and a later short burst does
not interrupt a target page already established. A confirmed
NodeNetworkDegraded verdict still takes precedence whatever the order.
Ordering comes from metric history: the first qualifying loss must precede or
coincide with the last healthy target reading plus the hold allowance and one
evaluation. The DNS state already includes its hold; the external history
uses the release threshold and adds the external hold. With no healthy target
reading inside that bound there is no provisional suppression. They remember
that evidence for 15m plus the node timer, two fast
windows and one evaluation (19m30s or 24m30s). A single burst can
delay an unrelated failure that long. After that much continuous DNS
failure, or the external hold extended by that duration, fast loss alone
cannot suppress it. A new DNS series with only failing samples may
qualify sooner because the minimum sees only available history.

### ExternalTargetDown

`warning` · scope `target` · per `target` · hold 2m15s · `prometheusRule.externalTargetDown`

**Meaning.** At least `sourcesShare` (half) of the sources probing one
external target, `minSources` (2) at least, fail it for the hold: the target
or the path the cluster shares to it is down, not a node.

**Look first.** The target itself and its DNS name, then the cluster's
egress: NAT gateway, proxy, egress firewall, egress NetworkPolicy.

**Quiet while.** ClusterNetworkDown or ZonePartition holds. It silences
ExternalChecksFailing for the same target.

**Limits.** Only sources with series in the fast window count. The
summary gives the count and up to five names, `nodes` the full list.
A single failure separated by empty probe windows cannot sustain the hold.
The cluster latch (the count of failing sources while the share holds) is read
back from the record `kconmon:external_cluster:count`, shared with
ExternalChecksFailing, so the history comes from evaluations the rule group
made. A rule hole that coincides with the event the history is about (a
latch) leaves no history for its span; a record younger than its window, after
an upgrade, reads the part that exists.

### ExternalChecksFailing

`warning` · scope `target` · per `node`, `target` · hold 3m · `prometheusRule.externalChecksFailing`

**Meaning.** One source fails more than `threshold` (10%) of its probes to
an external target the others reach. The labels are `node` and `target`;
2.5.2's `source_node`, `source_zone`, `target_kind` and `check_type` are
gone.

The fast window needs two samples of at least one result counter for
the same probe. A window with no new probes cannot confirm recovery
of a firing alert. The rule retains the last verdict for up to 5m plus
two scrape intervals. If the verdict expires, check probe traffic
before concluding that connectivity recovered.

If scrapes stop before the failure meets the hold time, the target can
recover during the gap without a page. For example, with 1m scrapes and
a gap from minute 5 to minute 10, a failure that ends at minute 10 can
go unreported. If probes still fail after collection resumes, the new
measurements can trigger the alert.

During a rollout, the old and new pods can each report failures without
either counter advancing within the window. If the pods appear in separate
halves of the window, that interval does not clear an existing failure.
It still counts against the majority needed to fire. This check needs the
`pod` label. Complementary scrape gaps on two concurrent pods can look
like a rollout.

**Look first.** That node's egress: its NAT, routes and firewall. A probe the
allowlist refused never reaches this counter; if the target looks untested
rather than failing, read `external_denied_total` for its reason (`cidr`,
`resolve` or `disabled`) before suspecting the network.

**Quiet while.** ExternalTargetDown holds for the target. The same
[source loss exclusions](#dnschecksfailing) apply. The cluster latch and the
last healthy evaluation of the target (`kconmon:external_healthy:time`, the
evaluation time while the target's share was at most half the threshold) come
from records, with the newest
evaluation read inline; the differences from the old subquery reads are the
ones under ExternalTargetDown.

## Self

### KconmonControllerDown

`warning` · scope `self` · one series · `for` 5m · `prometheusRule.kconmonControllerDown`

**Meaning.** No controller has reported itself leader for 1m (2m30s at 60s)
plus `for`, so 6m at 15s and 7m30s at 60s, and no controller target still
in service discovery failed a scrape: a crashed or deleted pod leaves no
target, also when it failed a scrape on its way out. It reads the release's
own series, by the `namespace` label the chart's ServiceMonitor puts on
every target (a series without the label counts too), so a second release
in the same Prometheus neither masks nor doubles it. Agents keep probing the last peer list; the
alerts that need controller facts fall back or go quiet: NodeLost decides
from the network, KconmonAgentsMissing, KconmonAgentNotReporting and
KconmonExternalAgentDown are silent.

**Look first.** `kubectl -n <ns> get pods,lease` for the controller, then the
logs of both replicas (election errors, RBAC on leases).

**Limits.**

- A failover (the 17s lease) or a rollout never pages, nor does a Prometheus
  restart or a scrape gap up to 5 minutes: the render refuses a `for` under
  5m.
- With `controller.leaderElection=false` the single replica reports itself
  leader.
- A crashlooping or flapping controller whose endpoint stays listed reads
  KconmonControllerNotScraped instead.
- 2.5.2 shipped it `critical`; a `--reuse-values` upgrade keeps that.

### KconmonControllerNotScraped

`warning` · scope `self` · one series · `for` 5m · `prometheusRule.kconmonControllerNotScraped`

**Meaning.** No leader in sight and at least one controller target still in
service discovery failed a scrape within the longer `for` + factBridge (6m
at 15s): Prometheus has no controller data, so the alerts that read it are
blind. No data is never "all fine".

**Look first.** The Prometheus target page for the controller job, then the
NetworkPolicy (`networkPolicy.prometheusNamespace`), the ServiceMonitor
selector and the pods' readiness.

**Limits.**

- The same 5m floor as KconmonControllerDown. A failing standby alone is
  silent: the leader reports.
- A crashloop that answers a scrape now and then stays one steady page here.

### KconmonRecordsMissing

`critical` · scope `self` · one series · `for` 1m (two evaluations if omitted on reuse) · `prometheusRule.kconmonRecordsMissing`

**Meaning.** At every evaluation for 6m at 15s or 7m30s at 60s, at
least two agents scraped successfully without CPU starvation over the
fast window, yet a recording group has no sample. At least one
`kconmon_ng_probe_intended` series needs two samples in that window.
Keep this gauge in scrape filters. New agents without a peer plan
cannot establish that records are missing. Zone-only omits this alert.
Check `records`.

- `kconmon-verdicts` needs `kconmon:pair_down:bool`.
- With ClusterNetworkDown enabled, `kconmon-records` needs either
  `kconmon:cluster_down:bool` or `kconmon:node_down:bool` where present.

Treat network paging as impaired. A fleet starved of CPU can lose its
pair records too. Check KconmonAgentStarved in that case.

**Look first.** The rule engine's own view of both groups:
failing rules (query or sample limits) in Prometheus' rule page or vmalert's
`/api/v1/rules`. On vmalert, check `-remoteWrite.url`: without it the records
are never written back and vmalert refuses the rule file of 3.0.

**Limits.**

- Quiet while fewer than two agents are scraped at any evaluation of the
  window (a scrape outage, a fresh install, Prometheus down) and through a
  rule hole of up to 5 minutes.
- Renders only where pair verdicts render: not with
  `agent.metrics.detail=zone-only`, not with the TCP and ICMP checkers both off.
- A single record failing while its group's witnesses are written, and the
  kconmon-slow group, are not covered.
- If all rule evaluation stops, this alert stops too. Route the rule
  engine's Watchdog to an independent monitor. Agents without peers
  or working probes can also leave the pair record empty.

### KconmonControllerDegraded

`warning` · scope `self` · one series · `for` 5m · `prometheusRule.kconmonControllerDegraded`

**Meaning.** The leader runs degraded (`kconmon_ng_controller_degraded`,
the reasons in the summary): it lacks RBAC on pods or the state ConfigMap
(`forbidden`), an informer did not sync (`unsynced`), or the state ConfigMap
cannot be read or written (`store`). It also fires on an informer at 0 for
1m or on state store errors within max(2m, 2 × resolution + 1m) without the
flag. In degraded mode the peer lists come from registrations, plus every
node the leader planned with whose registration ran out without a
`Deregister`: it stays listed, flagged lost, until its agent registers again
or deregisters, its Node object is deleted, or presence decides from the
Kubernetes objects again (a node still silent then stays listed through the
new sync grace). The leader
keeps that set on its Lease (annotation `kconmon-ng.io/kept-peers`, cleared
once presence is back), so a leader that takes over goes on with it, the
node whose hang took the old leader down included. So a node that hangs
meanwhile keeps being probed, and NodeLost pages through its network branch
and holds for the whole hang. A `Deregister` is acknowledged at once and
kept on the same annotation until presence is back, then written to the
state. A graceful stop remains protected only within the departure
bound or under prior cordon. No agent presence is exported (`node_agent`,
`node_agent_pod`), the node alerts lose their controller branch, and the
network keeps being measured.

**Look first.** The controller logs; `kubectl auth can-i
--as=system:serviceaccount:<ns>:<sa> list pods`; the state ConfigMap
(`controller.stateConfigMap.name`, `<fullname>-controller-state` by
default), its size and who else edits it.

**Limits.**

- A single store error does not page. `for` may be 0s: planned controller
  events raise no flag.
- A node whose agent stops without deregistering reads as a hang while its
  Node object stays, as it does with presence (a VM terminated outright and
  not yet deleted pages NodeLost). Without RBAC on nodes the leader cannot see
  a deletion either, and such a node stays listed until the mode ends.
- With `controller.leaderElection=false` there is no Lease: the one replica
  restarting while degraded starts with only the agents that register with
  it.
- The annotation is capped at 128 KiB (the Lease is rewritten on every
  renewal). Past the cap the oldest departures are left off it first, then
  nodes that still register, and nodes kept silent last;
  `kconmon_ng_controller_kept_overflow{kind}` counts what is left off and the
  leader logs when that starts. The leader itself keeps everything; only a
  leader that takes over misses it. A pending departure goes when its Node
  object is deleted.

### KconmonExternalAgentDown

`warning` · scope `self` · per `node`, or one series · configured hold 5m (final `for` 1m) · `prometheusRule.externalAgentDown`

**Meaning.** An external agent the controller held registered has sent no
heartbeat past `config.controllerAgentTtl` and is lost, with no planned
Deregister. One series per external agent, `node` being its name; from
`clusterShare` (50%) of the external agents registered or lost, two at
least, one series for the cluster with the agents listed (the gateway
down). By default the agent counts after 4m lost and the alert waits the
final minute of the configured 5m. The cluster series holds while any
counted agent is still lost, for up to twice the configured duration plus
factBridge minus 1m (10m at 15s, 11m30s at 60s) after the share last held. On
by default since 3.0.0 (a `--reuse-values` upgrade keeps the 2.5.2 off).

**Look first.** The host: the systemd unit (`journalctl -u
kconmon-ng-agent`), then its route and certificate to the gateway. For the
cluster series, the gateway first: its Service, its pods and its
certificate.

**Limits.**

- A restart under a minute does not page (the render refuses a `for` under
  1m). Probes to a lost external agent continue for 24h.
- The last state holds indefinitely through controller outages, even
  if the agent recovers unseen. A new report replaces it. If the agent
  is no longer listed, allow a full healthy leader window (4m at 15s,
  7m at 60s) plus any remaining per-node record read.
- An agent that registers but is not scraped is KconmonAgentNotReporting,
  not this.

## Console

With `console.enabled` the chart adds four alerts that watch the console.
Each is `warning`, scope `self`, one series per release (the webhook alert
one per failing endpoint): the replicas share one database, one webhook pool
and one controller stream, so one trouble is one page (Kubernetes readiness
and crashloop alerts cover one broken replica beside healthy ones). All four
are quiet under ClusterNetworkDown and ZonePartition.

### KconmonConsoleDown

`warning` · scope `self` · one series · `for` 2m · `prometheusRule.kconmonConsoleDown`

**Meaning.** The console was scraped on fewer than half of the scrapes over
2 × (5m + 2 × resolution) (11m at 15s, 14m at 60s) and on fewer than half
over max(3m, 3 × resolution), then `for`: the UI, the API, incidents and the
console's webhooks are down or invisible most of the time. Replicas scraped
at the same time count as one scrape, so several replicas page as one does.
At the default `for` a console gone for good pages 7m45s to 8m30s after
its last scrape (10m to 11m30s at 60s), a crashlooping one once, held over
its short runs. It resolves within 2m of the console's first scrape back
(2m30s at 60s). It reads `<prefix>_console_build_info` of the
release's namespace (or without a `namespace` label), so it works under
any scrape job and another release's console masks nothing. It renders
when the chart's ServiceMonitor scrapes the console
(`serviceMonitor.enabled`); with a scrape of your own, set `enabled: true`.

**Look first.** `kubectl -n <ns> get deploy,pods -l
app.kubernetes.io/component=console` and the pod events (image pull, Pending
on resources, CrashLoopBackOff), then the console's scrape target in
Prometheus, then the console NetworkPolicy's metrics port.

**Quiet while.** Any replica is scraped on half of the scrapes; the node the
console ran on within the last day is NodeLost or NodeNetworkDown; the node
it ran on within 2 × (5m + 2 × resolution) was NotReady within 5m + 2 ×
resolution (a reboot without a drain, then the eviction and an image pull
elsewhere); ClusterNetworkDown or ZonePartition holds, and for 5m + 2 x
resolution after them.

**Limits.**

- A rollout or a Prometheus gap up to 5m is silent at any `for`.
- At 15s an absence from 6m30s pages once: one that ends before 7m30s
  pages as the console comes back and resolves within 2m. At 60s an absence
  pages from 9m.
- The node suppression reads the `node` label the chart's ServiceMonitor
  puts on `<prefix>_console_build_info` only; a hand-written scrape job
  needs the same relabel and metricRelabelings.

### KconmonConsoleIngesterDisconnected

`warning` · scope `self` · one series · `for` 5m · `prometheusRule.kconmonConsoleIngesterDisconnected`

**Meaning.** No console replica holds the controller's event stream over the
fast window while the controller has a leader: live events, incident history
and the events capability stop.

**Look first.** The console logs ("controller event stream disconnected",
"capability precheck failed"), then
`<prefix>_console_ingester_reconnects_total` by `reason` (`dial`: network or
address; `stream`: the controller hangs up; `capability`: the controller does
not offer events, for example an older controller or
`controller.events.enabled=false`), then the console's NetworkPolicy egress
to the controller's gRPC port and the controller Service.

**Quiet while.** Any replica was connected at any scrape of the fast window
and one scrape more (1m15s at 15s, 5m at 60s), so a break under a minute is
silent at any `for`;
the controller had no leader, or there was no controller data, at any
evaluation of the last 4m (7m at 60s); ingestion is off (no series).

**Limits.**

- Pages about 6m after the stream drops (9m at 60s); after a controller
  outage it waits 4m (7m) more once the leader is back.
- One replica disconnected beside a connected one does not page, and neither
  does a stream that reconnects at least once per fast window.

### KconmonConsoleStoreErrors

`warning` · scope `self` · one series · `for` 10m · `prometheusRule.kconmonConsoleStoreErrors`

**Meaning.** At least `minErrors` (10) failed console database queries over
`window` (5m), and `errorShare` of the queries the database answered (0 by
default: no share bar); once met it holds down to half of both bars. A
query its caller cancelled (`result="canceled"`, a closed browser tab, a
shutdown) is not a failure and not in the share. History, incidents, users
and audit writes fail.

**Look first.** The console logs for store errors, then
`sum by (query) (increase(<prefix>_console_store_queries_total{result="error"}[5m]))`:
one query name means a schema or migration mismatch, all of them the
database. Then the database itself (the PostgreSQL cluster's status, its
connections against `<prefix>_console_store_pool_conns`).

**Limits.**

- A short burst (a database switchover under about 5m) is silent at the
  default `for`.
- A lasting failure pages at any share of the traffic: one query failing
  2.5 times a minute beside 300 healthy queries a minute (0.8%) pages about
  14m after it starts (4m to `minErrors`, then `for`). A full outage pages after about
  11m; it resolves about 4m after the errors stop.
- A `for` under `window` + 1m fails the render; at resolutions that stretch
  the window past 9m the default `for` is raised to window + 1m.

### KconmonConsoleWebhookDeliveryFailing

`warning` · scope `self` · one series per endpoint · `for` 1m · `prometheusRule.kconmonConsoleWebhookDeliveryFailing`

**Meaning.** A webhook endpoint's last delivery failed after all its retries
(at once, 30s, 5m) and none has succeeded since: notifications to that Slack,
Telegram, Alertmanager or generic endpoint are lost. It fires on the first
such failure, a test send from the UI included, and resolves on the
endpoint's next successful delivery or test send, read from the endpoint's
row in the console database (`<prefix>_console_webhook_endpoint_failing`),
so whichever replica delivered, the answer is the same. A console rollout, a
failed scrape or a database blip up to 5m + 2 × resolution neither resolves
the page nor pages it again, and a retry that a console rollout or drain cut
short does not count as a failure. The `endpoint` label is the endpoint's id,
never its name or URL.

**Look first.** Settings → Webhooks, the endpoint whose last status failed
(its id is in `GET /api/v1/webhooks`), then the console logs ("delivery pool
saturated" means drops under load), `console.networkPolicy.webhookEgress`,
then the receiver (a revoked token, a 4xx).

**Quiet while.** ClusterNetworkDown or ZonePartition holds; after them, an
endpoint whose last delivery failed while they held, or within 5m + 2 ×
resolution before (the retry ladder outlasts the group onset), until its next
delivery: a success resolves it, a failure pages. That holds when the cut
also cut the console's scrape and the failure is only read back after it,
and through any later cut or console outage, however long. Disabling
and re-enabling keeps the latch until the next delivery. The `endpoint`
label is the ID. Disabled or deleted endpoint gauges go to zero and
retire after 10m. Deletion while latched leaves an idle
`kconmon:console_webhook_cut_failure:timestamp` series. IDs are never reused.

## Removed in 3.0.0

These 2.5.2 alerts are gone. A `prometheusRule.<name>` block that differs
from its 2.5.2 defaults fails the render and names the successor; a block
equal to the defaults, as `--reuse-values` carries it, is ignored. Routes,
silences, inhibit rules and Grafana panels that name them need the new names.

### NodeUnreachable

Replaced by two alerts, by cause: [NodeLost](#nodelost) (the agent is lost
and the node NotReady: dead or cut off whole, warning) and
[NodeNetworkDown](#nodenetworkdown) (the node is up and its network is not,
critical). Tune `prometheusRule.nodeLost` and
`prometheusRule.nodeNetworkDown`.

### NodeIsolated

Replaced by [NodeNetworkDown](#nodenetworkdown), whichever direction fails;
the direction is in the annotation, not in a second alert. Tune
`prometheusRule.nodeNetworkDown`.

### PairWentSilent

Replaced by [PairNetworkDown](#pairnetworkdown) for a pair whose probes fail
on the network and [KconmonAgentsMissing](#kconmonagentsmissing) for an agent
that stopped while its node lives. A planned reboot or a rollout no longer
pages. Tune `prometheusRule.pairNetworkDown` and
`prometheusRule.kconmonAgentsMissing`.

### ZoneChecksFailing

Replaced by [ZonePartition](#zonepartition), one alert for the cluster with
the zone pairs in its annotation. Tune `prometheusRule.zonePartition`.

### ZoneLossHigh

Replaced by [ZonePartition](#zonepartition) when most pairs between two zones
are down, and [NodeNetworkDegraded](#nodenetworkdegraded) when one node's
pairs lose well above their zone pair's baseline. Tune
`prometheusRule.zonePartition` and `prometheusRule.nodeNetworkDegraded`.
