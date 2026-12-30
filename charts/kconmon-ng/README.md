# kconmon-ng

Kubernetes Node Connectivity Monitor — Next Generation. kconmon-ng makes
inter-node connectivity a measured fact instead of a guess. An **agent
DaemonSet** probes from every node and a **controller Deployment** hands each
agent its peer list over gRPC. Agents run TCP, UDP, ICMP, DNS and HTTP checkers
and a once-a-minute path MTU probe, trace loss episodes,
and export latency, jitter, loss, path MTU and per-hop results
as Prometheus metrics — per ordered node pair, per protocol.

An optional [Console](#console-optional) web UI ships in the same chart, off by
default. The project docs (install guide, console guide, annotated Helm values,
FAQ) live at <https://esdmitrii.github.io/kconmon-ng/>; the source is on
[GitHub](https://github.com/EsDmitrii/kconmon-ng).

## Prerequisites

- Kubernetes 1.31+ (CI tests against 1.37)
- Helm 4 (Helm ≥3.14 also works; the chart ships as an OCI artifact)
- Optional: Prometheus Operator, if you want the `ServiceMonitor` and
  `PrometheusRule` resources (`serviceMonitor.enabled` / `prometheusRule.enabled`),
  and its `ScrapeConfig` CRD (`scrapeconfigs.monitoring.coreos.com`) if you
  want the chart to scrape external agents through the controller's HTTP SD
  endpoint (`scrapeConfig.externalAgents.enabled`; see
  [Scraping external agents](#scraping-external-agents))
- `agent.hostNetwork` brings prerequisites of its own, each failing quietly
  when missed: a namespace at PSS `privileged` or an exemption (`baseline`
  refuses `hostNetwork` at admission while the release still looks healthy);
  TCP 8080, UDP 9090 and TCP 9091 (or your `config.*Port` values) free on
  EVERY node, checked with `ss -lntup` first, since an occupied port
  CrashLoops the agent on that node alone; `net.ipv4.ping_group_range` set by
  the node OS, because the kubelet refuses `net.*` pod sysctls under host
  networking and the chart stops rendering it; and `networkPolicy.nodeCidrs`
  whenever `networkPolicy.enabled`. The option changes what every in-cluster
  pair measures (node-to-node underlay, not the CNI datapath); the docs'
  [External agents](https://esdmitrii.github.io/kconmon-ng/external-agents/#when-the-pod-network-does-not-route)
  page says when that trade is worth it
- Agents request no capabilities. MTR reads intermediate replies on
  unprivileged ICMP sockets via `IP_RECVERR` and falls back to UDP.
- The ICMP checker opens an unprivileged ICMP "ping" socket, which the kernel
  gates on `net.ipv4.ping_group_range`. Some container runtimes leave this at the
  closed default (`1 0`), so the chart sets the (safe) sysctl via
  `agent.podSecurityContext`. Set `agent.pingGroupRange: false` to drop just that
  sysctl — `agent.podSecurityContext: null` also works but takes
  `runAsNonRoot`, `runAsUser: 65532` and `seccompProfile: RuntimeDefault` with
  it, which is exactly the set a namespace enforcing restricted PSS requires, so
  the DaemonSet is then rejected at admission.

## Installing

The chart is published as an OCI artifact on GHCR.

```bash
helm install kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng
```

With the Prometheus Operator objects, which is what most installs want:

```bash
helm upgrade --install kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  --set serviceMonitor.enabled=true \
  --set prometheusRule.enabled=true
```

With custom values:

```bash
helm install kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  -f values.yaml
```

### Multi-node kind/minikube needs a real local provisioner

The default `standard` StorageClass on minikube (`minikube-hostpath`) binds
immediately and creates the backing directory only on the control plane, with no
node affinity — a database Pod scheduled on a worker then dies in `initdb` with
`Permission denied`. Install a `WaitForFirstConsumer` provisioner (`minikube
addons enable storage-provisioner-rancher`, or local-path on kind) and point
your database chart's `storageClass` at it.

### Upgrading

```bash
helm upgrade kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  -f values.yaml
```

`--reuse-values` renders the new templates over the old release's values, so
every default that changed between versions keeps its old value (for 2.5.0: the
DNS timeout and the geoipupdate image). Use `--reset-then-reuse-values` (Helm
3.14+) to take the new chart's defaults and keep your own overrides.

### Uninstalling

```bash
helm uninstall kconmon-ng
```

## Values

Full mesh is supported through 75 nodes. Above 75 use sparse. Full mesh
above 75 is experimental. A new install gets that by default: `topology.mode: sparse`
with `topology.sparse.autoThreshold: 76` probes the full mesh through 75 nodes and
sparse above. Six probers give 750 directed
paths at 125 nodes before zone repair, compared with 15,500 in full mesh.
The table below lists the shipped defaults. An explicit topology choice
survives an upgrade: `helm upgrade --reuse-values` keeps the stored mode and threshold. See [pair counts](https://esdmitrii.github.io/kconmon-ng/metrics/#topology-support).

`values.yaml` is laid out in nine sections, and the first thing worth knowing is
what is NOT under `console:` — the stack it runs on is configured on its own:

| Block | What it is |
| --- | --- |
| `database:` | PostgreSQL: the Secret holding its `postgres://` DSN, plus pool/retention settings |
| `redis:` | The session/rate-limit/pub-sub server: the Secret holding its `redis://` DSN |
| `console:` | The Console workload itself — auth, features, ingress, resources |
| `agent:` / `controller:` | The two always-on workloads |

So "bring your own PostgreSQL" is `database.existingSecret`, not a Console
setting, and any Redis-compatible server is `redis.existingSecret` — the Console
never had an opinion about either, and the chart installs neither.

The table below lists the most relevant parameters. See
[`values.yaml`](values.yaml) for the complete set.

| Key | Default | Description |
| --- | --- | --- |
| `controller.replicaCount` | empty | Controller replicas; the lease holder leads, the others stand by. Empty means `2` with `controller.leaderElection` (since 3.0.0, so a node that hangs with the leader costs a lease expiry, 15s, instead of the monitor) and `1` without; a set number wins. A `--reuse-values` upgrade from 2.x keeps the old chart's `1` |
| `controller.leaderElection` | `true` | Enable leader election between controller replicas. With `false` an empty `controller.replicaCount` means one replica, and a set count above one fails the render: replicas without an election split the mesh |
| `controller.stateConfigMap.name` | `""` | The controller's state ConfigMap (agent departures, external agents), `<fullname>-controller-state` when empty. Rendered WITHOUT `data`: a templated field would be Helm's (and Flux drift detection's) to reset. The `<fullname>-presence` Role grants get/update on it by name, plus pods get/list/watch in the release namespace |
| `controller.resources` | requests `50m`/`64Mi`, limits `200m`/`128Mi` | Controller resource requests/limits |
| `controller.affinity` | `{}` | Empty renders a preferred `podAntiAffinity` by `kubernetes.io/hostname` (weight 100) over the controller's own pods, so the replicas spread where the cluster allows and still schedule on a single node. A set affinity REPLACES that default, never merges with it: keep a `podAntiAffinity` in yours, or set `{podAntiAffinity: {}}` for none at all |
| `controller.terminationGracePeriodSeconds` | `45` | Controller pod grace period. A stopping leader writes its state, waits for the departures in flight, hands back the lease and stops gRPC and HTTP: up to about 28s, too close to the Kubernetes default of 30s. A whole number of seconds, at least 1 |
| `controller.externalGateway.enabled` | `false` | TLS + bootstrap-token gRPC gateway for agents OUTSIDE the cluster, with its own NodePort/LoadBalancer Service exposing the gateway port ALONE (the plaintext in-cluster gRPC port authenticates by network position and never leaves the cluster). Requires `tls.secretName` and `bootstrapToken.secretName`; with `networkPolicy.enabled` also `networkPolicy.externalAgentCidrs`. Rotating the referenced Secrets needs a controller restart |
| `controller.externalGateway.tls.clientCaKey` | `""` | Key in the TLS Secret holding the CA that signs agent CLIENT certs; setting it pins each cert's CN/URI SAN to the agent's node name. Empty is token-only mode: any token holder can impersonate any agent |
| `controller.prometheusSD.enabled` | `true` | Serve `GET /api/v1/prometheus/sd` (the external-agent target list Prometheus reads) on `httpPort` and `metricsPort`; `false` answers 404 on both. Written to the shared ConfigMap ONLY when `false`, so a controller image older than 2.4.0 never sees the key |
| `agent.tolerations` | `[{operator: Exists}]` | Agent DaemonSet tolerations (default: run on all nodes). The controller gets them with `agent.nodeSelector`, `agent.affinity` and `agent.hostNetwork` (`KCONMON_NG_AGENT_SCHEDULING`) to tell a node without an agent from a node the agent may not run on |
| `agent.resources` | requests `50m`/`64Mi`, limits `200m`/`128Mi` | Agent resource requests/limits |
| `agent.securityContext` | `{allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}` | No capability needed for MTR. Check ping group access for ICMP and uplink bursts |
| `agent.podSecurityContext` | `{runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: RuntimeDefault}, sysctls: [{name: net.ipv4.ping_group_range, value: "0 2147483647"}]}` | Agent Pod securityContext. `null` deletes the WHOLE sub-tree, restricted-PSS keys included; to drop only the sysctl use `agent.pingGroupRange: false` |
| `agent.pingGroupRange` | `true` | Render the `net.ipv4.ping_group_range` sysctl. Set `false` on a runtime that already opens it, or where the sysctl is not allowed, without losing the restricted-PSS keys. Never rendered under `agent.hostNetwork`, where the kubelet refuses `net.*` pod sysctls and the node OS must set it |
| `agent.metrics.detail` | `full` | Scrape-time cardinality valve on the agent ServiceMonitor and the external-agent ScrapeConfig: `full \| counters-only \| zone-only` (83 / 17 / 0 series per directed pair). Needs `serviceMonitor.enabled` or `scrapeConfig.externalAgents.enabled`; `zone-only` needs agents that export the zone metric family. Series math in `docs/metrics.md`, "Scaling and cardinality" |
| `agent.hostNetwork` | `false` | Run the agents in the node's network namespace (node IPs, `hostPort` on all three ports) so external hosts reach them without a routable pod network. Changes WHAT every in-cluster pair measures (the underlay, not the CNI datapath); see [Prerequisites](#prerequisites). Cannot share a machine with a bare-host external agent |
| `agent.dnsPolicy` | `""` | Pod `dnsPolicy`, passed through verbatim (`ClusterFirst`, `ClusterFirstWithHostNet`, `Default`, `None`). Empty renders `ClusterFirstWithHostNet` under `agent.hostNetwork` (the controller address is a bare Service name only cluster DNS resolves) and nothing otherwise |
| `agent.terminationGracePeriodSeconds` | `30` | The agent pod's grace period, also passed to the agent (`KCONMON_NG_TERMINATION_GRACE_PERIOD_SECONDS`): on shutdown it retries `Deregister` until 2s before this deadline, because without the controller's ACK a planned departure counts as a lost agent. With the controller unreachable, a stopping agent takes that long to exit. A whole number of seconds, at least 1 |
| `topology.mode` | `sparse` | Probe topology plan: `full` probes every peer from every agent; `sparse` gives every node `topology.sparse.probersPerNode` targets and as many probers, picked by hashing the node names (two independent permutations up to 4 probers, one ring above), with every ordered zone pair probed and `topology.sparse.autoThreshold` as a fleet-size floor below which the mesh stays full. Needs controller and agent images at appVersion 2.3.0 or newer |
| `topology.sparse.probersPerNode` | `6` | Targets and probers per node in sparse mode, an even number from 2 to 16: up to 4 two independent hashed permutations, above 4 one hashed ring with `probersPerNode` successors. Written to the config only off the default, so tuning it needs images 3.0.0 or newer |
| `topology.sparse.autoThreshold` | `76` | Fleets smaller than this many nodes get the full mesh whatever the mode, so the default is full mesh through 75 nodes and sparse above; `0` removes the floor. A full mesh summary in NOTES warns above 75 nodes |
| `topology.sparse.ringDegree`, `topology.sparse.zoneChords` | unset | Removed in 3.0.0 (the 2.x ring and zone chords): any value but `2` fails the render with a pointer to `probersPerNode`; `2` is ignored |
| `config.metricsPrefix` | `kconmon_ng` | Prefix for all exported Prometheus metrics |
| `config.checkers.tcp.enabled` | `true` | Enable TCP checker (interval `5s`, timeout `3s` since 3.0.0, below the interval) |
| `config.checkers.udp.enabled` | `true` | Enable UDP checker (interval `5s`, `packets: 5`, `packetGap` `20ms` between them, one `probeTimeout` `1s` for the burst; `packets` × `packetGap` + `probeTimeout` must stay below `interval`). Tuning `probeTimeout` or `packetGap` needs agent images 3.0.0 or newer: the chart writes only tuned keys and an older agent refuses them. `config.checkers.udp.timeout` is removed in 3.0.0: any value but `250ms` fails the render |
| `config.checkers.icmp.enabled` | `true` | Enable ICMP checker (interval `5s`, timeout `1s`, below the interval) |
| `config.checkers.pmtu.enabled` | `true` | Enable the path MTU probe (interval `60s`, timeout `500ms` per datagram, `size: 0` = the MTU of the route to the peer; `interval` must stay above 4× `timeout`). Tuning any `pmtu` key needs agent images 2.5.0 or newer: the chart writes only tuned keys and an older agent refuses them |
| `config.checkers.dns.enabled` | `true` | Enable DNS checker (interval `1s`, timeout `900ms`) |
| `config.checkers.uplink.enabled`, `interval` | `true`, `5s` | Probe gateway and anchors |
| `config.checkers.uplink.packets`, `packetGap`, `probeTimeout` | `10`, `20ms`, `1s` | Burst size, spacing and deadline after last send |
| `config.checkers.uplink.gateway.discovery`, `anchors` | `auto`, `[]` | Route on host network, TTL walk in pods. Also `route`, `trace` or `off`. Anchors have unique names and single IPs |
| `config.checkers.mtr.cycles`, `interval`, `size` | `200`, `1s`, `1000` | Episode trace cycles (1-1000), spacing and IP bytes (0-65000) |
| `config.checkers.mtr.targetCooldown`, `maxConcurrent`, `maxPerHour` | `15m`, `2`, `6` | Per-target delay and per-node limits |
| `config.checkers.mtr.trigger.window`, `lostPackets`, `lossRatio` | `60s`, `3`, `0.02` | Require both packet and share thresholds, or two failed TCP checks among the last twelve |
| `networkPolicy.uplinkEgress` | `[]` | Rules without port restrictions to first routers. Empty disables discovery under pod NetworkPolicy |
| `prometheusRule.consoleURL` | `""` | Investigation link base, then `console.webhooks.externalURL`, then a kubectl command |
| `prometheusRule.nodeUplinkDegraded` | `enabled: true`, `for: 3m`, `severity: warning`, `labels: {}` | Page on loss to the gateway or past it while traffic to other nodes stays healthy. One page for shared egress loss |
| `prometheusRule.nodeUplinkDegraded.floor`, `youngFloor`, `baselineFactor`, `gatewaySilent`, `pairsShare`, `clusterShare` | `0.02`, `0.06`, `3`, `0.9`, `0.5`, `0.5` | Loss floors, baseline multiplier, gateway silence cutoff, peer loss share and cluster share |
| `config.checkers.mtr.maxHops` | `30` | Trace hop limit (1-64) |
| `config.checkers.dns.hosts`, `clusterDomain` | `[]`, `""` | Default to the rooted Kubernetes Service name in the pod search domain, falling back to `cluster.local` |
| `agent.flap.minBreakRounds` | `5` | Rounds before a peer break counts as long (minimum 1) |
| `controller.presence.departureBound` | `30m` | Limit on a departure without prior cordon, minimum 20m30s |
| `controller.callerBinding` | `node` | Bind agent calls to pod or node addresses. Use `strict` for pod IPs without NAT, `off` for a controller behind a loopback proxy |
| `config.checkers.http.enabled` | `false` | Enable HTTP checker (interval `30s`, timeout `5s`) |
| `serviceMonitor.enabled` | `false` | Create Prometheus Operator `ServiceMonitor`s for the agents, the controller and the console. The agent's relabels `__meta_kubernetes_pod_node_name` to `node` (since 3.0.0), which ties each agent's `up` to its node without the controller; a `PodMonitor` or scrape config of your own needs the same relabel on the agent targets only ([The node label on agent targets](https://esdmitrii.github.io/kconmon-ng/metrics/#the-node-label-on-agent-targets)) |
| `scrapeConfig.externalAgents.enabled` | `false` | Create a Prometheus Operator `ScrapeConfig` that reads the controller's HTTP SD endpoint and scrapes external agents ([Scraping external agents](#scraping-external-agents)). Refused without `controller.externalGateway.enabled`, or with `controller.prometheusSD.enabled=false` |
| `scrapeConfig.externalAgents.labels` | `{}` | Selector labels the operator's Prometheus requires on the object: kube-prometheus-stack selects only `release: <its release name>`; an empty `scrapeConfigSelector` needs nothing |
| `scrapeConfig.externalAgents.jobName` | `""` | Job label; empty means `<release>-agent-external`. Keep `kconmon` in it (the bundled dashboards filter `job=~".*kconmon.*"`); `KconmonExternalAgentDown` follows whatever name this resolves to |
| `scrapeConfig.externalAgents.refreshInterval` | `30s` | How often Prometheus re-reads the target list; matches `config.controllerAgentTtl` |
| `scrapeConfig.externalAgents.interval` | `""` | Scrape interval; empty falls back to `serviceMonitor.interval` |
| `prometheusRule.enabled` | `false` | Create a Prometheus Operator `PrometheusRule` with the built-in alerts, in four groups with explicit intervals ([Alerting rules](#alerting-rules)) |
| `prometheusRule.resolution` | `""` | The data resolution the alert windows are sized from: max(scrape interval, dedup interval). Empty takes `serviceMonitor.interval` while `serviceMonitor.enabled`; otherwise the render fails. **Set it on VictoriaMetrics** with `-dedup.minScrapeInterval`, which the chart cannot see ([Windows and intervals](#windows-and-intervals)) |
| `prometheusRule.evaluationInterval` | `30s` | Interval of `kconmon-verdicts`, `kconmon-records` and `kconmon-alerts`. The chart requires an interval at most half the fast window |
| `prometheusRule.slowInterval` | `5m` | Interval of the `kconmon-slow` group (24h and 7d windows); not below `evaluationInterval` |
| `prometheusRule.evalDelay` | `30s` | vmalert's `-rule.evalDelay` (default 30s, meant to equal vmselect's `-search.latencyOffset`); slow records are read over 2 × `slowInterval` plus this. Set it to your value on VictoriaMetrics with either flag off its default |
| `prometheusRule.additionalLabels` | `{}` | Labels on every built-in alert, e.g. `{jsm: "true"}`, or `{shadow: "true"}` for a trial run routed apart; a rule's own `labels` win. `severity`, `scope` and `namespace` are refused |
| `prometheusRule.verdicts` | see [Verdict records](#verdict-records) | Thresholds of the `kconmon-verdicts` records: `tcpDownShare` `0.5`, `icmpDownShare` `0.5`, `tcpOnlyShare` `0.5`, `icmpAliveShare` `0.2`, `episodeShare` `0.5`, `episodeMinPairs` `2` |
| `prometheusRule.kconmonAgentStarved` | `schedLatencyP99: 0.1`, `throttledRatio: 0.5`, `pressureRatio: 0.5` | CPU starvation of an agent from its own gauges: while one is above its threshold within a verdict's window, the probes that agent ran are left out of the verdict |
| `prometheusRule.clusterNetworkDown` | `inboundShare: 0.5`, `holdInboundShare: 0.4`, `minNodes: 3`, `nodesShare: 0.3`, `pairsShare: 0.5`, `spreadShare: 0.3`, `for: 2m`, `severity: critical` | A large part of the cluster unreachable, from raw pair verdicts: at least max(`minNodes`, `nodesShare` × N) nodes each with more than `inboundShare` of their inbound pairs down, seen by two checkers or more; or more than `pairsShare` of the pairs from nodes not past `inboundShare` themselves down, with two such nodes; or at least `spreadShare` of the pairs touching no such node down, from three sources; new nodes out of every arm. Once it has held for `for`, it keeps going for two fast windows after that while one node fewer stays past `holdInboundShare`. Not while `ZonePartition` explains it |
| `prometheusRule.clusterNetworkDegraded` | `failShare: 0.1`, `baselineFactor: 20`, `sourcesShare: 0.5`, `for: 2m`, `severity: warning` | Probes failing across the cluster on pairs that still work: at `sourcesShare` of the sources or more (two at least), the source's median pair failed at least `failShare` of its probes and `baselineFactor` times the 24h baseline |
| `prometheusRule.zonePartition` | `threshold: 0.5`, `holdThreshold: 0.4`, `for: 2m`, `severity: critical` | At least `threshold` of the cross-zone pairs of a zone pair down, from two sources towards two destinations or more, the other way down or not measured; once it has held for `for`, a zone pair keeps going for two fast windows after that while `holdThreshold` stays down both ways; one series for the cluster |
| `prometheusRule.nodesUnreachable` | `minNodes: 2`, `for: 2m`, `severity: critical` | At least `minNodes` nodes at once in the `NodeLost` or `NodeNetworkDown` condition, nodes the controller has known for less than `nodeNetworkDown.for` + fast window + two evaluations left out (a scale-up whose datapath lags); one series with the node list. Enabled ClusterNetworkDown and ZonePartition timers must match. An upper outage timer cannot exceed a lower one it suppresses. A firing node alert hands over when NodesUnreachable fires. |
| `prometheusRule.nodeLost` | `threshold: 0.5`, `minPeers: 3`, `for: 2m`, `severity: warning` | A node dead or cut off whole: its agent lost and the node NotReady; with no controller data for the node, its agent not scraped while more than `threshold` of at least min(`minPeers`, N-1) checkers cannot reach it |
| `prometheusRule.nodeNetworkDown` | `threshold: 0.5`, `holdThreshold: 0.4`, `minPeers: 3`, `for: 5m`, `forWhenFlapping: 15m`, `severity: critical` | A node up while its network is down, in either direction, or with a dead pod network; on a flapping node an episode pages only after `forWhenFlapping`, which the render caps at gapBridge + 3 × `for` − `evaluationInterval` (20m at 15s) |
| `prometheusRule.nodeNetworkFlapping` | `episodes: 3`, `for: 0s`, `severity: warning` | `NodeNetworkFlapping{node}`: at least `episodes` fast node episodes in 7d that ended without the node's agent restarting; NodeNetworkDown holds a flapping node's short episodes back by the same threshold |
| `prometheusRule.nodeNetworkLossChronic` | `floor: 0.0025`, `baselineFactor: 3`, `minPairs: 3`, `for: 1h`, `severity: warning` | `NodeNetworkLossChronic{node}`: more than half of the node's pairs (both directions, `minPairs` at least) lose more UDP over 24h than `floor` and `baselineFactor` times their zone pair's median; windows that lost half or more are left out |
| `prometheusRule.nodeNetworkLossChronic.minCoverage` | `12h` | Quarter-hour samples needed per pair, 1h to 24h. First page around 13h including the timer |
| `prometheusRule.nodeNetworkDegraded.ownBaselineFactor` | `2` | Require loss above this multiple of the pair's covered 24h median. Zero disables it |
| `prometheusRule.nodeNetworkDegraded.lossFloor`, `for` | `0.02`, `2m` (1m at resolution ≥1m) | Enter above 1.2 times the higher of floor and zone bar, stay above 0.8 times it. An explicit timer wins |
| `prometheusRule.<alertName>` | all enabled | Per-rule `enabled` / `threshold` / `for` / `severity` / `labels`, plus `sustainedThreshold` on `pathMtuBlackHole` ([Alerting rules](#alerting-rules)). `nodeUnreachable`, `nodeIsolated`, `pairWentSilent`, `zoneChecksFailing` and `zoneLossHigh` are removed in 3.0.0: one that differs from its 2.5.2 defaults fails the render, naming the alerts that replace it |
| `prometheusRule.pathMtuBlackHole.sizeOutlier` | `true` | Detect reduced outbound sizes against the source zone median. Disable for intentionally mixed MTUs in a zone |
| `prometheusRule.externalAgentDown.enabled` | `true` | `KconmonExternalAgentDown`: an external agent the controller holds lost for `for` (`5m`, at least `1m`, `warning`), one series for the cluster from `clusterShare` (`0.5`) of the external agents registered or lost; a `--reuse-values` upgrade from 2.x keeps its old `false` |
| `prometheusRule.additionalRules` | `[]` | Extra rules appended to the `kconmon-alerts` group verbatim |
| `prometheusRule.kinds` | `[PrometheusRule]` | Objects the rules ship in, one or both: `PrometheusRule` (the VictoriaMetrics operator converts it into a `VMRule`) and `ConfigMap`, a rule file for vmalert or Prometheus without an operator: `<fullname>-rules`, key `kconmon-ng-rules.yaml`, for `-rule` or `rule_files` |
| `prometheusRule.configMap.namespace` / `labels` / `annotations` | `""` / `{}` / `{}` | Where the rules ConfigMap renders (empty: the release namespace; a pod mounts ConfigMaps of its own namespace only) and what it carries |
| `networkPolicy.enabled` | `false` | Create one `NetworkPolicy` per component: `<fullname>-agent`, `<fullname>-controller` (plus `<fullname>-controller-apiserver`, and `<fullname>-controller-gateway` with the external gateway) and the console's own, plus on Cilium the CiliumNetworkPolicy `<fullname>-kube-apiserver` (`networkPolicy.ciliumKubeAPIEgress`). Set `networkPolicy.prometheusNamespace` to allow scraping |
| `networkPolicy.ciliumKubeAPIEgress` | `auto` | Cilium only: with `networkPolicy.enabled`, also render the CiliumNetworkPolicy `<fullname>-kube-apiserver`, egress to the `kube-apiserver` entity on TCP 443/6443 for the controller, and for the console when `console.kubernetesContext` or `console.alerting` is on. Under Cilium's default `policy-cidr-match-mode` no `ipBlock` matches the apiserver, so without it the controller stays NotReady. `auto` renders it when the cluster serves `cilium.io/v2` CiliumNetworkPolicy (plain `helm template` needs `--api-versions cilium.io/v2/CiliumNetworkPolicy`); `true` or `false` forces it |
| `networkPolicy.dnsEgress` | `[]` | Replaces the default DNS egress rule (UDP/TCP 53 to any pod) in the agent, controller and console policies. Needed for NodeLocal DNSCache or any host-network resolver, which no `namespaceSelector` matches; keep a `namespaceSelector: {}` peer in it if kube-dns pods must stay reachable |
| `networkPolicy.clusterCIDRs` | `[]` | The cluster's IPv4 pod and Service CIDRs, written as `except` entries of the default `0.0.0.0/0` rules of `networkPolicy.httpEgress` and the console's `webhookEgress`, `oidcEgress` and `geoipEgress`. On Calico and Antrea that `ipBlock` matches pod IPs too, so without the list those defaults open every pod on their ports. The default `oidcEgress` still admits any pod on 443 through its `namespaceSelector: {}` peer; narrowing that takes an explicit `console.networkPolicy.oidcEgress`. The apiserver defaults (`networkPolicy.kubeAPIEgress`, `console.networkPolicy.kubeAPIEgress`) get no `except` and keep every pod open on 443/6443 to the controller and to a console that calls the apiserver until you name the apiserver endpoint in them. Entries must be network addresses: `/0` and host bits set fail the render. Changes nothing on Cilium, where an `ipBlock` never matches a pod |
| `networkPolicy.externalPeerCidrs` | `[]` | External agents' source CIDRs spliced into the agent↔agent probe rules in both directions (UDP `grpcPort`, TCP `httpPort`, the ports-less ICMP/MTR rule), never into the gateway rule. `externalAgentCidrs` covers registration only; without this list an external agent registers and every cell between it and the cluster stays red |
| `networkPolicy.nodeCidrs` | `[]` | Node CIDRs admitted to the controller's gRPC port. REQUIRED with `agent.hostNetwork` when policies are on: host-network agents register from node IPs, which no podSelector matches, and the chart refuses to render the policy without it rather than drop every registration silently |
| `controller.pdb.enabled` | `true` | PodDisruptionBudget for the controller (`minAvailable: 1`) — rendered ONLY at more than one controller replica, so on by default with leader election since 3.0.0 |

## Console (optional)

An optional web UI Deployment, off by default (`console.enabled: false`).
Read-only pages (topology, matrix, PromQL) work with no extra setup; setting
`database.existingSecret` (any PostgreSQL, by DSN)
and `console.auth.mode` (`anonymous | local | header | oidc`) adds durable
event/run history, authentication, RBAC and an on-demand diagnostics runner.
Every knob is documented inline in this chart's `values.yaml`, and the HTTP
API is specified in
[`docs/console-api.yaml`](https://github.com/EsDmitrii/kconmon-ng/blob/main/docs/console-api.yaml).

| Key | Default | Description |
| --- | --- | --- |
| `console.enabled` | `false` | Deploy the Console |
| `console.replicas` | `1` | Console replica count. More than 1 REQUIRES `redis.existingSecret`: sessions, the rate-limit counters and the realtime fan-out live there, and the chart refuses the combination rather than silently multiplying every rate limit by the replica count |
| `console.auth.mode` | `anonymous` | `anonymous \| local \| header \| oidc` |
| `console.auth.header.trustedProxyCIDRs` | `[]` | Proxies whose identity headers `header` mode trusts: required there, and it names the authenticating proxy only, never the whole pod CIDR. It gives the client address too, in every mode, but only while `console.clientAddress.trustedProxyCIDRs` is empty (or the console image is older than 2.5.0) |
| `console.clientAddress.trustedProxyCIDRs` | `[]` | Proxies whose `X-Forwarded-For` gives the client address: the per-address login, OIDC sign-in, anonymous PromQL and runs budgets, the WebSocket per-address cap and the audit `remoteAddr`. Never used for identity. Behind an Ingress, list the ingress controller's addresses (its pod CIDR at the widest), or every client shares one address and one budget. A pod inside the list can name any client address. Empty falls back to `console.auth.header.trustedProxyCIDRs`. Written only for console images 2.5.0 or newer |
| `console.websocket.maxConnections` | `1024` | Open `/ws` sockets per console replica; `maxConnectionsPerAddress` (`256`) and `maxConnectionsPerSubject` (`32`, per user or API token; anonymous callers count only per address) cap them per client. `0` turns a cap off. A socket over a cap is closed with 1013 and the browser reconnects with backoff. Written only for console images 2.5.0 or newer |
| `console.auth.groupRoles` | `{}` | Group the identity provider asserts → role this console grants. The union with API-made bindings; a group absent from the map grants nothing. What makes an oidc/header install usable from a cold database |
| `console.auth.session.ttl` | `12h` | Absolute session lifetime, counted from login and never extended |
| `console.auth.session.idleTimeout` | `1h` | Session is refused and purged after this much inactivity; slides forward on every request, never past `ttl`. `0` disables it |
| `database.existingSecret` | `""` | Secret holding a `postgres://` DSN; empty means an in-memory console |
| `database.maxConns` | `10` | Per replica. Start with one query connection, add two for the scheduler, one for alerting and one for alert webhooks (alerting, a key and a Prometheus URL). |
| `redis.existingSecret` | `""` | Secret holding a `redis://` DSN; empty means the in-process bus (`console.replicas: 1`) |
| `console.kubernetesContext.enabled` | `false` | Capture core/v1 Events into the Investigate timeline; renders a console-only ServiceAccount and a `ClusterRole` for events |
| `console.alerting.enabled` | `false` | Manage Prometheus alert rules from the Console; renders a **namespaced** `Role` for `monitoring.coreos.com/prometheusrules` and applies one `PrometheusRule` object (`console.alerting.bundleName`). Needs a database and the Prometheus Operator CRD |
| `console.networkPolicy.prometheusTargetPort` | `0` | The pod port behind `console.prometheus.url` when the URL names a Service whose `targetPort` differs from its port (the Bitnami Thanos chart: 9090 to 10902). The policy sees the pod port after the Service DNAT, so the default Prometheus egress rule then opens both. `0` opens the URL's port only; ignored when `console.networkPolicy.prometheusEgress` is set. `redisEgress` and `databaseEgress` have no such key: a Service mapping 6379 or 5432 to another pod port needs the list set on the pod port |
| `console.webhooks.existingSecret` | `""` | Secret holding the AES-256-GCM key that encrypts webhook signing secrets at rest; empty leaves webhook create/test answering 503 |
| `console.webhooks.externalURL` | `""` | Console base URL (no trailing slash) that Slack, Telegram and Alertmanager-format messages link to; empty falls back to the root of `console.auth.oidc.redirectURL`, and without OIDC messages carry no link |
| `<consumer>.secret.create` | `false` | Let the chart render the Secret instead of referencing one ([Chart-managed Secrets](#chart-managed-secrets)) |

## Metrics

All metrics are prefixed with `config.metricsPrefix` (default `kconmon_ng`).
Selected key metrics:

- `kconmon_ng_tcp_results_total` — total TCP probe results (labelled by `result`)
- `kconmon_ng_udp_packet_loss_ratio` — UDP packet loss ratio (0.0–1.0)
- `kconmon_ng_icmp_packet_loss_ratio` — ICMP packet loss ratio (0.0–1.0)
- `kconmon_ng_zone_{udp,icmp}_packets_{sent,received}_total` — the zone plane's loss counters; the whole `kconmon_ng_zone_*` family is in `docs/metrics.md`
- `kconmon_ng_pmtu_bytes` and `kconmon_ng_pmtu_probe_bytes`: per pair, the size that crossed on the last path MTU probe and the size the source probes that peer at; the first below the second is a reduced path or a black hole
- `kconmon_ng_dns_results_total` — total DNS resolution results (labelled by `result`)
- `kconmon_ng_controller_registered_agents` — agents currently registered with the controller, external ones included
- `kconmon_ng_controller_expected_agents` — nodes expected to run an agent: schedulable ones, and cordoned ones while their agent is registered
- `kconmon_ng_controller_external_agents` — registered agents running outside the cluster (2.4.0+); subtract it from the registered count for in-cluster agents only

### Scraping external agents

In-cluster agents are scraped through their Service by the agent
`ServiceMonitor`. An [external agent](https://esdmitrii.github.io/kconmon-ng/external-agents/)
has no Service, so the controller publishes it instead: `GET /api/v1/prometheus/sd`
answers in Prometheus' HTTP SD format with one target per external agent
(`<advertised address>:<its metricsPort>`, labels `node`, `zone`, `external`,
`agent_id` and nothing an agent could inject), served on `config.metricsPort`
so the scrape NetworkPolicy already admits it. `scrapeConfig.externalAgents.enabled`
renders a `ScrapeConfig` named `<release>-agent-external` that reads it:

```yaml
controller:
  externalGateway:
    enabled: true          # external agents only exist through the gateway
    tls:
      secretName: kconmon-ng-gateway-tls       # the gateway's serving pair, required
    bootstrapToken:
      secretName: kconmon-ng-gateway-token     # the agents' token, required
scrapeConfig:
  externalAgents:
    enabled: true
    labels:
      release: kube-prometheus-stack   # whatever your Prometheus' scrapeConfigSelector wants
```

The two Secrets are the ones set up in
[Cluster side: enable the gateway](https://esdmitrii.github.io/kconmon-ng/external-agents/#cluster-side-enable-the-gateway);
an install that already runs the gateway only adds the `scrapeConfig` block.

The object carries the same `agent.metrics.detail` relabelings as the
ServiceMonitor, so a bare host never returns detail the valve dropped for the
pods. Two combinations are refused at render time: the ScrapeConfig without
the gateway (the target list would be empty forever) and with
`controller.prometheusSD.enabled=false` (every refresh would 404). The endpoint
is leader-only and answers `503` from a standby rather than an empty list,
because Prometheus treats every `200` as the complete target set; with
more than one controller replica (the default) the standby's share of refreshes shows up as
`prometheus_sd_http_failures_total` while the targets stay right. Reaching
the hosts is the scraper namespace's egress policy, and on most CNIs that
egress is NATed to a node IP, so the host firewall must admit the node CIDR.
`KconmonExternalAgentDown` pages when the controller holds a host's agent
lost; one that registers but cannot be scraped is `KconmonAgentNotReporting`. Without the operator, the plain-Prometheus
`http_sd_configs` job is in the docs'
[Scraping external agents](https://esdmitrii.github.io/kconmon-ng/external-agents/#scraping-external-agents).

## Alerting rules

`prometheusRule.enabled=true` renders one `PrometheusRule` with the built-in
alerts. Without an operator, `prometheusRule.kinds={ConfigMap}` ships the same
groups as a rule file in the ConfigMap `<fullname>-rules` (key
`kconmon-ng-rules.yaml`) to mount into vmalert (`-rule`) or Prometheus
(`rule_files`). The rules themselves live in the chart
(`templates/_rules_*.tpl`, with the shared lists in [`_rules_core.tpl`](templates/_rules_core.tpl)), not in `values.yaml`: rule
text, rate windows and label groupings are chart code, and `values.yaml` carries
only what an operator actually tunes.

`NodeUnreachable`, `NodeIsolated`, `PairWentSilent`, `ZoneChecksFailing` and
`ZoneLossHigh` are removed in 3.0.0 (see [Removed in 3.0.0](#removed-in-300)).

### Windows and intervals

Each of the four rule groups sets an explicit `interval` so vmalert uses
the chart's intervals.

| Group | Interval | Holds |
| --- | --- | --- |
| `kconmon-verdicts` | `evaluationInterval` (`30s`) | 0/1 verdicts and ratios per pair and node, including the PMTU record with recovery memory |
| `kconmon-records` | `evaluationInterval` (`30s`) | cluster and zone conditions and their hold thresholds, node and agent conditions, the alert that owns each node's failure, degraded, TCP-wide, PMTU, DNS and external records, and node episode edges (`kconmon:node_episode_rise:bool` for diagnosis and `kconmon:node_episode_fall:bool` for counts in `kconmon-slow`) |
| `kconmon-alerts` | `evaluationInterval` (`30s`) | alerts and `prometheusRule.additionalRules` |
| `kconmon-slow` | `slowInterval` (`5m`) | 24h and 7d windows: flapping, chronic loss, baselines |

Alerts read `kconmon-records` over the greater of two evaluations and a
resolution plus one evaluation, so either group can evaluate first.
The episode edge records emit one sample per bucket sized to the greater of
the resolution and evaluation interval, allowing VictoriaMetrics deduplication
to retain the edge sample. The cluster conditions use `kconmon:cluster_down:bool`
and `kconmon:cluster_down_hold:bool`, while zone pairs use
`kconmon:zone_split:bool` and `kconmon:zone_split_hold:bool`.
The `kconmon:node_zone_cut:state` record maps each zoned node to the
highest state of its zone pairs. A held split reads 2, strict evidence
alone reads 1 and no split reads 0. Destination zones from pair verdicts
keep the mapping available through a controller scrape gap. The chart
omits the record when ZonePartition or pair verdicts are disabled.

The `kconmon:node_down:bool` record tracks the `NodeLost` or
`NodeNetworkDown` condition for nodes with inbound verdicts and is rendered
while any reader needs it. It reads 1 for an enabled alert's condition,
0.5 when only a disabled alert's condition holds, and 0 otherwise.
Group counts use values above zero. Only 1 suppresses lower-level alerts
on behalf of a node alert. `NodesUnreachable`, its node list and the node
alerts' count term read it. `NodeNetworkDown` can also read it across an
agent restart. `kconmon:node_down_restart:bool` preserves the condition
when an egress cut prevents a restarted agent from registering again.
`KconmonAgentUnresponsive` reads back `kconmon:agent_unresponsive:bool` across
an agent restart.

Windows follow the data resolution (`prometheusRule.resolution`). The fast
window is max(1m, 4 × resolution), the slow one twice that (1m and 2m at a 15s
scrape, 4m and 8m at 60s). On Prometheus the resolution is the scrape interval,
and the chart takes `serviceMonitor.interval` when it renders the
ServiceMonitor. On VictoriaMetrics with `-dedup.minScrapeInterval` it is the
larger of scrape and dedup, and the chart cannot see dedup: set it. Without
either the render fails rather than guess. At 60s or coarser resolution, NOTES
warns that short breaks can be missed. At 60s a 90s stall can still count
toward NodeNetworkFlapping if enough checks fail.

The render also refuses intervals the rules cannot work with:

- a zero resolution or evaluation interval;
- `evaluationInterval` above half the fast window: an episode as long as the
  window would be seen by one evaluation at most, and one late or skipped
  evaluation (a vmalert restart, a slow query) would lose it;
- `slowInterval` below `evaluationInterval`: the slow group exists to run the
  long, costly windows less often than the alerts that read it.

### Verdict records

`kconmon-verdicts` turns the raw probe counters into the records the built-in
alerts read. Some records read earlier results, including their own
previous state. On vmalert configure `-remoteWrite.url` for recording
rules and `-remoteRead.url` for restoration. Pair records carry `source_node`, `destination_node`,
`source_zone` and `destination_zone`, node records `node`; none carries the
scrape target's `pod`, `instance` or `job`.

| Record | Value | Window |
| --- | --- | --- |
| `kconmon:pair_down:bool` | 1 while network-class TCP failures (`timeout`, `unreachable`, `refused`: refused with pings lost is a REJECT on the path) and lost pings are each above `tcpDownShare` and `icmpDownShare` of the pair's probes, else 0 | fast |
| `kconmon:pair_down_slow:bool` | the same | slow |
| `kconmon:pair_tcp_only_down:bool` | 1 while TCP fails for any reason on more than `tcpOnlyShare` of the probes and fewer than `icmpAliveShare` of the pings are lost: an agent that does not answer or a TCP filter, not the path; else 0 | fast |
| `kconmon:pair_udp_loss:ratio_fast` | 1 − received/sent UDP packets; absent while the pair sent nothing | fast |
| `kconmon:pair_loss:ratio_15m` | the same | 15m |
| `kconmon:pair_fail:ratio_fast` | failed TCP, UDP and ICMP probes over all of them; a UDP probe fails when no echo came back, a burst that never left the host included | fast |
| `kconmon:pair_pmtu_blackhole:ratio` | Failed share for a hole. Three clean probes can clear a full hole early. The 30m memory requires fewer than three failures in 10m for that clear | 10m and 30m |
| `kconmon:node_episode:bool` | 1 while more than `episodeShare` of the node's pairs in one direction, out of at least `episodeMinPairs`, are down at any resolution step of the evaluation interval; 0 for every other node with pairs | max(30s, 2 × resolution), counted over one resolution more |
| `kconmon:pair_loss:baseline7d` | Per zone pair, the median of hourly samples of the zone pair's median fast-window UDP loss over seven days. The first hourly sample requires loss on more than half of the measured directions. Within one zone it also requires at least three distinct nodes because one burst can affect both directions of a single link. Until then the loss floor applies. From the second sample onward, all hourly samples in the window contribute |
| `kconmon:node_explained:bool` | 1 for a node that explains the failures of its own pairs: lost, or cordoned and NotReady, within 2m + fast window + two evaluations, starving, or down both ways (more than `nodeNetworkDown.threshold` of its inbound pairs down and its outbound ones down too or not reported); 0 for every other node expected to run an in-cluster agent, the N of the node verdicts' checker floor and half guard (cordoned agentless nodes and external agents are not). Rendered while `NodeLost`, `NodeNetworkDown` or `NodesUnreachable` is on, or anything that reads `kconmon:node_down:bool` | fast |
| `kconmon:node_new:bool` | 1 for a node the controller has known for less than `nodeNetworkDown.for` + the fast window + two evaluations (a scale-up whose pod network lags), only while the controller had `node_ready` samples that long ago; 0 for every other node it knows. From `node_ready` alone, so under `zone-only` too. Rendered while `NodesUnreachable` is on, or `ClusterNetworkDown` with pair verdicts | - |

The following records in `kconmon-records` explain which alert owns a failure.

| Record | Interpretation |
|---|---|
| `kconmon:node_network_down:bool` | Strict condition before the node timer |
| `kconmon:nodes_unreachable:count` | Number of qualifying nodes |
| `kconmon:node_owner:state` | 0 unclaimed, 1 independent node, 2 NodesUnreachable, 3 ClusterNetworkDown, 4 ZonePartition, 5 returning with old verdicts: also a node in `kconmon:node_down:bool` and out of NodesUnreachable's count at an evaluation where ClusterNetworkDown or ZonePartition has fired, not only a node the alert took earlier. 5 is quiet, holds no group tail, and lets go when the node is counted again or leaves the node record. New ownership in states 3 and 4 and a new state 5 at upper-alert firing exclude a node reported NotReady within the fact window (4m at 15s, 7m at 60s) whose last report is Ready. Existing state 3 or 4 ownership survives a reboot |
| `kconmon:nodes_unreachable:bool` | Group condition excluding nodes held by a cluster or zone alert |
| `kconmon:cluster_network_down:bool`, `kconmon:zone_partition:bool` | Outage conditions before extending the page for remaining nodes |
| `kconmon:cluster_nodes:count` | Fleet size for the cluster floor, retaining the smaller size during an outage |
| `kconmon:cluster_down_within:bool` | Enough nodes unreachable from all local checkers, at least two checkers per node |
| `kconmon:cluster_down_wins:bool` | 2 cluster, 3 zones, 0 or 1 before a decision |
| `kconmon:uplink_degraded:bool` | 1 sustained loss, 0.5 early evidence for symptom suppression, 0 clear |

The owner reads the previous evaluation's group conditions. Groups can
keep affected nodes for up to 30m after the condition last held.
NodeLost and NodeNetworkDown normally hold inside their expressions
and render a final one-evaluation timer. For sustained UDP degradation
allow about 5m after 8% loss stops at 15s and 8 to 9m at 60s.

`kconmon-slow` holds `kconmon:node_flaps:count7d`, the completed fast episodes
of a node over 7d (the falling edges, without the ones the agent reports as a
short break or a restart), which `NodeNetworkFlapping` and NodeNetworkDown's
flapping hold both read, and, while
`ClusterNetworkDegraded` is on, `kconmon:cluster_fail:baseline24h`: the median
source's failure share over 24h, from each pair's median over the day sampled
every 30m, pairs into a node that failed most of the day left out.

Until the daily baseline has a usable sample, the last hour at 5m
steps stands in. The fallback and daily pairs with under 12h of
samples skip cluster degradation. At least half the nodes with UDP
degradation also triggers the cluster condition. Once armed, it follows
affected nodes for up to 30m after the condition last held.

In `kconmon-records`, `kconmon:pair_loss:median15m` and
`kconmon:node_degraded:ratio` precede `kconmon:cluster_degraded:bool`
(source failures or half the nodes). After the cluster alert,
`kconmon:node_degraded_owner:state` assigns 0 quiet, 1 local or 2 held
by the cluster. Then `kconmon:cluster_degraded_hold:bool` gives 0 off,
1 condition or 2 armed. `kconmon:node_tcp_degraded:ratio` tracks the
affected outbound share when TCP and ICMP run.

With uplink enabled, `kconmon:uplink_loss:ratio` in `kconmon-verdicts`
gives fast loss by node and kind (gateway, anchors, near, far). Anchors
use the second-highest loss or the only measured anchor. In `kconmon-slow`,
`kconmon:uplink_base:ratio` is the daily median from at least 24 half-hour
steps. `kconmon:uplink_locus:code` in `kconmon-records` identifies the likely
location per node only when one can be inferred. See
[location codes](https://esdmitrii.github.io/kconmon-ng/reference/alerts/#how-to-read-an-alert).

Two more records in `kconmon-records` track partial recovery.

- `kconmon:tcp_wide_tail:bool` per destination is 1 failing, 0.5 carried
  during agent downtime or 0 clear. The cluster TCP, unresponsive agent
  and pair TCP rules use it.
- `kconmon:dns_failing:state` per node, host and resolver is 2 for
  intermittent failure, continued loss or a gap, 1 for the dense hold
  alone and 0 otherwise. Both DNS rules read it; DNSChecksFailing counts a 2
  only while a lookup of that node, host and resolver arrived within the gap
  bridge.
- `kconmon:node_fast_loss:ratio` per node and direction (`source_node` or
  `destination_node` kept) is the share of the node's pairs past
  `nodeNetworkDegraded.lossFloor` for max(2m, fast window). DNSChecksFailing
  and ExternalChecksFailing read it for their order check against the last
  healthy target evaluation, so the pair matrix stays out of their history.
- `kconmon:external_cluster:count` per target is the count of failing sources
  while the cluster share holds, and `kconmon:external_healthy:time` per node
  and target the evaluation time while the target's share was at most half the
  threshold. ExternalChecksFailing and ExternalTargetDown read the history
  from these and keep the newest evaluation inline: a rule hole that
  coincides with the event the history is about leaves no history for its
  span.
- `kconmon:agent_starving:bool` per node is 1 while one starvation gauge of
  the agent is above its threshold in the window or its bridged reading
  (a source that misses scrapes keeps the reading for 10m), and
  `kconmon:agent_starved:bool` that held for KconmonAgentStarved's lag. The
  first explains TCPChecksFailing toward the node. NodeNetworkDegraded uses
  sustained starvation across the scrape-gap bridge and the held
  `kconmon:agent_starved:bool` record. The starvation records render only
  while KconmonAgentStarved is on.

`kconmon:external_agent_lost:bool` reads back its last sample over
the gap bridge plus an evaluation until a healthy leader supplies
fresh facts. When PairNetworkDown is enabled, a sustained unexplained pair outage keeps both ends
out of KconmonAgentNotReporting until one scrape window after recovery.

PairNetworkDown bridges missing fast verdicts only after sufficient
positive samples (about 2m at defaults). The latest TCP-only verdict
per checker protects KconmonAgentUnresponsive across scrape gaps.
Keep `probe_intended` in custom scrape filters for KconmonRecordsMissing.

A pair with no probes normally has no record. PMTU can retain its
30m verdict through a node outage. A pair whose source agent was
starving for CPU within the record's window (its scheduling latency, throttling
or CPU pressure above `prometheusRule.kconmonAgentStarved`) has none either:
an agent that cannot run times out on healthy peers. Probes into a starving
node from healthy sources still count.

With TCP, ICMP and UDP enabled, `NodeNetworkDown` also counts a pair
that alternated between up and down with sustained heavy UDP loss (median above two thirds, latest
above half). TCP failures for any one reason (`timeout`, `unreachable`
or `refused`) and ICMP failures must each exceed
20% of the expected probes in the fast window for that direction and
zone pair. This affects the directional share only. It leaves the required
number of peers and the individual pair verdict unchanged.
At 1m resolution with `ClusterNetworkDegraded` enabled, a single degraded
node can clear its warning on seven consecutive minutes of complete
loss-free UDP measurements when fast records lag.

The node episode is the fast verdict `NodeNetworkFlapping` counts. It is per
direction, so a cut of a node's ingress alone is a full majority, and strictly
above half: at three nodes a stalled peer is exactly half of each healthy
node's pairs. At a 15s scrape every break of 30s or more is an episode and one
of 20s or less rarely is; at 60s, from 2m.

With `config.checkers.icmp.enabled=false` the network verdicts rest on TCP
timeouts and unreachables alone (refused could be a dead agent), so a TCP filter
that drops reads as a dead path, and `pair_tcp_only_down` is not rendered; with
TCP off they rest on lost pings.
`agent.metrics.detail=zone-only` exports no pair series. Uplink records can still be present.
NOTES says so in each case.

Many alerts read verdict records over two evaluations
(`max_over_time(<record>[1m:30s])` at 30s), because vmalert writes records back
through remote write and sees them only after `-search.latencyOffset`; records of
`kconmon-slow` are read with `last_over_time(<record>[2 × slowInterval + evalDelay])`,
`prometheusRule.evalDelay` being vmalert's `-rule.evalDelay` (30s by default; set
it if you run that flag or `-search.latencyOffset` off its default). Every alert carries
`severity`, `scope` (`cluster`, `zones`, `nodes`, `node`, `pair`, `target`,
`agent` or `self`) and `namespace`, plus `prometheusRule.additionalLabels` and
its own `labels`.

| Rule | Fires when | Values key | Tunables |
| --- | --- | --- | --- |
| `ClusterNetworkDown` | at least max(3, 30% of N) nodes each with more than half of their inbound pairs down (two checkers or more), or more than half of the pairs from nodes not down themselves (two such nodes or more), or 30% of the pairs touching no such node (three sources or more), raw verdicts without attribution, new nodes left out; not when `ZonePartition` explains it (pairs within zones mostly up); once held for `for`, it holds for two fast windows while one node fewer than the floor stays past `holdInboundShare`; for 2m. One series. Also when Prometheus reaches one agent only that sees more than `pairsShare` of its pairs down, while at least max(`minNodes`, `nodesShare` × N) agents, N the nodes the controller expects an agent on, are held lost on Ready nodes for 1m (2m30s at 60s): the summary says `view from one node, start with <node>`. A firing NodesUnreachable hands over at cluster onset. Earlier independent node pages continue | `prometheusRule.clusterNetworkDown` | `inboundShare` `0.5`, `holdInboundShare` `0.4`, `minNodes` `3`, `nodesShare` `0.3`, `pairsShare` `0.5`, `spreadShare` `0.3`, `for` `2m`, `severity` `critical` |
| `ClusterNetworkDegraded` | at least half the nodes show UDP degradation or, at half the sources or more, the source's median pair failed at least 10% of its probes over the fast window and 20 times `kconmon:cluster_fail:baseline24h`; pairs that are down or fail TCP alone, and pairs of a node in a fast episode or with a failed agent scrape within the window, left out; not under `ClusterNetworkDown` or `ZonePartition`; for 2m | `prometheusRule.clusterNetworkDegraded` | `failShare` `0.1`, `baselineFactor` `20`, `sourcesShare` `0.5`, `for` `2m`, `severity` `warning` |
| `ZonePartition` | at least half of the cross-zone pairs of a zone pair down (lost nodes count), from two sources towards two destinations or more, and the pairs the other way down or without a verdict; nodes without a zone label are no zone; once held for `for`, a zone pair holds for two fast windows while `holdThreshold` stays down both ways; for 2m. One series; once chosen, keeps the event until within-zone failure exceeds `pairsShare + 0.1` and ClusterNetworkDown fires | `prometheusRule.zonePartition` | `threshold` `0.5`, `holdThreshold` `0.4`, `for` `2m`, `severity` `critical` |
| `NodesUnreachable` | at least two nodes at once in the `NodeLost` or `NodeNetworkDown` condition (before their `for`), whether those alerts are on or not; not under `ClusterNetworkDown` or `ZonePartition`; for 2m, plus half the fast window and a resolution where its count makes one of those plausible. One series; the two node alerts stay quiet under it | `prometheusRule.nodesUnreachable` | `minNodes` `2`, `for` `2m`, `severity` `critical` |
| `NodeLost` | the node's agent is lost and the node NotReady; where the controller says nothing about the node, its agent is not scraped and more than half of at least min(3, N-1) checkers cannot reach it; quiet for maintenance the leader recorded (a cordon that began before the incident; a cordon after the hang changes nothing) or a recorded departure. The configured 2m hold adds the larger of resolution and one evaluation | `prometheusRule.nodeLost` | `threshold` `0.5`, `minPeers` `3`, `for` `2m`, `severity` `warning` |
| `NodeNetworkDown` | more than half of the node's pairs in one direction down (attributed, at least min(3, N-1) checkers; held above `holdThreshold`, however long, once the strict verdict has held for `for`, `forWhenFlapping` on a flapping node, outside a `NodeLost` condition) while its agent is registered or scraped, or its agent lost while the node stays Ready and peers cannot reach it (not with ICMP off); never in maintenance (cordoned and NotReady; a cordon alone is none) or with the agent departed; an agent restart holds it back only if it did not hold before, and a node whose agent restarted inside it keeps it (egress) while the agent is scraped but cannot register (`kconmon:node_down_restart:bool`); for 5m, 15m on a flapping node | `prometheusRule.nodeNetworkDown` | `threshold` `0.5`, `holdThreshold` `0.4`, `minPeers` `3`, `for` `5m`, `forWhenFlapping` `15m`, `severity` `critical` |
| `NodeUplinkDegraded` | Gateway or anchor loss above the baseline while peer traffic stays healthy. One egress page when at least half the reporting nodes qualify, two or more | `prometheusRule.nodeUplinkDegraded` | `for` `3m`, `floor` `0.02`, `youngFloor` `0.06`, `baselineFactor` `3`, `severity` `warning` |
| `NodeNetworkDegraded` | UDP loss over 15m above the zone and covered pair bars, or outbound TCP failing to over half the peers with pings answering unless the agent or fleet verdict explains it. UDP enters above 1.2× on over half, stays above 0.8× on over 40%. During widespread loss use 0.8×, over 40% to enter excluding losses into members and over half to stay; the entry bar alone drops to 0.8× for every node once the typical pair loses more than 0.8 × `lossFloor`. Quiet while the node's agent starves (`kconmon:agent_starving:bool`). | `prometheusRule.nodeNetworkDegraded` | `lossFloor` `0.02`, `baselineFactor` `5`, `threshold` `0.5`, `minPeers` `3`, `ownBaselineFactor` `2`, `for` `2m` (1m at resolution ≥1m), `severity` `warning` |
| `NodeNetworkLossChronic` | after 12h of coverage per pair, more than half of the node's pairs (both directions, `minPairs` at least) lost more than `floor` of their UDP packets over the day (the median of the quarter-hour windows that lost less than half) and more than `baselineFactor` times their zone pair's usual loss; held while more than 0.4 of the pairs stay above 0.8 x `floor`; for 1h | `prometheusRule.nodeNetworkLossChronic` | `floor` `0.0025`, `baselineFactor` `3`, `minPairs` `3`, `for` `1h`, `severity` `warning` |
| `NodeNetworkFlapping` | `episodes` fast network episodes or more in 7d (more than half of the node's pairs in one direction down for at least 30s at 15s, 2m at 60s); an episode that ends with the agent younger than 6m30s (a reboot, crash or rollout), inside a cluster or zone condition, or with more than half of the cluster in an episode does not count, nor does one the node's own agent reports as a short break under `agent.flap.minBreakRounds` (a CNI rollout); not held back by the upper alerts; for 0s. `enabled: false` leaves `NodeNetworkDown`'s flapping hold working | `prometheusRule.nodeNetworkFlapping` | `episodes` `3`, `for` `0s`, `severity` `warning` |
| `NodePathMTUBlackHole` | at least `nodeShare` of the node's probed paths as a source, two at least, lose full-size probes with no ICMP frag-needed (the `PathMTUBlackHole` arms), paths of a zone pair in a black hole within 10m left out; also when `sizeOutlier` detects paths below the source zone reference. Quiet under `ClusterNetworkDown`/`ZonePartition`; for 5m. It silences `PathMTUBlackHole` on the node's pairs | `prometheusRule.pathMtuBlackHole` (shared) | `nodeShare` `0.5`, and the `PathMTUBlackHole` knobs |
| `PairNetworkDown` | one direction of a pair down (TCP timeouts, refused or unreachable with pings lost, `kconmon:pair_down:bool`) for 3m, held on the slow pair verdict once fired; not while either end explains it (in the `NodeLost` or `NodeNetworkDown` condition or a fast episode, held by `NodeNetworkDown` above `holdThreshold`, lost, departed, cordoned while NotReady, newly joined) or its loss is the node's (`NodeNetworkDegraded`), nor under `ClusterNetworkDown`/`ZonePartition`; `for` at least 60s + three evaluations | `prometheusRule.pairNetworkDown` | `for` `3m`, `severity` `warning` |
| `TCPChecksFailing` | TCP probes on one direction of a pair fail, any reason, while the pings answer (`kconmon:pair_tcp_only_down:bool`, bar `verdicts.tcpOnlyShare`), for 3m. Quiet for widespread outbound TCP failure at the source, towards a down or starved agent or one in `KconmonAgentUnresponsive`'s verdict, under `TCPProbesFailingClusterWide` (its pending included), or where an end explains the pair as for `PairNetworkDown` (a node `NodeNetworkDown` holds above `holdThreshold` explains only its down pairs). The 2.5.2 `threshold` is gone: a value other than its old default 0.05 fails the render | `prometheusRule.tcpChecksFailing` | `for` `3m`, `severity` `warning` |
| `UDPLossHigh` | more than `threshold` of UDP echoes lost over the fast window on one direction of a pair (packet counters) while the pair is not down and TCP works, for 3m; once the loss averaged over `for` passed `threshold`, held while it stays above `holdThreshold`; quiet as `TCPChecksFailing`, and for an end in `NodeNetworkDegraded` or with most of its pairs lossy | `prometheusRule.udpLossHigh` | `threshold` `0.5`, `holdThreshold` `0.4`, `for` `3m`, `severity` `warning` |
| `PathMTUBlackHole` | more than `threshold` of path MTU probes on a pair lose the full-size datagram with no ICMP frag-needed over 10m, or more than `sustainedThreshold` of them over 30m, at least two, with one in the last 10m (a black hole on one of several ECMP paths); not while its source is in `NodePathMTUBlackHole` or its zone pair in `ZonePathMTUBlackHole` within 10m, or under `ClusterNetworkDown`/`ZonePartition`; for 5m (never under `config.checkers.pmtu.interval` + resolution + `evaluationInterval`); the value is the failed share of the probes | `prometheusRule.pathMtuBlackHole` | `threshold` `0.5`, `sustainedThreshold` `0.1` (`1` turns the 30m arm off), `nodeShare` `0.5` and `zoneShare` `0.5` (the node and zone forms), `for` `5m`, `severity` `warning` |
| `ZonePathMTUBlackHole` | at least `zoneShare` of a zone pair's probed paths lose full-size probes, from two sources or more towards two destinations or more; under `agent.metrics.detail=zone-only` the zone family's failure ratio (`<prefix>_zone_pmtu_results_total`) with the `PathMTUBlackHole` arms; not under `ClusterNetworkDown`/`ZonePartition`; for 5m. It silences `PathMTUBlackHole` and `NodePathMTUBlackHole` inside it | `prometheusRule.pathMtuBlackHole` (shared) | `zoneShare` `0.5`, and the `PathMTUBlackHole` knobs |
| `TCPProbesFailingClusterWide` | at least `threshold` of all probed pairs fail TCP while the pings answer, from two sources and towards two destinations at least: a policy on the probe port over the whole cluster; pairs towards a down agent left out; once held for `for`, it holds for two fast windows while `holdThreshold` still fails, then follows covered destinations still failing to half their checkers; not rendered with ICMP off; for 2m. One series; `KconmonAgentUnresponsive`, `TCPChecksFailing` and `UDPLossHigh` stay quiet under it, its pending included | `prometheusRule.tcpProbesFailingClusterWide` | `threshold` `0.5`, `holdThreshold` `0.4`, `for` `2m`, `severity` `warning` |
| `DNSFailingClusterWide` | at least half of the nodes with a registered agent (the nodes reporting DNS while the controller exports nothing), two or more, fail one name with one resolver as `DNSChecksFailing` counts a node, its node in `NodeLost`/`NodeNetworkDown` left out; once held, it stays while any node fails, up to the node hold plus a fast window and an evaluation after the share last held; not under `ClusterNetworkDown`/`ZonePartition`. One series per name and resolver | `prometheusRule.dnsFailingClusterWide` | `nodesShare` `0.5`, `for` `2m`, `severity` `warning` |
| `DNSChecksFailing` | the node failed more than 5% of its queries of one name with one resolver over the fast window at half the evaluations of `for`, and more than 2.5% at every one, or intermittent failures exceeded 5% over 10m (15m at 60s); `for` is never less than the fast window + 60s + a resolution (2m15s at 15s, 6m at 60s); not when `DNSFailingClusterWide` explains it, nor for a node in `NodeLost`/`NodeNetworkDown`, under `ClusterNetworkDown`/`ZonePartition` or with a starving agent | `prometheusRule.dnsChecksFailing` | `threshold` `0.05`, `for` `3m`, `severity` `warning` |
| `ExternalTargetDown` | at least half of the sources probing the target, two or more, fail it as `ExternalChecksFailing` counts a source; the latch and exclusions of `DNSFailingClusterWide`. One series per target | `prometheusRule.externalTargetDown` | `sourcesShare` `0.5`, `minSources` `2`, `for` `2m`, `severity` `warning` |
| `ExternalChecksFailing` | dense hold at 10% (5% held), per source and external target; not when `ExternalTargetDown` explains it. Empty probe windows count zero. Recent source UDP loss can delay both node target alerts | `prometheusRule.externalChecksFailing` | `threshold` `0.1`, `for` `3m`, `severity` `warning` |
| `KconmonAgentUnresponsive` | at least half of the node's checkers, min(3, N-1) or more, fail TCP to it while their pings pass (`kconmon:pair_tcp_only_down:bool`); not while its pod is pending, crashlooping or gone, its agent lost, absent or departed within 4m (7m at 60s) unless the alert had held for `for` before (a liveness kill of an overloaded agent that paged is no recovery), or it starves; not once `KconmonAgentsMissing` holds the node; not for a node in `NodeLost`/`NodeNetworkDown`, under `ClusterNetworkDown`/`ZonePartition` or `TCPProbesFailingClusterWide`; not rendered with ICMP off; for 3m, not under 1.5 x `config.controllerAgentTtl` + 30s | `prometheusRule.kconmonAgentUnresponsive` | `threshold` `0.5`, `minPeers` `3`, `for` `3m`, `severity` `warning` |
| `KconmonAgentsMissing` | the agent pod pending, crashlooping, not ready (agent not registered) or absent for most of 15m counting only Ready evaluations, or the agent lost for 10m with the node Ready and in no fast episode; not for a node in `NodeLost`/`NodeNetworkDown` or under `ClusterNetworkDown`/`ZonePartition`; one series for the cluster at half the expected agents, held while any node is still missing; a crashloop holds until about 6m after its last restart, a lone restart does not; for 1m, at most half the shorter window | `prometheusRule.kconmonAgentsMissing` | `podWindow` `15m`, `lostFor` `10m`, `clusterShare` `0.5`, `for` `1m`, `severity` `warning` |
| `KconmonAgentNotReporting` | the agent registered at the controller (in-cluster or external) without one successful scrape in 10m; the same exclusions; one series for the cluster at half the registered agents, held the same way; for 1m | `prometheusRule.kconmonAgentNotReporting` | `notScrapedFor` `10m`, `clusterShare` `0.5`, `for` `1m`, `severity` `warning` |
| `KconmonAgentStarved` | one of the agent's CPU gauges above its threshold within every fast window (at most max(4m, resolution + 30s)); the same exclusions; one series for the cluster at half the agents, held the same way; a source with no latency sample in the window keeps its reading for max(`for`, gap bridge); for 10m (at least 1m30s + that window) | `prometheusRule.kconmonAgentStarved` | `schedLatencyP99` `0.1`, `throttledRatio` `0.5`, `pressureRatio` `0.5`, `clusterShare` `0.5`, `for` `10m`, `severity` `warning` |
| `KconmonControllerDown` | no controller reported leader over the last factBridge while every controller target scrapes; for 5m (at least gapBridge - factBridge + 30s) | `prometheusRule.kconmonControllerDown` | `for` `5m`, `severity` `warning` |
| `KconmonControllerNotScraped` | no leader in sight and a controller target that failed a scrape within for + factBridge; not under `ClusterNetworkDown`/`ZonePartition`; for 5m, the same floor | `prometheusRule.kconmonControllerNotScraped` | `for` `5m`, `severity` `warning` |
| `KconmonRecordsMissing` | No pair verdict or, with ClusterNetworkDown enabled, neither node nor cluster verdict for 6m (7m30s at 60s), with two or more scraped agents free of starvation throughout and two samples of a planned probe in the fast window | `prometheusRule.kconmonRecordsMissing` | `for` `1m`, `severity` `critical` |
| `KconmonControllerDegraded` | the leader degraded (any reason), an informer unsynced for a factBridge, or state ConfigMap errors in the last max(2m, 2 x resolution + 1m); one series, the reasons in its summary; for 5m | `prometheusRule.kconmonControllerDegraded` | `for` `5m`, `severity` `warning` |
| `KconmonExternalAgentDown` | an external agent lost at the controller (`node_agent{external="true",state="lost"}`), the last word held until a healthy leader reports again; one series for the cluster at half the external agents registered or lost, held the same way; for 5m (at least 1m) | `prometheusRule.externalAgentDown` | `clusterShare` `0.5`, `for` `5m`, `severity` `warning` |
| `KconmonConsoleDown` | the console (`<prefix>_console_build_info` of the release's namespace) scraped on fewer than half of the scrapes over 2 x (5m + 2 x resolution) and over max(3m, 3 x resolution); not while the node the console ran on is in `NodeLost`/`NodeNetworkDown` or was NotReady within 5m + 2 x resolution, or under `ClusterNetworkDown`/`ZonePartition`; for 2m. The console alerts render with `console.enabled`, this one with `enabled` unset only while `serviceMonitor.enabled` scrapes the console | `prometheusRule.kconmonConsoleDown` | `for` `2m`, `severity` `warning`, `enabled` unset |
| `KconmonConsoleIngesterDisconnected` | no console replica holds the controller's event stream over the fast window and a scrape while the controller has a leader; for 5m | `prometheusRule.kconmonConsoleIngesterDisconnected` | `for` `5m`, `severity` `warning` |
| `KconmonConsoleStoreErrors` | at least 10 failed database queries over 5m (cancelled ones are not failures), held down to half once met; for 10m, at least the window + 1m | `prometheusRule.kconmonConsoleStoreErrors` | `window` `5m`, `minErrors` `10`, `errorShare` `0` (no share bar), `for` `10m`, `severity` `warning` |
| `KconmonConsoleWebhookDeliveryFailing` | per endpoint: its last delivery failed after all retries, until its next success; a failure while `ClusterNetworkDown`/`ZonePartition` held stays quiet to the next delivery; for 1m | `prometheusRule.kconmonConsoleWebhookDeliveryFailing` | `for` `1m`, `severity` `warning` |

`ZonePathMTUBlackHole` counts the per-pair paths of a zone pair; under
`agent.metrics.detail=zone-only`, with no per-pair series, it reads the
zone-level family (`<prefix>_zone_pmtu_results_total`), which the agents
aggregate at the source. The node and zone forms silence `PathMTUBlackHole` on
the paths they explain, so one hole pages once.

Every rule takes `enabled` (`true` by default)
alongside the tunables above; `NodePathMTUBlackHole` and
`ZonePathMTUBlackHole` follow `pathMtuBlackHole.enabled`.
Setting one to `false` removes exactly that rule and nothing else. A `threshold`
is a ratio in `0.0-1.0` and is interpolated into the alert's own annotation text,
so a retuned rule still describes itself correctly.

A `threshold` may be written as a number (`0.25`) or as a string (`"0.25"`) and
renders identically either way — `helm --set` types only integers, booleans and
null, so `--set prometheusRule.udpLossHigh.threshold=0.25` arrives as a string
and must keep working:

```bash
helm upgrade --install kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  --set serviceMonitor.enabled=true \
  --set prometheusRule.enabled=true \
  --set prometheusRule.udpLossHigh.threshold=0.25
```

```yaml
prometheusRule:
  enabled: true
  resolution: 1m         # VictoriaMetrics: max(scrape, -dedup.minScrapeInterval)
  additionalLabels:
    team: network
  udpLossHigh:
    threshold: 0.25      # page earlier on UDP loss
    severity: critical
    labels:
      jsm: "true"        # this rule only
  externalChecksFailing:
    enabled: false       # not running external checks
  additionalRules:
    - alert: MyOwnRule
      expr: up{job="kconmon-ng"} == 0
      for: 1m
      labels: {severity: page}
      annotations: {summary: custom}
```

`prometheusRule.additionalRules` is appended to the `kconmon-alerts` group
verbatim — nothing in it is rewritten, so write metric names with whatever `config.metricsPrefix` you
actually run.

### Annotations name the pair

Every rule annotates with the labels its own series carry, so a notification
names the failing pair (or zone pair), direction and measured value instead of
repeating one generic sentence per firing series:

| Rule | Annotation identifies |
| --- | --- |
| `ClusterNetworkDown` | share of pairs down and the nodes counted, up to five in `summary`; `nodes`: all of them |
| `ClusterNetworkDegraded` | failed share and source count, or held node count and up to five names |
| `ZonePartition` | the zone pairs, each once (three, then "+N more"), and the share of cross-zone pairs down; `zones`: every zone pair |
| `NodesUnreachable` | how many nodes, up to five named in `summary`; `nodes`: all of them |
| `NodeLost` | the node |
| `NodeNetworkDown` | the node; `direction`: ingress, egress, both, or a dead pod network |
| `NodeUplinkDegraded` | affected node and uplink loss, or egress loss and the affected nodes |
| `NodeNetworkDegraded` | the node and loss percentage or count of peers failing TCP |
| `NodeNetworkLossChronic` | the node, its median daily UDP loss % |
| `NodeNetworkFlapping` | the node, episodes in 7d |
| `NodePathMTUBlackHole` | node and failed share, or smallest MTU, zone reference and path count |
| `PairNetworkDown` | source → destination node |
| `TCPChecksFailing` | source → destination node |
| `UDPLossHigh` | source → destination node, loss % |
| `PathMTUBlackHole` | source → destination node, share of probes that lost the full size |
| `ZonePathMTUBlackHole` | source → destination zone, share of probes that lost the full size; `investigateUrl` deep link |
| `TCPProbesFailingClusterWide` | one series for the cluster, share of pairs failing TCP, up to five names and the full `nodes` list |
| `DNSFailingClusterWide` | queried `host`, `resolver`, how many nodes fail it, up to five names and the full `nodes` list |
| `DNSChecksFailing` | the node, queried `host`, `resolver`, failed % |
| `ExternalTargetDown` | `target`, how many sources fail it, up to five names and the full `nodes` list |
| `ExternalChecksFailing` | source node → `target`, failed % |
| `KconmonAgentUnresponsive` | the node, share of its checkers failing TCP |
| `KconmonAgentsMissing` | the node; or for the cluster, how many, up to five named in `summary`, `nodes`: all of them |
| `KconmonAgentNotReporting` | the node; or for the cluster, as `KconmonAgentsMissing` |
| `KconmonAgentStarved` | the node |
| `KconmonExternalAgentDown` | the external agent (its name in `node`) |
| `KconmonControllerDown`, `KconmonControllerNotScraped` | nothing to identify: one series for the controller, the wait in `summary` |
| `KconmonControllerDegraded` | the degraded reasons the leader reports |
| `KconmonConsoleDown`, `KconmonConsoleIngesterDisconnected` | one series for the console; the window in `summary` |
| `KconmonConsoleStoreErrors` | failed share of the console's queries over the window |
| `KconmonConsoleWebhookDeliveryFailing` | the endpoint's id |

The series already carry the peer label set (`source_node`,
`destination_node`, `source_zone`, `destination_zone`). An annotation that omits
them turns N distinct broken links into N byte-identical notifications, and the
operator cannot tell which link, which direction, or how bad. `$labels` costs
nothing and answers all three. DNS and external checks are not pair-scoped —
their series carry `host`/`resolver` and `target` instead of a destination,
which is why those annotations name a resolver or a target rather than a peer.

`ZonePathMTUBlackHole` also annotates `investigateUrl`, a **console-relative** deep
link (`/investigate?kind=zone-pair&scope=<source>-><destination>`) into the
Investigate page scoped to the firing zone pair. Relative because the chart
cannot know the console's external URL — ingress is optional — so a
notification template prepends its own console origin; the console normalises
the typeable `->` into its canonical pair arrow.

### Why a ratio, not a rate

The three `*ChecksFailing` rules compare a **failure ratio** —
`rate(fail) / rate(all results)` for the same pair — rather than
`rate(fail) > 0`. A raw rate stays positive for the whole window after one flaky
probe, so it reported "a probe failed recently" instead of "this link is
unhealthy". The ratio keeps a single failure inside a healthy stream below the
threshold while a genuinely broken link crosses it immediately. Thresholds are
5% in-cluster (TCP, DNS) and 10% for external targets, which cross networks the
cluster operator does not run and where a stricter bound would page on somebody
else's packet loss.

The denominator deliberately selects the metric family with **no** `result`
selector, so a third `result` value added later widens the denominator instead
of silently skewing the ratio.

A pair that has never failed has no `{result="fail"}` series, so the division
produces no sample for it and the rule stays silent rather than materialising a
zero for every pair in the mesh.

### Removed in 3.0.0

| 2.x rule | Replaced by | Values blocks to tune instead |
| --- | --- | --- |
| `NodeUnreachable` | `NodeLost` (the node is dead or cut off whole), `NodeNetworkDown` (the node is up, its network is not) | `nodeLost`, `nodeNetworkDown` |
| `NodeIsolated` | `NodeNetworkDown` | `nodeNetworkDown` |
| `PairWentSilent` | `PairNetworkDown`, `KconmonAgentsMissing` | `pairNetworkDown`, `kconmonAgentsMissing` |
| `ZoneChecksFailing` | `ZonePartition` | `zonePartition` |
| `ZoneLossHigh` | `ZonePartition`, `NodeNetworkDegraded` | `zonePartition`, `nodeNetworkDegraded` |

There is no automatic carry-over: a removed block that differs from its 2.5.2
defaults (`enabled: false` included) fails the render, naming the alerts that
replace it; a block equal to the defaults, as a `--reuse-values` upgrade from
2.5.2 carries, is accepted and ignored.

### Self-monitoring

The agent and self alerts watch kconmon-ng itself, so a monitor that goes
quiet pages you instead of looking healthy. Since 3.0.0 they work per node
from the leader's presence gauges (`<prefix>_node_agent`,
`<prefix>_node_agent_pod`) and the agents' `up{node}`, not from the
registered and expected counts, and they also work with
`controller.leaderElection=false`, where the single replica runs the
informers and reports itself leader. No controller data means "unknown",
never "all fine": the presence-based alerts go quiet and the controller's
own alerts page. The counts (`<prefix>_controller_expected_agents`,
`registered_agents`, `external_agents`) stay for dashboards. Every alert
and its limits:
[Alert runbooks](https://esdmitrii.github.io/kconmon-ng/reference/alerts/#agent).

### Metric prefix

Built-in rule expressions print `config.metricsPrefix` directly, so a custom
prefix renders correctly with no rewriting. Annotations deliberately do not name
metrics, since prose is not rewritten either. The Grafana dashboards in
`dashboards/` are rewritten AT RENDER TIME: `dashboards.enabled` substitutes
`kconmon_ng_` for `<config.metricsPrefix>_` in every panel, so the shipped JSON
must keep the literal `kconmon_ng_` prefix and must NOT be hand-edited — this
paragraph used to say the opposite and sent operators off to edit that JSON by
hand, and a fork of it would then trip `make dashboards-check`.

### `prometheusRule.rules` is removed

The pre-1.12 shape — a full list of rule objects — **replaced every built-in
rule** and silently discarded the per-rule knobs beside it. 2.0.0 removes it, and
a values file that still sets it fails the render with this paragraph's advice.

To migrate: drop the entries that are just the built-ins, move genuinely custom
rules to `additionalRules` (rewriting their metric names to your real prefix),
and express threshold/severity changes through the per-rule knobs.

### Two different `PrometheusRule` objects

`prometheusRule.enabled` and `console.alerting.enabled` are two different things
and neither implies the other. The former renders the static object described
here, from the chart, edited in Git. The latter lets operators build rules in
the Console UI, stores them in PostgreSQL and reconciles them into a *separate*,
console-owned `PrometheusRule` object. Run both, either, or neither.

## The stack around it: bring your own

The chart installs the **monitor** — agent, controller, console — and nothing
else. PostgreSQL, a Redis-compatible bus and Prometheus are infrastructure this
chart *consumes*: a cluster has one of each, shared by everything in it, and a
product chart is the wrong owner for them. There are no subcharts and no
`helm dependency` step.

Each is one connection string:

| What | How you configure it | Empty means |
| --- | --- | --- |
| PostgreSQL | `database.existingSecret` → a Secret holding a `postgres://` DSN | in-memory console: no history, no incidents, no local/oidc auth |
| Redis-compatible bus | `redis.existingSecret` → a Secret holding a `redis://` DSN | in-process bus, and `console.replicas` must be 1 |
| Prometheus | `console.prometheus.url` | the matrix, Metrics and PromQL pages answer 503 |

So any provider works: CloudNativePG, Percona, Zalando, RDS, Cloud SQL, a plain
StatefulSet; Valkey, Redis, a sentinel-fronted pair, ElastiCache. The DSN carries
the host, the credentials, the database number and TLS (`rediss://`,
`postgres://…?sslmode=verify-full`), so the chart never has to model any of it.

### The stack this chart is tested against

Nothing here is required — it is what CI and the maintainer's own cluster run,
written down so "it works on our stack" is a checkable claim rather than a
promise:

**PostgreSQL — [CloudNativePG](https://cloudnative-pg.io/).** Install the
operator once per cluster, then a `Cluster` per application:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: kconmon-db
spec:
  instances: 2
  storage:
    size: 10Gi
```

CNPG publishes the DSN itself, in a Secret named `<cluster>-app` under the key
`uri` — point the chart straight at it:

```yaml
database:
  existingSecret: kconmon-db-app
  existingSecretKey: uri
```

**Bus — [valkey-helm](https://github.com/valkey-io/valkey-helm)** (the official
Valkey chart). A single instance is plenty; nothing on this bus is durable, so
persistence can stay off:

```yaml
# values for the valkey chart, installed as its own release
fullnameOverride: kconmon-valkey
replica:
  enabled: false
auth:
  enabled: true
  usersExistingSecret: kconmon-redis-credentials
  aclUsers:
    default:
      permissions: "~* &* +@all"
      passwordKey: password
metrics:
  enabled: true
  serviceMonitor:
    enabled: true
```

Then give the console a DSN pointing at it:

```bash
kubectl create secret generic kconmon-redis-dsn \
  --from-literal=console-redis-dsn="redis://default:$PASSWORD@kconmon-valkey:6379"
```

```yaml
redis:
  existingSecret: kconmon-redis-dsn
```

**Prometheus — [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts).**
`serviceMonitor.enabled` and `prometheusRule.enabled` render objects for its
operator; `console.prometheus.url` points the data pages at the server.

## Batteries: what the chart sets up for you

| Thing you need | How you get it | Manual work left |
| --- | --- | --- |
| Grafana dashboards | `dashboards.enabled=true` renders them as ConfigMaps with the `grafana_dashboard` sidecar label, or as grafana-operator `GrafanaDashboard` objects with `dashboards.kinds={GrafanaDashboard}` (`dashboards.grafanaDashboard.*` for the instance selector, folder UID and resync) | none, if you run the Grafana sidecar or the grafana-operator |
| GeoLite2 databases | `console.mtr.enrichment.geoip.mode=auto` runs the official `maxmind/geoipupdate` sidecar | supply MaxMind credentials once |
| PostgreSQL | yours, by DSN (`database.existingSecret`) | run one — CNPG, Percona, RDS… |
| Redis-compatible bus | yours, by DSN (`redis.existingSecret`) | run one — Valkey, Redis, ElastiCache… |
| Secrets | `existingSecret`, or `secret.create` with an injector | none |
| Pod hardening | restricted-PSS defaults for every component, agent included (runAsNonRoot, drop ALL, seccomp RuntimeDefault, read-only root) | none — `net.ipv4.ping_group_range` is a kubelet safe sysctl. If you re-add `NET_RAW` to `agent.securityContext`, or turn on `agent.hostNetwork`, the agent needs a `privileged` namespace or a PSS exemption — `baseline` refuses an added capability and host networking alike, and the DaemonSet is then rejected at admission with nothing in the release marked unhealthy |
| Prometheus / Grafana themselves | **not installed** — external infrastructure | you run them |

### GeoLite2 databases keep themselves current

Hop enrichment needs MaxMind's GeoLite2 ASN and City databases. With
`mode: auto` — which you must set; enrichment ships with `mode: ""` — the chart runs MaxMind's own
`geoipupdate` image as a sidecar on the Console Pod. It downloads both editions
into an `emptyDir` mounted at `/geoip` and re-downloads every
`updateIntervalHours`. No files to stage, no versions to carry by hand.

```yaml
console:
  mtr:
    enrichment:
      enabled: true
      geoip:
        mode: auto
        updateIntervalHours: 24
        reloadInterval: 1h
        secret:
          create: true
          accountId: ${vault:secret/data/example/maxmind#accountId}
          licenseKey: ${vault:secret/data/example/maxmind#licenseKey}
```

Credentials come from a free GeoLite2 account and use the same Secret pattern as
everything else: `existingSecret` (keys `console-maxmind-account-id` /
`console-maxmind-license-key`, both overridable) or the managed `secret:` block
with `accountId` / `licenseKey`, placeholders included.

**A refreshed database is picked up without a restart.** The console's
enrichment reader re-stats the two files every `reloadInterval` and reopens
whichever one changed, swapping it in under a lock so no in-flight lookup ever
reads a closed mmap. A half-written download simply fails to open and is retried
on the next tick, and the previous database keeps serving until then. Set
`reloadInterval: 0` to switch that off, in which case pickup is restart-based.

For an **airgapped** cluster, `mode: volume` keeps the previous behaviour: you
supply an opaque VolumeSource in `geoip.volume` and it is mounted read-only at
`/geoip`. `mode: disabled` turns the geoip sources off entirely.

Paths default to `/geoip/<edition>.mmdb` from `geoip.editions`; set `asnPath` /
`cityPath` only if your files are named differently.

## UX debt: every manual step, fixed or justified

| Point | Verdict |
| --- | --- |
| Grafana dashboards were repo JSON nothing installed — while alert annotations told operators to open them | **fixed** — `dashboards.enabled` |
| GeoLite2 files had to be staged by hand, forever | **fixed** — `geoipupdate` sidecar + hot reload |
| No `NOTES.txt`: nothing told a fresh operator what was still unconfigured | **fixed** — post-install checklist naming only what *this* release left undecided |
| CNPG operator assumed pre-installed | **by design** — the chart installs no infrastructure; the README documents the stack it is tested against |
| Valkey had no managed option beyond a hand-rolled Deployment | **by design** — bring any Redis-compatible server by DSN; the README documents the tested one |
| Secrets all had to pre-exist | **fixed** — `secret.create` with semantic fields |
| Secret key defaults collided in a shared Secret | **fixed** — component-scoped key names |
| `console.prometheus.url` empty ⇒ silent 503 pages | **partly fixed** — `NOTES.txt` calls it out by name at install time. Not auto-detected: a cluster can hold several Prometheis and guessing wrong points the Console at someone else's data |
| Webhook encryption key must be supplied | **justified manual** — auto-generating with `randAlphaNum` + `lookup` looks convenient and is a data-loss trap: `lookup` returns empty during `helm template`, `--dry-run` and any upgrade run without cluster access, so the key silently rotates and every stored webhook secret becomes undecryptable. Keyless is already a supported, documented state |
| Prometheus Operator / Grafana not installed | **justified manual** — a cluster has one monitoring stack, shared by everything; a product chart is the wrong owner |
| CNPG operator + database in one release | **not this chart's problem any more** — install your database however you install infrastructure, then hand the chart its DSN |
| `dashboards/` duplicated into the chart (Helm cannot read outside the chart dir) | **guarded** — `make dashboards-check` and a CI step fail on drift |

## Chart-managed Secrets

Every sensitive value the chart consumes normally lives in a Secret **you**
create and name through `existingSecret`. Each of those consumers also accepts a
sibling `secret:` block that makes the chart render the Secret itself — which is
what lets a secrets injector (the Vault mutating webhook, External Secrets,
SOPS) rewrite placeholder values at admission time.

```yaml
console:
  auth:
    oidc:
      existingSecretKey: console-oidc-client-secret   # the key read AND written
      secret:
        create: true
        name: ""                                      # empty = <release>-console-oidc
        annotations:
          vault.security.banzaicloud.io/vault-addr: "https://vault.example.com:8200"
          vault.security.banzaicloud.io/vault-role: "kconmon-ng-console"
          vault.security.banzaicloud.io/vault-path: "kubernetes"
        labels: {}
        clientSecret: ${vault:secret/data/example/oidc#clientSecret}
```

The block asks for the credential **by name** — `clientSecret`, `dsn`,
`password`, `encryptionKey` — rather than a free-form `stringData` map. That
follows how mature charts shape the same choice: `bitnami/postgresql` exposes
`auth.password` + `auth.existingSecret` + `auth.secretKeys.*`, `bitnami/valkey`
exposes `auth.password` + `auth.existingSecret` +
`auth.existingSecretPasswordKey`, and `grafana` exposes `adminPassword` +
`admin.existingSecret` + `admin.passwordKey`. None of them accept an arbitrary
map, and neither does this chart: a chart that writes keys it never reads cannot
validate anything, and anything the chart does not consume belongs in a Secret
of your own that you point `existingSecret` at.

Field values are rendered verbatim: Helm's delimiters are `{{ }}`, so a
`${vault:...}` placeholder passes through byte-for-byte and reaches the injector
intact. Annotations and labels land on the generated Secret, which is how the
injector is addressed. See
[`ci/console-managed-secrets-values.yaml`](ci/console-managed-secrets-values.yaml)
for a full profile.

### The consumers, their key, and their field

| Consumer | Existing Secret | Key (`existingSecretKey` default) | Create block field |
| --- | --- | --- | --- |
| PostgreSQL DSN | `database.existingSecret` | `console-database-dsn` | `database.secret.dsn` |
| Redis-compatible DSN | `redis.existingSecret` | `console-redis-dsn` | `redis.secret.dsn` |
| Local bootstrap admin | `console.auth.local.existingSecret` | `console-local-admin-password` | `console.auth.local.secret.password` |
| OIDC client secret | `console.auth.oidc.existingSecret` | `console-oidc-client-secret` | `console.auth.oidc.secret.clientSecret` |
| Webhook encryption key | `console.webhooks.existingSecret` | `console-webhooks-encryption-key` | `console.webhooks.secret.encryptionKey` |
| MaxMind credentials | `console.mtr.enrichment.geoip.existingSecret` | `console-maxmind-account-id` / `console-maxmind-license-key` (`…geoip.accountIdKey` / `…licenseKeyKey`) | `console.mtr.enrichment.geoip.secret.{accountId,licenseKey}` |

The key defaults are **component-scoped on purpose**, so one shared Secret can
carry the whole stack's credentials without two components fighting over a
generic `password` or `dsn`. Override `existingSecretKey` to anything you like;
whatever you set is both the key the console reads and the key the create path
writes.

A database that publishes its own DSN Secret needs no create path at all: point
`existingSecret`/`existingSecretKey` at it (CNPG's is `<cluster>-app`, key
`uri`).

### Rules

- **`existingSecret` XOR `secret.create`.** Setting both fails the render with a
  message naming the values path. Setting neither, where the consumer requires
  one, keeps the exact error it raised before.
- **A required field left empty with `create: true` fails the render** naming
  the field. The chart writes exactly the keys it reads, and nothing else.
- **`secret.name` overrides the generated name**; leave it empty for the
  fullname-derived default.
- **Every field is written as a string.** A value YAML reads as a number (a
  MaxMind `accountId` written unquoted) renders as its digits, never as
  `1.234567e+06`.
- The generated Secret is a normal chart resource: `helm uninstall` removes it,
  and its values live in your release. Prefer the create path for *placeholders*
  an injector resolves, not for literal credentials.

## Upgrading to 2.0.0

**No old key is silently honoured.** Every key listed below fails the render with
a message naming its replacement — see
[`templates/_migrations.tpl`](templates/_migrations.tpl). That is the point: a
rename that keeps quietly accepting the old name leaves two names for one setting
in every template, and an operator whose values file still carries the old one
never learns it moved. A rename is only safe when the old name fails.

### The chart installs no infrastructure any more

PostgreSQL and the Redis-compatible bus were subcharts and modes; they are now
two DSNs. Run whatever you already run — CNPG, Percona, RDS, Valkey, a sentinel
quorum, ElastiCache — and hand the chart a Secret holding the URL. See
[The stack around it: bring your own](#the-stack-around-it-bring-your-own) for
the stack this is tested against.

| Removed | Replacement |
| --- | --- |
| `console.database.*` | top-level `database.*` |
| `console.valkey.*` | top-level `redis.*` |
| `database.mode`, `database.cnpg.*` | `database.existingSecret` → a `postgres://` DSN |
| `redis.mode`, `redis.address`, the separate password Secret | `redis.existingSecret` → a `redis://` DSN |
| the `valkey` and `cnpg-operator` subcharts | install them yourself |
| `console.networkPolicy.valkeyEgress` | `console.networkPolicy.redisEgress` |
| `console.networkPolicy.valkeyIngressFrom` | write it where your bus is installed |
| `networkPolicy.cnpgOperatorNamespace`, `…PodLabels` | write it where your database is installed |

### Renamed or removed elsewhere

| Removed | Replacement |
| --- | --- |
| `console.webhooks.encryptionKeySecret.{name,key}` | `console.webhooks.existingSecret` / `existingSecretKey` |
| `console.controller.grpcAddr` | `console.controller.grpcAddress` |
| `pdb.*` | `controller.pdb.*` — it only ever rendered the controller's budget |
| `prometheusRule.rules` | per-rule knobs + `prometheusRule.additionalRules` |

### Breaking: `existingSecretKey` defaults changed

If you rely on a **default** key name inside an existing Secret, set it
explicitly to keep the old value — or rename the key in your Secret. This one
cannot fail loudly: the chart cannot tell a value you set deliberately from the
default it shipped, so a silent coalesce would guess. It is a major bump instead.

| Values key | Old default | New default |
| --- | --- | --- |
| `database.existingSecretKey` | `dsn` | `console-database-dsn` |
| `console.auth.local.existingSecretKey` | `password` | `console-local-admin-password` |
| `console.auth.oidc.existingSecretKey` | `clientSecret` | `console-oidc-client-secret` |
| `console.webhooks.existingSecretKey` | `encryptionKey` | `console-webhooks-encryption-key` |

```yaml
# keep 1.x behaviour verbatim
database:
  existingSecretKey: dsn
console:
  auth:
    local: {existingSecretKey: password}
    oidc: {existingSecretKey: clientSecret}
  webhooks: {existingSecretKey: encryptionKey}
```

**Deliberately not renamed.** `controller.replicaCount` and `console.replicas`
still differ: both are idiomatic Helm, and a key with a non-empty chart default
cannot be coalesced without guessing which of the two the user meant — the cost
is a permanent shim on a hot path for a cosmetic gain. `timeoutMs` keeps its
unit suffix because it is an integer of milliseconds, not a duration string like
every `timeout:` next to it. `url` versus `address` tracks a real difference (a
URL versus `host:port`). The `grpcAddr` key inside the *rendered console config
file* is the application's own schema, not a chart value, and is unchanged.

### GeoIP gained an automated path, opt-in

`console.mtr.enrichment.geoip.mode` is new and defaults to **empty**, which
means: `volume` when a volume or an explicit path is supplied, and `disabled`
otherwise. An upgrade therefore changes nothing on its own — no `geoipupdate`
sidecar appears, no MaxMind egress is needed, and hop enrichment that was off
stays off. Ask for the sidecar explicitly with `mode: auto` plus MaxMind
credentials. If you were mounting your own mmdb files with `geoip.volume`, you
can set `mode: volume` to say so out loud; leaving it empty keeps exactly the
old behaviour:

```yaml
console:
  mtr:
    enrichment:
      geoip:
        mode: volume        # was implicit before 2.0.0
        volume: {persistentVolumeClaim: {claimName: geolite2}}
```

Rendering fails fast either way — `mode: volume` with no volume, or `mode: auto`
with no MaxMind credentials — rather than starting a console with geoip silently
off.

### values.yaml was regrouped

The file is now nine numbered sections: naming, shared config, database, redis,
agent, controller, console, observability, kubernetes. The two infrastructure
blocks sit at the top level ahead of the components that consume them, rather
than nested under `console:` — you configure a database whether or not the
console is on, and `console.database.*` said otherwise. YAML key order does not
affect rendering, and CI proves it: every profile renders byte-identically
across the move.

## Chart internals worth knowing

- **Null overrides delete defaults.** Naming a block with nothing under it
  (`secret:`, `resources:`) merges a null over the chart default and removes the
  sub-tree.
- **Secrets are referenced by name by default.** The chart never GENERATES or
  reads credential material, and `existingSecret` is the recommended path. The
  `secret.create` blocks are the exception: they template a Secret from the
  values you supply, which is meant for an injector's placeholders
  (`${vault:...}`) rather than for literals — a literal in `values.yaml` is a
  credential in your release history. The DSN, bootstrap password, OIDC client
  secret and webhook encryption key all ride one projected volume mounted at
  `/etc/kconmon-ng-console-secrets` — a sibling of the config mount, because a
  mountpoint cannot be created inside an already-mounted read-only volume. All
  four are read once at boot, so rotating one is an operator-initiated restart.
  Rotating the OIDC client secret also fails the sign-ins in flight, for at
  most 5 minutes, since it keys the sealed OIDC `state`.
  A chart-made Secret that changes rolls the console through its
  `checksum/secret` annotation, except the local bootstrap password, which
  only ever seeds an empty users table.
- **The console gets a Kubernetes identity only when it needs one.**
  `console.kubernetesContext.enabled` (event reader) or
  `console.alerting.enabled` (rule reconciler) render a console-only
  ServiceAccount, `POD_NAMESPACE`, the apiserver egress rule and the matching
  grant — a cluster-scoped `ClusterRole` for events, a *namespaced* `Role` for
  `prometheusrules` whose verbs are exactly the calls the client makes:
  `get`, `create`, `patch` and `delete` on `console.alerting.bundleName` alone
  (server-side apply needs `patch` plus `create`, and names the object, so
  `create` can be scoped too; `delete` removes the bundle when the last rule is
  disabled), and `list` namespace-wide, to offer the other PrometheusRules for
  import. There is no `update` (apply never falls back to read-modify-write)
  and no `watch` (the reconciler polls). The agent/controller grant is never
  widened.
- **The console's own ingress rule is open by default, and that is a choice.**
  Nothing inside the release dials the console, so the only legitimate caller is
  whatever fronts the UI — an ingress controller, a `NodePort`, a
  `LoadBalancer` — whose namespace, labels or source CIDR the chart cannot know.

  One caller IS inside the release: Prometheus scraping the console's own
  `/metrics`, through the `ServiceMonitor`, a PodMonitor or a plain scrape
  config. That gets its own ingress rule, and the rule renders **only when
  `networkPolicy.prometheusNamespace` is set**, with or without
  `serviceMonitor.enabled`, as on the agent and the controller. `/metrics`
  has a listener of its own on `config.metricsPort`, and the rule opens that
  port only: a rule on the API port would admit everything else in the
  scraper's namespace to the whole API, quietly undoing the narrowing
  `ingressFrom` exists to express. So if you narrow `ingressFrom`,
  set `networkPolicy.prometheusNamespace` alongside it, or the console's own
  metrics go dark (`up{job="…-console"} = 0`) while everything else keeps
  working. Restricting by default would mean a silent,
  total UI outage on upgrade for every existing install, so the default stays
  open and `console.networkPolicy.ingressFrom` narrows it:

  ```yaml
  console:
    networkPolicy:
      ingressFrom:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ingress-nginx
  ```

  Set it. `kubectl port-forward` does **not** traverse NetworkPolicy — the
  kubelet attaches to the pod's network namespace directly — so restricting this
  cannot lock you out of the UI for debugging. Note the console's real
  authentication boundary is `console.auth.mode`, which is `anonymous` unless
  you change it; this rule is defence in depth, not the lock.
- **Optional config blocks are emitted only when enabled.** Both config files
  are parsed with unknown fields rejected, so an unconditional key would
  crashloop an older image while a Deployment or DaemonSet rolls.
- **One policy per component.** `<fullname>-agent` carries the
  agent-to-agent probe rules (with `networkPolicy.externalPeerCidrs`), the
  ports-less ICMP/MTR rule, the scrape rule and every agent egress rule.
  `<fullname>-controller` admits agents and `networkPolicy.nodeCidrs` on
  `config.grpcPort` only, the console on `config.httpPort` (and `grpcPort`
  with events), and the `helm test` pod and the scraper on `metricsPort`;
  its only egress is DNS, and the apiserver rule lives in
  `<fullname>-controller-apiserver`. Until 2.5.0 one shared policy selected
  the agents and the controller alike, so the agents' peer rules and egress
  applied to the controller too.
- **Episode traces.** The policy allows configured anchor IPs. For
  gateway discovery set `networkPolicy.uplinkEgress` without ports.
  For peer node addresses set `networkPolicy.nodeCidrs` or use the
  chart's Cilium policy for `remote-node`. See the
  [egress example](https://esdmitrii.github.io/kconmon-ng/configuration/#networkpolicy-and-cilium).
- **NetworkPolicy v1 cannot say "ICMP".** `ports[].protocol` accepts only
  `TCP`, `UDP` and `SCTP`; anything else is rejected by the API server. An ICMP
  allowance can therefore only be written as a peer rule with **no `ports`
  section**, which allows every protocol to (or from) that peer. Agent-to-agent
  ICMP and MTR get such a rule on **both** halves — egress *and* ingress, since
  a policy that opens only one direction drops the probes just as dead — and
  both stay narrow because the peer is a `podSelector`, not a CIDR.
- **Every probe rule is a matched pair.** The TCP checker dials the *peer's*
  `config.httpPort` (and then `GET /readyz` on it), the UDP probe server listens
  on `config.grpcPort`; both appear in one egress rule and one identical ingress
  rule. Note that `config.httpPort` ingress from the console is its own rule:
  the Prometheus scrape rule only covers console-to-controller traffic while
  `networkPolicy.prometheusNamespace` is empty, which is exactly the kind of
  accident that works in CI and fails on a real cluster.
- **The external checker has no default egress rule, on purpose.** Its targets
  are operator-chosen and take `tcp`/`udp`/`icmp`/`mtr` on any port, so the only
  default the chart could render is a ports-less rule to `0.0.0.0/0` — which is
  allow-everything egress and not something to hand out silently.
  `config.checkers.external.enabled` together with `networkPolicy.enabled` and
  an empty `networkPolicy.externalEgress` therefore **fails the render** with a
  message naming the key. Set it to the rules your targets need, scoped to the
  same range as `config.checkers.external.allowedCidrs`:

  ```yaml
  networkPolicy:
    externalEgress:            # a list of whole egress rules, spliced in verbatim
      - to:
          - ipBlock:
              cidr: 10.0.0.0/8 # no ports: key, so ICMP and MTR pass too
  ```

  Ask for the old permissive shape explicitly with
  `[{to: [{ipBlock: {cidr: 0.0.0.0/0}}]}]` if that is really what you want.
- **Your database's own policies are yours.** The chart renders egress from the
  *console* to whatever `database.existingSecret` points at, and nothing else —
  it installs no database and writes no policy for one. If your PostgreSQL is a
  CNPG Cluster, the operator still needs its own rule to reach the instance
  manager on `8000` (without one the Cluster hangs on `Instance Status
  Extraction Error`), and that rule belongs with the Cluster, in whatever
  installs it. Same for a Percona cluster, a sentinel quorum, or anything else
  you run: this chart's business ends at the DSN.
- **The apiserver rules assume your CNI matches pre-DNAT.** Both
  `networkPolicy.kubeAPIEgress` and `console.networkPolicy.kubeAPIEgress`
  default to TCP `443`/`6443` to `0.0.0.0/0`, which matches the `kubernetes`
  *Service* ClusterIP. Policy engines that evaluate the post-DNAT **endpoint**
  (Calico among them) see the real backend port instead, and that is often
  neither — minikube's is `8443`. Check with `kubectl get endpointslices -n
  default -l kubernetes.io/service-name=kubernetes` and, if it differs, put the
  real address and port in the knob. The symptom is a clean `dial tcp
  10.96.0.1:443: i/o timeout` from the controller's Lease renewal or the
  console's alert-rule sync.

  Cilium is the other case. Under its default `policy-cidr-match-mode` it
  never matches a pod, a node or the apiserver against an `ipBlock`: it
  resolves them to identities first (the pod's labels, the `remote-node` and
  `host` entities, the `kube-apiserver` entity), whatever address and port
  you write. With `networkPolicy.ciliumKubeAPIEgress` at `auto` the chart
  detects Cilium and adds CiliumNetworkPolicies for its own flows:
  `<fullname>-kube-apiserver` lets the controller, and the console when it
  calls the apiserver, reach the `kube-apiserver` entity, and with
  `agent.hostNetwork` or the external gateway `<fullname>-node-ingress`
  admits the `remote-node` and `host` entities to the controller's gRPC and
  gateway ports, which the `nodeCidrs` and `externalAgentCidrs` `ipBlock`s
  never match there. The NetworkPolicy rules above stay for every other CNI.
- **`0.0.0.0/0` means something different per CNI.** The default egress
  rules for HTTP checks (`networkPolicy.httpEgress`), webhooks, the OIDC IdP
  and geoipupdate allow `0.0.0.0/0` on their ports. On Cilium that reaches
  only peers outside the cluster. On Calico and Antrea the `ipBlock` matches
  pod IPs too, so it also opens every pod listening on those ports; list the
  cluster's IPv4 pod and Service CIDRs in `networkPolicy.clusterCIDRs` and
  they become `except` entries. The default `oidcEgress` stays the
  exception: next to the `ipBlock` it carries a `namespaceSelector: {}` peer
  on 443 for an IdP behind an in-cluster ingress controller, so it keeps
  every pod open on 443 to the console until you set
  `console.networkPolicy.oidcEgress` yourself. `clusterCIDRs` does not narrow
  `networkPolicy.kubeAPIEgress` or `console.networkPolicy.kubeAPIEgress`
  either: their default `0.0.0.0/0` on 443/6443 has no `except`, because
  after kube-proxy's DNAT the apiserver is a node IP, so the controller
  always, and the console whenever it calls the apiserver
  (`console.kubernetesContext` or `console.alerting` on), still reaches
  every pod listening on 443 or 6443, whatever `clusterCIDRs` and
  `oidcEgress` say. To close that, name the apiserver endpoint in both keys;
  the `endpointslices` command in the bullet above lists its addresses and
  port. `clusterCIDRs` entries must be network addresses: `/0` fails the
  schema and an entry with host bits set fails the render. An in-cluster peer (an HTTP
  target, a webhook receiver, an IdP pod) needs a selector peer on the
  pod's own port, not the Service's, on every CNI: Cilium never matches the
  pod against an `ipBlock`, and Calico and Antrea see the `targetPort` after
  kube-proxy's DNAT. A list you set replaces the default, so keep an
  `ipBlock` rule next to it for the peers outside the cluster. The same
  targetPort rule applies to the console's Prometheus, Redis and PostgreSQL
  egress: `console.networkPolicy.prometheusTargetPort` adds the pod port to
  the default Prometheus rule, and `redisEgress` or `databaseEgress` has to
  name the pod port when the Service maps 6379 or 5432 elsewhere. Details in
  [NetworkPolicy on Cilium, Calico and Antrea](https://esdmitrii.github.io/kconmon-ng/configuration/#networkpolicy-and-cilium).
- **NetworkPolicy is only the cluster-side gate.** For any destination outside
  the cluster (an external Valkey or PostgreSQL, an OIDC IdP, a control plane),
  the destination's own firewall — iptables/nftables, a cloud security group —
  must be opened separately. Egress allowed here and still refused on the wire
  almost always means that layer was missed.
- **Nothing in the bus is durable.** Sessions, rate-limit counters and pub/sub only: losing the
  instance on a Pod restart is a liveness event, never a data-loss one — which is why the subchart's
  persistence can stay off.

## Links

- Documentation: <https://esdmitrii.github.io/kconmon-ng/>
- Helm values reference (this chart, annotated): <https://esdmitrii.github.io/kconmon-ng/reference/helm-values/>
- Release notes: <https://esdmitrii.github.io/kconmon-ng/reference/release-notes/>
- GitHub repository: <https://github.com/EsDmitrii/kconmon-ng>
- Grafana dashboards: [`dashboards/`](https://github.com/EsDmitrii/kconmon-ng/tree/main/dashboards)
  (`overview.json`, `node-detail.json`, `zone-heatmap.json`)
