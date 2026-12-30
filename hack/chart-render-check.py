#!/usr/bin/env python3
"""Render-time contracts of the kconmon-ng chart that no other check covers.

  - A value the agent, controller or console refuses at startup must fail `helm install` on the
    schema (or a template fail where JSON Schema cannot express the check), naming the key.
    Otherwise the upgrade renders, the checksum rolls the DaemonSet, and the first new pod exits:
    the rollout stalls with a node unmonitored. The same values must keep rendering where the
    binaries accept them.
  - console.clientAddress.trustedProxyCIDRs and console.auth.header.trustedProxyCIDRs reach the
    console's config.yaml in every auth mode: the console reads the first (or the second while the
    first is empty) for per-address rate limits and the audit remoteAddr whatever the mode, and
    without them every client behind an ingress shares the ingress address. clientAddress stays out
    for a console image older than 2.5.0 (strict decoder).
  - Every object keeps a name of its own under a long release name: a name truncated as a whole
    string loses the suffix that tells two objects apart.
  - console.websocket caps reach config.yaml as set, 0 (cap off) included, and are left out where
    the console would exit on the key: an image older than 2.5.0 (strict decoder) and a
    --reuse-values upgrade over values that carry no websocket block (the console defaults apply).
  - dashboards.kinds and prometheusRule.kinds ship the dashboards as sidecar ConfigMaps and/or
    grafana-operator GrafanaDashboards (same JSON, operator fields only where set), and the rules as the
    PrometheusRule and/or a ConfigMap rule file holding exactly its groups (promtool-clean); without the
    keys (--reuse-values over 2.5.2) the 2.5.2 objects render. console.webhooks.externalURL reaches the
    console only with a webhook key and an image from 3.0.0; NOTES says when messages carry no link.
  - The alerting and leader-election Roles scope every verb that addresses one object to their own
    (resourceNames): the PrometheusRule bundle and the controller's Lease. Only list on
    PrometheusRules and create on Leases (a POST carries no name) stay unscoped.
  - A chart-created Secret holds a number from a -f values file as its digits: Helm reads it as a
    float64, and a MaxMind accountId of 1234567 must not reach geoipupdate as "1.234567e+06".
  - NOTES flags an Ingress with both trust lists empty, an external gateway whose agents arrive
    from node IPs (externalTrafficPolicy Cluster and no LoadBalancer source filter), a leader-elected
    controller without a standby, and a scrape left to the operator without the node relabel; with an
    election it reads registrations off the lease holder, since logs deploy/ may pick the standby.
  - networkPolicy.clusterCIDRs entries the apiserver refuses as an except of 0.0.0.0/0 (/0, host
    bits set) fail the render, not the apply.
  - The helm test log keeps its own lines although /healthz answers without a newline.
  - The agent reads its pod UID from the Downward API (KCONMON_NG_POD_UID <- metadata.uid) in both
    network modes: it is how the controller tells a pod that left with Deregister from a lost one.
  - The agent pod's terminationGracePeriodSeconds and KCONMON_NG_TERMINATION_GRACE_PERIOD_SECONDS are
    the same number, digits even from a values file: the agent retries Deregister until 2s before
    the deadline the kubelet enforces, and a number it cannot parse refuses its start.
  - The agent's udp block carries probeTimeout and packetGap only where they differ from the agent's
    defaults (an agent before 3.0.0 exits on them), and never the removed per-packet timeout.
  - The agent's tcp block always carries timeout, 3s by default since 3.0.0: a 2.x agent reads the key.
  - The controller's state ConfigMap renders without data and without helm.sh/resource-policy: a templated
    data field is owned by Helm (and Flux drift detection), which would wipe the controller's facts on
    every reconcile. The controller gets its name and the agent pod selector, the DaemonSet's own
    matchLabels, as env (an agent before 3.0.0 refuses unknown keys in the shared config.yaml).
  - topology.sparse.probersPerNode reaches the shared config only off its default 6 (a controller or
    agent before 3.0.0 exits on the key), and the removed ringDegree and zoneChords never do.
  - KCONMON_NG_AGENT_SCHEDULING is the agent pod spec's nodeSelector, affinity, tolerations and
    hostNetwork, as rendered: the controller decides which nodes expect an agent from it, and a
    copy that drifted would mark real nodes not_expected and hide their missing agent.
  - The presence Role grants pods get/list/watch and, on the state ConfigMap alone, get/update; never
    create, since the chart creates the object.
  - The agent DaemonSet runs under its own ServiceAccount, which no binding names, also under
    --reuse-values over values without agent.serviceAccount; with serviceAccount.create false and no
    agent.serviceAccount.name it stays on the controller's, as in 2.5.
  - agent.metrics.detail, rendered on the agent ServiceMonitor and the external-agent ScrapeConfig,
    keeps the pair packet and TCP failure counters at counters-only and drops them at zone-only, and
    keeps the per-agent starvation and probe-size gauges in every mode, custom prefix included.
  - Every agent target carries node in every detail mode (the agent ServiceMonitor from the pod's node,
    the external-agent ScrapeConfig from the controller's SD labels), and no controller target does:
    the 3.0 rules join agent up on it without the controller, and the controller's own node_* series
    would lose their node to exported_node.
  - The controller runs two replicas by default (an empty replicaCount: 2 with leader election, 1 without;
    an explicit count wins) with a preferred anti-affinity by hostname over its own
    pods while controller.affinity is empty (a set affinity replaces it whole), a PDB only above one
    replica, and a grace period (45s) that covers the leader's shutdown; every ci profile renders so.
  - The alert rules are sized from the data resolution: prometheusRule.resolution, else the chart's
    ServiceMonitor interval, else the render fails (VictoriaMetrics dedup is invisible to the chart).
    Intervals that leave fewer than two evaluations in the fast window, or a slow group faster than the
    alerts, fail the render; NOTES warns from a 1m resolution on. The PrometheusRule holds the three 3.0
    groups with explicit intervals, and the window and reader helpers render from those numbers.
  - Every built-in alert carries severity, namespace and its scope, plus prometheusRule.additionalLabels
    and its own labels (which win), whole numbers from a values file as their digits; severity, scope,
    namespace and names outside the label syntax are refused, in additionalLabels even with every alert
    off. Slow records are read over 2 x slowInterval + prometheusRule.evalDelay.
  - The five rules 3.0.0 removed render only from blocks equal to their 2.5.2 defaults, and are ignored
    then; anything else fails naming the alerts that replace them.
  - kconmon-verdicts holds the records the checkers allow (pair_tcp_only_down only with TCP and ICMP,
    the UDP ratios only with UDP, nothing under agent.metrics.detail=zone-only), windows from the
    resolution, thresholds from prometheusRule.verdicts and kconmonAgentStarved; NOTES says what a
    checker off or zone-only costs.
Usage: hack/chart-render-check.py charts/kconmon-ng
"""
import json
import os
import re
import subprocess
import sys
import tempfile

import yaml

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "rules-test"))
import lint  # noqa: E402

CHART = sys.argv[1] if len(sys.argv) > 1 else "charts/kconmon-ng"
HTTP_TARGET = ["--set", "config.checkers.http.enabled=true",
               "--set", "config.checkers.http.targets[0].url=https://example.com"]
EXTERNAL = ["--set", "config.checkers.external.enabled=true"]
EXTERNAL_ON = [*EXTERNAL, "--set", "config.checkers.external.allowedCidrs[0]=10.0.0.0/8"]
SPARSE = ["--set", "topology.mode=sparse"]
# With networkPolicy.enabled and no gateway rule the agents' gateway discovery is off; this rule keeps it on.
UPLINK_EGRESS = ["--set-json", 'networkPolicy.uplinkEgress=[{"to":[{"ipBlock":{"cidr":"198.18.0.0/15"}}]}]']
NP = ["--set", "networkPolicy.enabled=true", *UPLINK_EGRESS]
NP_HTTP = [*NP, *HTTP_TARGET]
ANCHORS = ["--set-json", 'config.checkers.uplink.anchors=[{"name":"cloudflare","address":"1.1.1.1"},'
                         '{"name":"v6","address":"2606:4700::1111"}]']
# Without an election an empty controller.replicaCount means one replica (two with one, since 3.0.0).
LEADERLESS = ["--set", "controller.leaderElection=false"]
CONSOLE = ["--set", "console.enabled=true"]
ALERTING = [*CONSOLE, "--set", "console.alerting.enabled=true", "--set", "database.existingSecret=dsn"]
WEBHOOK_KEY = ["--set", "console.webhooks.existingSecret=wh"]
SCHEDULER = [*CONSOLE, "--set", "console.scheduler.enabled=true"]
CONSOLE_DB = [*CONSOLE, "--set", "database.existingSecret=dsn"]
PROM_URL = ["--set", "console.prometheus.url=http://prometheus:9090"]
POOL_MINIMUMS = [
    ("scheduler", [*SCHEDULER, "--set", "database.existingSecret=dsn"], 3),
    ("alerting", ALERTING, 2),
    ("alerting with a key but no Prometheus URL", [*ALERTING, *WEBHOOK_KEY], 2),
    ("alerting with a Prometheus URL but no key", [*ALERTING, *PROM_URL], 2),
    ("alerting with webhook polling", [*ALERTING, *WEBHOOK_KEY, *PROM_URL], 3),
    ("scheduler and alerting", [*SCHEDULER, *ALERTING], 4),
    ("scheduler and alerting with webhook polling", [*SCHEDULER, *ALERTING, *WEBHOOK_KEY, *PROM_URL], 5),
]
KUBE_CONTEXT = [*CONSOLE, "--set", "console.kubernetesContext.enabled=true"]
ENRICHMENT = [*CONSOLE, "--set", "console.mtr.enrichment.enabled=true",
              "--set", "console.mtr.enrichment.rdns.enabled=true"]
OIDC = [*CONSOLE, "--set", "console.auth.mode=oidc", "--set", "database.existingSecret=dsn",
        "--set", "console.auth.oidc.issuer=https://idp.example.com",
        "--set", "console.auth.oidc.clientID=kconmon",
        "--set", "console.auth.oidc.existingSecret=oidc",
        "--set", "console.auth.oidc.redirectURL=https://console.example.com/api/v1/auth/oidc/callback"]
RULES = ["--set", "prometheusRule.enabled=true"]
RULES_15S = [*RULES, "--set", "prometheusRule.resolution=15s"]
RULES_60S = [*RULES, "--set", "prometheusRule.resolution=1m"]
# Every built-in alert off: the label checks must not depend on an alert rendering.
NO_ALERTS = [*RULES_15S, *[a for k in ("udpLossHigh", "tcpChecksFailing", "pathMtuBlackHole", "nodeNetworkDegraded", "dnsChecksFailing",
                                       "externalChecksFailing", "kconmonAgentsMissing", "kconmonControllerDown",
                                       "kconmonAgentUnresponsive", "kconmonAgentNotReporting", "kconmonAgentStarved",
                                       "kconmonControllerNotScraped", "kconmonControllerDegraded", "externalAgentDown")
                           for a in ("--set", f"prometheusRule.{k}.enabled=false")]]
SCRAPED = ["--set", "serviceMonitor.enabled=true"]
NO_ICMP = ["--set", "config.checkers.icmp.enabled=false"]
NO_TCP = ["--set", "config.checkers.tcp.enabled=false"]
ZONE_ONLY = [*SCRAPED, "--set", "agent.metrics.detail=zone-only"]


def helm(args):
    return subprocess.run(["helm", "template", "t", CHART, *args], capture_output=True, text=True)


REFUSE = [
    *[(f"database pool below minimum for {name}", [*args, "--set", f"database.maxConns={minimum - 1}"],
       f"database.maxConns must be at least {minimum}") for name, args, minimum in POOL_MINIMUMS],
    ("controller.stateConfigMap.name not an object name", ["--set", "controller.stateConfigMap.name=Kc_State"],
     "stateConfigMap"),
    ("controller.presence.departureBound under 20m30s", ["--set", "controller.presence.departureBound=20m29s"],
     "departureBound"),
    ("controller.presence.departureBound without a unit",
     ["--set-string", "controller.presence.departureBound=1800"], "departureBound"),
    ("controller.callerBinding not a mode", ["--set", "controller.callerBinding=loose"], "callerBinding"),
    ("mtr.cooldown 0s", ["--set", "config.checkers.mtr.cooldown=0s"], "targetCooldown"),
    ("mtr.cooldown 0m0s", ["--set", "config.checkers.mtr.cooldown=0m0s"], "targetCooldown"),
    ("mtr.cooldown negative", ["--set", "config.checkers.mtr.cooldown=-1m"], "targetCooldown"),
    ("mtr.cooldown without a unit", ["--set-string", "config.checkers.mtr.cooldown=60"], "targetCooldown"),
    # 3.0.0 removed the per-pair gap: a tuned one would be dropped in silence (card uplink-trace 4.7).
    ("mtr.cooldown 5m, removed", ["--set", "config.checkers.mtr.cooldown=5m"], "mtr.targetCooldown"),
    ("mtr.cooldown 1m30s, removed", ["--set", "config.checkers.mtr.cooldown=1m30s"], "mtr.targetCooldown"),
    ("mtr.cooldown 0.5s, removed", ["--set", "config.checkers.mtr.cooldown=0.5s"], "mtr.targetCooldown"),
    ("mtr.cycles 0", ["--set", "config.checkers.mtr.cycles=0"], "cycles"),
    ("mtr.cycles 1001", ["--set", "config.checkers.mtr.cycles=1001"], "cycles"),
    ("mtr.size 65001", ["--set", "config.checkers.mtr.size=65001"], "size"),
    ("mtr.interval 0s", ["--set", "config.checkers.mtr.interval=0s"], "interval"),
    ("mtr.targetCooldown 0s", ["--set", "config.checkers.mtr.targetCooldown=0s"], "targetCooldown"),
    ("mtr.maxConcurrent 0", ["--set", "config.checkers.mtr.maxConcurrent=0"], "maxConcurrent"),
    ("mtr.maxPerHour 0", ["--set", "config.checkers.mtr.maxPerHour=0"], "maxPerHour"),
    ("mtr.trigger.window 0s", ["--set", "config.checkers.mtr.trigger.window=0s"], "window"),
    ("mtr.trigger.lostPackets 0", ["--set", "config.checkers.mtr.trigger.lostPackets=0"], "lostPackets"),
    ("mtr.trigger.lossRatio 0", ["--set", "config.checkers.mtr.trigger.lossRatio=0"], "lossRatio"),
    ("mtr.trigger.lossRatio 2 (a percent)", ["--set", "config.checkers.mtr.trigger.lossRatio=2"], "lossRatio"),
    ("mtr.trigger.lossRatio as a percent string", ["--set-string", "config.checkers.mtr.trigger.lossRatio=5%"],
     "lossRatio"),
    ("mtr unknown key", ["--set", "config.checkers.mtr.cooldownPerTarget=15m"], "cooldownPerTarget"),
    ("uplink burst past its interval", ["--set", "config.checkers.uplink.packets=100",
                                        "--set", "config.checkers.uplink.packetGap=50ms"], "uplink.interval"),
    ("uplink.interval 50ms", ["--set", "config.checkers.uplink.interval=50ms"], "interval"),
    ("uplink.packets 0", ["--set", "config.checkers.uplink.packets=0"], "packets"),
    ("uplink.gateway.discovery not a mode", ["--set", "config.checkers.uplink.gateway.discovery=dhcp"],
     "discovery"),
    ("uplink anchor without an address", ["--set-json", 'config.checkers.uplink.anchors=[{"name":"cf"}]'],
     "address"),
    ("uplink anchor named gateway", ["--set-json",
                                     'config.checkers.uplink.anchors=[{"name":"gateway","address":"1.1.1.1"}]'],
     "name"),
    ("uplink anchor address a CIDR", ["--set-json",
                                      'config.checkers.uplink.anchors=[{"name":"cf","address":"1.1.1.0/24"}]'],
     "address"),
    ("uplink anchor address a name", ["--set-json",
                                      'config.checkers.uplink.anchors=[{"name":"cf","address":"one.one.one.one"}]'],
     "address"),
    ("uplink anchors repeat a name", ["--set-json", 'config.checkers.uplink.anchors=[{"name":"a","address":"1.1.1.1"},'
                                                     '{"name":"a","address":"8.8.8.8"}]'], "repeats the name"),
    ("nodeUplinkDegraded.for equal to nodeNetworkDegraded.for", [
        *RULES_15S, "--set", "prometheusRule.nodeUplinkDegraded.for=2m"], "nodeNetworkDegraded.for (2m) + 1m"),
    ("nodeUplinkDegraded.for under nodeNetworkDegraded.for + 1m, tuned", [
        *RULES_15S, "--set", "prometheusRule.nodeNetworkDegraded.for=5m", "--set", "prometheusRule.nodeUplinkDegraded.for=5m59s"],
     "nodeUplinkDegraded.for"),
    ("nodeUplinkDegraded.floor as a percent", ["--set", "prometheusRule.nodeUplinkDegraded.floor=2"], "floor"),
    ("nodeUplinkDegraded unknown key", ["--set", "prometheusRule.nodeUplinkDegraded.threshold=0.5"], "threshold"),
    ("expectStatus 700", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].expectStatus=700"],
     "expectStatus"),
    ("expectStatus 99", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].expectStatus=99"],
     "expectStatus"),
    ("expectStatus negative", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].expectStatus=-1"],
     "expectStatus"),
    ("tcp.interval 0s, tcp enabled", ["--set", "config.checkers.tcp.interval=0s"], "interval"),
    ("udp.probeTimeout 0ms, udp enabled", ["--set", "config.checkers.udp.probeTimeout=0ms"], "probeTimeout"),
    ("pmtu.interval 0s, pmtu enabled", ["--set", "config.checkers.pmtu.interval=0s"], "interval"),
    ("tcp.interval 5ns, tcp enabled", ["--set", "config.checkers.tcp.interval=5ns"], "interval"),
    ("udp.interval 50ms, udp enabled", ["--set", "config.checkers.udp.interval=50ms"], "interval"),
    ("icmp.interval 99.9ms, icmp enabled", ["--set", "config.checkers.icmp.interval=99.9ms"], "interval"),
    ("pmtu.interval 500us, pmtu enabled", ["--set", "config.checkers.pmtu.interval=500us"], "interval"),
    ("dns.interval 0.05s, dns enabled", ["--set", "config.checkers.dns.interval=0.05s"], "interval"),
    ("http.interval 0m5ms, http enabled", [*HTTP_TARGET, "--set", "config.checkers.http.interval=0m5ms"],
     "interval"),
    ("http.timeout 0s, http enabled", [*HTTP_TARGET, "--set", "config.checkers.http.timeout=0s"], "timeout"),
    ("tcp.timeout 5ns, tcp enabled", ["--set", "config.checkers.tcp.timeout=5ns"], "timeout"),
    # A probe of a dead peer runs for the whole timeout, which must end before the next round (3.0.0+).
    ("tcp.timeout = interval (3s default, 3s interval)", ["--set", "config.checkers.tcp.interval=3s"],
     "config.checkers.tcp.interval"),
    ("tcp.timeout over the interval (6s, 5s)", ["--set", "config.checkers.tcp.timeout=6s"],
     "config.checkers.tcp.interval"),
    ("tcp.timeout = interval spelled differently (3000ms, 0.05m)", ["--set", "config.checkers.tcp.timeout=3000ms",
                                                                    "--set", "config.checkers.tcp.interval=0.05m"],
     "config.checkers.tcp.interval"),
    ("udp.probeTimeout 999999ns, udp enabled", ["--set", "config.checkers.udp.probeTimeout=999999ns"],
     "probeTimeout"),
    ("udp.packetGap negative, udp enabled", ["--set", "config.checkers.udp.packetGap=-1ms"], "packetGap"),
    ("udp.packetGap without a unit, udp enabled", ["--set-string", "config.checkers.udp.packetGap=20"], "packetGap"),
    # The burst must be over before the next round: packets x packetGap + probeTimeout < interval.
    ("udp burst = interval (1s probeTimeout, 1s interval)", ["--set", "config.checkers.udp.interval=1s"],
     "probeTimeout"),
    ("udp burst = interval (100 x 40ms + 1s, 5s)", ["--set", "config.checkers.udp.packets=100",
                                                   "--set", "config.checkers.udp.packetGap=40ms"], "probeTimeout"),
    # The 2.x per-packet timeout changed meaning: only its old default passes, and the error names the new key.
    ("udp.timeout 300ms (removed)", ["--set", "config.checkers.udp.timeout=300ms"], "probeTimeout"),
    ("udp.timeout 0ms (removed)", ["--set", "config.checkers.udp.timeout=0ms"], "probeTimeout"),
    ("udp.timeout 1s, udp disabled (removed)", ["--set", "config.checkers.udp.enabled=false",
                                               "--set", "config.checkers.udp.timeout=1s"], "probeTimeout"),
    ("icmp.timeout 999us, icmp enabled", ["--set", "config.checkers.icmp.timeout=999us"], "timeout"),
    # One echo must be over before the next round, as a tcp probe (3.0.0+).
    ("icmp.timeout = interval (5s, 5s)", ["--set", "config.checkers.icmp.timeout=5s"], "config.checkers.icmp.interval"),
    ("icmp.timeout over the interval (6s, 5s)", ["--set", "config.checkers.icmp.timeout=6s"],
     "config.checkers.icmp.interval"),
    # A silent peer costs the search 4 x timeout before it looks at its budget (3.0.0+).
    ("pmtu.interval = 4 x timeout (2s, 500ms)", ["--set", "config.checkers.pmtu.interval=2s"],
     "config.checkers.pmtu.timeout"),
    ("pmtu.interval under 4 x timeout (1s, 500ms)", ["--set", "config.checkers.pmtu.interval=1s"],
     "config.checkers.pmtu.timeout"),
    ("pmtu.timeout 15s on the 60s default interval", ["--set", "config.checkers.pmtu.timeout=15s"],
     "config.checkers.pmtu.timeout"),
    ("dns.timeout 0.5ms, dns enabled", ["--set", "config.checkers.dns.timeout=0.5ms"], "timeout"),
    ("agent.flap.minBreakRounds 0", ["--set", "agent.flap.minBreakRounds=0"], "minBreakRounds"),
    ("http.timeout 0.0009s, http enabled", [*HTTP_TARGET, "--set", "config.checkers.http.timeout=0.0009s"], "timeout"),
    ("pmtu.timeout 500us, pmtu enabled", ["--set", "config.checkers.pmtu.timeout=500us"], "timeout"),
    ("external.timeout 500us", [*EXTERNAL_ON, "--set", "config.checkers.external.timeout=500us"], "timeout"),
    ("external.timeout negative", [*EXTERNAL_ON, "--set", "config.checkers.external.timeout=-1s"], "timeout"),
    ("external.timeout empty", [*EXTERNAL_ON, "--set-string", "config.checkers.external.timeout="], "timeout"),
    # The 2.x sparse knobs are gone in every mode: only their old default (2) passes, and the error names
    # the successor.
    ("topology.sparse.zoneChords 65", [*SPARSE, "--set", "topology.sparse.zoneChords=65"],
     "topology.sparse.probersPerNode"),
    ("topology.sparse.zoneChords 0", [*SPARSE, "--set", "topology.sparse.zoneChords=0"],
     "topology.sparse.probersPerNode"),
    ("topology.sparse.ringDegree 3", [*SPARSE, "--set", "topology.sparse.ringDegree=3"],
     "topology.sparse.probersPerNode"),
    ("topology.sparse.ringDegree 1, mode full", ["--set", "topology.sparse.ringDegree=1"],
     "topology.sparse.probersPerNode"),
    ("topology.sparse.ringDegree 2.5 from a values file", [*SPARSE, "--set-json", "topology.sparse.ringDegree=2.5"],
     "ringDegree"),
    ("topology.sparse.probersPerNode odd", [*SPARSE, "--set", "topology.sparse.probersPerNode=5"], "probersPerNode"),
    ("topology.sparse.probersPerNode 0", [*SPARSE, "--set", "topology.sparse.probersPerNode=0"], "probersPerNode"),
    ("topology.sparse.probersPerNode 18", [*SPARSE, "--set", "topology.sparse.probersPerNode=18"], "probersPerNode"),
    ("websocket.maxConnections negative", [*CONSOLE, "--set", "console.websocket.maxConnections=-1"],
     "maxConnections"),
    ("websocket.maxConnectionsPerAddress negative",
     [*CONSOLE, "--set", "console.websocket.maxConnectionsPerAddress=-1"], "maxConnectionsPerAddress"),
    ("websocket.maxConnectionsPerSubject negative",
     [*CONSOLE, "--set", "console.websocket.maxConnectionsPerSubject=-1"], "maxConnectionsPerSubject"),
    ("controllerAgentTtl 5s", ["--set", "config.controllerAgentTtl=5s"], "controllerAgentTtl"),
    ("controllerAgentTtl 9999ms", ["--set", "config.controllerAgentTtl=9999ms"], "controllerAgentTtl"),
    ("controllerAgentTtl 0m9s", ["--set", "config.controllerAgentTtl=0m9s"], "controllerAgentTtl"),
    ("controllerAgentTtl 0.1m", ["--set", "config.controllerAgentTtl=0.1m"], "controllerAgentTtl"),
    ("controllerAgentTtl .1m", ["--set", "config.controllerAgentTtl=.1m"], "controllerAgentTtl"),
    ("controllerAgentTtl 9999999µs", ["--set", "config.controllerAgentTtl=9999999µs"], "controllerAgentTtl"),
    ("external allowedCidrs bare IP", [*EXTERNAL, "--set", "config.checkers.external.allowedCidrs[0]=10.0.0.1"],
     "allowedCidrs"),
    ("external deniedCidrs bare IP", [*EXTERNAL, "--set", "config.checkers.external.allowedCidrs[0]=10.0.0.0/8",
                                      "--set", "config.checkers.external.deniedCidrs[0]=10.0.0.1"], "deniedCidrs"),
    ("external allowedCidrs octet 256", [*EXTERNAL, "--set", "config.checkers.external.allowedCidrs[0]=10.0.0.256/32"],
     "allowedCidrs"),
    ("http url without a scheme", ["--set", "config.checkers.http.enabled=true",
                                   "--set", "config.checkers.http.targets[0].url=example.com"], "url"),
    ("http url ftp scheme", ["--set", "config.checkers.http.enabled=true",
                             "--set", "config.checkers.http.targets[0].url=ftp://example.com"], "url"),
    ("http bodyPattern not a regex", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].bodyPattern=("],
     "bodyPattern"),
    ("dns hosts {}", ["--set", "config.checkers.dns.hosts={}"], "config.checkers.dns.hosts[0] is empty"),
    ("dns host blank", ["--set", "config.checkers.dns.hosts[0]=kubernetes.default.svc.cluster.local.",
                        "--set", "config.checkers.dns.hosts[1]= "], "config.checkers.dns.hosts[1] is empty"),
    ("dns host empty, dns disabled", ["--set", "config.checkers.dns.enabled=false",
                                      "--set", "config.checkers.dns.hosts={}"], "config.checkers.dns.hosts[0] is empty"),
    ("dns resolver port 99999", ["--set", "config.checkers.dns.resolvers[0]=8.8.8.8:99999"], "resolvers"),
    ("dns resolver port 0", ["--set", "config.checkers.dns.resolvers[0]=[2001:db8::1]:0"], "resolvers"),
    ("dns resolver empty port", ["--set", "config.checkers.dns.resolvers[0]=dns.google:"], "resolvers"),
    ("trustedProxyCIDRs bare IP, anonymous", ["--set", "console.enabled=true",
                                              "--set", "console.auth.header.trustedProxyCIDRs[0]=10.0.0.5"],
     "trustedProxyCIDRs"),
    ("clientAddress.trustedProxyCIDRs bare IP", ["--set", "console.enabled=true",
                                                 "--set", "console.clientAddress.trustedProxyCIDRs[0]=10.0.0.5"],
     "clientAddress/trustedProxyCIDRs"),
    ("alerting bundleName is the chart's own PrometheusRule", [*ALERTING, *RULES_15S,
                                                             "--set", "console.alerting.bundleName=t-kconmon-ng"],
     "bundleName"),
    ("alerting.bundleName empty", [*ALERTING, "--set-string", "console.alerting.bundleName="], "bundleName"),
    ("alerting.bundleName Kc_Rules", [*ALERTING, "--set", "console.alerting.bundleName=Kc_Rules"], "bundleName"),
    ("alerting.bundleName ends in a dot", [*ALERTING, "--set", "console.alerting.bundleName=kc-rules."], "bundleName"),
    ("alerting.namespace Mon_NS, rbac.create=false",
     [*ALERTING, "--set", "rbac.create=false", "--set", "console.alerting.namespace=Mon_NS"], "alerting/namespace"),
    ("alerting.syncInterval 0s", [*ALERTING, "--set", "console.alerting.syncInterval=0s"], "syncInterval"),
    ("webhooks.alertPollInterval 0s, alerting and a webhook key", [*ALERTING, *WEBHOOK_KEY,
                                                                    "--set", "console.webhooks.alertPollInterval=0s"],
     "alertPollInterval"),
    ("scheduler.tickInterval 0s", [*SCHEDULER, "--set", "console.scheduler.tickInterval=0s"], "tickInterval"),
    ("kubernetesContext.resyncInterval 0s", [*KUBE_CONTEXT, "--set", "console.kubernetesContext.resyncInterval=0s"],
     "resyncInterval"),
    ("mtr.enrichment.ttl 0s", [*ENRICHMENT, "--set", "console.mtr.enrichment.ttl=0s"], "enrichment/ttl"),
    ("prometheus.queryTimeout 0s", [*CONSOLE, "--set", "console.prometheus.queryTimeout=0s"], "queryTimeout"),
    ("prometheus.maxRange 0s", [*CONSOLE, "--set", "console.prometheus.maxRange=0s"], "maxRange"),
    ("console controller.timeout 0s", [*CONSOLE, "--set", "console.controller.timeout=0s"], "controller/timeout"),
    ("auth.session.ttl 0s", [*CONSOLE, "--set", "console.auth.session.ttl=0s"], "session/ttl"),
    ("auth.session.idleTimeout negative", [*CONSOLE, "--set", "console.auth.session.idleTimeout=-1h"], "idleTimeout"),
    ("auth.session.cookieName __Host- without secure", [*CONSOLE, "--set", "console.auth.session.secure=false"],
     "secure"),
    ("redis.dialTimeout 0s", [*CONSOLE, "--set", "redis.dialTimeout=0s"], "dialTimeout"),
    ("database.connectTimeout 0s", [*CONSOLE, "--set", "database.existingSecret=dsn",
                                    "--set", "database.connectTimeout=0s"], "connectTimeout"),
    ("console controller.url with a trailing slash", [*CONSOLE, "--set", "console.controller.url=http://ctl:8080/"],
     "controller/url"),
    ("prometheus.url without a scheme", [*CONSOLE, "--set", "console.prometheus.url=prometheus:9090"],
     "prometheus/url"),
    ("oidc issuer over http", [*OIDC, "--set", "console.auth.oidc.issuer=http://idp.example.com"], "issuer"),
    ("oidc issuer with a trailing slash", [*OIDC, "--set", "console.auth.oidc.issuer=https://idp.example.com/"],
     "issuer"),
    ("oidc clientID empty", [*OIDC, "--set-string", "console.auth.oidc.clientID="], "clientID"),
    ("header mode, userHeader empty", [*CONSOLE, "--set", "console.auth.mode=header",
                                       "--set", "console.auth.header.trustedProxyCIDRs[0]=10.0.0.0/8",
                                       "--set-string", "console.auth.header.userHeader="], "userHeader"),
    ("groupRoles role blank", [*CONSOLE, "--set-json", 'console.auth.groupRoles={"ops":" "}'], "groupRoles"),
    ("networkPolicy.nodeCidrs bare IP", ["--set", "networkPolicy.enabled=true", "--set", "agent.hostNetwork=true",
                                         "--set", "networkPolicy.nodeCidrs[0]=10.0.0.5"], "nodeCidrs"),
    # The apiserver refuses an except entry that is not a strict subset of 0.0.0.0/0 or has host bits.
    ("clusterCIDRs 0.0.0.0/0", [*NP_HTTP, "--set", "networkPolicy.clusterCIDRs[0]=0.0.0.0/0"], "clusterCIDRs"),
    ("clusterCIDRs host bits 10.244.1.0/16", [*NP_HTTP, "--set", "networkPolicy.clusterCIDRs[0]=10.244.1.0/16"],
     "clusterCIDRs"),
    ("clusterCIDRs host bits 10.96.0.1/12", [*NP_HTTP, "--set", "networkPolicy.clusterCIDRs[0]=10.96.0.0/16",
                                             "--set", "networkPolicy.clusterCIDRs[1]=10.96.0.1/12"], "clusterCIDRs"),
    ("clusterCIDRs host bits 192.168.1.129/25", [*NP_HTTP,
                                                 "--set", "networkPolicy.clusterCIDRs[0]=192.168.1.129/25"],
     "clusterCIDRs"),
    ("agent.terminationGracePeriodSeconds 0", ["--set", "agent.terminationGracePeriodSeconds=0"],
     "terminationGracePeriodSeconds"),
    ("agent.terminationGracePeriodSeconds as a duration", ["--set-string", "agent.terminationGracePeriodSeconds=30s"],
     "terminationGracePeriodSeconds"),
    ("controller.terminationGracePeriodSeconds 0", ["--set", "controller.terminationGracePeriodSeconds=0"],
     "terminationGracePeriodSeconds"),
    ("controller.terminationGracePeriodSeconds as a duration",
     ["--set-string", "controller.terminationGracePeriodSeconds=45s"], "terminationGracePeriodSeconds"),
    ("controller.replicaCount 0", ["--set", "controller.replicaCount=0"], "replicaCount"),
    # Replicas without an election each serve their own registry and split the mesh.
    ("explicit replicaCount 2 with leader election off", [*LEADERLESS, "--set", "controller.replicaCount=2"],
     "leaderElection=false"),
    # The rule windows are sized from the data resolution; without it the chart would guess.
    ("rules on, no resolution and no ServiceMonitor", RULES, "prometheusRule.resolution"),
    ("rules on, ServiceMonitor with an empty interval", [*RULES, *SCRAPED, "--set-string", "serviceMonitor.interval="],
     "prometheusRule.resolution"),
    ("rules on, serviceMonitor.interval not a duration", [*RULES, *SCRAPED, "--set", "serviceMonitor.interval=fast"],
     "serviceMonitor.interval"),
    ("resolution 0s", [*RULES, "--set", "prometheusRule.resolution=0s"], "prometheusRule.resolution"),
    ("resolution without a unit", [*RULES, "--set-string", "prometheusRule.resolution=15"], "resolution"),
    ("resolution 1.5m (Prometheus durations are whole numbers)", [*RULES, "--set", "prometheusRule.resolution=1.5m"],
     "resolution"),
    ("evaluationInterval 0s", [*RULES_15S, "--set", "prometheusRule.evaluationInterval=0s"],
     "prometheusRule.evaluationInterval"),
    ("evaluationInterval 31s, one evaluation in the 1m fast window",
     [*RULES_15S, "--set", "prometheusRule.evaluationInterval=31s"], "prometheusRule.evaluationInterval"),
    ("evaluationInterval 2m1s at resolution 1m (fast window 4m)",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.evaluationInterval=2m1s",
      "--set", "prometheusRule.slowInterval=5m"], "prometheusRule.evaluationInterval"),
    ("slowInterval below evaluationInterval", [*RULES_15S, "--set", "prometheusRule.slowInterval=20s"],
     "prometheusRule.slowInterval"),
    ("additionalLabels.severity (reserved)", [*RULES_15S, "--set", "prometheusRule.additionalLabels.severity=page"],
     "prometheusRule.additionalLabels.severity"),
    ("additionalLabels.scope (reserved)", [*RULES_15S, "--set", "prometheusRule.additionalLabels.scope=x"],
     "prometheusRule.additionalLabels.scope"),
    ("udpLossHigh.labels.namespace (reserved)", [*RULES_15S, "--set", "prometheusRule.udpLossHigh.labels.namespace=x"],
     "prometheusRule.udpLossHigh.labels.namespace"),
    ("additionalLabels name with a dash", [*RULES_15S, "--set", "prometheusRule.additionalLabels.my-team=x"],
     "prometheusRule.additionalLabels.my-team"),
    ("additionalLabels.severity, every alert disabled",
     [*NO_ALERTS, "--set", "prometheusRule.additionalLabels.severity=page"], "prometheusRule.additionalLabels.severity"),
    ("additionalLabels name with a dash, every alert disabled",
     [*NO_ALERTS, "--set", "prometheusRule.additionalLabels.my-team=x"], "prometheusRule.additionalLabels.my-team"),
    ("evalDelay without a unit", [*RULES_15S, "--set-string", "prometheusRule.evalDelay=30"], "evalDelay"),
    ("verdicts.tcpDownShare as a percent", [*RULES_15S, "--set", "prometheusRule.verdicts.tcpDownShare=50"],
     "tcpDownShare"),
    ("verdicts.icmpAliveShare above 1", [*RULES_15S, "--set", "prometheusRule.verdicts.icmpAliveShare=1.5"],
     "icmpAliveShare"),
    ("verdicts.episodeMinPairs 0", [*RULES_15S, "--set", "prometheusRule.verdicts.episodeMinPairs=0"],
     "episodeMinPairs"),
    ("verdicts.episodeMinPairs 1.5", [*RULES_15S, "--set", "prometheusRule.verdicts.episodeMinPairs=1.5"],
     "episodeMinPairs"),
    ("an unknown verdicts key", [*RULES_15S, "--set", "prometheusRule.verdicts.tcpShare=0.5"], "tcpShare"),
    ("kconmonAgentStarved.schedLatencyP99 0", [*RULES_15S, "--set", "prometheusRule.kconmonAgentStarved.schedLatencyP99=0"],
     "schedLatencyP99"),
    ("kconmonAgentStarved.throttledRatio as a percent",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentStarved.throttledRatio=50"], "throttledRatio"),
    ("nodeLost.minPeers 1: two nodes have no node verdict",
     [*RULES_15S, "--set", "prometheusRule.nodeLost.minPeers=1"], "minPeers"),
    ("nodeNetworkDown.threshold as a percent", [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.threshold=50"],
     "threshold"),
    ("nodeNetworkDown.forWhenFlapping shorter than for",
     [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=1m"], "prometheusRule.nodeNetworkDown.forWhenFlapping"),
    ("nodeNetworkDown.forWhenFlapping without a unit",
     [*RULES_15S, "--set-string", "prometheusRule.nodeNetworkDown.forWhenFlapping=15"], "forWhenFlapping"),
    ("nodeNetworkFlapping.episodes 0", [*RULES_15S, "--set", "prometheusRule.nodeNetworkFlapping.episodes=0"], "episodes"),
    ("nodeNetworkDown.forWhenFlapping above gapBridge + 3 x for - evaluationInterval (20m at 15s)",
     [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=20m30s"],
     "prometheusRule.nodeNetworkDown.forWhenFlapping (20m30s) is above 20m"),
    ("nodeNetworkDown.forWhenFlapping above the bound at resolution 1m (21m30s)",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=22m"],
     "prometheusRule.nodeNetworkDown.forWhenFlapping (22m) is above 21m30s"),
    # Nodes that break together cross minNodes an evaluation or so before the cluster floor or the zone:
    # with no for, NodesUnreachable pages before an upper alert is even plausible.
    ("levels D1 O14 for-min at 15s",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.for=30s"],
     "prometheusRule.nodesUnreachable.for (30s) is below 1m30s with an upper alert enabled"),
    ("levels D1 O14 for-min at 60s",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.nodesUnreachable.for=30s"],
     "prometheusRule.nodesUnreachable.for (30s) is below 2m with an upper alert enabled"),
    ("NU needs time to read plausibility at both resolutions",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.for=10s", "--set", "prometheusRule.clusterNetworkDown.for=10s",
      "--set", "prometheusRule.zonePartition.for=10s"], "prometheusRule.nodesUnreachable.for (10s) is below 1m30s"),
    ("NU with 60s dedup",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.nodesUnreachable.for=1m30s",
      "--set", "prometheusRule.clusterNetworkDown.for=1m", "--set", "prometheusRule.zonePartition.for=1m"],
     "prometheusRule.nodesUnreachable.for (1m30s) is below 2m"),
    ("nodesUnreachable.for 0s while ClusterNetworkDown is on",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.for=0s"],
     "prometheusRule.nodesUnreachable.for (0s) is zero"),
    ("nodesUnreachable.for 0s while only ZonePartition is on",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.for=0s", "--set", "prometheusRule.clusterNetworkDown.enabled=false"],
     "prometheusRule.nodesUnreachable.for (0s) is zero"),
    # An upper alert's for at most the for of each lower alert it silences, both keys named; ClusterNetworkDown
    # and ZonePartition equal (levels card U10).
    ("clusterNetworkDown.for 4m over NodesUnreachable's 2m",
     [*RULES_15S, "--set", "prometheusRule.clusterNetworkDown.for=4m", "--set", "prometheusRule.zonePartition.for=4m"],
     "prometheusRule.clusterNetworkDown.for (4m) is above prometheusRule.nodesUnreachable.for (2m)"),
    ("zonePartition.for 3m over NodesUnreachable's 2m, ClusterNetworkDown off",
     [*RULES_15S, "--set", "prometheusRule.zonePartition.for=3m", "--set", "prometheusRule.clusterNetworkDown.enabled=false"],
     "prometheusRule.zonePartition.for (3m) is above prometheusRule.nodesUnreachable.for (2m)"),
    ("nodesUnreachable.for 1m30s under ClusterNetworkDown's 2m",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.for=1m30s"],
     "prometheusRule.clusterNetworkDown.for (2m) is above prometheusRule.nodesUnreachable.for (1m30s)"),
    ("nodeLost.for 1m under NodesUnreachable's, the upper alerts at 1m",
     [*RULES_15S, "--set", "prometheusRule.nodeLost.for=1m", "--set", "prometheusRule.clusterNetworkDown.for=1m",
      "--set", "prometheusRule.zonePartition.for=1m"],
     "prometheusRule.nodesUnreachable.for (2m) is above prometheusRule.nodeLost.for (1m)"),
    ("nodeNetworkDown.for 90s under ZonePartition's 2m, ClusterNetworkDown and NodesUnreachable off",
     [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.for=90s", "--set", "prometheusRule.clusterNetworkDown.enabled=false",
      "--set", "prometheusRule.nodesUnreachable.enabled=false", "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=9m"],
     "prometheusRule.zonePartition.for (2m) is above prometheusRule.nodeNetworkDown.for (1m30s)"),
    ("zonePartition.for 3m over ClusterNetworkDown's 2m",
     [*RULES_15S, "--set", "prometheusRule.zonePartition.for=3m", "--set", "prometheusRule.nodesUnreachable.for=3m",
      "--set", "prometheusRule.nodeLost.for=3m"],
     "prometheusRule.clusterNetworkDown.for (2m) and prometheusRule.zonePartition.for (3m) differ"),
    ("clusterNetworkDown.for 3m over ZonePartition's 2m",
     [*RULES_15S, "--set", "prometheusRule.clusterNetworkDown.for=3m", "--set", "prometheusRule.nodesUnreachable.for=3m",
      "--set", "prometheusRule.nodeLost.for=3m"],
     "prometheusRule.clusterNetworkDown.for (3m) and prometheusRule.zonePartition.for (2m) differ"),
    # for was the whole wait in 2.5.2 (10m, kept by --reuse-values); since 3.0.0 it is added after the windows.
    ("kconmonAgentsMissing.for 10m, the 2.5.2 default",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentsMissing.for=10m"],
     "prometheusRule.kconmonAgentsMissing.for (10m) is above 5m, half the shorter of podWindow (15m) and lostFor (10m). In 2.5.2"),
    ("kconmonAgentsMissing.for above half of a shortened lostFor",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentsMissing.lostFor=4m", "--set", "prometheusRule.kconmonAgentsMissing.for=2m30s"],
     "prometheusRule.kconmonAgentsMissing.for (2m30s) is above 2m"),
    # A hung agent reads as unresponsive until the controller calls it lost.
    ("kconmonAgentUnresponsive.for 0s",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentUnresponsive.for=0s"],
     "prometheusRule.kconmonAgentUnresponsive.for (0s) is under 1m15s, the time the controller takes to call a silent agent lost"),
    ("kconmonAgentUnresponsive.for under the floor at resolution 1m (1m15s)",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.kconmonAgentUnresponsive.for=1m"],
     "prometheusRule.kconmonAgentUnresponsive.for (1m) is under 1m15s"),
    ("kconmonAgentUnresponsive.for under the floor of a longer controllerAgentTtl (1m: 2m)",
     [*RULES_15S, "--set", "config.controllerAgentTtl=1m", "--set", "prometheusRule.kconmonAgentUnresponsive.for=1m45s"],
     "prometheusRule.kconmonAgentUnresponsive.for (1m45s) is under 2m"),
    # A Go duration such as 1.5m is a valid controllerAgentTtl: the floor reads it as the controller does.
    ("kconmonAgentUnresponsive.for under the floor of a Go-only controllerAgentTtl (1.5m: 2m45s)",
     [*RULES_15S, "--set", "config.controllerAgentTtl=1.5m", "--set", "prometheusRule.kconmonAgentUnresponsive.for=2m44s"],
     "prometheusRule.kconmonAgentUnresponsive.for (2m44s) is under 2m45s"),
    ("an unknown kconmonAgentsMissing key", [*RULES_15S, "--set", "prometheusRule.kconmonAgentsMissing.lostfor=3m"], "lostfor"),
    ("clusterNetworkDown.holdInboundShare above inboundShare",
     [*RULES_15S, "--set", "prometheusRule.clusterNetworkDown.holdInboundShare=0.6"], "prometheusRule.clusterNetworkDown.holdInboundShare"),
    ("zonePartition.holdThreshold above threshold",
     [*RULES_15S, "--set", "prometheusRule.zonePartition.holdThreshold=0.6"], "prometheusRule.zonePartition.holdThreshold"),
    ("nodeNetworkDown.holdThreshold above threshold",
     [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.holdThreshold=0.6"], "prometheusRule.nodeNetworkDown.holdThreshold"),
    ("an unknown nodeLost key", [*RULES_15S, "--set", "prometheusRule.nodeLost.minPeer=3"], "minPeer"),
    ("config.metricsPrefix over 44 characters (the rules are linted at 44)",
     [*RULES_15S, "--set", "config.metricsPrefix=" + "k" * 45], "metricsPrefix"),
    # A 5-minute scrape gap leaves no controller sample for gapBridge - factBridge (4m30s): for must
    # outlast it, with 30s for a late evaluation.
    ("kconmonControllerDown.for 4m30s, under gapBridge - factBridge + 30s",
     [*RULES_15S, "--set", "prometheusRule.kconmonControllerDown.for=4m30s"],
     "prometheusRule.kconmonControllerDown.for (4m30s) is under 5m"),
    ("kconmonControllerNotScraped.for 2m at resolution 1m",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.kconmonControllerNotScraped.for=2m"],
     "prometheusRule.kconmonControllerNotScraped.for (2m) is under 5m"),
    ("kconmonAgentStarved.for 2m, under 1m30s + fast at 15s",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentStarved.for=2m"],
     "prometheusRule.kconmonAgentStarved.for (2m) is under 2m30s"),
    ("kconmonAgentStarved.for 5m at resolution 1m (fast 4m)",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.kconmonAgentStarved.for=5m"],
     "prometheusRule.kconmonAgentStarved.for (5m) is under 5m30s"),
    ("externalAgentDown.for 30s", [*RULES_15S, "--set", "prometheusRule.externalAgentDown.for=30s"],
     "prometheusRule.externalAgentDown.for (30s) is under 1m"),
    ("an unknown kconmonControllerDegraded key", [*RULES_15S, "--set", "prometheusRule.kconmonControllerDegraded.reason=x"],
     "reason"),
    ("pathMtuBlackHole.for under pmtu.interval + resolution + evaluationInterval",
     [*RULES_15S, "--set", "prometheusRule.pathMtuBlackHole.for=1m40s"],
     "prometheusRule.pathMtuBlackHole.for (1m40s) is under 1m45s, config.checkers.pmtu.interval (60s)"),
    ("pathMtuBlackHole.for 0s at 1m resolution", [*RULES, "--set", "prometheusRule.resolution=1m",
                                                  "--set", "prometheusRule.pathMtuBlackHole.for=0s"],
     "prometheusRule.pathMtuBlackHole.for (0s) is under 2m30s"),
    # Under sparse a node has probersPerNode checkers each way; below an alert's minPeers it never fires.
    ("sparse probersPerNode 2 under the default minPeers 3", [*RULES_15S, *SPARSE, "--set", "topology.sparse.probersPerNode=2"],
     "topology.sparse.probersPerNode (2) is below prometheusRule.nodeLost.minPeers (3)"),
    ("sparse probersPerNode 4 under kconmonAgentUnresponsive.minPeers 6",
     [*RULES_15S, *SPARSE, "--set", "topology.sparse.probersPerNode=4",
      "--set", "prometheusRule.kconmonAgentUnresponsive.minPeers=6"],
     "topology.sparse.probersPerNode (4) is below prometheusRule.kconmonAgentUnresponsive.minPeers (6)"),
    ("sparse default probersPerNode 6 under kconmonAgentUnresponsive.minPeers 8",
     [*RULES_15S, *SPARSE, "--set", "prometheusRule.kconmonAgentUnresponsive.minPeers=8"],
     "topology.sparse.probersPerNode (6) is below prometheusRule.kconmonAgentUnresponsive.minPeers (8)"),
    ("sparse probersPerNode 2 under nodeNetworkDegraded.minPeers 3 alone",
     [*RULES_15S, *SPARSE, "--set", "topology.sparse.probersPerNode=2",
      *[a for k in ("nodeLost", "nodeNetworkDown", "kconmonAgentUnresponsive") for a in ("--set", f"prometheusRule.{k}.minPeers=2")]],
     "prometheusRule.nodeNetworkDegraded.minPeers (3)"),
    # Every alert's for is a Prometheus duration, schema and template both (the template also guards
    # renders with the schema skipped).
    *[(f"{k}.for {v!r}", [*RULES_15S, "--set-string", f"prometheusRule.{k}.for={v}"], f"/prometheusRule/{k}/for")
      for k in ("nodeNetworkFlapping", "nodeNetworkLossChronic", "kconmonControllerDegraded", "nodeLost", "pairNetworkDown")
      for v in ("5min", "1.5h", "")],
    *[(f"{k}.for {v!r} without the schema", ["--skip-schema-validation", *RULES_15S, "--set-string", f"prometheusRule.{k}.for={v}"],
       f"prometheusRule.{k}.for ({v!r}".replace("'", '"'))
      for k in ("nodeNetworkFlapping", "nodeNetworkLossChronic", "kconmonControllerDegraded") for v in ("5min", "1.5h", "")],
    # A reused 2.5.2 release (no 3.0 key such as prometheusRule.verdicts): a pair for over 4m is refused.
    ("tcpChecksFailing.for 4m30s in a reused 2.5.2 block",
     [*RULES_15S, "--set", "prometheusRule.verdicts=null", "--set", "prometheusRule.tcpChecksFailing.threshold=0.05",
      "--set", "prometheusRule.tcpChecksFailing.for=4m30s"],
     "comes from a 2.5.2 block kept by helm upgrade --reuse-values"),
]
ACCEPT = [
    *[(f"database pool at minimum for {name}", [*args, "--set", f"database.maxConns={minimum}"])
      for name, args, minimum in POOL_MINIMUMS],
    ("one database connection without advisory locks", [*CONSOLE_DB, "--set", "database.maxConns=1"]),
    ("webhook key and Prometheus without alerting", [*CONSOLE_DB, *WEBHOOK_KEY, *PROM_URL,
                                                    "--set", "database.maxConns=1"]),
    ("scheduler without a database ignores the pool size", [*SCHEDULER, "--set", "database.maxConns=1"]),
    ("pathMtuBlackHole.for at its floor, 1m45s at 15s", [*RULES_15S, "--set", "prometheusRule.pathMtuBlackHole.for=1m45s"]),
    ("pathMtuBlackHole.for 0s at zone-only: no node or pair PMTU alert to hold",
     [*RULES_15S, *ZONE_ONLY, "--set", "prometheusRule.pathMtuBlackHole.for=0s"]),
    ("config.metricsPrefix of 44 characters", [*RULES_15S, "--set", "config.metricsPrefix=" + "k" * 44]),
    ("kconmonAgentsMissing.for at its bound, 5m", [*RULES_15S, "--set", "prometheusRule.kconmonAgentsMissing.for=5m"]),
    ("kconmonAgentsMissing.for 10m with the 2.5.2 rule off", [*RULES_15S, "--set", "prometheusRule.kconmonAgentsMissing.for=10m",
                                                             "--set", "prometheusRule.kconmonAgentsMissing.enabled=false"]),
    ("kconmonAgentUnresponsive.for at its floor, 1m15s at 15s",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentUnresponsive.for=1m15s"]),
    ("kconmonAgentUnresponsive default for at resolution 4m59s", [*RULES, "--set", "prometheusRule.resolution=4m59s",
                                                                 "--set", "prometheusRule.evaluationInterval=4m59s"]),
    ("kconmonAgentUnresponsive.for 0s with ICMP off (the rule does not render)",
     [*RULES_15S, *NO_ICMP, "--set", "prometheusRule.kconmonAgentUnresponsive.for=0s"]),
    ("the self alerts and KconmonAgentStarved at their for floors",
     [*RULES_15S, "--set", "prometheusRule.kconmonControllerDown.for=5m", "--set", "prometheusRule.kconmonControllerNotScraped.for=5m",
      "--set", "prometheusRule.kconmonAgentStarved.for=2m30s", "--set", "prometheusRule.externalAgentDown.for=1m",
      "--set", "prometheusRule.kconmonControllerDegraded.for=0s"]),
    ("the controller floor at resolution 1m, KconmonAgentStarved at 5m30s",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.kconmonAgentStarved.for=5m30s"]),
    # The window stops at max(4m, resolution + 30s), so the defaults render at the coarsest resolution.
    ("the self alerts and KconmonAgentStarved at their defaults, resolution 4m59s",
     [*RULES, "--set", "prometheusRule.resolution=4m59s"]),
    ("a for under the floor with its rule off",
     [*RULES_15S, "--set", "prometheusRule.kconmonControllerDown.for=1m", "--set", "prometheusRule.kconmonControllerDown.enabled=false",
      "--set", "prometheusRule.kconmonAgentStarved.for=1m", "--set", "prometheusRule.kconmonAgentStarved.enabled=false"]),
    ("--reuse-values over the 2.5.2 self blocks (severity critical, externalAgentDown off)",
     [*RULES_15S, "--set", "prometheusRule.kconmonControllerDown.severity=critical",
      "--set", "prometheusRule.externalAgentDown.enabled=false", "--set", "prometheusRule.kconmonControllerNotScraped=null",
      "--set", "prometheusRule.kconmonControllerDegraded=null"]),
    ("every upper for equal to the lower ones at 3m",
     [*RULES_15S, *[a for k in ("clusterNetworkDown", "zonePartition", "nodesUnreachable", "nodeLost")
                    for a in ("--set", f"prometheusRule.{k}.for=3m")]]),
    ("clusterNetworkDown.for 4m with ClusterNetworkDown off: a disabled upper alert sets no bound",
     [*RULES_15S, "--set", "prometheusRule.clusterNetworkDown.enabled=false", "--set", "prometheusRule.clusterNetworkDown.for=4m"]),
    ("nodesUnreachable.for 0s with both upper alerts off",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.for=0s", "--set", "prometheusRule.clusterNetworkDown.enabled=false",
      "--set", "prometheusRule.zonePartition.enabled=false"]),
    ("nodeNetworkDown.forWhenFlapping at its bound, 21m30s at resolution 1m",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=21m30s"]),
    ("leader election off, replicaCount empty", LEADERLESS),
    ("leader election off, one replica", [*LEADERLESS, "--set", "controller.replicaCount=1"]),
    ("controller.stateConfigMap.name dotted", ["--set", "controller.stateConfigMap.name=kc.state-1"]),
    # The 2.5.2 default of the removed key, in any spelling, is accepted and ignored.
    ("mtr.cooldown 60s", ["--set", "config.checkers.mtr.cooldown=60s"]),
    ("mtr.cooldown 1m", ["--set", "config.checkers.mtr.cooldown=1m"]),
    ("mtr.cooldown 60000ms", ["--set", "config.checkers.mtr.cooldown=60000ms"]),
    ("mtr tuned", ["--set", "config.checkers.mtr.cycles=10", "--set", "config.checkers.mtr.size=0",
                   "--set", "config.checkers.mtr.targetCooldown=30m", "--set", "config.checkers.mtr.trigger.lossRatio=0.05"]),
    ("uplink off", ["--set", "config.checkers.uplink.enabled=false"]),
    ("uplink anchors v4 and v6", ["--set-json", 'config.checkers.uplink.anchors=[{"name":"cloudflare","address":"1.1.1.1"},'
                                                 '{"name":"hetzner-v6","address":"2a01:4ff:ff00::add:1"}]']),
    ("networkPolicy, uplink off", ["--set", "networkPolicy.enabled=true", "--set", "config.checkers.uplink.enabled=false"]),
    # An upgrade with the policy on must keep rendering: discovery goes off instead (coordinator, Q2).
    ("networkPolicy without uplinkEgress", ["--set", "networkPolicy.enabled=true"]),
    ("networkPolicy without uplinkEgress, discovery trace", [
        "--set", "networkPolicy.enabled=true", "--set", "config.checkers.uplink.gateway.discovery=trace"]),
    ("networkPolicy, gateway discovery off", ["--set", "networkPolicy.enabled=true",
                                              "--set", "config.checkers.uplink.gateway.discovery=off"]),
    ("networkPolicy, host network, no uplinkEgress", ["--set", "networkPolicy.enabled=true", "--set", "agent.hostNetwork=true",
                                                      "--set", "networkPolicy.nodeCidrs[0]=10.0.0.0/16"]),
    ("networkPolicy with uplinkEgress", NP),
    ("nodeUplinkDegraded.for nodeNetworkDegraded.for + 1m", [*RULES_15S, "--set", "prometheusRule.nodeNetworkDegraded.for=5m",
                                                             "--set", "prometheusRule.nodeUplinkDegraded.for=6m"]),
    ("nodeUplinkDegraded.for 2m with NodeNetworkDegraded off", [
        *RULES_15S, "--set", "prometheusRule.nodeNetworkDegraded.enabled=false", "--set", "prometheusRule.nodeUplinkDegraded.for=2m"]),
    ("nodeUplinkDegraded.for 2m with the uplink checker off", [
        *RULES_15S, "--set", "config.checkers.uplink.enabled=false", "--set", "prometheusRule.nodeUplinkDegraded.for=2m"]),
    ("nodeUplinkDegraded.for 2m with NodeUplinkDegraded off", [
        *RULES_15S, "--set", "prometheusRule.nodeUplinkDegraded.enabled=false", "--set", "prometheusRule.nodeUplinkDegraded.for=2m"]),
    ("nodeUplinkDegraded tuned", [*RULES_15S, "--set", "prometheusRule.nodeUplinkDegraded.floor=0.03",
                                  "--set", "prometheusRule.nodeUplinkDegraded.baselineFactor=2.5"]),
    ("expectStatus 0 (unset)", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].expectStatus=0"]),
    ("expectStatus 100", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].expectStatus=100"]),
    ("expectStatus 599", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].expectStatus=599"]),
    # validateTiming runs only for an enabled checker, so a disabled one keeps any timing.
    ("tcp disabled with interval 0s", ["--set", "config.checkers.tcp.enabled=false",
                                       "--set", "config.checkers.tcp.interval=0s"]),
    ("pmtu.interval empty (agent default)", ["--set", "config.checkers.pmtu.interval="]),
    ("tcp.interval 100ms, timeout 50ms", ["--set", "config.checkers.tcp.interval=100ms",
                                          "--set", "config.checkers.tcp.timeout=50ms"]),
    ("tcp.timeout just inside the interval (2999ms, 3s)", ["--set", "config.checkers.tcp.interval=3s",
                                                           "--set", "config.checkers.tcp.timeout=2999ms"]),
    ("tcp disabled with the timeout over the interval", ["--set", "config.checkers.tcp.enabled=false",
                                                         "--set", "config.checkers.tcp.interval=1s"]),
    ("udp.interval 0.1s, burst 5 x 0s + 50ms", ["--set", "config.checkers.udp.interval=0.1s",
                                                "--set", "config.checkers.udp.probeTimeout=50ms",
                                                "--set", "config.checkers.udp.packetGap=0s"]),
    ("icmp.interval 100000us", ["--set", "config.checkers.icmp.interval=100000us",
                                "--set", "config.checkers.icmp.timeout=50ms"]),
    ("icmp.timeout just below the interval (4999ms, 5s)", ["--set", "config.checkers.icmp.timeout=4999ms"]),
    ("icmp disabled with the timeout over the interval", ["--set", "config.checkers.icmp.enabled=false",
                                                          "--set", "config.checkers.icmp.timeout=6s"]),
    ("pmtu.interval just above 4 x timeout (2001ms, 500ms)", ["--set", "config.checkers.pmtu.interval=2001ms"]),
    ("pmtu disabled with the interval under 4 x timeout", ["--set", "config.checkers.pmtu.enabled=false",
                                                           "--set", "config.checkers.pmtu.interval=1s"]),
    ("dns.interval 60ms60ms", ["--set", "config.checkers.dns.interval=60ms60ms"]),
    ("tcp disabled with interval 5ns", ["--set", "config.checkers.tcp.enabled=false",
                                       "--set", "config.checkers.tcp.interval=5ns"]),
    ("tcp.timeout 1ms", ["--set", "config.checkers.tcp.timeout=1ms"]),
    ("udp.probeTimeout 1000us", ["--set", "config.checkers.udp.probeTimeout=1000us"]),
    ("udp.packetGap 0", ["--set-string", "config.checkers.udp.packetGap=0"]),
    ("udp burst just inside the interval (100 x 39ms + 1s, 5s)", ["--set", "config.checkers.udp.packets=100",
                                                                 "--set", "config.checkers.udp.packetGap=39ms"]),
    ("udp disabled with a burst over the interval", ["--set", "config.checkers.udp.enabled=false",
                                                     "--set", "config.checkers.udp.interval=1s"]),
    ("udp.timeout 250ms (the 2.5.2 default, ignored)", ["--set", "config.checkers.udp.timeout=250ms"]),
    ("udp.timeout 0.25s (the 2.5.2 default, ignored)", ["--set", "config.checkers.udp.timeout=0.25s"]),
    ("icmp.timeout 0.001s", ["--set", "config.checkers.icmp.timeout=0.001s"]),
    ("dns.timeout 1000000ns", ["--set", "config.checkers.dns.timeout=1000000ns"]),
    ("pmtu.timeout empty (agent default)", ["--set", "config.checkers.pmtu.timeout="]),
    ("tcp disabled with timeout 5ns", ["--set", "config.checkers.tcp.enabled=false",
                                      "--set", "config.checkers.tcp.timeout=5ns"]),
    ("external.timeout 0 (agent default)", [*EXTERNAL_ON, "--set-string", "config.checkers.external.timeout=0"]),
    ("external.timeout 0s (agent default)", [*EXTERNAL_ON, "--set", "config.checkers.external.timeout=0s"]),
    ("external.timeout 1ms", [*EXTERNAL_ON, "--set", "config.checkers.external.timeout=1ms"]),
    ("external disabled with timeout empty", ["--set-string", "config.checkers.external.timeout="]),
    ("topology.sparse 2.5.2 knobs at their defaults", [*SPARSE, "--set", "topology.sparse.ringDegree=2",
                                                       "--set", "topology.sparse.zoneChords=2"]),
    ("topology.sparse.zoneChords 2, mode full", ["--set", "topology.sparse.zoneChords=2"]),
    ("topology.sparse.probersPerNode 2", [*SPARSE, "--set", "topology.sparse.probersPerNode=2"]),
    ("topology.sparse.probersPerNode 16", [*SPARSE, "--set", "topology.sparse.probersPerNode=16"]),
    ("controllerAgentTtl 10s", ["--set", "config.controllerAgentTtl=10s"]),
    ("controllerAgentTtl 10000ms", ["--set", "config.controllerAgentTtl=10000ms"]),
    ("controllerAgentTtl 0.5m", ["--set", "config.controllerAgentTtl=0.5m"]),
    ("controllerAgentTtl 1m30s", ["--set", "config.controllerAgentTtl=1m30s"]),
    ("controllerAgentTtl .5m", ["--set", "config.controllerAgentTtl=.5m"]),
    ("controllerAgentTtl 1.m", ["--set", "config.controllerAgentTtl=1.m"]),
    ("controllerAgentTtl 10000000µs", ["--set", "config.controllerAgentTtl=10000000µs"]),
    ("controllerAgentTtl 45.5s with the rules on", [*RULES_15S, "--set", "config.controllerAgentTtl=45.5s"]),
    ("controllerAgentTtl 1.5m with kconmonAgentUnresponsive.for at its floor (2m45s)",
     [*RULES_15S, "--set", "config.controllerAgentTtl=1.5m", "--set", "prometheusRule.kconmonAgentUnresponsive.for=2m45s"]),
    ("controllerAgentTtl 30000000us with the rules on", [*RULES_15S, "--set", "config.controllerAgentTtl=30000000us"]),
    ("external allowedCidrs v4 and v6", [*EXTERNAL, "--set", "config.checkers.external.allowedCidrs[0]=10.0.0.0/8",
                                         "--set", "config.checkers.external.allowedCidrs[1]=fd00::/8",
                                         "--set", "config.checkers.external.deniedCidrs[0]=10.1.2.3/32"]),
    ("http url upper-case scheme with port", ["--set", "config.checkers.http.enabled=true",
                                              "--set", "config.checkers.http.targets[0].url=HTTPS://example.com:8443/x"]),
    ("http bodyPattern regex", [*HTTP_TARGET, "--set", "config.checkers.http.targets[0].bodyPattern=ok|healthy"]),
    ("alerting bundleName = fullname, no chart PrometheusRule", [*ALERTING,
                                                                 "--set", "console.alerting.bundleName=t-kconmon-ng"]),
    ("every console feature on, defaults", [*ALERTING, *WEBHOOK_KEY, *SCHEDULER, *KUBE_CONTEXT, *ENRICHMENT]),
    ("console features off with zero intervals and an empty bundleName",
     [*CONSOLE, "--set", "console.scheduler.tickInterval=0s", "--set", "console.kubernetesContext.resyncInterval=0s",
      "--set", "console.mtr.enrichment.ttl=0s", "--set", "console.alerting.syncInterval=0s",
      "--set-string", "console.alerting.bundleName="]),
    ("webhooks.alertPollInterval 0s without a webhook key",
     [*ALERTING, "--set", "console.webhooks.alertPollInterval=0s"]),
    ("webhooks.alertPollInterval 0s with alerting off", [*CONSOLE, *WEBHOOK_KEY,
                                                         "--set", "console.webhooks.alertPollInterval=0s"]),
    ("alerting.bundleName kc.rules-1 in namespace mon-1, rbac.create=false",
     [*ALERTING, "--set", "rbac.create=false", "--set", "console.alerting.bundleName=kc.rules-1",
      "--set", "console.alerting.namespace=mon-1"]),
    ("auth.session.idleTimeout 0", [*CONSOLE, "--set", "console.auth.session.idleTimeout=0"]),
    ("auth.session.idleTimeout 0s", [*CONSOLE, "--set", "console.auth.session.idleTimeout=0s"]),
    ("auth.session.cookieName without __Host-, secure=false", [*CONSOLE, "--set", "console.auth.session.secure=false",
                                                               "--set", "console.auth.session.cookieName=kc_session"]),
    ("console controller.url and prometheus.url with a path",
     [*CONSOLE, "--set", "console.controller.url=http://ctl:8080/base",
      "--set", "console.prometheus.url=HTTPS://prom.example.com:9090/prometheus"]),
    ("oidc issuer with a path", [*OIDC, "--set", "console.auth.oidc.issuer=https://idp.example.com/realms/kc"]),
    ("dns resolvers in every spelling", ["--set", "config.checkers.dns.resolvers[0]=8.8.8.8:53",
                                         "--set", "config.checkers.dns.resolvers[1]=[2001:db8::1]:53",
                                         "--set", "config.checkers.dns.resolvers[2]=2001:4860:4860::8888",
                                         "--set", "config.checkers.dns.resolvers[3]=dns.google",
                                         "--set", "config.checkers.dns.resolvers[4]=1.1.1.1"]),
    ("clusterCIDRs pod, Service, /25 and /32", [*NP_HTTP, "--set-json", "networkPolicy.clusterCIDRs="
                                                 + json.dumps(["10.244.0.0/16", "10.96.0.0/12", "192.168.1.128/25",
                                                               "10.0.0.1/32", "128.0.0.0/1"])]),
    ("rules off with no resolution and no ServiceMonitor", []),
    ("rules on, resolution from serviceMonitor.interval", [*RULES, *SCRAPED]),
    ("rules on, explicit resolution, no ServiceMonitor", RULES_15S),
    ("resolution 1m30s", [*RULES, "--set", "prometheusRule.resolution=1m30s"]),
    ("evaluationInterval 30s, exactly two evaluations in the 1m fast window", RULES_15S),
    ("evaluationInterval 2m at resolution 1m (fast window 4m)",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.evaluationInterval=2m"]),
    ("slowInterval equal to evaluationInterval", [*RULES_15S, "--set", "prometheusRule.slowInterval=30s"]),
    ("additionalLabels shadow=true from --set (a bool)",
     [*RULES_15S, "--set", "prometheusRule.additionalLabels.shadow=true"]),
    ("every alert disabled, additionalLabels valid", [*NO_ALERTS, "--set", "prometheusRule.additionalLabels.jsm=x"]),
    ("evalDelay 0s (vmalert -rule.evalDelay=0)", [*RULES_15S, "--set", "prometheusRule.evalDelay=0s"]),
    ("verdict thresholds at their bounds", [*RULES_15S, "--set", "prometheusRule.verdicts.tcpDownShare=1",
                                            "--set", "prometheusRule.verdicts.icmpAliveShare=0",
                                            "--set", "prometheusRule.verdicts.episodeMinPairs=1"]),
    ("starvation thresholds tuned", [*RULES_15S, "--set", "prometheusRule.kconmonAgentStarved.schedLatencyP99=0.025",
                                     "--set", "prometheusRule.kconmonAgentStarved.pressureRatio=1"]),
    ("rules on with ICMP off", [*RULES_15S, *NO_ICMP]),
    ("nodeNetworkDown.forWhenFlapping equal to for", [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=5m"]),
    ("node verdicts at their floors", [*RULES_15S, "--set", "prometheusRule.nodeLost.minPeers=2",
                                       "--set", "prometheusRule.nodeNetworkDown.minPeers=2",
                                       "--set", "prometheusRule.nodeNetworkFlapping.episodes=1"]),
    ("rules on with TCP and ICMP off", [*RULES_15S, *NO_TCP, *NO_ICMP]),
    ("sparse probersPerNode 2 with every minPeers at 2",
     [*RULES_15S, *SPARSE, "--set", "topology.sparse.probersPerNode=2",
      *[a for k in ("nodeLost", "nodeNetworkDown", "nodeNetworkDegraded", "kconmonAgentUnresponsive")
        for a in ("--set", f"prometheusRule.{k}.minPeers=2")]]),
    ("sparse probersPerNode 2 with the four node alerts off",
     [*RULES_15S, *SPARSE, "--set", "topology.sparse.probersPerNode=2",
      *[a for k in ("nodeLost", "nodeNetworkDown", "nodeNetworkDegraded", "kconmonAgentUnresponsive")
        for a in ("--set", f"prometheusRule.{k}.enabled=false")]]),
    ("full mesh with probersPerNode 2 (read only under sparse)",
     [*RULES_15S, "--set", "topology.mode=full", "--set", "topology.sparse.probersPerNode=2"]),
    ("sparse probersPerNode 2 with the rules off", [*SPARSE, "--set", "topology.sparse.probersPerNode=2"]),
    ("sparse probersPerNode 4 at the default minPeers 3", [*RULES_15S, *SPARSE, "--set", "topology.sparse.probersPerNode=4"]),
    ("the default probersPerNode 6 at kconmonAgentUnresponsive.minPeers 6",
     [*RULES_15S, "--set", "prometheusRule.kconmonAgentUnresponsive.minPeers=6"]),
]

CIDRS = ["10.42.0.0/16", "fd00:10:42::/48"]
CLIENT_CIDRS = ["10.244.0.0/16", "fd00:10:244::/56"]
CLIENT_ADDRESS = ["--set-json", "console.clientAddress.trustedProxyCIDRs=" + json.dumps(CLIENT_CIDRS)]
PROXIES = ["--set", "console.enabled=true", "--set", "console.replicas=1",
           "--set-json", "console.auth.header.trustedProxyCIDRs=" + json.dumps(CIDRS), *CLIENT_ADDRESS]
MODES = [
    ("anonymous", []),
    ("local", ["--set", "console.auth.mode=local", "--set", "database.existingSecret=dsn"]),
    ("oidc", OIDC),
    ("header", ["--set", "console.auth.mode=header"]),
]

CLIENT_ADDRESS_RENDERS = [
    ("unset", [], None),
    ("no clientAddress block (--reuse-values over 2.4.x values)", ["--set", "console.clientAddress=null"], None),
    ("console image 2.4.1", [*CLIENT_ADDRESS, "--set", "console.image.tag=2.4.1"], None),
]
WS_CAPS = ("maxConnections", "maxConnectionsPerAddress", "maxConnectionsPerSubject")


def ws_set(*values):
    return [a for k, v in zip(WS_CAPS, values) for a in ("--set", f"console.websocket.{k}={v}")]


WEBSOCKET = [
    ("defaults", [], dict(zip(WS_CAPS, (1024, 256, 32)))),
    ("every cap off", ws_set(0, 0, 0), dict(zip(WS_CAPS, (0, 0, 0)))),
    ("tuned", ws_set(4096, 64, 8), dict(zip(WS_CAPS, (4096, 64, 8)))),
    ("no websocket block (--reuse-values over 2.4.x values)", ["--set", "console.websocket=null"], None),
    ("console image 2.4.1", ["--set", "console.image.tag=2.4.1"], None),
    ("console image v2.5.0", ["--set", "console.image.tag=v2.5.0"], dict(zip(WS_CAPS, (1024, 256, 32)))),
]


# 46 characters without "kconmon-ng", so fullname is <release>-kconmon-ng at 57.
LONG_RELEASE = "monitoring-network-connectivity-prod-eu-west1a"
LONG_NAME_VALUES = ["--set", "dashboards.enabled=true", "--set", "console.enabled=true",
                    "--set", "prometheusRule.enabled=true", *NP,
                    "--set", "serviceMonitor.enabled=true"]


def duplicate_names():
    res = subprocess.run(["helm", "template", LONG_RELEASE, CHART, *LONG_NAME_VALUES],
                         capture_output=True, text=True)
    if res.returncode != 0:
        return [f"long release name did not render: {res.stderr.strip()}"]
    seen, bad = set(), []
    for d in yaml.safe_load_all(res.stdout):
        if not d:
            continue
        key = (d["kind"], d["metadata"].get("namespace", ""), d["metadata"]["name"])
        if key in seen:
            bad.append(f"long release name renders {key[0]} {key[2]} twice")
        seen.add(key)
    return bad


def alerting_role():
    """The reconciler reads, applies and deletes one object, its bundle; only list stays open. The
    bundle is created by server-side apply, a PATCH the apiserver authorizes as create on its name."""
    res = helm([*ALERTING, "--set", "console.alerting.bundleName=kc-rules"])
    if res.returncode != 0:
        return [f"alerting did not render: {res.stderr.strip()}"]
    roles = [d for d in yaml.safe_load_all(res.stdout)
             if d and d["kind"] == "Role" and d["metadata"]["name"].endswith("-alerting")]
    if len(roles) != 1:
        return [f"want one alerting Role, got {len(roles)}"]
    bad = []
    for rule in roles[0]["rules"]:
        named = set(rule["verbs"]) & {"get", "create", "patch", "delete", "update"}
        if named and rule.get("resourceNames") != ["kc-rules"]:
            bad.append(f"alerting Role grants {sorted(named)} on {rule.get('resourceNames') or 'every'} "
                       "PrometheusRule, want only the bundle kc-rules")
    return bad


GEOIP = {"console": {"enabled": True, "mtr": {"enrichment": {"enabled": True, "geoip": {
    "mode": "auto", "secret": {"create": True, "licenseKey": "abcdef"}}}}}}
# accountId as written in a values file (-f), and the string the Secret must carry.
ACCOUNT_ID_RENDERS = [(123456, "123456"), (1000000, "1000000"), (1234567, "1234567"),
                  ("0012345", "0012345"), ("${MAXMIND_ACCOUNT_ID}", "${MAXMIND_ACCOUNT_ID}")]


def account_id_digits():
    bad = []
    # Messages name the case, never the rendered Secret value.
    for case, (account, want) in enumerate(ACCOUNT_ID_RENDERS, 1):
        values = json.loads(json.dumps(GEOIP))
        values["console"]["mtr"]["enrichment"]["geoip"]["secret"]["accountId"] = account
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
            yaml.safe_dump(values, f)
        try:
            res = helm(["-f", f.name])
        finally:
            os.unlink(f.name)
        if res.returncode != 0:
            bad.append(f"geoip accountId case {case} from a values file did not render (exit {res.returncode})")
            continue
        got = [d["stringData"].get("console-maxmind-account-id") for d in yaml.safe_load_all(res.stdout)
               if d and d["kind"] == "Secret" and "console-maxmind-account-id" in d.get("stringData", {})]
        if got != [want]:
            bad.append(f"geoip accountId case {case} from a values file: the Secret does not carry the expected "
                       f"digit string ({len(got)} value(s) rendered)")
    return bad


def leader_election_role():
    """The controller reads and renews one Lease, its own; only create (a POST carries no name) stays open."""
    res = helm([])
    if res.returncode != 0:
        return [f"default values did not render: {res.stderr.strip()}"]
    docs = [d for d in yaml.safe_load_all(res.stdout) if d]
    roles = [d for d in docs if d["kind"] == "Role" and d["metadata"]["name"].endswith("-leader-election")]
    lease = [e["value"] for d in docs if d["kind"] == "Deployment"
             for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", [])
             if e["name"] == "KCONMON_NG_LEASE_NAME"]
    if len(roles) != 1 or len(lease) != 1:
        return [f"want one leader-election Role and one KCONMON_NG_LEASE_NAME, got {len(roles)} and {len(lease)}"]
    bad = []
    for rule in roles[0]["rules"]:
        named = set(rule["verbs"]) - {"create"}
        if named and rule.get("resourceNames") != lease:
            bad.append(f"leader-election Role grants {sorted(named)} on {rule.get('resourceNames') or 'every'} "
                       f"Lease, want only the controller's {lease}")
    return bad


def controller_env(docs, name):
    return [e.get("value") for d in docs if d["kind"] == "Deployment"
            and d["metadata"]["labels"].get("app.kubernetes.io/component") == "controller"
            for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", []) if e["name"] == name]


BOUND_RENDERS = [
    ("default", [], "30m"),
    ("at its minimum", ["--set", "controller.presence.departureBound=20m30s"], "20m30s"),
    ("an hour", ["--set", "controller.presence.departureBound=1h"], "1h"),
    ("no presence block (--reuse-values over older values)", ["--set", "controller.presence=null"], "30m"),
]


def departure_bound():
    """The controller is told controller.presence.departureBound as KCONMON_NG_DEPARTURE_BOUND."""
    bad = []
    for name, args, want in BOUND_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"departure bound, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        env = controller_env(docs, "KCONMON_NG_DEPARTURE_BOUND")
        if env != [want]:
            bad.append(f"departure bound, {name}: KCONMON_NG_DEPARTURE_BOUND {env!r}, want [{want!r}]")
    return bad


BINDING_RENDERS = [
    ("default", [], "node"),
    ("strict", ["--set", "controller.callerBinding=strict"], "strict"),
    ("off", ["--set", "controller.callerBinding=off"], "off"),
    ("no key (--reuse-values over older values)", ["--set", "controller.callerBinding=null"], "node"),
]


def caller_binding():
    """The controller is told controller.callerBinding as KCONMON_NG_CALLER_BINDING, node when unset."""
    bad = []
    for name, args, want in BINDING_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"caller binding, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        env = controller_env(docs, "KCONMON_NG_CALLER_BINDING")
        if env != [want]:
            bad.append(f"caller binding, {name}: KCONMON_NG_CALLER_BINDING {env!r}, want [{want!r}]")
    return bad


STATE_RENDERS = [
    ("default", [], "t-kconmon-ng-controller-state"),
    ("named", ["--set", "controller.stateConfigMap.name=kc-state"], "kc-state"),
    ("no stateConfigMap block (--reuse-values over 2.5.x values)", ["--set", "controller.stateConfigMap=null"],
     "t-kconmon-ng-controller-state"),
    ("leader election off", ["--set", "controller.leaderElection=false"], "t-kconmon-ng-controller-state"),
]


def state_configmap():
    """One state ConfigMap, no data, no keep policy; the controller is told its name."""
    bad = []
    for name, args, want in STATE_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"state ConfigMap, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        cms = [d for d in docs if d["kind"] == "ConfigMap" and d["metadata"]["name"] == want]
        if len(cms) != 1:
            bad.append(f"state ConfigMap, {name}: want one ConfigMap {want}, got {len(cms)}")
            continue
        cm = cms[0]
        for key in ("data", "binaryData"):
            if key in cm:
                bad.append(f"state ConfigMap, {name}: renders {key}, which Helm would then own and reset")
        if "helm.sh/resource-policy" in (cm["metadata"].get("annotations") or {}):
            bad.append(f"state ConfigMap, {name}: carries helm.sh/resource-policy; the state is rebuildable")
        env = controller_env(docs, "KCONMON_NG_STATE_CONFIGMAP")
        if env != [want]:
            bad.append(f"state ConfigMap, {name}: KCONMON_NG_STATE_CONFIGMAP {env!r}, want [{want!r}]")
    return bad


AGENT_SA_RENDERS = [
    # name, args, the agent's account, the controller's, whether the chart creates the agent's
    ("default", [], "t-kconmon-ng-agent", "t-kconmon-ng", True),
    ("named", ["--set", "agent.serviceAccount.name=kc-agent"], "kc-agent", "t-kconmon-ng", True),
    ("no agent.serviceAccount block (--reuse-values over 2.5.x and 3.0 rc values)",
     ["--set", "agent.serviceAccount=null"], "t-kconmon-ng-agent", "t-kconmon-ng", True),
    ("create false, agent account named",
     ["--set", "serviceAccount.create=false", "--set", "serviceAccount.name=ctrl", "--set", "agent.serviceAccount.name=ag"],
     "ag", "ctrl", False),
    ("create false, no agent account: the controller's, as in 2.5",
     ["--set", "serviceAccount.create=false", "--set", "serviceAccount.name=ctrl"], "ctrl", "ctrl", False),
]


def agent_service_account():
    """The agent DaemonSet runs under an account of its own that no binding names (the node authorizer
    hands a kubelet a token for any account a pod on its node names); create false without a name
    keeps the 2.5 shared account; the same name for both is refused."""
    bad = []
    for name, args, agent_sa, ctrl_sa, created in AGENT_SA_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"agent ServiceAccount, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        pod_sa = {d["kind"]: d["spec"]["template"]["spec"].get("serviceAccountName") for d in docs
                  if d["kind"] in ("DaemonSet", "Deployment")
                  and d["metadata"]["labels"].get("app.kubernetes.io/component") in ("agent", "controller")}
        if pod_sa.get("DaemonSet") != agent_sa or pod_sa.get("Deployment") != ctrl_sa:
            bad.append(f"agent ServiceAccount, {name}: agent {pod_sa.get('DaemonSet')!r}, controller "
                       f"{pod_sa.get('Deployment')!r}, want {agent_sa!r} and {ctrl_sa!r}")
        sas = [d for d in docs if d["kind"] == "ServiceAccount" and d["metadata"]["name"] == agent_sa]
        if created and (len(sas) != 1 or sas[0].get("automountServiceAccountToken") is not False):
            bad.append(f"agent ServiceAccount, {name}: want one {agent_sa} with automountServiceAccountToken false")
        if not created and agent_sa != ctrl_sa and sas:
            bad.append(f"agent ServiceAccount, {name}: renders {agent_sa} with serviceAccount.create false")
        if agent_sa != ctrl_sa:
            for d in docs:
                if d["kind"] in ("RoleBinding", "ClusterRoleBinding") and any(
                        s.get("kind") == "ServiceAccount" and s.get("name") == agent_sa for s in d.get("subjects") or []):
                    bad.append(f"agent ServiceAccount, {name}: {d['kind']} {d['metadata']['name']} grants the agent's account")
    res = helm(["--set", "agent.serviceAccount.name=t-kconmon-ng"])
    if res.returncode == 0 or "agent.serviceAccount.name" not in res.stderr:
        bad.append("agent ServiceAccount: the controller's name for the agent is not refused")
    return bad


PRESENCE_RENDERS = [
    ("default", [], "t-kconmon-ng-controller-state"),
    ("named", ["--set", "controller.stateConfigMap.name=kc-state"], "kc-state"),
    ("leader election off", ["--set", "controller.leaderElection=false"], "t-kconmon-ng-controller-state"),
]


def presence_role():
    """pods get/list/watch in the namespace; the state ConfigMap by name, get/update, never create."""
    bad = []
    for name, args, state in PRESENCE_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"presence Role, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        roles = [d for d in docs if d["kind"] == "Role" and d["metadata"]["name"].endswith("-presence")]
        bindings = [d for d in docs if d["kind"] == "RoleBinding" and d["metadata"]["name"].endswith("-presence")]
        if len(roles) != 1 or len(bindings) != 1:
            bad.append(f"presence Role, {name}: want one Role and one RoleBinding, got {len(roles)} and {len(bindings)}")
            continue
        grants = {}
        for rule in roles[0]["rules"]:
            for res_name in rule["resources"]:
                key = (tuple(rule.get("apiGroups", [])), res_name, tuple(rule.get("resourceNames") or ()))
                grants.setdefault(key, set()).update(rule["verbs"])
        want = {(("",), "pods", ()): {"get", "list", "watch"}, (("",), "configmaps", (state,)): {"get", "update"}}
        if grants != want:
            bad.append(f"presence Role, {name}: grants {grants}, want {want}")
        b = bindings[0]
        if b["roleRef"]["name"] != roles[0]["metadata"]["name"] or [s["kind"] for s in b["subjects"]] != ["ServiceAccount"]:
            bad.append(f"presence Role, {name}: the RoleBinding does not bind the Role to the ServiceAccount")
    res = helm(["--set", "rbac.create=false"])
    if res.returncode != 0:
        bad.append(f"presence Role, rbac.create=false: did not render: {res.stderr.strip()}")
    elif any(d and d["kind"] in ("Role", "RoleBinding") and d["metadata"]["name"].endswith("-presence")
             for d in yaml.safe_load_all(res.stdout)):
        bad.append("presence Role rendered with rbac.create=false")
    return bad


SELECTOR_RENDERS = [
    ("default", []),
    ("nameOverride", ["--set", "nameOverride=kcm"]),
    ("fullnameOverride", ["--set", "fullnameOverride=mon"]),
    ("leader election off", ["--set", "controller.leaderElection=false"]),
]


def agent_pod_selector():
    """The controller watches exactly the pods the agent DaemonSet selects, by the container the chart names agent."""
    bad = []
    for name, args in SELECTOR_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"agent pod selector, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        ds = [d for d in docs if d["kind"] == "DaemonSet"]
        env = controller_env(docs, "KCONMON_NG_AGENT_POD_SELECTOR")
        if len(ds) != 1 or len(env) != 1:
            bad.append(f"agent pod selector, {name}: {len(ds)} DaemonSets and {len(env)} selector env values")
            continue
        got = dict(term.split("=", 1) for term in env[0].split(","))
        match = ds[0]["spec"]["selector"]["matchLabels"]
        if got != match:
            bad.append(f"agent pod selector, {name}: KCONMON_NG_AGENT_POD_SELECTOR {env[0]!r} is not the "
                       f"DaemonSet's matchLabels {match}")
        if [c["name"] for c in ds[0]["spec"]["template"]["spec"]["containers"]][:1] != ["agent"]:
            bad.append(f"agent pod selector, {name}: the DaemonSet's agent container is not named agent")
    return bad


SCHEDULING_RENDERS = [
    ("default", []),
    ("full values", ["-f", os.path.join(CHART, "ci", "full-values.yaml")]),
    ("host network", ["-f", os.path.join(CHART, "ci", "host-network-values.yaml")]),
    ("selector, affinity, keyed tolerations", [
        "--set-json", 'agent.nodeSelector={"role":"worker"}',
        "--set-json", 'agent.affinity={"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":'
                      '{"nodeSelectorTerms":[{"matchExpressions":[{"key":"gpu","operator":"DoesNotExist"}]}]}}}',
        "--set-json", 'agent.tolerations=[{"key":"dedicated","operator":"Equal","value":"x","effect":"NoExecute",'
                      '"tolerationSeconds":300}]']),
    ("no tolerations", ["--set-json", "agent.tolerations=[]"]),
    ("tolerations null (--reuse-values over a values file that cleared them)", ["--set", "agent.tolerations=null"]),
]


def agent_scheduling():
    """The controller's copy of the agent's scheduling constraints is the DaemonSet's own pod spec."""
    bad = []
    for name, args in SCHEDULING_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"agent scheduling, {name}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        ds = [d for d in docs if d["kind"] == "DaemonSet"]
        env = controller_env(docs, "KCONMON_NG_AGENT_SCHEDULING")
        if len(ds) != 1 or len(env) != 1:
            bad.append(f"agent scheduling, {name}: {len(ds)} DaemonSets and {len(env)} scheduling env values")
            continue
        spec = ds[0]["spec"]["template"]["spec"]
        want = {"nodeSelector": spec.get("nodeSelector") or {}, "affinity": spec.get("affinity") or {},
                "tolerations": spec.get("tolerations") or [], "hostNetwork": bool(spec.get("hostNetwork", False))}
        try:
            got = json.loads(env[0])
        except (TypeError, json.JSONDecodeError) as e:
            bad.append(f"agent scheduling, {name}: KCONMON_NG_AGENT_SCHEDULING {env[0]!r} is not JSON: {e}")
            continue
        if got != want:
            bad.append(f"agent scheduling, {name}: KCONMON_NG_AGENT_SCHEDULING {got} is not the DaemonSet's {want}")
    return bad


INGRESS = [*CONSOLE, "--set", "console.ingress.enabled=true",
           "--set", "console.ingress.hosts[0].host=console.example.com",
           "--set", "console.ingress.hosts[0].paths[0].path=/",
           "--set", "console.ingress.hosts[0].paths[0].pathType=Prefix"]
SHARED_ADDRESS = "console.clientAddress.trustedProxyCIDRs \u2014 empty behind an Ingress"
# The entry must not steer the operator to trust more than the ingress controller.
SPOOF_WARNING = "a pod inside the list can name any client address"
GATEWAY = ["--set", "controller.externalGateway.enabled=true",
           "--set", "controller.externalGateway.tls.secretName=gw-tls",
           "--set", "controller.externalGateway.bootstrapToken.secretName=gw-token"]
GATEWAY_SOURCE_RANGES = ["--set", "controller.externalGateway.service.loadBalancerSourceRanges[0]=203.0.113.0/24"]
NODE_SOURCES = "controller.externalGateway.service.externalTrafficPolicy \u2014 Cluster"
NO_STANDBY = "controller.replicaCount=1 \u2014 no standby"
BINDING_OFF = "controller.callerBinding=off \u2014 an agent's Register and Deregister are not bound"
BINDING_STRICT = "controller.callerBinding=strict \u2014 a pod-network agent's calls must come from its pod IP"
NODE_RELABEL = "relabel __meta_kubernetes_pod_node_name to node"
ALL_REPLICA_LOGS = "app.kubernetes.io/component=controller --prefix"
SPREAD = "spread over nodes where it can"
COARSE_RESOLUTION = "can still count toward NodeNetworkFlapping if enough checks fail"
ICMP_OFF = "config.checkers.icmp.enabled=false \u2014 the network verdicts rest on TCP timeouts and unreachables alone"
ICMP_OFF_PODNET = "NodeNetworkDown's dead-pod-network branch is off too"
TCP_OFF = "config.checkers.tcp.enabled=false \u2014 the network verdicts rest on lost pings alone"
NO_NETWORK_VERDICTS = "config.checkers.tcp and .icmp \u2014 both off"
ZONE_ONLY_VERDICTS = "agent.metrics.detail=zone-only \u2014 no per-pair series reach Prometheus"
LEADERLESS_NO_STANDBY = "controller.leaderElection=false \u2014 one controller and no standby"
LEADERLESS_2_5 = "alerts are inactive"
COARSE_TIMING = "reference/alerts/#timing"
NO_ANCHORS = "config.checkers.uplink.anchors \u2014 empty"
SOCKET_DENIED = "config.checkers.uplink with agent.hostNetwork"
TRACE_NODES = "networkPolicy.nodeCidrs \u2014 empty: episode traces"
GATEWAY_CLOSED = "networkPolicy.uplinkEgress \u2014 empty, so the agents do not look for their gateway"
FULL_MESH_ABOVE_75 = "Above 75 nodes use sparse topology; full mesh can miss rule evaluations."
NOTES = [
    ("networkPolicy without uplinkEgress", ["--set", "networkPolicy.enabled=true"], GATEWAY_CLOSED, True),
    ("networkPolicy with uplinkEgress", NP, GATEWAY_CLOSED, False),
    ("networkPolicy without uplinkEgress, discovery off", [
        "--set", "networkPolicy.enabled=true", "--set", "config.checkers.uplink.gateway.discovery=off"],
     GATEWAY_CLOSED, False),
    ("networkPolicy without uplinkEgress, host network", [
        "--set", "networkPolicy.enabled=true", "--set", "agent.hostNetwork=true",
        "--set", "networkPolicy.nodeCidrs[0]=10.0.0.0/16"], GATEWAY_CLOSED, False),
    ("networkPolicy off", [], GATEWAY_CLOSED, False),
    ("networkPolicy without nodeCidrs on Cilium (the agent's CNP covers node addresses)", [
        *NP, "--set", "networkPolicy.ciliumKubeAPIEgress=true"],
     TRACE_NODES, False),
    ("uplink without anchors (the default)", [], NO_ANCHORS, True),
    ("uplink with anchors", ANCHORS, NO_ANCHORS, False),
    ("uplink off", ["--set", "config.checkers.uplink.enabled=false"], NO_ANCHORS, False),
    ("uplink, pod network", [], SOCKET_DENIED, False),
    ("uplink, host network", ["--set", "agent.hostNetwork=true"], SOCKET_DENIED, True),
    ("uplink off, host network", ["--set", "agent.hostNetwork=true", "--set", "config.checkers.uplink.enabled=false"],
     SOCKET_DENIED, False),
    ("networkPolicy without nodeCidrs, pod network", NP, TRACE_NODES, True),
    ("networkPolicy with nodeCidrs", [*NP, "--set", "networkPolicy.nodeCidrs[0]=10.0.0.0/16"], TRACE_NODES, False),
    ("networkPolicy off", [], TRACE_NODES, False),
    ("caller binding off", ["--set", "controller.callerBinding=off"], BINDING_OFF, True),
    ("caller binding node (the default)", [], BINDING_OFF, False),
    ("caller binding strict", ["--set", "controller.callerBinding=strict"], BINDING_STRICT, True),
    ("caller binding, no key (--reuse-values over older values)", ["--set", "controller.callerBinding=null"],
     BINDING_STRICT, False),
    ("two controller replicas", [], NO_STANDBY, False),
    ("one controller replica", ["--set", "controller.replicaCount=1"], NO_STANDBY, True),
    ("leader election off, one replica by default (its own entry covers it)", LEADERLESS, NO_STANDBY, False),
    ("registrations read from every replica, leader or not", [], ALL_REPLICA_LOGS, True),
    ("registrations without an election", LEADERLESS, ALL_REPLICA_LOGS, False),
    ("default anti-affinity spreads the replicas", [], SPREAD, True),
    ("a user affinity makes no spreading claim", ["--set", "controller.affinity.podAntiAffinity.foo=bar"], SPREAD, False),
    ("no ServiceMonitor: scrape it yourself, with node", [], NODE_RELABEL, True),
    ("ServiceMonitor", ["--set", "serviceMonitor.enabled=true"], NODE_RELABEL, False),
    ("ingress, both trust lists empty", INGRESS, SHARED_ADDRESS, True),
    ("ingress, no clientAddress block (--reuse-values over 2.4.x values)",
     [*INGRESS, "--set", "console.clientAddress=null"], SHARED_ADDRESS, True),
    ("ingress, clientAddress set", [*INGRESS, *CLIENT_ADDRESS], SHARED_ADDRESS, False),
    ("ingress, auth.header list set", [*INGRESS, "--set-json", "console.auth.header.trustedProxyCIDRs="
                                       + json.dumps(CIDRS)], SHARED_ADDRESS, False),
    ("no ingress", CONSOLE, SHARED_ADDRESS, False),
    ("gateway, default traffic policy", GATEWAY, NODE_SOURCES, True),
    ("gateway, NodePort (source ranges do not apply)",
     [*GATEWAY, *GATEWAY_SOURCE_RANGES, "--set", "controller.externalGateway.service.type=NodePort"],
     NODE_SOURCES, True),
    ("gateway, externalTrafficPolicy Local",
     [*GATEWAY, "--set", "controller.externalGateway.service.externalTrafficPolicy=Local"], NODE_SOURCES, False),
    ("gateway, LoadBalancer with source ranges", [*GATEWAY, *GATEWAY_SOURCE_RANGES], NODE_SOURCES, False),
    ("no gateway", [], NODE_SOURCES, False),
    ("resolution 1m", [*RULES, "--set", "prometheusRule.resolution=1m"], COARSE_RESOLUTION, True),
    ("resolution 1m from the ServiceMonitor", [*RULES, *SCRAPED, "--set", "serviceMonitor.interval=1m"],
     COARSE_RESOLUTION, True),
    ("resolution 59s", [*RULES, "--set", "prometheusRule.resolution=59s"], COARSE_RESOLUTION, False),
    ("resolution 1m with the rules off", ["--set", "prometheusRule.resolution=1m"], COARSE_RESOLUTION, False),
    ("every checker on", RULES_15S, ICMP_OFF, False),
    ("ICMP off", [*RULES_15S, *NO_ICMP], ICMP_OFF, True),
    ("ICMP off: the dead-pod-network branch is named", [*RULES_15S, *NO_ICMP], ICMP_OFF_PODNET, True),
    ("ICMP off with the rules off", NO_ICMP, ICMP_OFF, False),
    ("TCP off", [*RULES_15S, *NO_TCP], TCP_OFF, True),
    ("TCP and ICMP off", [*RULES_15S, *NO_TCP, *NO_ICMP], NO_NETWORK_VERDICTS, True),
    ("TCP and ICMP off: no single-checker entry", [*RULES_15S, *NO_TCP, *NO_ICMP], ICMP_OFF, False),
    ("zone-only", [*RULES_15S, *ZONE_ONLY], ZONE_ONLY_VERDICTS, True),
    ("counters-only keeps the verdicts", [*RULES_15S, *SCRAPED, "--set", "agent.metrics.detail=counters-only"],
     ZONE_ONLY_VERDICTS, False),
    ("leader election off: one replica without a standby", LEADERLESS, LEADERLESS_NO_STANDBY, True),
    ("leader election on: no leaderless entry", [], LEADERLESS_NO_STANDBY, False),
    ("leader election off: the presence alerts work since 3.0.0", LEADERLESS, LEADERLESS_2_5, False),
    ("resolution 1m: the later pages are pointed at", [*RULES, "--set", "prometheusRule.resolution=1m"],
     COARSE_TIMING, True),
    ("resolution 15s: no timing pointer", RULES_15S, COARSE_TIMING, False),
    # The chart cannot see the fleet size, so the 75-node warning rides on the full mesh summary alone.
    ("full mesh: the 75-node warning", ["--set", "topology.mode=full"], FULL_MESH_ABOVE_75, True),
    ("default sparse: no full mesh warning", [], FULL_MESH_ABOVE_75, False),
    ("sparse with a floor above 76: the warning stays", ["--set", "topology.sparse.autoThreshold=200"],
     FULL_MESH_ABOVE_75, True),
    ("sparse with the floor at 76: no warning", ["--set", "topology.sparse.autoThreshold=76"], FULL_MESH_ABOVE_75, False),
]


def notes():
    """Each NOTES entry is listed exactly where its setting is still open."""
    bad = []
    for name, args, entry, want in NOTES:
        res = subprocess.run(["helm", "install", "t", CHART, "--dry-run=client", *args],
                             capture_output=True, text=True)
        if res.returncode != 0:
            bad.append(f"NOTES {name}: did not render: {res.stderr.strip()}")
            continue
        got = entry in res.stdout
        if got != want:
            bad.append(f"NOTES {name}: entry {entry!r} {'present' if got else 'missing'}, want "
                       f"{'present' if want else 'absent'}")
        if got and entry == SHARED_ADDRESS and SPOOF_WARNING not in res.stdout:
            bad.append(f"NOTES {name}: shared-address entry lacks the warning {SPOOF_WARNING!r}")
    return bad


ALERTS_DOC = os.environ.get("ALERTS_DOC") or os.path.join(CHART, "..", "..", "docs", "reference", "alerts.md")
# Renders that between them switch on every built-in alert the chart can ship.
RUNBOOK_RENDERS = [
    ("default rules", [*RULES_15S, *SCRAPED]),
    ("every optional alert on", [*RULES_15S, *SCRAPED, "--set", "prometheusRule.externalAgentDown.enabled=true"]),
    ("zone-only", [*RULES_15S, *ZONE_ONLY]),
    ("console on", [*RULES_15S, *SCRAPED, *CONSOLE]),
]


def doc_anchors(text):
    """The heading ids mkdocs' toc extension gives a page (its default slugify), duplicates included."""
    out = []
    fence = False
    for line in text.splitlines():
        if line.startswith("```"):
            fence = not fence
        m = None if fence else re.match(r"#{1,6}\s+(.*?)\s*#*\s*$", line)
        if m:
            out.append(re.sub(r"[-\s]+", "-", re.sub(r"[^\w\s-]", "", m.group(1)).strip().lower()))
    return out


def runbook_anchors():
    """Every runbook_url the chart renders lands on a heading of the alert reference, the removed 2.5.2
    alerts keep theirs, no heading id repeats (mkdocs would suffix the second) and every in-page link
    resolves: a renamed heading otherwise breaks the link in every notification silently."""
    bad = []
    try:
        with open(ALERTS_DOC, encoding="utf-8") as f:
            text = f.read()
    except OSError as e:
        return [f"runbooks: cannot read {ALERTS_DOC}: {e}"]
    anchors = doc_anchors(text)
    have = set(anchors)
    for a in sorted({a for a in anchors if anchors.count(a) > 1}):
        bad.append(f"runbooks: heading id #{a} appears {anchors.count(a)} times in {ALERTS_DOC}")
    for a in sorted(set(re.findall(r"\]\(#([^)]+)\)", text)) - have):
        bad.append(f"runbooks: in-page link #{a} has no heading in {ALERTS_DOC}")
    prefix = "https://esdmitrii.github.io/kconmon-ng/reference/alerts/#"
    for name in sorted(REMOVED_ALERTS):
        if name.lower() not in have:
            bad.append(f"runbooks: removed alert {name} has no heading #{name.lower()} pointing to its successor")
    for name, args in RUNBOOK_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"runbooks {name}: did not render: {res.stderr.strip()}")
            continue
        for g in rendered_groups(res.stdout) or []:
            for r in g.get("rules") or []:
                if "alert" not in r:
                    continue
                url = (r.get("annotations") or {}).get("runbook_url", "")
                if not url.startswith(prefix):
                    bad.append(f"runbooks {name}: {r['alert']} runbook_url {url!r} is not under {prefix}")
                elif url[len(prefix):] != r["alert"].lower():
                    bad.append(f"runbooks {name}: {r['alert']} runbook_url points at #{url[len(prefix):]}")
                elif url[len(prefix):] not in have:
                    bad.append(f"runbooks {name}: {r['alert']} has no section #{r['alert'].lower()} in {ALERTS_DOC}")
    return bad


def helm_test_log():
    """The helm test pod prints each step on its own line, though /healthz answers "ok" without a newline."""
    res = helm([])
    if res.returncode != 0:
        return [f"default values did not render: {res.stderr.strip()}"]
    pods = [d for d in yaml.safe_load_all(res.stdout)
            if d and d["kind"] == "Pod" and "helm.sh/hook" in d["metadata"].get("annotations", {})]
    if len(pods) != 1:
        return [f"want one helm test Pod, got {len(pods)}"]
    script = pods[0]["spec"]["containers"][0]["command"][-1]
    with tempfile.TemporaryDirectory() as bin_dir:
        curl = os.path.join(bin_dir, "curl")
        with open(curl, "w") as f:
            f.write("#!/bin/sh\nprintf ok\n")
        os.chmod(curl, 0o755)
        run = subprocess.run(["sh", "-c", script], capture_output=True, text=True,
                             env={**os.environ, "PATH": bin_dir + os.pathsep + os.environ["PATH"]})
    if run.returncode != 0 or not any(line.startswith("Health check passed") for line in run.stdout.splitlines()):
        return [f"helm test log {run.stdout!r} (exit {run.returncode}): want a line starting 'Health check passed'"]
    return []


def agent_pod_uid():
    """The agent container carries KCONMON_NG_POD_UID from metadata.uid, with and without hostNetwork."""
    bad = []
    for name, args in [("default", []), ("hostNetwork", ["--set", "agent.hostNetwork=true"])]:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"agent pod UID, {name}: did not render: {res.stderr.strip()}")
            continue
        refs = [((e.get("valueFrom") or {}).get("fieldRef") or {}).get("fieldPath")
                for d in yaml.safe_load_all(res.stdout) if d and d["kind"] == "DaemonSet"
                for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env", [])
                if e["name"] == "KCONMON_NG_POD_UID"]
        if refs != ["metadata.uid"]:
            bad.append(f"agent pod UID, {name}: KCONMON_NG_POD_UID field refs {refs}, want ['metadata.uid']")
    return bad


GRACE_RENDERS = [
    ("default", [], None, 30),
    ("45", ["--set", "agent.terminationGracePeriodSeconds=45"], None, 45),
    ("no key (--reuse-values over 2.5.x values)", ["--set", "agent.terminationGracePeriodSeconds=null"], None, 30),
    ("1234567 from a values file", [], 1234567, 1234567),
]


def agent_grace_period():
    """The agent's deregister budget is cut from the grace period it is told, so the env and the pod field
    must be one number; from a values file Helm reads it as a float64, which must still render as digits."""
    bad = []
    for name, args, from_file, want in GRACE_RENDERS:
        path = None
        if from_file is not None:
            with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
                yaml.safe_dump({"agent": {"terminationGracePeriodSeconds": from_file}}, f)
            path = f.name
            args = [*args, "-f", path]
        try:
            res = helm(args)
        finally:
            if path:
                os.unlink(path)
        if res.returncode != 0:
            bad.append(f"agent grace period, {name}: did not render: {res.stderr.strip()}")
            continue
        pods = [d["spec"]["template"]["spec"] for d in yaml.safe_load_all(res.stdout) if d and d["kind"] == "DaemonSet"]
        got = [p.get("terminationGracePeriodSeconds") for p in pods]
        env = [e.get("value") for p in pods for c in p["containers"] for e in c.get("env", [])
               if e["name"] == "KCONMON_NG_TERMINATION_GRACE_PERIOD_SECONDS"]
        if got != [want] or env != [str(want)]:
            bad.append(f"agent grace period, {name}: terminationGracePeriodSeconds {got!r} and "
                       f"KCONMON_NG_TERMINATION_GRACE_PERIOD_SECONDS {env!r}, want [{want}] and ['{want}']")
    return bad


UDP_RENDERS = [
    ("defaults", [], {"enabled": True, "interval": "5s", "packets": 5}),
    ("tuned", ["--set", "config.checkers.udp.probeTimeout=500ms", "--set", "config.checkers.udp.packetGap=0s"],
     {"enabled": True, "interval": "5s", "probeTimeout": "500ms", "packetGap": "0s", "packets": 5}),
    ("defaults spelled differently", ["--set", "config.checkers.udp.probeTimeout=1000ms",
                                      "--set", "config.checkers.udp.packetGap=0.02s"],
     {"enabled": True, "interval": "5s", "packets": 5}),
    ("2.5.2 timeout kept", ["--set", "config.checkers.udp.timeout=250ms"], {"enabled": True, "interval": "5s", "packets": 5}),
    ("no burst keys (--reuse-values over 2.5.x values)", ["--set", "config.checkers.udp.probeTimeout=null",
                                                         "--set", "config.checkers.udp.packetGap=null",
                                                         "--set", "config.checkers.udp.timeout=250ms"],
     {"enabled": True, "interval": "5s", "packets": 5}),
]


TCP_RENDERS = [
    ("defaults", [], {"enabled": True, "interval": "5s", "timeout": "3s"}),
    ("2.x timeout carried over", ["--set", "config.checkers.tcp.timeout=1s"],
     {"enabled": True, "interval": "5s", "timeout": "1s"}),
]


def tcp_block():
    """The agent's tcp block writes timeout whatever its value: the key exists in 2.x, so an agent the
    DaemonSet has not replaced yet reads it, and only its default changed in 3.0.0."""
    bad = []
    for name, args, want in TCP_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"tcp {name}: did not render: {res.stderr.strip()}")
            continue
        cfg = next((yaml.safe_load(d["data"]["config.yaml"]) for d in yaml.safe_load_all(res.stdout)
                    if d and d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "t-kconmon-ng-config"), None)
        got = ((cfg or {}).get("checkers") or {}).get("tcp")
        if got != want:
            bad.append(f"tcp {name}: checkers.tcp in config.yaml is {got!r}, want {want!r}")
    return bad


def udp_burst():
    """The agent's udp block carries probeTimeout and packetGap only when they differ from the agent's
    defaults (an agent before 3.0.0 refuses them), and never the removed per-packet timeout."""
    bad = []
    for name, args, want in UDP_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"udp {name}: did not render: {res.stderr.strip()}")
            continue
        cfg = next((yaml.safe_load(d["data"]["config.yaml"]) for d in yaml.safe_load_all(res.stdout)
                    if d and d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "t-kconmon-ng-config"), None)
        got = ((cfg or {}).get("checkers") or {}).get("udp")
        if got != want:
            bad.append(f"udp {name}: checkers.udp in config.yaml is {got!r}, want {want!r}")
    return bad


# (name, args, checkers.mtr, checkers.uplink): written only off the agent's defaults, which an agent
# before 3.0.0 refuses; cooldown never, since 3.0.0 reads targetCooldown (card uplink-trace 4.7).
TRACE_RENDERS = [
    ("defaults", [], {"maxHops": 30}, None),
    ("2.5.2 cooldown carried over", ["--set", "config.checkers.mtr.cooldown=60s"], {"maxHops": 30}, None),
    ("defaults spelt otherwise", ["--set", "config.checkers.mtr.interval=1000ms",
                                  "--set", "config.checkers.mtr.targetCooldown=900s",
                                  "--set", "config.checkers.uplink.interval=5000ms",
                                  "--set", "config.checkers.uplink.packetGap=20000us"], {"maxHops": 30}, None),
    ("--reuse-values over 2.x values (no trace keys, no uplink block)",
     ["--set", "config.checkers.uplink=null", "--set", "config.checkers.mtr.cycles=null",
      "--set", "config.checkers.mtr.trigger=null"], {"maxHops": 30}, None),
    ("mtr tuned", ["--set", "config.checkers.mtr.maxHops=20", "--set", "config.checkers.mtr.cycles=10",
                   "--set", "config.checkers.mtr.interval=500ms", "--set", "config.checkers.mtr.size=0",
                   "--set", "config.checkers.mtr.targetCooldown=30m", "--set", "config.checkers.mtr.maxConcurrent=1",
                   "--set", "config.checkers.mtr.maxPerHour=12", "--set", "config.checkers.mtr.trigger.window=2m",
                   "--set", "config.checkers.mtr.trigger.lostPackets=5", "--set", "config.checkers.mtr.trigger.lossRatio=0.05"],
     {"maxHops": 20, "cycles": 10, "interval": "500ms", "size": 0, "targetCooldown": "30m", "maxConcurrent": 1,
      "maxPerHour": 12, "trigger": {"window": "2m", "lostPackets": 5, "lossRatio": 0.05}}, None),
    ("uplink off", ["--set", "config.checkers.uplink.enabled=false"], {"maxHops": 30}, {"enabled": False}),
    ("uplink tuned", ["--set", "config.checkers.uplink.interval=10s", "--set", "config.checkers.uplink.packets=20",
                      "--set", "config.checkers.uplink.packetGap=10ms", "--set", "config.checkers.uplink.probeTimeout=2s",
                      "--set", "config.checkers.uplink.gateway.discovery=route"], {"maxHops": 30},
     {"interval": "10s", "packets": 20, "packetGap": "10ms", "probeTimeout": "2s", "gateway": {"discovery": "route"}}),
    ("uplink anchors", ANCHORS, {"maxHops": 30},
     {"anchors": [{"name": "cloudflare", "address": "1.1.1.1"}, {"name": "v6", "address": "2606:4700::1111"}]}),
    # The gateway is found at runtime; a policy without a rule to it would read as 100% loss.
    ("networkPolicy without uplinkEgress: discovery off", ["--set", "networkPolicy.enabled=true"], {"maxHops": 30},
     {"gateway": {"discovery": "off"}}),
    ("networkPolicy without uplinkEgress, discovery route: off", [
        "--set", "networkPolicy.enabled=true", "--set", "config.checkers.uplink.gateway.discovery=route"],
     {"maxHops": 30}, {"gateway": {"discovery": "off"}}),
    ("networkPolicy with uplinkEgress: discovery as set", NP, {"maxHops": 30}, None),
    ("networkPolicy, host network: discovery as set (the policy does not apply)", [
        "--set", "networkPolicy.enabled=true", "--set", "agent.hostNetwork=true",
        "--set", "networkPolicy.nodeCidrs[0]=10.0.0.0/16"], {"maxHops": 30}, None),
    ("networkPolicy without uplinkEgress, uplink off", [
        "--set", "networkPolicy.enabled=true", "--set", "config.checkers.uplink.enabled=false"], {"maxHops": 30},
     {"enabled": False}),
]


def config_of(out):
    return next((yaml.safe_load(d["data"]["config.yaml"]) for d in yaml.safe_load_all(out)
                 if d and d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "t-kconmon-ng-config"), None) or {}


def trace_config():
    bad = []
    for name, args, mtr, uplink in TRACE_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"trace config {name}: did not render: {res.stderr.strip()}")
            continue
        checkers = config_of(res.stdout).get("checkers") or {}
        if checkers.get("mtr") != mtr:
            bad.append(f"trace config {name}: checkers.mtr in config.yaml is {checkers.get('mtr')!r}, want {mtr!r}")
        if checkers.get("uplink") != uplink:
            bad.append(f"trace config {name}: checkers.uplink in config.yaml is {checkers.get('uplink')!r}, want {uplink!r}")
    return bad


def egress_rules(out, component):
    for d in yaml.safe_load_all(out):
        if d and d.get("kind") == "NetworkPolicy" and d["metadata"]["labels"].get("app.kubernetes.io/component") == component:
            return d["spec"].get("egress") or []
    return None


def ipblock_rules(rules):
    """{cidr: ports} for the egress rules that name ipBlocks only."""
    out = {}
    for r in rules or []:
        for peer in r.get("to") or []:
            if "ipBlock" in peer:
                out[peer["ipBlock"]["cidr"]] = r.get("ports")
    return out


NODE_CIDRS = ["--set-json", 'networkPolicy.nodeCidrs=["10.0.0.0/16","fd00:10::/64"]']
WALK = "192.0.2.1/32"
# (name, args, {cidr: ports} the agent's policy must hold, cidrs it must not): anchors as /32 and /128,
# the peers' node addresses for traces, the operator's gateway rule, all ports-less (ICMP; the UDP
# trace fallback), and the gateway walk's destination when no anchor is there to aim at.
UPLINK_POLICY_RENDERS = [
    ("defaults", NP, {"198.18.0.0/15": None, WALK: None}, ["10.0.0.0/16"]),
    ("anchors and node CIDRs", [*NP, *ANCHORS, *NODE_CIDRS],
     {"1.1.1.1/32": None, "2606:4700::1111/128": None, "10.0.0.0/16": None, "fd00:10::/64": None,
      "198.18.0.0/15": None}, [WALK]),
    ("discovery route: no walk", [*NP, "--set", "config.checkers.uplink.gateway.discovery=route"],
     {"198.18.0.0/15": None}, [WALK]),
    ("discovery off: no gateway rule needed", ["--set", "networkPolicy.enabled=true",
                                               "--set", "config.checkers.uplink.gateway.discovery=off", *ANCHORS],
     {"1.1.1.1/32": None}, [WALK]),
    ("no uplinkEgress: anchors only, no walk", ["--set", "networkPolicy.enabled=true", *ANCHORS],
     {"1.1.1.1/32": None, "2606:4700::1111/128": None}, [WALK]),
    ("no uplinkEgress, no anchors: no walk", ["--set", "networkPolicy.enabled=true"], {}, [WALK]),
    ("uplink off: node traces only", ["--set", "networkPolicy.enabled=true", "--set", "config.checkers.uplink.enabled=false",
                                      *ANCHORS, *NODE_CIDRS], {"10.0.0.0/16": None}, ["1.1.1.1/32", WALK]),
]


def uplink_policy():
    bad = []
    for name, args, want, absent in UPLINK_POLICY_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"uplink policy {name}: did not render: {res.stderr.strip()}")
            continue
        got = ipblock_rules(egress_rules(res.stdout, "agent"))
        for cidr, ports in want.items():
            if cidr not in got:
                bad.append(f"uplink policy {name}: the agent has no egress to {cidr}")
            elif got[cidr] != ports:
                bad.append(f"uplink policy {name}: the agent's egress to {cidr} has ports {got[cidr]!r}, want none (ICMP)")
        for cidr in absent:
            if cidr in got:
                bad.append(f"uplink policy {name}: the agent has egress to {cidr}, which it should not")
        ctl = ipblock_rules(egress_rules(res.stdout, "controller"))
        leaked = [c for c in (*want, *absent) if c in ctl]
        if leaked:
            bad.append(f"uplink policy {name}: the controller inherits the agent's uplink egress {leaked}")
    return bad


def agent_host_ips():
    """Peers trace to a node's address and the gateway walk skips the node's own: status.hostIPs, in both
    network modes."""
    bad = []
    for name, args in (("pod network", []), ("host network", ["--set", "agent.hostNetwork=true"])):
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"KCONMON_NG_HOST_IPS {name}: did not render: {res.stderr.strip()}")
            continue
        ds = [d for d in yaml.safe_load_all(res.stdout) if d and d.get("kind") == "DaemonSet"]
        env = {e["name"]: e for c in ds[0]["spec"]["template"]["spec"]["containers"] for e in c.get("env") or []}
        got = ((env.get("KCONMON_NG_HOST_IPS") or {}).get("valueFrom") or {}).get("fieldRef", {}).get("fieldPath")
        if got != "status.hostIPs":
            bad.append(f"KCONMON_NG_HOST_IPS {name}: fieldPath {got!r}, want status.hostIPs")
    return bad


TOPOLOGY_RENDERS = [
    # The chart default since 3.0.0 (13.12): sparse above 75 nodes, full mesh through 75, six probers.
    ("chart defaults", [], {"mode": "sparse", "sparse": {"autoThreshold": 76}}),
    ("full mode", ["--set", "topology.mode=full"], None),
    ("sparse defaults", SPARSE, {"mode": "sparse", "sparse": {"autoThreshold": 76}}),
    ("sparse without a floor", [*SPARSE, "--set", "topology.sparse.autoThreshold=0"],
     {"mode": "sparse", "sparse": {"autoThreshold": 0}}),
    ("sparse probersPerNode 4", [*SPARSE, "--set", "topology.sparse.probersPerNode=4",
                                 "--set", "topology.sparse.autoThreshold=12"],
     {"mode": "sparse", "sparse": {"probersPerNode": 4, "autoThreshold": 12}}),
    ("sparse probersPerNode 6 spelled out", [*SPARSE, "--set", "topology.sparse.probersPerNode=6"],
     {"mode": "sparse", "sparse": {"autoThreshold": 76}}),
    ("sparse with the 2.5.2 knobs at their defaults", [*SPARSE, "--set", "topology.sparse.ringDegree=2",
                                                        "--set", "topology.sparse.zoneChords=2"],
     {"mode": "sparse", "sparse": {"autoThreshold": 76}}),
]


def sparse_topology():
    """probersPerNode reaches config.yaml only off its default (a controller or agent before 3.0.0 exits
    on the key), and the removed ringDegree and zoneChords never do."""
    bad = []
    for name, args, want in TOPOLOGY_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"topology {name}: did not render: {res.stderr.strip()}")
            continue
        cfg = next((yaml.safe_load(d["data"]["config.yaml"]) for d in yaml.safe_load_all(res.stdout)
                    if d and d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "t-kconmon-ng-config"), None)
        got = (cfg or {}).get("topology")
        if got != want:
            bad.append(f"topology {name}: topology in config.yaml is {got!r}, want {want!r}")
    return bad


PAIR = {"source_node": "node-a", "destination_node": "node-b", "source_zone": "zone-a", "destination_zone": "zone-b"}
ZONE = {"source_zone": "zone-a", "destination_zone": "zone-b"}
AGENT = {"source_node": "node-a"}
DETAIL_MODES = ("full", "counters-only", "zone-only")
EVERY_MODE = set(DETAIL_MODES)
# (series name after the prefix, labels, the detail modes that keep it)
VALVE_SERIES = [
    ("udp_packets_sent_total", PAIR, {"full", "counters-only"}),
    ("udp_packets_received_total", PAIR, {"full", "counters-only"}),
    ("tcp_failures_total", {**PAIR, "reason": "timeout"}, {"full", "counters-only"}),
    ("tcp_results_total", {**PAIR, "result": "fail"}, {"full", "counters-only"}),
    ("probe_intended", {"source_node": "node-a", "destination_node": "node-b"}, {"full", "counters-only"}),
    ("pair_order", PAIR, {"full", "counters-only"}),
    ("zone_pair_order", ZONE, EVERY_MODE),
    ("tcp_connect_duration_seconds_bucket", {**PAIR, "le": "3"}, {"full"}),
    ("udp_rtt_seconds_count", PAIR, {"full"}),
    ("agent_sched_latency_p99_seconds", AGENT, EVERY_MODE),
    ("agent_cpu_throttled_ratio", AGENT, EVERY_MODE),
    ("agent_cpu_pressure_some_ratio", AGENT, EVERY_MODE),
    ("agent_pmtu_probe_bytes", AGENT, EVERY_MODE),
    ("agent_peer_breaks_total", AGENT, EVERY_MODE),
    ("agent_peer_breaks_long_total", AGENT, EVERY_MODE),
    ("zone_udp_packets_sent_total", ZONE, EVERY_MODE),
    ("zone_tcp_connect_seconds_bucket", {**ZONE, "le": "3"}, EVERY_MODE),
]
SCRAPE_OBJECTS = [
    ("agent ServiceMonitor", ["--set", "serviceMonitor.enabled=true"], "ServiceMonitor",
     lambda d: d["spec"]["endpoints"][0].get("metricRelabelings") or []),
    ("external-agent ScrapeConfig", [*GATEWAY, "--set", "scrapeConfig.externalAgents.enabled=true"], "ScrapeConfig",
     lambda d: d["spec"].get("metricRelabelings") or []),
]


def relabel_keeps(rules, name, labels):
    """Whether metric_relabel_configs of drop/keep rules keep one series, as Prometheus applies them."""
    for r in rules:
        action = r.get("action", "replace")
        if action not in ("drop", "keep") or set(r) - {"sourceLabels", "regex", "action"}:
            raise ValueError(f"relabel rule {r!r} is not modelled by this check")
        value = ";".join(name if l == "__name__" else labels.get(l, "") for l in r["sourceLabels"])
        match = re.fullmatch(r.get("regex", "(.*)"), value) is not None
        if match == (action == "drop"):
            return False
    return True


def detail_valve():
    """The valve's rules, read off both rendered scrape objects, keep and drop the series VALVE_SERIES
    says per mode, and a custom prefix moves the name match with it."""
    bad = []
    for obj, args, kind, rules_of in SCRAPE_OBJECTS:
        for prefix in ("kconmon_ng", "acme_net"):
            for mode in DETAIL_MODES:
                res = helm([*args, "--set", f"agent.metrics.detail={mode}", "--set", f"config.metricsPrefix={prefix}"])
                where = f"valve {obj}, detail={mode}, prefix {prefix}"
                if res.returncode != 0:
                    bad.append(f"{where}: did not render: {res.stderr.strip()}")
                    continue
                docs = [d for d in yaml.safe_load_all(res.stdout) if d and d.get("kind") == kind
                        and d["metadata"]["labels"].get("app.kubernetes.io/component") == "agent"]
                if len(docs) != 1:
                    bad.append(f"{where}: {len(docs)} agent {kind} objects rendered, want 1")
                    continue
                rules = rules_of(docs[0])
                for name, labels, keep_in in VALVE_SERIES:
                    try:
                        kept = relabel_keeps(rules, f"{prefix}_{name}", labels)
                    except ValueError as e:
                        bad.append(f"{where}: {e}")
                        break
                    if kept != (mode in keep_in):
                        bad.append(f"{where}: {prefix}_{name} {'kept' if kept else 'dropped'}, want "
                                   f"{'kept' if mode in keep_in else 'dropped'}")
    return bad


def relabel_targets(rules, labels):
    """The target labels Prometheus keeps after relabel_configs, for the actions modelled here;
    None when the target is dropped."""
    out = dict(labels)
    for r in rules:
        action = r.get("action", "replace").lower()
        if action not in ("replace", "keep", "drop", "labeldrop") or set(r) - {
                "sourceLabels", "separator", "regex", "targetLabel", "replacement", "action"}:
            raise ValueError(f"relabel rule {r!r} is not modelled by this check")
        regex = r.get("regex", "(.*)")
        if action == "labeldrop":
            out = {k: v for k, v in out.items() if not re.fullmatch(regex, k)}
            continue
        value = r.get("separator", ";").join(out.get(l, "") for l in r.get("sourceLabels", []))
        m = re.fullmatch(regex, value)
        if (action == "keep" and not m) or (action == "drop" and m):
            return None
        if action == "replace" and m:
            res = m.expand(re.sub(r"\$\{?(\d+)\}?", r"\\g<\1>", r.get("replacement", "$1")))
            if res:
                out[r["targetLabel"]] = res
            else:
                out.pop(r["targetLabel"], None)
    return {k: v for k, v in out.items() if not k.startswith("__")}


# What endpoints-role discovery hands the agent and controller ServiceMonitors for one pod, and what
# the controller's HTTP SD lists for one external agent (internal/controller/sd.go).
POD_TARGET = {"__address__": "10.0.0.7:9091", "__meta_kubernetes_pod_node_name": "node-a",
              "__meta_kubernetes_pod_name": "t-kconmon-ng-x"}
SD_TARGET = {"__address__": "192.0.2.10:9091", "node": "bare-1", "zone": "dc-1", "external": "true",
             "agent_id": "bare-1-host"}


def node_label():
    """Every agent target carries node, its node's name, whatever agent.metrics.detail says: the agent
    ServiceMonitor from the pod's node, the external-agent ScrapeConfig from the SD target labels it
    leaves alone. The controller's targets do not, or its node_* series would lose theirs to exported_node."""
    bad = []
    for mode in DETAIL_MODES:
        res = helm(["--set", "serviceMonitor.enabled=true", *GATEWAY, "--set", "scrapeConfig.externalAgents.enabled=true",
                    "--set", f"agent.metrics.detail={mode}"])
        where = f"node label, detail={mode}"
        if res.returncode != 0:
            bad.append(f"{where}: did not render: {res.stderr.strip()}")
            continue
        docs = [d for d in yaml.safe_load_all(res.stdout) if d]
        cases = []
        for d in docs:
            component = d["metadata"]["labels"].get("app.kubernetes.io/component")
            if d["kind"] == "ServiceMonitor" and component in ("agent", "controller"):
                for ep in d["spec"]["endpoints"]:
                    cases.append((f"{component} ServiceMonitor", ep.get("relabelings") or [], POD_TARGET,
                                  "node-a" if component == "agent" else None))
            elif d["kind"] == "ScrapeConfig" and component == "agent":
                cases.append(("external-agent ScrapeConfig", d["spec"].get("relabelings") or [], SD_TARGET, "bare-1"))
        if sorted(c[0] for c in cases) != ["agent ServiceMonitor", "controller ServiceMonitor",
                                           "external-agent ScrapeConfig"]:
            bad.append(f"{where}: scrape objects {sorted(c[0] for c in cases)}, want one agent and one controller "
                       "ServiceMonitor endpoint and one external-agent ScrapeConfig")
            continue
        for obj, rules, target, want in cases:
            try:
                got = relabel_targets(rules, target)
            except ValueError as e:
                bad.append(f"{where}, {obj}: {e}")
                continue
            if got is None:
                bad.append(f"{where}, {obj}: relabelings drop the target")
            elif got.get("node") != want:
                bad.append(f"{where}, {obj}: target label node={got.get('node')!r}, want {want!r}")
            elif target is SD_TARGET and got != {k: v for k, v in SD_TARGET.items() if not k.startswith("__")}:
                bad.append(f"{where}, {obj}: SD target labels {got}, want them as listed")
    return bad


def controller_objects(out, kind):
    return [d for d in yaml.safe_load_all(out) if d and d.get("kind") == kind
            and d["metadata"]["labels"].get("app.kubernetes.io/component") == "controller"]


def default_anti_affinity(match_labels):
    return {"podAntiAffinity": {"preferredDuringSchedulingIgnoredDuringExecution": [{
        "weight": 100, "podAffinityTerm": {"labelSelector": {"matchLabels": match_labels},
                                           "topologyKey": "kubernetes.io/hostname"}}]}}


def controller_shape(out, replicas, affinity, pdb_min):
    """Mismatches of the rendered controller against replicas, affinity (None = the chart's default
    anti-affinity) and the PDB's minAvailable (None = no PDB)."""
    deploys = controller_objects(out, "Deployment")
    if len(deploys) != 1:
        return [f"{len(deploys)} controller Deployments, want 1"]
    spec = deploys[0]["spec"]
    match = spec["selector"]["matchLabels"]
    bad = []
    if spec["replicas"] != replicas:
        bad.append(f"replicas {spec['replicas']}, want {replicas}")
    want = default_anti_affinity(match) if affinity is None else affinity
    if spec["template"]["spec"].get("affinity") != want:
        bad.append(f"affinity {spec['template']['spec'].get('affinity')}, want {want}")
    if not match.items() <= spec["template"]["metadata"]["labels"].items():
        bad.append(f"selector {match} does not select the pod template {spec['template']['metadata']['labels']}")
    pdbs = controller_objects(out, "PodDisruptionBudget")
    got = [(p["spec"].get("minAvailable"), p["spec"]["selector"]["matchLabels"]) for p in pdbs]
    if got != ([] if pdb_min is None else [(pdb_min, match)]):
        bad.append(f"PDB (minAvailable, selector) {got}, want {'none' if pdb_min is None else [(pdb_min, match)]}")
    return bad


USER_AFFINITY = {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {"nodeSelectorTerms": [
    {"matchExpressions": [{"key": "node-role.kubernetes.io/infra", "operator": "Exists"}]}]}}}
# (case, args, replicas, affinity (None = the default anti-affinity), PDB minAvailable (None = no PDB))
HA_RENDERS = [
    ("default (replicaCount empty, leader election on)", [], 2, None, 1),
    ("replicaCount null", ["--set", "controller.replicaCount=null"], 2, None, 1),
    ("leader election off alone", LEADERLESS, 1, None, None),
    ("one replica", ["--set", "controller.replicaCount=1"], 1, None, None),
    ("--reuse-values over 2.5.x values (one replica, no affinity key)",
     ["--set", "controller.replicaCount=1", "--set", "controller.affinity=null"], 1, None, None),
    ("three replicas", ["--set", "controller.replicaCount=3"], 3, None, 1),
    ("three replicas from a values file (float64)", ["--set-json", "controller.replicaCount=3"], 3, None, 1),
    ("a user affinity replaces the default", ["--set-json", "controller.affinity=" + json.dumps(USER_AFFINITY)],
     2, USER_AFFINITY, 1),
    ("an empty podAntiAffinity opts out", ["--set-json", 'controller.affinity={"podAntiAffinity":{}}'],
     2, {"podAntiAffinity": {}}, 1),
    ("pdb disabled", ["--set", "controller.pdb.enabled=false"], 2, None, None),
    ("leader election off, one replica", [*LEADERLESS, "--set", "controller.replicaCount=1"], 1, None, None),
]


def controller_ha():
    """Two controller replicas by default, spread by a preferred anti-affinity over the controller's own
    pods while controller.affinity is empty (a set one replaces it whole), and a PDB above one replica."""
    bad = []
    for name, args, replicas, affinity, pdb_min in HA_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"controller HA, {name}: did not render: {res.stderr.strip()}")
            continue
        bad += [f"controller HA, {name}: {b}" for b in controller_shape(res.stdout, replicas, affinity, pdb_min)]
    return bad


CONTROLLER_GRACE_RENDERS = [
    ("default", [], None, 45),
    ("60", ["--set", "controller.terminationGracePeriodSeconds=60"], None, 60),
    ("no key (--reuse-values over 2.5.x values)", ["--set", "controller.terminationGracePeriodSeconds=null"], None, 45),
    ("1234567 from a values file", [], 1234567, 1234567),
]


def controller_grace_period():
    """The controller pod's grace period covers the leader's shutdown (state flush, lease release, gRPC
    and HTTP stops); from a values file Helm reads the number as a float64, which must render as digits."""
    bad = []
    for name, args, from_file, want in CONTROLLER_GRACE_RENDERS:
        path = None
        if from_file is not None:
            with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
                yaml.safe_dump({"controller": {"terminationGracePeriodSeconds": from_file}}, f)
            path = f.name
            args = [*args, "-f", path]
        try:
            res = helm(args)
        finally:
            if path:
                os.unlink(path)
        if res.returncode != 0:
            bad.append(f"controller grace period, {name}: did not render: {res.stderr.strip()}")
            continue
        got = [d["spec"]["template"]["spec"].get("terminationGracePeriodSeconds")
               for d in controller_objects(res.stdout, "Deployment")]
        if got != [want] or type(got[0]) is not int:
            bad.append(f"controller grace period, {name}: terminationGracePeriodSeconds {got!r}, want [{want}]")
    return bad


def rendered_groups(out):
    for d in yaml.safe_load_all(out):
        if d and d.get("kind") == "PrometheusRule":
            return d["spec"]["groups"]
    return None


RULE_GROUPS = ["kconmon-verdicts", "kconmon-records", "kconmon-alerts", "kconmon-slow"]
# The 2.5.2 rule blocks 3.0.0 removed: their 2.5.2 defaults, and what the refusal must name (the alerts
# that replace the rule and the value blocks that tune them).
REMOVED_RULES = {
    "nodeUnreachable": ({"enabled": True, "threshold": 0.5, "minPeers": 2, "for": "5m", "severity": "critical"},
                        ["NodeLost", "NodeNetworkDown", "prometheusRule.nodeLost", "prometheusRule.nodeNetworkDown"]),
    "nodeIsolated": ({"enabled": True, "threshold": 0.5, "minPeers": 2, "for": "5m", "severity": "critical"},
                     ["NodeNetworkDown", "prometheusRule.nodeNetworkDown"]),
    "pairWentSilent": ({"enabled": True, "for": "10m", "severity": "warning"},
                       ["PairNetworkDown", "KconmonAgentsMissing", "prometheusRule.pairNetworkDown",
                        "prometheusRule.kconmonAgentsMissing"]),
    "zoneChecksFailing": ({"enabled": True, "threshold": 0.05, "for": "5m", "severity": "warning"},
                          ["ZonePartition", "prometheusRule.zonePartition"]),
    "zoneLossHigh": ({"enabled": True, "threshold": 0.1, "for": "5m", "severity": "warning"},
                     ["ZonePartition", "NodeNetworkDegraded", "prometheusRule.zonePartition",
                      "prometheusRule.nodeNetworkDegraded"]),
}
REMOVED_ALERTS = {"NodeUnreachable", "NodeIsolated", "PairWentSilent", "ZoneChecksFailing", "ZoneLossHigh"}


def removed_rules():
    """A removed 2.5.2 rule block renders only at its 2.5.2 defaults (whole, in part, respelled, empty or
    null) and is ignored then; any other value fails the render, rules on or off, naming the block, the
    key that differs, the alerts that replace the rule and the blocks that tune them."""
    bad = []
    for key, (defaults, successors) in REMOVED_RULES.items():
        block = f"prometheusRule.{key}"
        # A values file may spell the same defaults differently: the threshold as a string (the
        # documented --set workaround) and the duration in other units.
        respelled = {**defaults, "for": f"{int(defaults['for'][:-1]) * 60}s"}
        if "threshold" in defaults:
            respelled["threshold"] = str(defaults["threshold"])
        accept = [
            ("the 2.5.2 defaults", ["--set-json", f"{block}={json.dumps(defaults)}"]),
            ("the 2.5.2 defaults, rules on", [*RULES_15S, "--set-json", f"{block}={json.dumps(defaults)}"]),
            ("the 2.5.2 defaults respelled", [*RULES_15S, "--set-json", f"{block}={json.dumps(respelled)}"]),
            ("severity alone, at its default", ["--set", f"{block}.severity={defaults['severity']}"]),
            ("an empty block", ["--set-json", f"{block}={{}}"]),
            ("a null block", ["--set-json", f"{block}=null"]),
        ]
        for name, args in accept:
            res = helm(args)
            if res.returncode != 0:
                bad.append(f"{block}, {name}: refused: {res.stderr.strip()}")
                continue
            groups = rendered_groups(res.stdout) or []
            alerts = {r.get("alert") for g in groups for r in g.get("rules") or []}
            if alerts & REMOVED_ALERTS:
                bad.append(f"{block}, {name}: renders the removed {sorted(alerts & REMOVED_ALERTS)}")
        changed = [("enabled", False), ("for", "15m"), ("severity", "page")]
        if "threshold" in defaults:
            changed.append(("threshold", 0.3))
        if "minPeers" in defaults:
            changed.append(("minPeers", 3))
        for field, value in changed:
            for rules in ([], RULES_15S):
                res = helm([*rules, "--set-json", f"{block}.{field}={json.dumps(value)}"])
                where = f"{block}.{field}={value!r}, rules {'on' if rules else 'off'}"
                if res.returncode == 0:
                    bad.append(f"RENDERED (a removed rule tuned off its 2.5.2 default): {where}")
                    continue
                missing = [w for w in [block, field, *successors] if w not in res.stderr]
                if missing:
                    bad.append(f"{where}: the refusal does not name {missing}: {res.stderr.strip()}")
    return bad


# Scope of each built-in alert (spec 2.6); an alert left out here only needs a valid scope.
ALERT_SCOPES = {"UDPLossHigh": "pair", "TCPChecksFailing": "pair", "PathMTUBlackHole": "pair",
                "ZonePathMTUBlackHole": "zones", "DNSChecksFailing": "target", "ExternalChecksFailing": "target",
                "KconmonAgentsMissing": "agent", "KconmonAgentUnresponsive": "agent",
                "KconmonAgentNotReporting": "agent", "KconmonControllerDown": "self", "KconmonExternalAgentDown": "self",
                "KconmonConsoleDown": "self", "KconmonConsoleIngesterDisconnected": "self",
                "KconmonConsoleStoreErrors": "self", "KconmonConsoleWebhookDeliveryFailing": "self",
                "KconmonAgentStarved": "agent", "KconmonControllerNotScraped": "self", "KconmonControllerDegraded": "self",
                "NodeLost": "node", "NodeNetworkDown": "node", "ClusterNetworkDown": "cluster",
                "ClusterNetworkDegraded": "cluster", "ZonePartition": "zones", "NodesUnreachable": "nodes",
                "NodeNetworkDegraded": "node", "NodePathMTUBlackHole": "node",
                "NodeNetworkFlapping": "node", "NodeNetworkLossChronic": "node"}
# Records kconmon-records holds (they were kconmon-alerts' own until the group was split for its evaluation
# time; the alerts read them from there): the per-evaluation episode edges read kconmon-verdicts (so they cannot
# live there) and must run every evaluation (so not in kconmon-slow, which counts them); so do the strict
# group conditions and hold bars the group alerts, their latches and the lower alerts read, the node
# conditions NodesUnreachable counts, the agent conditions the agent alerts' cluster series hold on, and
# KconmonAgentUnresponsive's condition, which it reads back across an agent restart, and the nodes
# NodeNetworkDown keeps through an agent restart under an egress cut, and NodeNetworkDown's condition, which
# the alert holds its for on, and the group alerts' conditions and the alert each node's trouble belongs
# to, which carry a node through the tail of a group event.
ALERT_GROUP_RECORDS = {"kconmon:nu_plausible:bool", "kconmon:node_fast_loss:ratio", "kconmon:agent_unresponsive:bool", "kconmon:node_down_restart:bool", "kconmon:node_network_down:bool", "kconmon:node_episode_rise:bool", "kconmon:node_episode_fall:bool",
                       "kconmon:nodes_unreachable:count", "kconmon:nodes_unreachable:bool",
                       "kconmon:cluster_network_down:bool", "kconmon:zone_partition:bool", "kconmon:node_owner:state",
                       "kconmon:cluster_down:bool", "kconmon:cluster_down_hold:bool", "kconmon:cluster_nodes:count", "kconmon:cluster_down_wins:bool",
                       "kconmon:cluster_down_within:bool",
                       "kconmon:zone_split:bool", "kconmon:zone_split_hold:bool", "kconmon:node_zone_cut:state", "kconmon:node_down:bool",
                       "kconmon:node_down_band:bool", "kconmon:pair_down_away:bool",
                       "kconmon:agent_missing:bool", "kconmon:agent_not_reporting:bool",
                       "kconmon:agent_missing_fleet:bool", "kconmon:agent_not_reporting_fleet:bool",
                       "kconmon:agent_starving:bool", "kconmon:agent_starved:bool",
                       "kconmon:agent_starved_fleet:bool", "kconmon:external_agent_lost:bool",
                       "kconmon:external_agent_down:bool", "kconmon:external_agent_down_fleet:bool",
                       "kconmon:pair_loss:median15m", "kconmon:node_degraded:ratio", "kconmon:node_tcp_degraded:ratio", "kconmon:cluster_degraded:bool",
                       "kconmon:cluster_degraded_hold:bool", "kconmon:node_degraded_owner:state",
                       "kconmon:pmtu_zone_blackhole:ratio", "kconmon:pmtu_node_blackhole:ratio"}
ALERT_SCOPES.update({"PairNetworkDown": "pair", "TCPProbesFailingClusterWide": "target"})
ALERT_GROUP_RECORDS |= {"kconmon:tcp_wide:bool", "kconmon:tcp_wide_hold:bool", "kconmon:tcp_wide_tail:bool",
                        "kconmon:dns_failing:state", "kconmon:external_cluster:count", "kconmon:external_healthy:time"}
ALERT_GROUP_RECORDS |= {"kconmon:uplink_locus:code", "kconmon:uplink_degraded:bool"}
ALERT_SCOPES.update({"NodeUplinkDegraded": "node"})
ALERT_GROUP_RECORDS |= {"kconmon:console_webhook_cut_failure:timestamp", "kconmon:console_cut_begin:timestamp",
                        "kconmon:console_cut_end:timestamp"}
SCOPE_VALUES = {"cluster", "zones", "nodes", "node", "pair", "target", "agent", "self"}
EVERY_ALERT = [*RULES_15S, "--set", "prometheusRule.externalAgentDown.enabled=true"]
# (name, args, intervals of RULE_GROUPS in order)
FRAME_RENDERS = [
    ("defaults", EVERY_ALERT, ["30s", "30s", "30s", "5m"]),
    ("console on", [*EVERY_ALERT, "--set", "console.enabled=true"], ["30s", "30s", "30s", "5m"]),
    ("evaluationInterval 1m, slowInterval 10m at resolution 1m",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.evaluationInterval=1m",
      "--set", "prometheusRule.slowInterval=10m"], ["1m", "1m", "1m", "10m"]),
    # --reuse-values over 2.5.2 values: none of the 3.0 keys exist, the resolution comes from the
    # ServiceMonitor 2.5.2 already had, and no rule block carries labels.
    ("values without the 3.0 keys (--reuse-values over 2.5.2)",
     [*RULES, *SCRAPED, *[a for k in ("resolution", "evaluationInterval", "slowInterval", "evalDelay", "additionalLabels",
                                      "udpLossHigh.labels", "kconmonControllerDown.labels")
                          for a in ("--set", f"prometheusRule.{k}=null")]], ["30s", "30s", "30s", "5m"]),
]


def rule_frame():
    """The PrometheusRule holds exactly the four 3.0 groups in order, each with its explicit interval;
    alerts live in kconmon-alerts (additionalRules appended there), the alert path's records in
    kconmon-records, the others in kconmon-verdicts and kconmon-slow, and every alert carries severity,
    namespace and a valid scope, and nothing of the removed 2.5.2 rules."""
    bad = []
    extra = ["--set-json", 'prometheusRule.additionalRules=[{"alert":"MyOwn","expr":"vector(1)"}]']
    for name, args, intervals in FRAME_RENDERS:
        res = helm([*args, *extra])
        if res.returncode != 0:
            bad.append(f"rule frame, {name}: did not render: {res.stderr.strip()}")
            continue
        groups = rendered_groups(res.stdout) or []
        got = [(g.get("name"), g.get("interval")) for g in groups]
        if got != list(zip(RULE_GROUPS, intervals)):
            bad.append(f"rule frame, {name}: groups {got}, want {list(zip(RULE_GROUPS, intervals))}")
            continue
        for g in groups:
            for r in g.get("rules") or []:
                rule = r.get("alert") or r.get("record")
                want = ("kconmon-alerts" if "alert" in r else "kconmon-records" if rule in ALERT_GROUP_RECORDS
                        else None)
                if want != g["name"] if want else g["name"] in ("kconmon-alerts", "kconmon-records"):
                    bad.append(f"rule frame, {name}: {rule} in {g['name']}")
                if "alert" not in r or rule == "MyOwn":
                    continue
                labels = r.get("labels") or {}
                scope = labels.get("scope")
                if rule in REMOVED_ALERTS:
                    bad.append(f"rule frame, {name}: the removed {rule} still renders")
                if scope not in SCOPE_VALUES or scope != ALERT_SCOPES.get(rule, scope):
                    bad.append(f"rule frame, {name}: {rule} has scope {scope!r}, want {ALERT_SCOPES.get(rule)}")
                if not labels.get("severity") or labels.get("namespace") != "default":
                    bad.append(f"rule frame, {name}: {rule} labels {labels}")
        if [r.get("alert") for r in groups[2].get("rules") or []][-1:] != ["MyOwn"]:
            bad.append(f"rule frame, {name}: additionalRules are not appended to kconmon-alerts")
    return bad


LABELLED = [*EVERY_ALERT, "--set-json", 'prometheusRule.additionalLabels={"jsm":"true","team":"net"}',
            "--set-json", 'prometheusRule.udpLossHigh.labels={"team":"pairs","route":"x"}']
# (name, args, labels every alert but UDPLossHigh carries, labels UDPLossHigh carries)
LABEL_RENDERS = [
    ("global and per-rule labels", LABELLED, {"jsm": "true", "team": "net"},
     {"jsm": "true", "team": "pairs", "route": "x"}),
    ("--set additionalLabels.shadow=true (a bool) arrives as a string",
     [*EVERY_ALERT, "--set", "prometheusRule.additionalLabels.shadow=true"], {"shadow": "true"}, {"shadow": "true"}),
]


# From a values file a number arrives as float64: a whole one must keep its digits, not 1.234567e+06.
LABEL_FILE = {"prometheusRule": {"additionalLabels": {"cost_center": 1234567, "big": 1000000, "ratio": 0.25,
                                                      "zero": 0, "text": "007"}}}
LABEL_FILE_WANT = {"cost_center": "1234567", "big": "1000000", "ratio": "0.25", "zero": "0", "text": "007"}


def rule_labels():
    """prometheusRule.additionalLabels reach every built-in alert and no record; a rule's own labels win
    over them for that rule only; label values render as strings, whole numbers from a values file as
    their digits."""
    bad = []
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as fh:
        yaml.safe_dump(LABEL_FILE, fh)
    renders = [*LABEL_RENDERS, ("numbers from a values file", [*EVERY_ALERT, "-f", fh.name], LABEL_FILE_WANT,
                                LABEL_FILE_WANT)]
    for name, args, everyone, udp in renders:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"rule labels, {name}: did not render: {res.stderr.strip()}")
            continue
        for g in rendered_groups(res.stdout) or []:
            for r in g.get("rules") or []:
                labels = r.get("labels") or {}
                if "record" in r:
                    if set(labels) & {*everyone, *udp}:
                        bad.append(f"rule labels, {name}: record {r['record']} carries {labels}")
                    continue
                want = udp if r["alert"] == "UDPLossHigh" else everyone
                got = {k: labels.get(k) for k in want}
                if got != want or (r["alert"] != "UDPLossHigh" and "route" in labels):
                    bad.append(f"rule labels, {name}: {r['alert']} labels {labels}, want {want} among them")
    os.unlink(fh.name)
    return bad


# Renders the rule helpers T4.2+ build their expressions from, in a copy of the chart.
HELPER_PROBE = """apiVersion: v1
kind: ConfigMap
metadata:
  name: rule-helpers-probe
data:
  fast: {{ include "kconmon-ng.window.fast" . | quote }}
  slow: {{ include "kconmon-ng.window.slow" . | quote }}
  rec: {{ include "kconmon-ng.rec" (list . "kconmon:pair_down:bool") | quote }}
  recSelector: {{ include "kconmon-ng.rec" (list . "kconmon:pair_down:bool{source_node=\\"n1\\"}") | quote }}
  slowRec: {{ include "kconmon-ng.slowRec" (list . "kconmon:node_flaps:count7d") | quote }}
"""
HELPER_RENDERS = [
    ("defaults at resolution 15s", RULES_15S,
     {"fast": "1m", "slow": "2m", "rec": "max_over_time(kconmon:pair_down:bool[1m:30s])",
      "recSelector": 'max_over_time(kconmon:pair_down:bool{source_node="n1"}[1m:30s])',
      "slowRec": "last_over_time(kconmon:node_flaps:count7d[10m30s])"}),
    ("resolution 10s: the 1m floor", [*RULES, "--set", "prometheusRule.resolution=10s"], {"fast": "1m", "slow": "2m"}),
    ("resolution 20s", [*RULES, "--set", "prometheusRule.resolution=20s"], {"fast": "1m20s", "slow": "2m40s"}),
    ("resolution 1m30s", [*RULES, "--set", "prometheusRule.resolution=1m30s"], {"fast": "6m", "slow": "12m"}),
    ("resolution from serviceMonitor.interval 1m", [*RULES, *SCRAPED, "--set", "serviceMonitor.interval=1m"],
     {"fast": "4m", "slow": "8m"}),
    ("an explicit resolution wins over the ServiceMonitor",
     [*RULES_15S, *SCRAPED, "--set", "serviceMonitor.interval=1m"], {"fast": "1m"}),
    ("evaluationInterval 1m, slowInterval 1h at resolution 1m",
     [*RULES, "--set", "prometheusRule.resolution=1m", "--set", "prometheusRule.evaluationInterval=1m",
      "--set", "prometheusRule.slowInterval=1h"],
     {"rec": "max_over_time(kconmon:pair_down:bool[2m:1m])",
      "slowRec": "last_over_time(kconmon:node_flaps:count7d[2h30s])"}),
    ("evaluationInterval 500ms", [*RULES_15S, "--set", "prometheusRule.evaluationInterval=500ms"],
     {"rec": "(max_over_time(kconmon:pair_down:bool[1s:500ms]) or max_over_time(kconmon:pair_down:bool[15s500ms]) "
              "unless on () count_over_time(kconmon:node_new:bool[16s]) > 1)"}),
    ("evalDelay 1m", [*RULES_15S, "--set", "prometheusRule.evalDelay=1m"],
     {"slowRec": "last_over_time(kconmon:node_flaps:count7d[11m])"}),
    ("evalDelay 0s", [*RULES_15S, "--set", "prometheusRule.evalDelay=0s"],
     {"slowRec": "last_over_time(kconmon:node_flaps:count7d[10m])"}),
    ("no evalDelay key (--reuse-values over 2.x): 30s", [*RULES_15S, "--set", "prometheusRule.evalDelay=null"],
     {"slowRec": "last_over_time(kconmon:node_flaps:count7d[10m30s])"}),
]


def rule_helpers():
    """The window helpers follow the resolution (fast = max(1m, 4 x resolution), slow = 2 x fast), the
    record reader steps at the evaluation interval over two of them, and the slow-record reader looks
    back two slow intervals plus vmalert's default evaluation delay (30s)."""
    bad = []
    with tempfile.TemporaryDirectory() as tmp:
        chart = os.path.join(tmp, "kconmon-ng")
        subprocess.run(["cp", "-R", CHART, chart], check=True)
        with open(os.path.join(chart, "templates", "zz-rule-helpers-probe.yaml"), "w") as fh:
            fh.write(HELPER_PROBE)
        for name, args, want in HELPER_RENDERS:
            res = subprocess.run(["helm", "template", "t", chart, "--show-only",
                                  "templates/zz-rule-helpers-probe.yaml", *args], capture_output=True, text=True)
            if res.returncode != 0:
                bad.append(f"rule helpers, {name}: did not render: {res.stderr.strip()}")
                continue
            data = yaml.safe_load(res.stdout)["data"]
            got = {k: data.get(k) for k in want}
            if got != want:
                bad.append(f"rule helpers, {name}: {got}, want {want}")
    return bad


VERDICT_RECORDS = ["kconmon:pair_down:bool", "kconmon:pair_down_slow:bool", "kconmon:pair_tcp_only_down:bool",
                   "kconmon:pair_udp_loss:ratio_fast", "kconmon:pair_loss:ratio_15m", "kconmon:pair_pmtu_blackhole:ratio",
                   "kconmon:pair_fail:ratio_fast", "kconmon:node_episode:bool", "kconmon:node_explained:bool",
                   "kconmon:node_new:bool", "kconmon:uplink_loss:ratio"]
NO_TCP_ONLY = [r for r in VERDICT_RECORDS if r != "kconmon:pair_tcp_only_down:bool"]
NET_DEFAULTS = {"kconmon:pair_down:bool": ['reason=~"timeout|unreachable|refused"}[1m]', 'icmp_results_total{result="fail"}[1m]',
                                           'or 0 * sum by (source_node, destination_node, source_zone, destination_zone) '
                                           '(increase(kconmon_ng_tcp_results_total{result="fail"}[1m]))',
                                           "> bool 0.5", "sched_latency_p99_seconds[1m]) > 0.1",
                                           "throttled_ratio[1m]) > 0.5", "pressure_some_ratio[1m]) > 0.5"],
                "kconmon:pair_down_slow:bool": ["[2m]", "sched_latency_p99_seconds[2m])"],
                "kconmon:pair_tcp_only_down:bool": [
                    'last_over_time(kconmon_ng_tcp_results_total{result="fail"}[1m]) - '
                    'min_over_time(kconmon_ng_tcp_results_total{result="fail"}[1m])',
                    "last_over_time(kconmon_ng_tcp_results_total[1m]) - min_over_time(kconmon_ng_tcp_results_total[1m])",
                    "> bool 0.5", "< bool 0.2"],
                "kconmon:pair_loss:ratio_15m": ["udp_packets_sent_total[15m]", "sched_latency_p99_seconds[15m])"],
                "kconmon:node_episode:bool": ['reason=~"timeout|unreachable|refused"}[45s]', ")[30s:15s]", "> bool 0.5",
                                              ">= bool 2", "sched_latency_p99_seconds[1m])"],
                "kconmon:node_explained:bool": ['kconmon_ng_node_agent{state="lost"}[4m]) == 1',
                                                "min by (node) (min_over_time(kconmon_ng_node_schedulable[4m])) == 0",
                                                "min by (node) (min_over_time(kconmon_ng_node_ready[4m])) == 0",
                                                "sched_latency_p99_seconds[4m]) > 0.1", "> 0.5", "<= 0.5",
                                                'reason=~"timeout|unreachable|refused"}[1m]',
                                                'last_over_time(kconmon_ng_node_agent{external="false",state!="not_expected"}[5m30s]) == 1',
                                                'last_over_time(up{job=~".*kconmon.*", node!="", external!="true"}[5m30s])',
                                                "and on (node)"],
                # New nodes: known for less than NodeNetworkDown's for + fast + recWindow (7m at 15s), and only
                # while the controller spoke 7m ago; 0 for every other node it knows.
                "kconmon:node_new:bool": ["group by (node) (last_over_time(kconmon_ng_node_ready[1m])) unless on (node) "
                                          "group by (node) (last_over_time(kconmon_ng_node_ready[5m30s] offset 7m)) "
                                          "and on () group(last_over_time(kconmon_ng_node_ready[5m30s] offset 7m))",
                                          "or\n0 * group by (node) (last_over_time(kconmon_ng_node_ready[5m30s]))"]}
# node_episode reads the failure counters only in its two verdict copies; the two pair counts need the
# probe counters alone.
EPISODE_READS = {"kconmon:node_episode:bool": {"tcp_failures_total": 2, "icmp_results_total{": 2,
                                               "icmp_results_total[": 4, "tcp_results_total[": 4}}
# (name, args, records in kconmon-verdicts in order, {record: fragments its expr has}, {record: fragments it
# lacks}[, {record: {fragment: occurrences}}])
VERDICT_RENDERS = [
    ("defaults at resolution 15s", RULES_15S, VERDICT_RECORDS, NET_DEFAULTS, {}, EPISODE_READS),
    ("--reuse-values over values without the verdict blocks",
     [*RULES_15S, "--set", "prometheusRule.verdicts=null", "--set", "prometheusRule.kconmonAgentStarved=null"],
     VERDICT_RECORDS, NET_DEFAULTS, {}),
    ("resolution 1m: fast 4m, slow 8m, episodes over 3m stepped every minute",
     [*RULES, "--set", "prometheusRule.resolution=1m"], VERDICT_RECORDS,
     {"kconmon:pair_down:bool": ["[4m]"], "kconmon:pair_down_slow:bool": ["[8m]"],
      "kconmon:pair_udp_loss:ratio_fast": ["[4m]"], "kconmon:node_episode:bool": ["}[3m]", ")[1m:1m]"],
      "kconmon:node_explained:bool": ['{state="lost"}[7m]', 'state!="not_expected"}[7m]']}, {}),
    ("resolution 10s: the 30s episode floor", [*RULES, "--set", "prometheusRule.resolution=10s"], VERDICT_RECORDS,
     {"kconmon:node_episode:bool": ["}[40s]", ")[30s:10s]"]}, {}),
    ("thresholds from values",
     [*RULES_15S, *[a for k, v in (("verdicts.tcpDownShare", 0.6), ("verdicts.icmpDownShare", 0.7),
                                   ("verdicts.tcpOnlyShare", 0.4), ("verdicts.icmpAliveShare", 0.15),
                                   ("verdicts.episodeShare", 0.66), ("verdicts.episodeMinPairs", 3),
                                   ("kconmonAgentStarved.schedLatencyP99", 0.25),
                                   ("kconmonAgentStarved.throttledRatio", 0.3),
                                   ("kconmonAgentStarved.pressureRatio", 0.4))
                    for a in ("--set", f"prometheusRule.{k}={v}")]], VERDICT_RECORDS,
     {"kconmon:pair_down:bool": ["> bool 0.6", "> bool 0.7", "> 0.25", "> 0.3", "> 0.4"],
      "kconmon:pair_tcp_only_down:bool": ["> bool 0.4", "< bool 0.15"],
      "kconmon:node_episode:bool": ["> bool 0.66", ">= bool 3", "> bool 0.6", "> bool 0.7"]}, {}),
    ("ICMP off: TCP timeouts and unreachables alone (refused may be a dead agent), no agent verdict",
     [*RULES_15S, *NO_ICMP], NO_TCP_ONLY,
     {"kconmon:pair_down:bool": ['reason=~"timeout|unreachable"}'],
      "kconmon:node_episode:bool": ['reason=~"timeout|unreachable"}']},
     {r: ["icmp", "refused"] for r in ("kconmon:pair_down:bool", "kconmon:pair_down_slow:bool",
                                       "kconmon:pair_fail:ratio_fast", "kconmon:node_episode:bool")}),
    ("TCP off: lost pings alone", [*RULES_15S, *NO_TCP], NO_TCP_ONLY,
     {"kconmon:pair_down:bool": ['icmp_results_total{result="fail"}']},
     {r: ["tcp_"] for r in ("kconmon:pair_down:bool", "kconmon:pair_fail:ratio_fast", "kconmon:node_episode:bool")}),
    ("UDP off", [*RULES_15S, "--set", "config.checkers.udp.enabled=false"],
     [r for r in VERDICT_RECORDS if "pair_udp_loss" not in r and "pair_loss" not in r], {},
     {"kconmon:pair_fail:ratio_fast": ["udp"]}),
    ("TCP and ICMP off", [*RULES_15S, *NO_TCP, *NO_ICMP],
     ["kconmon:pair_udp_loss:ratio_fast", "kconmon:pair_loss:ratio_15m", "kconmon:pair_pmtu_blackhole:ratio",
      "kconmon:pair_fail:ratio_fast", "kconmon:node_new:bool", "kconmon:uplink_loss:ratio"], {}, {}),
    ("both node alerts and NodesUnreachable off: kconmon:node_down:bool still reads the explained nodes",
     [*RULES_15S, "--set", "prometheusRule.nodeLost.enabled=false", "--set", "prometheusRule.nodeNetworkDown.enabled=false",
      "--set", "prometheusRule.nodesUnreachable.enabled=false", "--set", "prometheusRule.nodeNetworkDegraded.enabled=false"],
     VERDICT_RECORDS, {}, {}),
    ("both node alerts off: NodesUnreachable still counts their conditions",
     [*RULES_15S, "--set", "prometheusRule.nodeLost.enabled=false", "--set", "prometheusRule.nodeNetworkDown.enabled=false"],
     VERDICT_RECORDS, {}, {}),
    ("zone-only: no pair series, only the new nodes NodesUnreachable leaves out", [*RULES_15S, *ZONE_ONLY],
     ["kconmon:node_new:bool", "kconmon:uplink_loss:ratio"], {}, {}),
    ("NodesUnreachable and ClusterNetworkDown off: nothing leaves new nodes out",
     [*RULES_15S, "--set", "prometheusRule.nodesUnreachable.enabled=false",
      "--set", "prometheusRule.clusterNetworkDown.enabled=false"],
     [r for r in VERDICT_RECORDS if r != "kconmon:node_new:bool"], {}, {}),
    ("metricsPrefix", [*RULES_15S, "--set", "config.metricsPrefix=acme"], VERDICT_RECORDS,
     {"kconmon:pair_down:bool": ["acme_tcp_failures_total", "acme_agent_sched_latency_p99_seconds"]},
     {"kconmon:pair_down:bool": ["kconmon_ng_"]}),
]


def unrecorded(groups):
    """A rule that reads a record its render lacks reads nothing: the record is gated on fewer toggles
    than its readers."""
    rules = [r for g in groups for r in g.get("rules") or []]
    recorded = {r["record"] for r in rules if "record" in r}
    return [f"{r.get('alert') or r.get('record')} reads {rec}, which this render does not record"
            for r in rules for rec in lint.unrecorded_reads(str(r.get("expr", "")), recorded)]


def verdict_renders():
    """kconmon-verdicts holds the records each render calls for: every one while TCP and ICMP probe,
    pair_tcp_only_down only with both, the UDP ratios only with UDP, under zone-only only the new-node
    set (from node_ready, for NodesUnreachable and the cluster record). The windows
    follow the resolution, the thresholds come from prometheusRule.verdicts and kconmonAgentStarved
    (their defaults when the blocks are absent), and no record carries a label. No rule of these renders
    reads a record the render lacks: a record gated on fewer toggles than its readers is read as nothing."""
    bad = []
    for name, args, want, has, lacks, *counts in VERDICT_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"verdicts, {name}: did not render: {res.stderr.strip()}")
            continue
        groups = {g["name"]: g for g in rendered_groups(res.stdout) or []}
        bad += [f"verdicts, {name}: {m}" for m in unrecorded(groups.values())]
        rules = (groups.get("kconmon-verdicts") or {}).get("rules") or []
        got = [r.get("record") for r in rules]
        if got != want:
            bad.append(f"verdicts, {name}: records {got}, want {want}")
        exprs = {r.get("record"): r.get("expr", "") for r in rules}
        for rec, frags in has.items():
            missing = [f for f in frags if f not in exprs.get(rec, "")]
            if missing:
                bad.append(f"verdicts, {name}: {rec} lacks {missing}")
        for rec, frags in lacks.items():
            present = [f for f in frags if f in exprs.get(rec, "")]
            if present:
                bad.append(f"verdicts, {name}: {rec} has {present}")
        for rec, frags in (counts[0] if counts else {}).items():
            got_counts = {f: exprs.get(rec, "").count(f) for f in frags}
            if got_counts != frags:
                bad.append(f"verdicts, {name}: {rec} reads {got_counts}, want {frags}")
        for r in rules:
            if r.get("labels") or r.get("alert"):
                bad.append(f"verdicts, {name}: {r.get('record') or r.get('alert')} is not a bare record")
    return bad


def compact(expr):
    """An expression as kconmon-ng.compact writes it: blanks collapsed, none next to brackets or commas.
    Fragments are matched in this form, whether the rule is on one line or not."""
    return re.sub(r"\s*([(),{}\[\]])\s*", r"\1", re.sub(r"\s+", " ", expr)).strip()


NODE_ALERTS = ["NodeLost", "NodeNetworkDown"]
FLAPPING_15S = "last_over_time(kconmon:node_flaps:count7d[10m30s] offset 10m) >= 3"
PAGED_15S = (f"(min_over_time(kconmon:node_episode:bool[15m:30s]) and {FLAPPING_15S} "
             f"or min_over_time(kconmon:node_episode:bool[5m:30s]) unless {FLAPPING_15S})")
NODE_15S = {
    "NodeLost": ['(max by (node) (last_over_time(kconmon_ng_node_agent{state="lost",external="false"}[1m])) or '
                 'max by (node) (last_over_time(kconmon_ng_node_agent{state="lost",external="false"}[5m30s]))) == 1',
                 "kconmon_ng_node_ready[5m30s]))) == 0", "kconmon_ng_node_schedulable[4m])) == 0",
                 '(max_over_time(kconmon:pair_down:bool[1m:30s]) or last_over_time(kconmon:pair_down:bool[5m30s]))',
                 'max by (node) (last_over_time(kconmon:node_network_down:bool[6m])) == 1',
                 'kconmon_ng_node_agent{state="departed",external="false"}[5m30s]))) == 1',
                 'kconmon_ng_node_agent{external="false"}[1m]))',
                 'up{job=~".*kconmon.*", node!="", external!="true"}) == 0', "> bool 0.5",
                 "clamp(count(last_over_time(kconmon:node_explained:bool[5m30s])) - 1, 2, 3)",
                 "unless on (source_node)", "avg(max_over_time(kconmon:node_explained:bool[1m:30s])) < 0.5"],
    "NodeNetworkDown": ["unless on (source_node)", "unless on (destination_node)", 'avg by (node, d) ((clamp_min(',
                        'and ignoring (node,p,d) (max_over_time(kconmon:pair_down:bool[9m30s] offset 1m) == 1',
                        'count by (node,d) ((label_replace(label_join(label_join(',
                        'unless on (p) label_join((max_over_time(kconmon:node_explained:bool[1m:30s]) == 1',
                        '* on (d) group_left () (vector(1) or label_replace(vector(2), "d", "o", "", ""))', '% 4 > 0) + (3 * (', "3 * (",
                        'kconmon_ng_node_agent{state="registered",external="false"}[1m])) == 1',
                        "min_over_time(kconmon_ng_node_ready[1m30s]) == 0",
                        'max_over_time(kconmon_ng_node_agent_pod{state=~"pending|none"}[1m30s]) == 1',
                        'node_agent_pod{state="crashloop"}[4m]) == 1 unless on (node) max_over_time(kconmon:node_down:bool[5m30s:30s]) == 1',
                        "last_over_time(kconmon:node_flaps:count7d[10m30s] offset 10m) >= 3",
                        "min_over_time(max_over_time(kconmon:node_episode:bool[5m30s:30s])[10m:30s]) == 1",
                        # the hold bar arms on an episode long enough to page: forWhenFlapping on a flapping node
                        f"> bool on (node) group_left () (0.5 - 0.1 * ((max_over_time({PAGED_15S}[5m30s:30s]) "
                        "unless on (node) max_over_time((max by (node) (kconmon_ng_node_agent{state=\"lost\",external=\"false\"}) == 1 "
                        "and min by (node) (kconmon_ng_node_ready) == 0 or max by (node) (up{job=~\".*kconmon.*\", node!=\"\", "
                        "external!=\"true\"}) == 0 unless max by (node) (last_over_time(kconmon_ng_node_agent{external=\"false\"}[1m])) "
                        "and on () up{job=~\".*kconmon.*\", node!=\"\", external!=\"true\"} == 1)"
                        f"[7m30s:30s]) or 0 * max_over_time(kconmon:node_episode:bool[5m30s:30s])) == bool 1))",
                        "> 0 and on (node) max_over_time(kconmon:node_down_band:bool[1m:30s]) > 0",
                        'increase(kconmon_ng_tcp_failures_total{reason=~"timeout|unreachable|refused"}[1m]) > 2.4',
                        'increase(kconmon_ng_icmp_results_total{result="fail"}[1m]) > 2.4',
                        "sum by (node) (4 +",
                        "max by (node) (max_over_time(kconmon:node_explained:bool[1m]))",
                        "max by (node) (last_over_time(kconmon:node_network_down:bool[6m])) == 1",
                        "> 8) % 4 > 0",
                        "quantile_over_time(0.5, kconmon:pair_udp_loss:ratio_fast[10m30s]) > 2/3",
                        "and on (source_node, destination_node, source_zone, destination_zone) increase(kconmon_ng_tcp_failures_total",
                        "and on (source_node, destination_node, source_zone, destination_zone) increase(kconmon_ng_icmp_results_total",
                        # the band keeps a down pair whose end is away in a planned event until it is back
                        "last_over_time(kconmon:pair_down:bool[5m30s])) or max_over_time(kconmon:pair_down_away:bool[5m30s]) == 1) "
                        "unless last_over_time(kconmon:pair_down_away:bool[1m]) == 0 unless on (source_node) "
                        "label_join(max_over_time(kconmon:node_new:bool[1m:30s]) == 1, \"source_node\", \"\", \"node\"), "
                        "\"node\", \"\", \"destination_node\"",
                        "max_over_time((min_over_time(kconmon:node_episode:bool[5m:30s]) == 1 unless "
                        "last_over_time(kconmon:node_flaps:count7d[10m30s] offset 10m) >= 3)[10m:30s])))) or (2 * (max_over_time(kconmon:node_down_restart:bool[1m:30s]) == 1)",
                        "3 * ("],
    "kconmon:node_episode_rise:bool": ["max_over_time(kconmon:node_episode:bool[30s:30s] offset 30s)",
                                       "last_over_time(kconmon:node_episode:bool[30s:30s] offset 1m)"],
    "kconmon:node_flaps:count7d": ["sum_over_time(kconmon:node_episode_fall:bool[7d])"],
    # held from the verdict, latched only where no verdict is left, on either end departed or in maintenance
    "kconmon:pair_down_away:bool": ["max_over_time(kconmon:pair_down_away:bool[5m30s]) == 1 unless (max_over_time(kconmon:pair_down:bool[1m:30s])",
                                    'max by (node) (last_over_time(kconmon_ng_node_agent{state="departed",external="false"}[5m30s]))) == 1',
                                    "max by (node) (last_over_time(kconmon_ng_node_schedulable[5m30s]))) == 0 and",
                                    "max by (node) (last_over_time(kconmon_ng_node_ready[5m30s]))) == 0",
                                    "and on (source_node) label_replace(", "and on (destination_node) label_replace(",
                                    "last_over_time(kconmon:node_down_band:bool[5m30s]) > 0",
                                    "last_over_time(kconmon:pair_down_away:bool[5m30s]) == 0",
                                    "max_over_time(kconmon:node_new:bool[1m:30s]) == 1"],
}
NODE_RECORDS = ["kconmon:node_episode_rise:bool", "kconmon:node_flaps:count7d", "kconmon:pair_down_away:bool"]
TUNED = [a for k, v in (("nodeLost.threshold", 0.6), ("nodeLost.minPeers", 4), ("nodeNetworkDown.threshold", 0.7),
                        ("nodeNetworkDown.holdThreshold", 0.5),
                        ("nodeNetworkDown.minPeers", 5), ("nodeNetworkDown.forWhenFlapping", "20m"),
                        ("nodeNetworkFlapping.episodes", 4), ("nodeLost.for", "3m"), ("nodeNetworkDown.severity", "warning"))
         for a in ("--set", f"prometheusRule.{k}={v}")]
# (name, args, {rule: fragments its expr has}, {rule: fragments it lacks}, rules that must be absent,
#  {alert: (for, severity)})
NODE_RENDERS = [
    ("defaults at resolution 15s", RULES_15S, NODE_15S, {"NodeLost": ["8 * (", "8 * group by (node) ("], "NodeNetworkDown": ["8 * (", "8 * group by (node) ("]}, [],
     {"NodeLost": ("30s", "warning"), "NodeNetworkDown": ("30s", "critical")}),
    ("--reuse-values over values without the node blocks",
     [*RULES_15S, *[a for k in ("nodeLost", "nodeNetworkDown", "nodeNetworkFlapping") for a in ("--set", f"prometheusRule.{k}=null")]],
     NODE_15S, {}, [], {"NodeLost": ("30s", "warning"), "NodeNetworkDown": ("30s", "critical")}),
    ("resolution 1m: factBridge 2m30s, gapBridge 7m, factWindow 7m, the episode edge per minute bucket",
     [*RULES, "--set", "prometheusRule.resolution=1m"],
     {"NodeLost": ['{state="lost",external="false"}[2m30s]', '{state="lost",external="false"}[7m]',
                   "kconmon_ng_node_schedulable[7m]"],
      "NodeNetworkDown": ["kconmon_ng_node_ready[2m]", "kconmon_ng_node_schedulable[2m]", "last_over_time(kconmon:pair_down:bool[7m])",
                          "max_over_time(kconmon:pair_down_away:bool[7m])"],
      "kconmon:node_episode_rise:bool": ["kconmon:node_episode:bool[1m:30s] offset 1m)", "kconmon:node_episode:bool[1m:30s] offset 2m)",
                                         "(vector(time()) % 60 < bool 30)"]}, {}, [], {}),
    ("thresholds, for and severity from values", [*RULES_15S, *TUNED],
     {"NodeLost": ["> bool 0.6", "- 1, 2, 4)"],
      "NodeNetworkDown": ["(0.7 - 0.2 * (", "- 1, 2, 5)", "count7d[10m30s] offset 15m) >= 4", "[5m30s:30s])[15m:30s]) == 1",
                          # the latch: min(hold 15m, gapBridge 5m30s + for 5m)
                          "kconmon:node_down_band:bool[15m:30s]) > 0)))[10m30s:30s])))) or (2 * (max_over_time(kconmon:node_down_restart:bool[1m:30s]) == 1)",
                          "(min_over_time(kconmon:node_episode:bool[20m:30s]) and last_over_time("]},
     {"NodeNetworkDown": ["0.5 - "]}, [], {"NodeLost": ("30s", "warning"), "NodeNetworkDown": ("30s", "warning")}),
    ("nodeNetworkDown.for sets how long an episode holds before the lower threshold and the flapping latch apply",
     [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.for=7m"],
     {"NodeNetworkDown": ["((max_over_time((min_over_time(kconmon:node_episode:bool[15m:30s]) and "
                          "last_over_time(kconmon:node_flaps:count7d[10m30s] offset 8m) >= 3 or "
                          "min_over_time(kconmon:node_episode:bool[7m:30s]) unless "
                          "last_over_time(kconmon:node_flaps:count7d[10m30s] offset 8m) >= 3)[5m30s:30s]) unless on (node) max_over_time(",
                          "max_over_time((min_over_time(kconmon:node_episode:bool[7m:30s]) == 1 unless "
                          "last_over_time(kconmon:node_flaps:count7d[10m30s] offset 8m) >= 3)[8m:30s])))) or (2 * (max_over_time(kconmon:node_down_restart:bool[1m:30s]) == 1)"]},
     {"NodeNetworkDown": ["[5m:30s]"]}, [], {"NodeNetworkDown": ("30s", "critical")}),
    ("forWhenFlapping equal to for: no flapping hold", [*RULES_15S, "--set", "prometheusRule.nodeNetworkDown.forWhenFlapping=5m"],
     {}, {"NodeNetworkDown": ["count7d"]}, [], {}),
    ("agent.hostNetwork: the dead pod network seen from peers that still reach the node",
     [*RULES_15S, "--set", "agent.hostNetwork=true"],
     {"NodeNetworkDown": ["8 * group by (node) (", "max_over_time(kconmon:pair_tcp_only_down:bool[1m:30s])", ") <= 0.5 and count by (node) (label_join(",
                          ") >= scalar(clamp(count(max_over_time(kconmon:node_explained:bool[1m:30s])) - 1, 2, 3))) and on (node)"]},
     {}, [], {}),
    ("ICMP off: no dead-pod-network branch (a hung agent looks the same), hostNetwork or not",
     [*RULES_15S, *NO_ICMP, "--set", "agent.hostNetwork=true"],
     {"NodeNetworkDown": ["0 * ("]}, {"NodeNetworkDown": ["3 * (", "8 * (", "8 * group by (node) (", "pair_tcp_only_down"]}, [], {}),
    ("ICMP off, pod-network agents", [*RULES_15S, *NO_ICMP], {"NodeNetworkDown": ["0 * ("]},
     {"NodeNetworkDown": ["3 * (", "8 * (", "8 * group by (node) ("]}, [], {}),
    ("zone-only: NodeLost from the controller alone, no node network verdicts", [*RULES_15S, *ZONE_ONLY],
     {"NodeLost": ['{state="lost",external="false"}[1m]']}, {"NodeLost": ["kconmon:pair", "kconmon:node_explained"]},
     ["NodeNetworkDown", *NODE_RECORDS], {}),
    ("TCP and ICMP off: as zone-only", [*RULES_15S, *NO_TCP, *NO_ICMP], {},
     {"NodeLost": ["kconmon:pair", "kconmon:node_explained"]},
     ["NodeNetworkDown", *NODE_RECORDS], {}),
    ("both node alerts off", [*RULES_15S, "--set", "prometheusRule.nodeLost.enabled=false",
                              "--set", "prometheusRule.nodeNetworkDown.enabled=false"], {}, {}, [*NODE_ALERTS, "kconmon:pair_down_away:bool"], {}),
    ("an agent fullname without kconmon: its own job joins the regex", [*RULES_15S, "--set", "fullnameOverride=netmon"],
     {"NodeLost": ['up{job=~"netmon-agent|.*kconmon.*"'], "NodeNetworkDown": ['up{job=~"netmon-agent|.*kconmon.*"']},
     {}, [], {}),
    ("metricsPrefix", [*RULES_15S, "--set", "config.metricsPrefix=acme"],
     {"NodeLost": ["acme_node_agent{", "acme_node_ready[", "acme_node_schedulable["],
      "NodeNetworkDown": ["acme_node_agent_pod{"]}, {"NodeLost": ["kconmon_ng_"], "NodeNetworkDown": ["kconmon_ng_"]}, [], {}),
]


def node_alert_renders():
    """NodeLost and NodeNetworkDown render in kconmon-alerts with the windows of the resolution (factBridge,
    factWindow), their thresholds, for and severity from values (defaults when the blocks are absent), the
    flapping hold only while forWhenFlapping exceeds for, the hostNetwork branch only for hostNetwork
    agents, and no node network verdict where there are no pair verdicts; the episode edge record runs in
    kconmon-records and its 7d count in kconmon-slow."""
    bad = []
    for name, args, has, lacks, absent, meta in NODE_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"node alerts, {name}: did not render: {res.stderr.strip()}")
            continue
        rules = {}
        bad += [f"node alerts, {name}: {m}" for m in unrecorded(rendered_groups(res.stdout) or [])]
        for g in rendered_groups(res.stdout) or []:
            for r in g.get("rules") or []:
                rules[r.get("alert") or r.get("record")] = (g["name"], r)
        for rule in absent:
            if rule in rules:
                bad.append(f"node alerts, {name}: {rule} renders")
        for rule, frags in has.items():
            expr = compact(rules.get(rule, ("", {}))[1].get("expr", ""))
            missing = [f for f in frags if compact(f) not in expr]
            if missing:
                bad.append(f"node alerts, {name}: {rule} lacks {missing}")
        for rule, frags in lacks.items():
            present = [f for f in frags if compact(f) in compact(rules.get(rule, ("", {}))[1].get("expr", ""))]
            if present:
                bad.append(f"node alerts, {name}: {rule} has {present}")
        for rule, (want_for, sev) in meta.items():
            r = rules.get(rule, ("", {}))[1]
            if (r.get("for"), (r.get("labels") or {}).get("severity")) != (want_for, sev):
                bad.append(f"node alerts, {name}: {rule} for/severity {r.get('for')}/{(r.get('labels') or {}).get('severity')}")
        where = {"kconmon:node_episode_rise:bool": "kconmon-records", "kconmon:node_flaps:count7d": "kconmon-slow"}
        for rec, grp in where.items():
            if rec in rules and rules[rec][0] != grp:
                bad.append(f"node alerts, {name}: {rec} in {rules[rec][0]}, want {grp}")
    return bad


GROUP_ALERTS = ["ClusterNetworkDown", "ZonePartition", "NodesUnreachable", "ClusterNetworkDegraded"]
C_REC, C_HOLD = "kconmon:cluster_down:bool", "kconmon:cluster_down_hold:bool"
Z_REC, Z_HOLD = "kconmon:zone_split:bool", "kconmon:zone_split_hold:bool"
N_REC = "kconmon:node_down:bool"
Z_NODE = "kconmon:node_zone_cut:state"
GROUP_RECORDS = [C_REC, C_HOLD, Z_REC, Z_HOLD, Z_NODE, N_REC]


def zone_nodes(d="2m", w="1m"):
    return f"min_over_time({Z_NODE}[{d}]) > 0 or last_over_time({Z_NODE}[{w}]) > 1"

PAIR_FRESH = "last_over_time(kconmon:pair_down:bool[1m])"
PAIR_PRIOR = "last_over_time(kconmon:pair_down:bool[5m30s])"
HELD = f"{PAIR_FRESH} or ({PAIR_PRIOR} unless on () group({PAIR_FRESH}))"
# Node alerts may read the same long range per pair. Forbid all forms
# of the global fallback, which discards all old pairs on any fresh read.
GLOBAL_PAIR_HOLDS = [HELD, f"{PAIR_FRESH} or on () {PAIR_PRIOR}", f"{PAIR_PRIOR} unless on () {PAIR_FRESH}"]
PAIR_COARSE = ("(max_over_time(kconmon:pair_down:bool[1m:30s]) or max_over_time(kconmon:pair_down:bool[1m30s]) "
               "unless on () count_over_time(kconmon:node_new:bool[2m]) > 1)")
HELD_COARSE = f"{PAIR_COARSE} or (last_over_time(kconmon:pair_down:bool[7m]) unless on () group({PAIR_COARSE}))"
DNS_POPULATION = ('max by (node) (last_over_time(kconmon_ng_node_agent{state="registered",external="false"}[1m])) '
                  '== 1 or on () group by (node) (label_replace(rate(kconmon_ng_dns_results_total[1m]), "node", "$1", "source_node", "(.*)"))')
ZONE_READ = 'last_over_time(kconmon:pair_down:bool{source_zone!="",destination_zone!=""}[1m])'
CLUSTER_15S = ["avg by (destination_node) (", ") > 0.5", ") >= 2", "clamp_min(0.3 * count(count by (destination_node)",
               ", 3))", ") > 0.5 and count("]
ZONES_15S = [ZONE_READ, ">= 0.5", "< 0.5, \"zone\", \"$1\", \"source_zone\", \"(.*)\")",
             "count by (source_zone, destination_zone) (count by (source_zone, destination_zone, destination_node) (",
             "unless on (source_zone, destination_zone) label_replace("]
INTRA = "and on (source_zone, destination_zone) label_replace("
# Which of ClusterNetworkDown and ZonePartition owns an event both explain (levels card A1-A5).
WINS = "last_over_time(kconmon:cluster_down_wins:bool[1m])"
NL_FRAG = 'kconmon_ng_node_agent{state="departed",external="false"}[5m30s]))) == 1'
NND_FRAG = 'node_agent_pod{state="crashloop"}[4m]) == 1 unless on (node) max_over_time(kconmon:node_down:bool[5m30s:30s]) == 1'
BASELINE = "kconmon:cluster_fail:baseline24h"
# NodesUnreachable's count in the node alerts, held over D = min(its for, the node alert's for) and an
# evaluation (the record's newest sample is the evaluation before in vmalert), from the node condition
# record; the new nodes (kconmon:node_new:bool, kconmon-verdicts) left out. At 1m, D alone.
HELD_COUNT = "or vector(0))[2m30s:30s]) >= 2"
NEW_NODE_SET = "max_over_time(kconmon:node_new:bool[1m:30s]) == 1"
NEW_NODES = "unless " + NEW_NODE_SET


def new_node_set(w="1m"):
    """The new nodes as NodesUnreachable reads them: over two evaluations, without the fallback (D2F)."""
    return NEW_NODE_SET
AGENT_UP = 'up{job=~".*kconmon.*", node!="", external!="true"}'


def resumed(w="1m30s"):
    """Nodes scraped again after a failed scrape, their agent lost, within fast + record read + an
    evaluation + a resolution: a resumed node's post-stall tail stays out of NodesUnreachable's count."""
    target = AGENT_UP.replace(', node!=""', '')
    return (f"(min_over_time({target}[{w}]) == 0 and on (node) {target} == 1 "
            f'and on (node) max_over_time(kconmon_ng_node_agent{{state="lost",external="false"}}[{w}]) == 1)')


def counted_(w="1m", rw="1m30s", band=True):
    """The down and held members, excluding new nodes and every resumed node."""
    nd = f"last_over_time({N_REC}[{w}:30s])"
    bridge = "5m30s" if w == "1m" else "7m"
    held = f"last_over_time(kconmon:node_down_band:bool[{w}:30s])"
    band = (f" unless ({held} == 1 and min_over_time({N_REC}[{bridge}]) == 0)"
            f" or {held} == 2") if band else ""
    return (f"(({nd} == 1{band}) unless on (node) {resumed(rw)} "
            f"unless {new_node_set(w)})")


COUNTED = counted_()
# The nodes ClusterNetworkDown or ZonePartition holds inside the 30m cap, which NodesUnreachable does not count.
HELD_UPPER = ("last_over_time(kconmon:node_owner:state[6m30s]) == 3 and on () max_over_time(kconmon:cluster_network_down:bool[30m]) == 1"
              " or last_over_time(kconmon:node_owner:state[6m30s]) == 4 and on () max_over_time(kconmon:zone_partition:bool[30m]) == 1")
NODE_ZEROS = ('or 0 * group by (node) (label_replace(last_over_time(kconmon:pair_down:bool[1m]), "node", "$1", '
              '"destination_node", "(.*)"))')
# New nodes out of every arm of the cluster record, as destination and as source.
KNOWN = [f'unless on (destination_node) label_replace({NEW_NODE_SET}, "destination_node", "$1", "node", "(.*)")',
         f'unless on (source_node) label_replace({NEW_NODE_SET}, "source_node", "$1", "node", "(.*)")']
SPREAD = ['unless on (source_node) label_replace(avg by (destination_node) (', ') > 0.5, '
          '"source_node", "$1", "destination_node", "(.*)"))) >= 0.3']


def latch(rec, w="1m", held="2m", span="2m30s", covered=False):
    """Check the 30s evaluation grid, including short runs and a one-tick dip."""
    strict = f"min_over_time(max_over_time({rec}[{w}:30s])[{held}:30s]) == 1"
    if rec != C_REC or w != "1m":
        return f"max_over_time(({strict})[{span}:30s])"
    # The smoothed cluster read alone can stretch a short strict run. Pin
    # both the raw evidence that disarms it and the ongoing dip exception.
    points, history = {"1m": (2, "1m30s"), "2m": (4, "2m30s")}[held]
    short = (f"sum_over_time({rec}[{held}]) == {points - 1} and on () last_over_time({rec}[{w}]) == 0 "
             f"and on () sum_over_time({rec}[{history}]) < {points} "
             f"and on () count_over_time({rec}[{history}]) >= {points + 1}")
    if covered:
        return f"max_over_time(({strict} unless on () ({short}))[{span}:30s])"
    return (f"(max_over_time(({strict} unless on () ({short}))[{span}:30s]) "
            f"or ({strict} and on () max_over_time({rec}[{w}]) == 1))")


def cond(rec, hold, on, w="1m", held="2m", span="2m30s"):
    """Zone alerts bridge missing records. A fresh zero immediately supersedes the last cut."""
    read = "6m" if rec == Z_REC else w
    return (f"(last_over_time({rec}[{read}]) == 1 or "
            f"(last_over_time({hold}[{read}]) == 1 and on ({on}) {latch(rec, w, held, span)}))")


def supp(rec, hold, on, d="2m", w="1m", held="2m", span="2m30s"):
    """What a lower alert stays quiet under: the strict record held for D, or the armed latch with its hold bar."""
    return (f"(min_over_time(max_over_time({rec}[{w}:30s])[{d}:30s]) == 1 or "
            f"(max_over_time({hold}[{w}:30s]) == 1 and on ({on}) {latch(rec, w, held, span, d == held)}))")


ZZ = "source_zone, destination_zone"
COND_C, COND_Z = cond(C_REC, C_HOLD, ""), cond(Z_REC, Z_HOLD, ZZ)
SUPP_C, SUPP_Z = supp(C_REC, C_HOLD, ""), supp(Z_REC, Z_HOLD, ZZ)
# A 1m reader cannot absorb the 2m strict arm. Keep its one-tick dip
# even where the same expression also contains the full 2m suppressor.
SHORT_C = supp(C_REC, C_HOLD, "", d="1m", held="2m")
SHORT_C_NO_DIP = SHORT_C.replace(latch(C_REC), latch(C_REC, covered=True))
SHORT_C_AGENTS = ("kconmon:agent_missing:bool", "kconmon:agent_not_reporting:bool")
SHORT_C_TARGETS = ("DNSFailingClusterWide", "DNSChecksFailing", "ExternalTargetDown", "ExternalChecksFailing")


def band(f="3m", own="2m30s", delay="1m30s", n=2, w="1m", rw="1m30s", span="2m30s", coarse=False,
         share=0.3, minimum=3):
    """Read the recorded floor and include one extra record read in the bypass."""
    p = f"max_over_time(kconmon:nu_plausible:bool[{f}]) == 1"
    pause = ""
    if minimum:
        # Controller facts bridge a late floor record for one delay, excluding new nodes.
        nodes = f"(group by (node) (kconmon_ng_node_ready) unless on (node) {new_node_set(w)})"
        lost = f'({nodes} and on (node) kconmon_ng_node_agent{{state="lost",external="false"}} == 1)'
        floor = f"((count({lost}) or vector(0)) >= bool scalar(clamp_min({share} * count({nodes}), {minimum})))"
        p = f"({p} or ({floor} == 1 unless on () min_over_time({floor}[{delay}:30s]) == 1))"
    if coarse:
        # A scrape pause cannot complete the delay on stale evidence.
        pause = (f" unless on () (max(max_over_time({AGENT_UP}[7m] offset 2m)) == 1 unless on () "
                 f"(max(max_over_time({AGENT_UP}[{w}] offset 2m)) == 1 or "
                 f"group(last_over_time(kconmon_ng_node_ready[{w}] offset 2m)) or "
                 f"sum_over_time((max_over_time(kconmon:nu_plausible:bool[{f}]) or vector(0))[10m:30s]) >= 20))")
    counted = counted_(w, rw)
    o = f"(count({counted}) or vector(0)) >= bool {n}"
    eligible = f"min_over_time(({o})[{own}:30s]) == 1"
    if minimum and not coarse:
        # A pending group of lost agents must wait for the full read.
        short = {"2m30s": "2m", "2m": "1m30s"}[own]
        eligible += f" or (min_over_time(({o})[{short}:30s]) == 1 unless on () count({lost}) >= {n})"
    return (f"(vector(1) unless on () {p}) or min_over_time((max_over_time(kconmon:nu_plausible:bool[{f}]))[{delay}:30s]) == 1{pause} or "
            f"max_over_time((({eligible}) unless on () {p})[{span}:30s])")


GROUP_15S = {
    **{r: [SHORT_C] for r in SHORT_C_AGENTS},
    **{r: [SHORT_C, SUPP_C] + ([DNS_POPULATION] if r.startswith("DNS") else []) for r in SHORT_C_TARGETS},
    "kconmon:nu_plausible:bool": ["group(", "or vector(0)", "clamp_min(0.3 * count(", " > 0.5 * scalar(",
                                   'state="lost",external="false"', "kconmon_ng_node_ready", "avg by (destination_node)",
                                   "sum by (zone)", "count by (source_zone, destination_zone, source_node)", C_REC, Z_REC],
    C_REC: ["group(", ") or vector(0)", *CLUSTER_15S, HELD, *KNOWN, *SPREAD],
    C_HOLD: ["group(", ") or vector(0)", "- 1, 2))", ") > 0.4 and count by (destination_node) (", HELD, *KNOWN],
    Z_REC: ["group by (source_zone, destination_zone) (", *ZONES_15S,
            f"or 0 * group by (source_zone, destination_zone) ({ZONE_READ})"],
    Z_HOLD: [">= 0.4", "< 0.4, \"zone\"", "or 0 * group by (source_zone, destination_zone) ("],
    "ClusterNetworkDown": [COND_C, f"unless on () (({SUPP_Z} or min_over_time({Z_REC}[2m]) == 1) unless on () ({WINS} == 2 or ((avg(",
                           INTRA, HELD],
    "ZonePartition": ["max(avg by (source_zone, destination_zone) (", ZONE_READ, "and on (source_zone, destination_zone) " + COND_Z,
                      f"unless on () (({SUPP_C} or min_over_time({C_REC}[2m]) == 1) and on () ({WINS} == 2 or ((avg(", INTRA, HELD],
    N_REC: ["group by (node) (", NL_FRAG, NND_FRAG, NODE_ZEROS],
    "NodesUnreachable": [f"count({COUNTED} unless ({zone_nodes()}) unless ({HELD_UPPER})) >= 2 and on () (", band(), SUPP_C, zone_nodes()],
    "ClusterNetworkDegraded": ["clamp_min(20 * (max(last_over_time(kconmon:cluster_fail:baseline24h[10m30s])) or vector(0)), 0.1)",
                               "clamp_min(0.5 * count(count by (source_node) (max_over_time(kconmon:pair_fail:ratio_fast[1m:30s])) "
                               "unless on (source_node) label_replace(group by (node) (min_over_time(up{job=~\".*kconmon.*\", "
                               "node!=\"\", external!=\"true\"}[2m]) == 0) unless on (node) max_over_time(kconmon:node_episode:bool"
                               "[2m:30s]) == 1, \"source_node\", \"$1\", \"node\", \"(.*)\")), 2)",
                               "max_over_time(kconmon:pair_down:bool[1m:30s]) == 1",
                               "max_over_time(kconmon:pair_tcp_only_down:bool[1m:30s]) == 1",
                               'label_replace((max_over_time(kconmon:node_episode:bool[2m:30s]) == 1 or group by (node) '
                               '(min_over_time(up{job=~".*kconmon.*", node!="", external!="true"}[2m]) == 0)), "source_node"',
                               "quantile by (source_node) (0.5,", SUPP_C, SUPP_Z],
    "NodeLost": [NL_FRAG, HELD_COUNT, COUNTED, SUPP_C, zone_nodes()],
    "NodeNetworkDown": ['kconmon_ng_node_agent{state="departed",external="false"}[1m30s]) == 1 unless on (node) last_over_time(kconmon:node_network_down:bool[6m]) == 1', NND_FRAG, HELD_COUNT, COUNTED, SUPP_C, zone_nodes()],
    BASELINE: ["quantile(0.5,",
               "avg by (destination_node) ((quantile_over_time(0.5, kconmon:pair_fail:ratio_fast[24h:30m]) "
               "unless on (source_node, destination_node) count_over_time(kconmon:pair_fail:ratio_fast[24h:30m]) < 24 "
               "or quantile_over_time(0.5, (kconmon:pair_fail:ratio_fast unless on () kconmon:cluster_degraded:bool == 1)[24h:30m]))"],
}
# The pair picture lives in the four records alone: the alerts read them, the lower ones never the pairs
# with the gap hold, the cluster body or the zone pairs.
LOWER = ("NodesUnreachable", "NodeLost", "NodeNetworkDown", "ClusterNetworkDegraded")
GROUP_LACKS = {**{r: [*GLOBAL_PAIR_HOLDS, "clamp_min(0.3 * count(count by (destination_node)", ZONE_READ,
                     "kconmon:node_episode:bool[2m30s:30s]"] for r in LOWER},
               **{r: [SHORT_C_NO_DIP] for r in SHORT_C_AGENTS + SHORT_C_TARGETS},
               # The count and the band read the node records alone: no condition inline, no episode proxy.
               "NodesUnreachable": [*GLOBAL_PAIR_HOLDS, "clamp_min(0.3 * count(count by (destination_node)", ZONE_READ, NL_FRAG,
                                    NND_FRAG, "kconmon:node_episode:bool[2m45s:30s]", "group by (node) (last_over_time(kconmon_ng_node_ready[1m]))"],
               "NodeLost": [*GLOBAL_PAIR_HOLDS, "clamp_min(0.3 * count(count by (destination_node)", ZONE_READ, NND_FRAG,
                            "group by (node) (last_over_time(kconmon_ng_node_ready[1m]))"],
               "ClusterNetworkDown": ["clamp_min(0.3 *", "count by (source_zone, destination_zone, destination_node)"],
               "ZonePartition": ["clamp_min(0.3 *", "count by (source_zone, destination_zone, destination_node)"]}
# The lists of the default render: ClusterNetworkDown names the nodes that hold it, past the hold bar too;
# ZonePartition the zone pairs that hold it, hold bar and latch included.
GROUP_ANNOTATIONS = {("ClusterNetworkDown", "nodes"): [") > 0.4 and count by (destination_node) (", *KNOWN],
                     ("ClusterNetworkDown", "summary"): [") > 0.4 and count by (destination_node) ("],
                     ("ZonePartition", "zones"): [COND_Z], ("ZonePartition", "summary"): [COND_Z],
                     ("NodesUnreachable", "summary"): [COUNTED], ("NodesUnreachable", "nodes"): [COUNTED]}
GROUP_META = {"ClusterNetworkDown": ("2m", "critical"), "ZonePartition": ("2m", "critical"),
              "NodesUnreachable": ("2m", "critical"), "ClusterNetworkDegraded": ("2m", "warning")}
GROUP_TUNED = [a for k, v in (("clusterNetworkDown.inboundShare", 0.6), ("clusterNetworkDown.minNodes", 4),
                              ("clusterNetworkDown.nodesShare", 0.4), ("clusterNetworkDown.pairsShare", 0.7),
                              ("clusterNetworkDown.for", "1m"), ("clusterNetworkDown.severity", "warning"),
                              ("zonePartition.threshold", 0.6), ("zonePartition.for", "1m"),
                              ("nodesUnreachable.minNodes", 3), ("nodesUnreachable.for", "1m30s"), ("nodeLost.for", "3m"),
                              ("clusterNetworkDegraded.failShare", 0.2), ("clusterNetworkDegraded.baselineFactor", 10),
                              ("clusterNetworkDegraded.sourcesShare", 0.6), ("clusterNetworkDegraded.severity", "critical"),
                              ("clusterNetworkDown.holdInboundShare", 0.45), ("clusterNetworkDown.spreadShare", 0.35),
                              ("zonePartition.holdThreshold", 0.45))
               for a in ("--set", f"prometheusRule.{k}={v}")]
OFF = {k: ["--set", f"prometheusRule.{k}.enabled=false"] for k in
       ("clusterNetworkDown", "zonePartition", "nodesUnreachable", "clusterNetworkDegraded")}
# The agent alerts read kconmon:node_down:bool too, and so do NodeNetworkDegraded and the PMTU alerts.
AGENTS_OFF = [a for k in ("kconmonAgentUnresponsive", "kconmonAgentsMissing", "kconmonAgentNotReporting",
                          "kconmonAgentStarved", "nodeNetworkDegraded", "pathMtuBlackHole")
              for a in ("--set", f"prometheusRule.{k}.enabled=false")]
# So do the pair alerts.
AGENTS_OFF += [a for k in ("pairNetworkDown", "tcpChecksFailing", "udpLossHigh") for a in ("--set", f"prometheusRule.{k}.enabled=false")]
# And the per-node DNS and external alerts.
AGENTS_OFF += [a for k in ("dnsChecksFailing", "externalChecksFailing") for a in ("--set", f"prometheusRule.{k}.enabled=false")]
# (name, args, {rule: fragments its expr has}, {rule: fragments it lacks}, rules that must be absent,
#  {alert: (for, severity)})
GROUP_RENDERS = [
    ("defaults at resolution 15s", RULES_15S, GROUP_15S, GROUP_LACKS, [], GROUP_META),
    ("defaults at resolution 60s", RULES_60S, {}, {}, [], GROUP_META),
    ("--reuse-values over values without the group blocks",
     [*RULES_15S, *[a for k in OFF for a in ("--set", f"prometheusRule.{k}=null")]], GROUP_15S, {}, [], GROUP_META),
    # D = min(upper for, own for): CND 1m, ZP 1m, NU 1m, NodeLost 3m, NodeNetworkDown 5m, CNDeg 2m (no upper for
    # above a lower one's, CND and ZP equal: the render refuses the rest). The latch holds the strict record for
    # the alert's own for.
    ("thresholds, for and severity from values", [*RULES_15S, *GROUP_TUNED],
     {C_REC: [") > 0.6", "clamp_min(0.4 * count(", ", 4))", ") > 0.7", ")) >= 0.35"], C_HOLD: [") > 0.45 and count by"],
      Z_REC: [">= 0.6", "< 0.6, \"zone\""], Z_HOLD: [">= 0.45", "< 0.45, \"zone\""],
      "ClusterNetworkDown": [cond(C_REC, C_HOLD, "", held="1m"), supp(Z_REC, Z_HOLD, ZZ, d="1m", held="1m")],
      "ZonePartition": [cond(Z_REC, Z_HOLD, ZZ, held="1m"), supp(C_REC, C_HOLD, "", d="1m", held="1m")],
      "NodesUnreachable": [") >= 3 and on () (", supp(C_REC, C_HOLD, "", d="1m", held="1m"),
                           zone_nodes("1m"),
                           band(f="2m30s", own="2m", n=3, share=0.4, minimum=4)],
      "NodeLost": ["or vector(0))[2m:30s]) >= 3", supp(C_REC, C_HOLD, "", d="1m", held="1m"),
                   zone_nodes("1m")],
      "NodeNetworkDown": ["or vector(0))[2m:30s]) >= 3", supp(C_REC, C_HOLD, "", d="1m", held="1m")],
      "ClusterNetworkDegraded": ["clamp_min(10 * (max(", ")), 0.2)", "clamp_min(0.6 * count(",
                                 supp(C_REC, C_HOLD, "", d="1m", held="1m"), supp(Z_REC, Z_HOLD, ZZ, d="1m", held="1m")]},
     {C_REC: ["clamp_min(0.3 *"]}, [],
     {"ClusterNetworkDown": ("1m", "warning"), "ZonePartition": ("1m", "critical"), "NodesUnreachable": ("1m30s", "critical"),
      "ClusterNetworkDegraded": ("2m", "critical")}),
    # At 1m deduplication keeps one sample of the records kconmon-records writes per minute: they are read
    # over a resolution and an evaluation, the verdicts over two evaluations with a fallback to that read.
    ("resolution 1m: the gap hold over 7m, the group records read over 1m30s", [*RULES, "--set", "prometheusRule.resolution=1m"],
     {C_REC: [HELD_COARSE, "max_over_time(kconmon:pair_down:bool[1m:30s])"],
      "ClusterNetworkDown": [cond(C_REC, C_HOLD, "", w="1m30s", span="8m30s"),
                             HELD_COARSE],
      "NodesUnreachable": [supp(C_REC, C_HOLD, "", w="1m30s", span="8m30s"), zone_nodes(w="1m30s"),
                           band(f="6m30s", own="2m30s", delay="5m", w="1m30s", rw="4m30s", span="6m30s", coarse=True)],
      N_REC: ["kconmon_ng_node_ready[7m])) == 0", 'label_replace(last_over_time(kconmon:pair_down:bool[1m30s]), "node"'],
      "NodeLost": ["or vector(0))[2m:30s]) >= 2"],
      "ClusterNetworkDegraded": ["max_over_time(kconmon:node_episode:bool[5m:30s]) == 1"]}, {}, [], {}),
    ("ClusterNetworkDown off: suppresses nothing, ZonePartition without the arbitration",
     [*RULES_15S, *OFF["clusterNetworkDown"]], {"ZonePartition": ["max(", COND_Z], "NodeLost": [zone_nodes()],
                                                "NodesUnreachable": [band(own="2m", minimum=0)]},
     {r: ["kconmon:cluster_down", INTRA] for r in ("ZonePartition", "NodesUnreachable", "NodeLost", "NodeNetworkDown",
                                                    "ClusterNetworkDegraded")}, ["ClusterNetworkDown", C_REC, C_HOLD], {}),
    ("ZonePartition off: suppresses nothing", [*RULES_15S, *OFF["zonePartition"]],
     {"ClusterNetworkDown": [COND_C], C_REC: CLUSTER_15S, "NodesUnreachable": [band()]},
     {r: ['source_zone!=""', "kconmon:zone_split", INTRA] for r in ("ClusterNetworkDown", "NodesUnreachable", "NodeLost",
                                                                   "NodeNetworkDown", "ClusterNetworkDegraded")},
     ["ZonePartition", Z_REC, Z_HOLD, Z_NODE], {}),
    # NodeNetworkDown still reads the node record, for its condition before an agent restart.
    ("NodesUnreachable off: the node alerts do not count each other", [*RULES_15S, *OFF["nodesUnreachable"], *AGENTS_OFF],
     {"NodeLost": [SUPP_C, zone_nodes()]}, {"NodeLost": [NND_FRAG, HELD_COUNT, N_REC, NEW_NODES]}, ["NodesUnreachable"],
     {}),
    ("all three off: the node alerts as alone", [*RULES_15S, *OFF["clusterNetworkDown"], *OFF["zonePartition"],
                                                 *OFF["nodesUnreachable"], *AGENTS_OFF],
     {}, {r: ["unless on () ("] for r in ("NodeLost", "NodeNetworkDown", "ClusterNetworkDegraded")},
     ["ClusterNetworkDown", "ZonePartition", "NodesUnreachable", *[r for r in GROUP_RECORDS if r != N_REC]], {}),
    ("NodesUnreachable off, the agent alerts on: they still read the node record",
     [*RULES_15S, *OFF["nodesUnreachable"]], {"kconmon:agent_missing:bool": [N_REC], N_REC: ["group by (node)"]}, {},
     ["NodesUnreachable"], {}),
    ("ClusterNetworkDegraded off: no baseline", [*RULES_15S, *OFF["clusterNetworkDegraded"]], {}, {},
     ["ClusterNetworkDegraded", BASELINE], {}),
    ("ICMP off: no TCP-only exclusion", [*RULES_15S, *NO_ICMP],
     {"ClusterNetworkDegraded": ["max_over_time(kconmon:pair_down:bool[1m:30s]) == 1"]},
     {"ClusterNetworkDegraded": ["pair_tcp_only_down"]}, [], {}),
    ("zone-only: NodesUnreachable over NodeLost from the controller alone", [*RULES_15S, *ZONE_ONLY],
     {N_REC: [NL_FRAG, 'or 0 * group by (node) (last_over_time(kconmon_ng_node_agent{external="false",state=~"registered|lost"}[5m30s]) == 1)'],
      "NodesUnreachable": [f"count({counted_(band=False)}) >= 2"]},
     {"NodesUnreachable": ["kconmon:pair", "kconmon:cluster", "kconmon:zone", "unless on () ("], N_REC: ["kconmon:pair"],
      "NodeLost": ["kconmon:pair"]},
     ["ClusterNetworkDown", "ZonePartition", "ClusterNetworkDegraded", BASELINE, *[r for r in GROUP_RECORDS if r != N_REC]], {}),
    ("TCP and ICMP off: the degraded alert over UDP alone", [*RULES_15S, *NO_TCP, *NO_ICMP],
     {"ClusterNetworkDegraded": ["max_over_time(kconmon:pair_fail:ratio_fast[1m:30s])"]},
     {"ClusterNetworkDegraded": ["pair_down", "pair_tcp_only_down", "node_episode"],
      "NodesUnreachable": ["kconmon:pair", "kconmon:cluster", "kconmon:zone"], N_REC: ["kconmon:pair"]},
     ["ClusterNetworkDown", "ZonePartition", *[r for r in GROUP_RECORDS if r != N_REC]], {}),
]


def group_fragment(rule, fragment):
    """Spell the expected fragment exactly as the alert emits it, including shared suppressors."""
    expected = compact(fragment)
    if rule == "ClusterNetworkDegraded":
        expected = re.sub(r" *([+*/<>=!-]+) *", r"\1", expected)
        expected = re.sub(r"([,(<>=*/+-]|bool )0\.", r"\1.", expected)
    return expected


def degraded_summary_errors(annotations, group_read):
    """The held-by branch is the runbook's only list of owners. The source branch reports probe failures."""
    expected = (
        "{{ with query `last_over_time(kconmon:node_degraded_owner:state[" + group_read + "]) == 2 "
        "unless on () kconmon:cluster_degraded:bool == 1` }}Cluster network degraded: held by "
        "{{ len . }} node{{ if gt (len .) 1 }}s{{ end }}: {{ range $i, $s := . }}"
        "{{ if lt $i 5 }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}"
        "{{ if gt (len .) 5 }}, ...{{ end }}{{ else }}Cluster network degraded: "
    )
    errors = []
    summary = annotations.get("summary") or ""
    if not summary.startswith(expected) or not summary.endswith(" sources{{ end }}"):
        errors.append(f"ClusterNetworkDegraded summary: expected the held-by query over [{group_read}], "
                      "owner count, first five names and source fallback")
    if "nodes" in annotations:
        errors.append("ClusterNetworkDegraded unexpectedly has a nodes annotation")
    return errors


def group_alert_renders():
    """The group alerts render in kconmon-alerts with their thresholds, for and severity from values
    (defaults when the blocks are absent); the strict cluster and zone conditions and their hold bars are
    records in kconmon-records, read with the gap hold, new nodes out of the cluster's; the alerts hold on
    the strict record or the hold bar with the latch armed; the lower alerts carry NodesUnreachable's
    count and the upper records held for D = min(upper for, own for) as unless terms, of the alerts that
    are on only, and never the pair picture itself; nothing renders that has no pair verdicts to count;
    the 24h baseline runs in kconmon-slow while ClusterNetworkDegraded is on."""
    bad = []
    for name, args, has, lacks, absent, meta in GROUP_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"group alerts, {name}: did not render: {res.stderr.strip()}")
            continue
        rules = {}
        bad += [f"group alerts, {name}: {m}" for m in unrecorded(rendered_groups(res.stdout) or [])]
        for g in rendered_groups(res.stdout) or []:
            for r in g.get("rules") or []:
                rules[r.get("alert") or r.get("record")] = (g["name"], r)
        for rule in absent:
            if rule in rules:
                bad.append(f"group alerts, {name}: {rule} renders")
        for rule, frags in has.items():
            if rule not in rules:
                bad.append(f"group alerts, {name}: {rule} does not render")
                continue
            expr = compact(rules[rule][1].get("expr", ""))
            missing = [f for f in frags if group_fragment(rule, f) not in expr]
            if missing:
                bad.append(f"group alerts, {name}: {rule} lacks {missing}")
        for rule, frags in lacks.items():
            expr = compact(rules.get(rule, ("", {}))[1].get("expr", ""))
            present = [f for f in frags if compact(f) in expr or group_fragment(rule, f) in expr]
            if present:
                bad.append(f"group alerts, {name}: {rule} has {present}")
        for rule, (want_for, sev) in meta.items():
            r = rules.get(rule, ("", {}))[1]
            if (r.get("for"), (r.get("labels") or {}).get("severity")) != (want_for, sev):
                bad.append(f"group alerts, {name}: {rule} for/severity {r.get('for')}/{(r.get('labels') or {}).get('severity')}")
        if BASELINE in rules and rules[BASELINE][0] != "kconmon-slow":
            bad.append(f"group alerts, {name}: {BASELINE} in {rules[BASELINE][0]}, want kconmon-slow")
        if args in (RULES_15S, RULES_60S):
            ann = rules.get("ClusterNetworkDegraded", ("", {}))[1].get("annotations") or {}
            window = "1m" if args == RULES_15S else "1m30s"
            bad += [f"group alerts, {name}: {m}" for m in degraded_summary_errors(ann, window)]
        if has is GROUP_15S and lacks is GROUP_LACKS:
            for (rule, key), frags in GROUP_ANNOTATIONS.items():
                text = compact(str((rules.get(rule, ("", {}))[1].get("annotations") or {}).get(key, "")))
                missing = [f for f in frags if compact(f) not in text]
                if missing:
                    bad.append(f"group alerts, {name}: {rule} annotation {key} lacks {missing}")
        for rule in [*GROUP_ALERTS, *GROUP_RECORDS]:
            want = "kconmon-alerts" if rule in GROUP_ALERTS else "kconmon-records"
            if rule in rules and rules[rule][0] != want:
                bad.append(f"group alerts, {name}: {rule} in {rules[rule][0]}, want {want}")
    return bad


def ci_profiles():
    """Every ci profile renders with the controller shape its values ask for, and an agent
    ServiceMonitor, where one renders, carries the node relabeling."""
    bad = []
    defaults = yaml.safe_load(open(os.path.join(CHART, "values.yaml")))["controller"]
    profiles = sorted(f for f in os.listdir(os.path.join(CHART, "ci")) if f.endswith(".yaml"))
    for prof in profiles:
        path = os.path.join(CHART, "ci", prof)
        res = helm(["-f", path])
        if res.returncode != 0:
            bad.append(f"ci profile {prof}: did not render: {res.stderr.strip()}")
            continue
        ctl = (yaml.safe_load(open(path)) or {}).get("controller") or {}
        replicas = ctl.get("replicaCount", defaults["replicaCount"])
        if replicas is None:
            replicas = 2 if ctl.get("leaderElection", defaults["leaderElection"]) else 1
        pdb = {**defaults["pdb"], **(ctl.get("pdb") or {})}
        bad += [f"ci profile {prof}: {b}" for b in controller_shape(
            res.stdout, replicas, ctl.get("affinity") or None,
            pdb["minAvailable"] if pdb["enabled"] and replicas > 1 else None)]
        for d in yaml.safe_load_all(res.stdout):
            if d and d["kind"] == "ServiceMonitor" and d["metadata"]["labels"].get(
                    "app.kubernetes.io/component") == "agent":
                if (relabel_targets(d["spec"]["endpoints"][0].get("relabelings") or [], POD_TARGET) or {}).get(
                        "node") != "node-a":
                    bad.append(f"ci profile {prof}: the agent ServiceMonitor does not set node")
    return bad, len(profiles)


def console_config(out):
    for d in yaml.safe_load_all(out):
        if (d and d.get("kind") == "ConfigMap"
                and d["metadata"]["labels"].get("app.kubernetes.io/component") == "console"):
            return yaml.safe_load(d["data"]["config.yaml"])
    return None


# --- Delivery objects: GrafanaDashboard, the rules ConfigMap, the console's webhook link base. ---
DASHBOARDS = ["--set", "dashboards.enabled=true"]
GRAFANA_OPERATOR = [*DASHBOARDS, "--set", "dashboards.kinds={GrafanaDashboard}"]
DASHBOARD_FILES = sorted(f[:-5] for f in os.listdir(os.path.join(CHART, "dashboards")) if f.endswith(".json"))
GRAFANA_DASHBOARD_API = "grafana.integreatly.org/v1beta1"
RULES_CONFIGMAP_KEY = "kconmon-ng-rules.yaml"
CONSOLE_3 = [*CONSOLE, "--set", "console.image.tag=3.0.0"]
CONSOLE_LINK = "https://console.example.com/kconmon"
EXTERNAL_URL = ["--set", f"console.webhooks.externalURL={CONSOLE_LINK}"]
NO_CONSOLE_LINK = "console.webhooks.externalURL — empty"

DELIVERY_REFUSE = [
    ("dashboards.kinds with an unknown kind", [*DASHBOARDS, "--set", "dashboards.kinds={GrafanaDashboards}"],
     "kinds"),
    ("dashboards.kinds empty", [*DASHBOARDS, "--set-json", "dashboards.kinds=[]"], "kinds"),
    ("dashboards.kinds twice the same", [*DASHBOARDS, "--set", "dashboards.kinds={ConfigMap,ConfigMap}"], "kinds"),
    ("grafanaDashboard.resyncPeriod without a unit",
     [*GRAFANA_OPERATOR, "--set-string", "dashboards.grafanaDashboard.resyncPeriod=10"], "resyncPeriod"),
    ("grafanaDashboard.instanceSelector not a selector",
     [*GRAFANA_OPERATOR, "--set", "dashboards.grafanaDashboard.instanceSelector.dashboards=grafana"],
     "instanceSelector"),
    ("prometheusRule.kinds VMRule (the operator converts a PrometheusRule)",
     [*RULES_15S, "--set", "prometheusRule.kinds={VMRule}"], "kinds"),
    ("prometheusRule.kinds empty", [*RULES_15S, "--set-json", "prometheusRule.kinds=[]"], "kinds"),
    ("prometheusRule.configMap.namespace not a name",
     [*RULES_15S, "--set", "prometheusRule.kinds={ConfigMap}", "--set", "prometheusRule.configMap.namespace=Mon_1"],
     "namespace"),
    ("console.webhooks.externalURL with a trailing slash",
     [*CONSOLE_3, *WEBHOOK_KEY, "--set", "console.webhooks.externalURL=https://console.example.com/"],
     "externalURL"),
    ("console.webhooks.externalURL without a scheme",
     [*CONSOLE_3, *WEBHOOK_KEY, "--set", "console.webhooks.externalURL=console.example.com"], "externalURL"),
    ("console.webhooks.externalURL ftp", [*CONSOLE_3, *WEBHOOK_KEY, "--set",
                                          "console.webhooks.externalURL=ftp://console.example.com"], "externalURL"),
]


def objects(out, kind, component=None):
    return [d for d in yaml.safe_load_all(out) if d and d.get("kind") == kind and (
        component is None or (d["metadata"].get("labels") or {}).get("app.kubernetes.io/component") == component)]


DASHBOARD_RENDERS = [
    # name, args, ConfigMaps, GrafanaDashboards
    ("default kinds", DASHBOARDS, True, False),
    ("no kinds key (--reuse-values over 2.5.2 values)", [*DASHBOARDS, "--set", "dashboards.kinds=null"], True, False),
    ("GrafanaDashboard", GRAFANA_OPERATOR, False, True),
    ("GrafanaDashboard, no grafanaDashboard block", [*GRAFANA_OPERATOR, "--set", "dashboards.grafanaDashboard=null"],
     False, True),
    ("both kinds", [*DASHBOARDS, "--set", "dashboards.kinds={ConfigMap,GrafanaDashboard}"], True, True),
    ("GrafanaDashboard with dashboards off", ["--set", "dashboards.kinds={GrafanaDashboard}"], False, False),
]


def grafana_dashboards():
    """dashboards.kinds picks the sidecar ConfigMaps (the 2.5.2 objects, kept when the key is absent), the
    grafana-operator's GrafanaDashboard, or both. A GrafanaDashboard carries the same JSON as the
    ConfigMap, prefix rewrite included, and only the operator fields that were set."""
    bad = []
    for name, args, want_cm, want_gd in DASHBOARD_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"dashboards {name}: did not render: {res.stderr.strip()}")
            continue
        cms = objects(res.stdout, "ConfigMap", "dashboard")
        gds = objects(res.stdout, "GrafanaDashboard")
        if len(cms) != (len(DASHBOARD_FILES) if want_cm else 0):
            bad.append(f"dashboards {name}: {len(cms)} dashboard ConfigMaps, want {len(DASHBOARD_FILES) * want_cm}")
        if len(gds) != (len(DASHBOARD_FILES) if want_gd else 0):
            bad.append(f"dashboards {name}: {len(gds)} GrafanaDashboards, want {len(DASHBOARD_FILES) * want_gd}")
        for gd in gds:
            spec, meta = gd["spec"], gd["metadata"]
            if gd["apiVersion"] != GRAFANA_DASHBOARD_API:
                bad.append(f"dashboards {name}: {meta['name']} apiVersion {gd['apiVersion']}")
            if spec.get("instanceSelector") != {}:
                bad.append(f"dashboards {name}: {meta['name']} instanceSelector {spec.get('instanceSelector')!r}, "
                           "want {} (every Grafana in the namespace)")
            if spec.get("folder") != "kconmon-ng" or "folderUID" in spec:
                bad.append(f"dashboards {name}: {meta['name']} folder {spec.get('folder')!r}, want 'kconmon-ng'")
            for key in ("allowCrossNamespaceImport", "resyncPeriod"):
                if key in spec:
                    bad.append(f"dashboards {name}: {meta['name']} sets {key} although it was left at its default")
            if "grafana_dashboard" in (meta.get("labels") or {}):
                bad.append(f"dashboards {name}: {meta['name']} carries the sidecar label")
            if gd["metadata"]["labels"].get("app.kubernetes.io/component") != "dashboard":
                bad.append(f"dashboards {name}: {meta['name']} lacks app.kubernetes.io/component=dashboard")
        if want_cm and want_gd:
            for cm in cms:
                (key, body), = cm["data"].items()
                twin = [g for g in gds if g["metadata"]["name"] == cm["metadata"]["name"]]
                if len(twin) != 1 or json.loads(twin[0]["spec"]["json"]) != json.loads(body):
                    bad.append(f"dashboards {name}: GrafanaDashboard {cm['metadata']['name']} does not hold the "
                               f"ConfigMap's {key}")
    # Every operator field the values set reaches every object; folderUID replaces the folder title
    # (the operator refuses both at once); the metrics prefix is rewritten in the JSON.
    res = helm([*GRAFANA_OPERATOR, "--set", "dashboards.namespace=grafana",
                "--set", "dashboards.grafanaDashboard.instanceSelector.matchLabels.dashboards=grafana",
                "--set", "dashboards.grafanaDashboard.allowCrossNamespaceImport=true",
                "--set", "dashboards.grafanaDashboard.resyncPeriod=1h",
                "--set", "dashboards.grafanaDashboard.folderUID=net-folder",
                "--set", "dashboards.extraLabels.team=net", "--set", "dashboards.annotations.owner=net",
                "--set", "config.metricsPrefix=netmon"])
    if res.returncode != 0:
        bad.append(f"dashboards tuned GrafanaDashboard: did not render: {res.stderr.strip()}")
    else:
        gds = objects(res.stdout, "GrafanaDashboard")
        if len(gds) != len(DASHBOARD_FILES):
            bad.append(f"dashboards tuned GrafanaDashboard: {len(gds)} objects, want {len(DASHBOARD_FILES)}")
        for gd in gds:
            spec, meta = gd["spec"], gd["metadata"]
            want = {"instanceSelector": {"matchLabels": {"dashboards": "grafana"}}, "allowCrossNamespaceImport": True,
                    "resyncPeriod": "1h", "folderUID": "net-folder"}
            got = {k: spec.get(k) for k in want}
            if got != want or "folder" in spec:
                bad.append(f"dashboards tuned GrafanaDashboard: {meta['name']} spec {got!r} "
                           f"(folder {spec.get('folder')!r}), want {want!r} and no folder")
            if meta.get("namespace") != "grafana":
                bad.append(f"dashboards tuned GrafanaDashboard: {meta['name']} namespace {meta.get('namespace')!r}")
            if meta["labels"].get("team") != "net" or (meta.get("annotations") or {}).get("owner") != "net":
                bad.append(f"dashboards tuned GrafanaDashboard: {meta['name']} lacks extraLabels/annotations")
            if "kconmon_ng_" in spec["json"] or "netmon_" not in spec["json"]:
                bad.append(f"dashboards tuned GrafanaDashboard: {meta['name']} JSON keeps the default metrics prefix")
    # Long release name: the operator objects keep one name each, under 64 characters.
    res = subprocess.run(["helm", "template", LONG_RELEASE, CHART, *DASHBOARDS,
                          "--set", "dashboards.kinds={ConfigMap,GrafanaDashboard}"], capture_output=True, text=True)
    names = [d["metadata"]["name"] for d in objects(res.stdout, "GrafanaDashboard")] if res.returncode == 0 else []
    if len(set(names)) != len(DASHBOARD_FILES) or any(len(n) > 63 for n in names):
        bad.append(f"dashboards long release name: GrafanaDashboard names {names!r}")
    return bad


def rule_file_groups(out):
    cms = objects(out, "ConfigMap", "rules")
    if len(cms) != 1:
        return None, len(cms)
    return yaml.safe_load(cms[0]["data"][RULES_CONFIGMAP_KEY])["groups"], 1


RULES_CM = [*RULES_15S, "--set", "prometheusRule.kinds={ConfigMap}"]
RULE_OBJECT_RENDERS = [
    # name, args, PrometheusRule, ConfigMap
    ("default kinds", RULES_15S, True, False),
    ("no kinds key (--reuse-values over 2.5.2 values)", [*RULES_15S, "--set", "prometheusRule.kinds=null"],
     True, False),
    ("ConfigMap", RULES_CM, False, True),
    ("ConfigMap, no configMap block", [*RULES_CM, "--set", "prometheusRule.configMap=null"], False, True),
    ("both kinds", [*RULES_15S, "--set", "prometheusRule.kinds={PrometheusRule,ConfigMap}"], True, True),
    ("ConfigMap with the rules off", ["--set", "prometheusRule.kinds={ConfigMap}"], False, False),
    ("ConfigMap with additionalRules", [*RULES_CM, "--set-json", 'prometheusRule.additionalRules=[{"alert":"X",'
                                        '"expr":"vector(1)","keep_firing_for":"5m"}]'], False, True),
]


def rules_configmap():
    """prometheusRule.kinds ships the rules as the PrometheusRule (default, and when the key is absent), as
    a rule file in a ConfigMap for vmalert or Prometheus without an operator, or both. The file holds
    exactly the PrometheusRule's groups and passes promtool."""
    bad = []
    for name, args, want_pr, want_cm in RULE_OBJECT_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"rule objects {name}: did not render: {res.stderr.strip()}")
            continue
        prs = objects(res.stdout, "PrometheusRule")
        if len(prs) != int(want_pr):
            bad.append(f"rule objects {name}: {len(prs)} PrometheusRules, want {int(want_pr)}")
        groups, n = rule_file_groups(res.stdout)
        if n != int(want_cm):
            bad.append(f"rule objects {name}: {n} rules ConfigMaps, want {int(want_cm)}")
        if groups is None:
            continue
        if [g["name"] for g in groups] != RULE_GROUPS:
            bad.append(f"rule objects {name}: rule file groups {[g['name'] for g in groups]!r}, want {RULE_GROUPS!r}")
        # The same values with the PrometheusRule rendered: the file must hold its groups exactly.
        ref = helm([*args, "--set", "prometheusRule.kinds={PrometheusRule}"])
        if ref.returncode != 0 or rendered_groups(ref.stdout) != groups:
            bad.append(f"rule objects {name}: the rule file differs from the PrometheusRule's groups")
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
            yaml.safe_dump({"groups": groups}, f)
        chk = subprocess.run(["promtool", "check", "rules", f.name], capture_output=True, text=True)
        os.unlink(f.name)
        if chk.returncode != 0:
            bad.append(f"rule objects {name}: promtool refuses the rule file: {chk.stdout.strip()} {chk.stderr.strip()}")
    res = helm([*RULES_CM, "--set", "prometheusRule.configMap.namespace=vmalert",
                "--set", "prometheusRule.configMap.labels.vmalert-rules=kconmon",
                "--set", "prometheusRule.configMap.annotations.owner=net"])
    cms = objects(res.stdout, "ConfigMap", "rules") if res.returncode == 0 else []
    if len(cms) != 1:
        bad.append(f"rule objects tuned ConfigMap: did not render one: {res.stderr.strip()}")
    else:
        meta = cms[0]["metadata"]
        if (meta["name"] != "t-kconmon-ng-rules" or meta.get("namespace") != "vmalert"
                or meta["labels"].get("vmalert-rules") != "kconmon"
                or (meta.get("annotations") or {}).get("owner") != "net"):
            bad.append(f"rule objects tuned ConfigMap: metadata {meta!r}")
    res = subprocess.run(["helm", "template", LONG_RELEASE, CHART, *RULES_15S, *DASHBOARDS,
                          "--set", "prometheusRule.kinds={PrometheusRule,ConfigMap}"], capture_output=True, text=True)
    names = [d["metadata"]["name"] for d in objects(res.stdout, "ConfigMap")] if res.returncode == 0 else []
    rules = [d["metadata"]["name"] for d in objects(res.stdout, "ConfigMap", "rules")] if res.returncode == 0 else []
    if res.returncode != 0 or len(set(names)) != len(names) or len(rules) != 1 or len(rules[0]) > 63:
        bad.append(f"rule objects long release name: ConfigMap names {names!r} {res.stderr.strip()}")
    # The console's bundle may take the PrometheusRule's name only while no PrometheusRule renders.
    bundle = [*ALERTING, "--set", "console.alerting.bundleName=t-kconmon-ng"]
    if helm([*RULES_15S, *bundle]).returncode == 0:
        bad.append("rule objects: console.alerting.bundleName equal to the chart's PrometheusRule renders")
    res = helm([*RULES_CM, *bundle])
    if res.returncode != 0:
        bad.append(f"rule objects: bundleName refused with no PrometheusRule rendered: {res.stderr.strip()}")
    return bad


WEBHOOK_LINK_RENDERS = [
    # name, args, externalURL in config.yaml (None: absent)
    ("set", [*CONSOLE_3, *WEBHOOK_KEY, *EXTERNAL_URL], CONSOLE_LINK),
    ("empty", [*CONSOLE_3, *WEBHOOK_KEY], None),
    ("no externalURL key (--reuse-values over 2.5.2 values)",
     [*CONSOLE_3, *WEBHOOK_KEY, "--set", "console.webhooks.externalURL=null"], None),
    ("set, no webhook key (no dispatcher to use it)", [*CONSOLE_3, *EXTERNAL_URL], None),
    ("set, console image 2.5.2 (strict decoder)", [*CONSOLE, *WEBHOOK_KEY, *EXTERNAL_URL,
                                                   "--set", "console.image.tag=2.5.2"], None),
    ("set, console image latest", [*CONSOLE, *WEBHOOK_KEY, *EXTERNAL_URL, "--set", "console.image.tag=latest"],
     CONSOLE_LINK),
]
WEBHOOK_LINK_NOTES = [
    ("webhook key, no link base", [*CONSOLE_3, *WEBHOOK_KEY], True),
    ("webhook key, externalURL", [*CONSOLE_3, *WEBHOOK_KEY, *EXTERNAL_URL], False),
    ("webhook key, OIDC gives the base", [*OIDC, "--set", "console.image.tag=3.0.0", *WEBHOOK_KEY], False),
    ("no webhook key (its own entry covers it)", CONSOLE_3, False),
    ("webhook key, console image 2.5.2 (no links before 3.0.0)",
     [*CONSOLE, *WEBHOOK_KEY, "--set", "console.image.tag=2.5.2"], False),
]


def webhook_external_url():
    """console.webhooks.externalURL reaches webhooks.externalURL, where the console builds the links of
    Slack, Telegram and Alertmanager-format messages, only for a 3.0.0 image with a webhook key; NOTES
    says when messages will carry no link."""
    bad = []
    for name, args, want in WEBHOOK_LINK_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"webhook link {name}: did not render: {res.stderr.strip()}")
            continue
        got = ((console_config(res.stdout) or {}).get("webhooks") or {}).get("externalURL")
        if got != want:
            bad.append(f"webhook link {name}: webhooks.externalURL {got!r}, want {want!r}")
    for name, args, want in WEBHOOK_LINK_NOTES:
        res = subprocess.run(["helm", "install", "t", CHART, "--dry-run=client", *args], capture_output=True, text=True)
        if res.returncode != 0:
            bad.append(f"webhook link NOTES {name}: did not render: {res.stderr.strip()}")
            continue
        if (NO_CONSOLE_LINK in res.stdout) != want:
            bad.append(f"webhook link NOTES {name}: entry {'missing' if want else 'present'}")
    return bad


def delivery():
    bad = []
    for name, args, key in DELIVERY_REFUSE:
        res = helm(args)
        if res.returncode == 0:
            bad.append(f"RENDERED: {name}")
        elif key not in res.stderr:
            bad.append(f"refused for another reason than {key}: {name}: {res.stderr.strip()}")
    return bad + grafana_dashboards() + rules_configmap() + webhook_external_url()


CONSOLE_ALERTS = ["KconmonConsoleDown", "KconmonConsoleIngesterDisconnected", "KconmonConsoleStoreErrors",
                  "KconmonConsoleWebhookDeliveryFailing"]


def console_alert_renders():
    """The console's alerts render with the console and only then, KconmonConsoleDown with enabled unset
    only while the chart's ServiceMonitor scrapes the console (a console nobody scrapes reads as down for
    good); minErrors refuses 0, the 2.x-shaped webhook keys window and minFailures are refused; the webhook
    alert reads its cut record only where ClusterNetworkDown or ZonePartition renders, and the record renders
    with it; KconmonConsoleDown reads kconmon:node_down:bool only where
    that record renders, and the console ServiceMonitor sets the node label it joins on; every console
    and controller alert reads the release's namespace."""
    bad = []

    def alerts(args):
        res = helm([*RULES_15S, *args])
        if res.returncode != 0:
            bad.append(f"console alerts, {args}: did not render: {res.stderr.strip()}")
            return {}
        out = {}
        for d in yaml.safe_load_all(res.stdout):
            if d and d.get("kind") == "PrometheusRule":
                for g in d["spec"]["groups"]:
                    for r in g["rules"]:
                        if r.get("alert", "").startswith("KconmonConsole"):
                            out[r["alert"]] = r
        return out

    if alerts([]):
        bad.append("console alerts: rendered with the console off")
    sm = ["--set", "console.enabled=true", "--set", "serviceMonitor.enabled=true"]
    on = alerts(sm)
    if sorted(on) != sorted(CONSOLE_ALERTS):
        bad.append(f"console alerts with the console on: {sorted(on)}, want {sorted(CONSOLE_ALERTS)}")
    unscraped = alerts(["--set", "console.enabled=true"])
    if sorted(unscraped) != sorted(CONSOLE_ALERTS[1:]):
        bad.append(f"console alerts with the console on and no ServiceMonitor: {sorted(unscraped)}, want {sorted(CONSOLE_ALERTS[1:])}")
    if "KconmonConsoleDown" not in alerts(["--set", "console.enabled=true", "--set", "prometheusRule.kconmonConsoleDown.enabled=true"]):
        bad.append("KconmonConsoleDown: enabled=true without the ServiceMonitor did not render it")
    for name, r in on.items():
        if r["expr"].count('namespace=~"default|"') < r["expr"].count("kconmon_ng_console_"):
            bad.append(f"{name}: a console selector without the release namespace")
    for d in yaml.safe_load_all(helm([*RULES_15S, *sm]).stdout):
        for g in (d or {}).get("spec", {}).get("groups", []) if (d or {}).get("kind") == "PrometheusRule" else []:
            for r in g["rules"]:
                if r.get("alert", "").startswith("KconmonController"):
                    sels = re.findall(r"(?:kconmon_ng_controller_\w+|\bup)\{[^}]*\}|kconmon_ng_controller_\w+(?!\{)\b", r["expr"])
                    if not sels or any('namespace=~"default|"' not in x for x in sels):
                        bad.append(f"{r['alert']}: a controller selector without the release namespace: {sels}")
    if "kconmon:node_down:bool" not in on.get("KconmonConsoleDown", {}).get("expr", ""):
        bad.append("KconmonConsoleDown does not read kconmon:node_down:bool in the default render")
    for key in ("kconmonConsoleDown", "kconmonConsoleIngesterDisconnected", "kconmonConsoleStoreErrors",
                "kconmonConsoleWebhookDeliveryFailing"):
        off = alerts([*sm, "--set", f"prometheusRule.{key}.enabled=false"])
        if len(off) != 3 or key[0].upper() + key[1:] in off:
            bad.append(f"console alerts with {key}.enabled=false: {sorted(off)}")
    # Every reader of kconmon:node_down:bool off, so the record does not render.
    lone_args = [*sm, "--set", "prometheusRule.nodesUnreachable.enabled=false",
                 "--set", "prometheusRule.nodeNetworkDown.enabled=false", *AGENTS_OFF]
    lone = alerts(lone_args)
    if "record: kconmon:node_down:bool" in helm([*RULES_15S, *lone_args]).stdout:
        bad.append("console alerts: kconmon:node_down:bool renders with every reader of it off")
    if "kconmon:node_down:bool" in lone.get("KconmonConsoleDown", {}).get("expr", "kconmon:node_down:bool"):
        bad.append("KconmonConsoleDown reads kconmon:node_down:bool in a render without that record")
    for key in ("kconmonConsoleStoreErrors.minErrors", "kconmonConsoleWebhookDeliveryFailing.minFailures",
                "kconmonConsoleWebhookDeliveryFailing.window"):
        res = helm([*RULES_15S, "--set", "console.enabled=true", "--set", f"prometheusRule.{key}=0"])
        if res.returncode == 0 or key.split(".")[1] not in res.stderr:
            bad.append(f"console alerts: prometheusRule.{key}=0 was not refused naming it")
    cut_recs = ("kconmon:console_cut_begin:timestamp", "kconmon:console_cut_end:timestamp",
                "kconmon:console_webhook_cut_failure:timestamp")
    groups_off = ["--set", "prometheusRule.clusterNetworkDown.enabled=false", "--set", "prometheusRule.zonePartition.enabled=false"]
    for args, want in (([], True), (groups_off, False)):
        out = helm([*RULES_15S, "--set", "console.enabled=true", *args]).stdout
        expr = alerts(["--set", "console.enabled=true", *args]).get("KconmonConsoleWebhookDeliveryFailing", {}).get("expr", "")
        for rec in cut_recs:
            if (f"record: {rec}" in out) != want or (rec in expr) != want:
                bad.append(f"KconmonConsoleWebhookDeliveryFailing, {args}: {rec} and the alert's read of it "
                           f"should {'' if want else 'not '}render")
        # begin reads end as the previous evaluation left it: Prometheus shows a rule what the rules
        # before it in the group wrote in the same evaluation.
        recs = [r.get("record") for g in rendered_groups(out) or [] for r in g.get("rules") or []]
        if want and not recs.index(cut_recs[0]) < recs.index(cut_recs[1]) < recs.index(cut_recs[2]):
            bad.append("KconmonConsoleWebhookDeliveryFailing: the cut records must render begin, end, latch in that order")
    for res_, short, floor in (("15s", "5m59s", "6m"), ("1m", "5m30s", "6m")):
        for f, refused in ((short, True), ("0s", True), (floor, False)):
            res = helm([*RULES, "--set", f"prometheusRule.resolution={res_}", "--set", "console.enabled=true",
                        "--set", f"prometheusRule.kconmonConsoleStoreErrors.for={f}"])
            if refused and (res.returncode == 0 or "kconmonConsoleStoreErrors.for" not in res.stderr
                            or f"Set for to {floor} or more" not in res.stderr):
                bad.append(f"console alerts: kconmonConsoleStoreErrors.for={f} at {res_} was not refused with the {floor} floor")
            if not refused and res.returncode != 0:
                bad.append(f"console alerts: kconmonConsoleStoreErrors.for={f} at {res_} was refused: {res.stderr.strip()}")
    # A long resolution stretches the window to the fast window; the default for follows it.
    long_ = alerts(["--set", "console.enabled=true", "--set", "prometheusRule.resolution=4m59s",
                    "--set", "prometheusRule.evaluationInterval=4m59s"])
    se = long_.get("KconmonConsoleStoreErrors", {})
    if se.get("for") != "20m56s" or "[19m56s]" not in se.get("expr", ""):
        bad.append(f"console alerts at resolution 4m59s: KconmonConsoleStoreErrors for {se.get('for')}, want 20m56s over a 19m56s window")
    res = helm([*SCRAPED, "--set", "console.enabled=true", "--show-only", "templates/console/servicemonitor.yaml"])
    sm = yaml.safe_load(res.stdout) if res.returncode == 0 else {}
    ep = ((sm or {}).get("spec", {}).get("endpoints") or [{}])[0]
    target = {k: v for k, v in relabel({"__meta_kubernetes_pod_node_name": "n1", "__address__": "10.0.0.1:9090"},
                                       ep.get("relabelings") or []).items() if not k.startswith("__")}
    # A new label on a counter is a new series at the upgrade from 2.5.2, and MetricsQL's increase()
    # counts a small first value of a new series as an increase: only build_info may carry the node.
    for name, want in (("kconmon_ng_console_build_info", {"node": "n1"}),
                       ("kconmon_ng_console_webhook_deliveries_total", {}),
                       ("kconmon_ng_console_store_queries_total", {})):
        got = relabel({**target, "__name__": name}, ep.get("metricRelabelings") or [])
        got.pop("__name__", None)
        if got != want:
            bad.append(f"console ServiceMonitor: {name} gets labels {got} from the scrape, want {want}")
    return bad


def relabel(labels, rules):
    """Prometheus relabeling of one label set, for the replace and labeldrop actions a chart uses."""
    out = dict(labels)
    for r in rules:
        action = r.get("action", "replace").lower()
        rx = re.compile("^(?:" + r.get("regex", "(.*)") + ")$")
        if action == "labeldrop":
            out = {k: v for k, v in out.items() if not rx.match(k)}
        elif action == "replace":
            m = rx.match(r.get("separator", ";").join(out.get(k, "") for k in r.get("sourceLabels", [])))
            if m:
                v = m.expand(r.get("replacement", "$1").replace("$", "\\"))
                if v:
                    out[r["targetLabel"]] = v
                else:
                    out.pop(r["targetLabel"], None)
        else:
            raise ValueError(f"relabel action {action} is not modelled here")
    return out


# (name, args, alert, its rendered for). A 2.5.2 key left in a -f values file is not a reused release:
# only the absence of a key every 3.0 values file has (prometheusRule.verdicts) is.
PAIR_FOR_RENDERS = [
    ("tcpChecksFailing for 5m beside a leftover 2.5.2 threshold, -f", [*RULES_15S, "--set", "prometheusRule.tcpChecksFailing.threshold=0.05",
     "--set", "prometheusRule.tcpChecksFailing.for=5m"], "TCPChecksFailing", "5m"),
    ("tcpChecksFailing for 4m30s beside a leftover 2.5.2 threshold, -f", [*RULES_15S,
     "--set", "prometheusRule.tcpChecksFailing.threshold=0.05", "--set", "prometheusRule.tcpChecksFailing.for=4m30s"],
     "TCPChecksFailing", "4m30s"),
    ("tcpChecksFailing for 5m in a reused 2.5.2 block", [*RULES_15S, "--set", "prometheusRule.verdicts=null",
     "--set", "prometheusRule.tcpChecksFailing.threshold=0.05", "--set", "prometheusRule.tcpChecksFailing.for=5m"],
     "TCPChecksFailing", "3m"),
    ("udpLossHigh for 5m without holdThreshold, -f", [*RULES_15S, "--set", "prometheusRule.udpLossHigh.holdThreshold=null",
     "--set", "prometheusRule.udpLossHigh.for=5m"], "UDPLossHigh", "5m"),
    ("udpLossHigh for 5m in a reused 2.5.2 block", [*RULES_15S, "--set", "prometheusRule.verdicts=null",
     "--set", "prometheusRule.udpLossHigh.holdThreshold=null", "--set", "prometheusRule.udpLossHigh.for=5m"],
     "UDPLossHigh", "3m"),
]


def pair_for_renders():
    bad = []
    for name, args, alert, want in PAIR_FOR_RENDERS:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"pair for {name}: did not render: {res.stderr.strip()}")
            continue
        got = [r.get("for") for g in rendered_groups(res.stdout) or [] for r in g["rules"] if r.get("alert") == alert]
        if got != [want]:
            bad.append(f"pair for {name}: {alert} for {got!r}, want [{want!r}]")
    return bad


def main():
    bad = []
    for name, args, key in REFUSE:
        res = helm(args)
        if res.returncode == 0:
            bad.append(f"RENDERED (the binary refuses it at startup): {name}")
        elif key not in res.stderr:
            bad.append(f"refused for another reason than {key}: {name}: {res.stderr.strip()}")
    for name, args in ACCEPT:
        res = helm(args)
        if res.returncode != 0:
            bad.append(f"REFUSED (the binary accepts it): {name}: {res.stderr.strip()}")
    for mode, args in MODES:
        res = helm([*PROXIES, *args])
        if res.returncode != 0:
            bad.append(f"console auth.mode={mode} did not render: {res.stderr.strip()}")
            continue
        cfg = console_config(res.stdout) or {}
        got = ((cfg.get("auth") or {}).get("header") or {}).get("trustedProxyCIDRs")
        if got != CIDRS:
            bad.append(f"auth.mode={mode}: auth.header.trustedProxyCIDRs in config.yaml is {got!r}, want {CIDRS!r}")
        got = (cfg.get("clientAddress") or {}).get("trustedProxyCIDRs")
        if got != CLIENT_CIDRS:
            bad.append(f"auth.mode={mode}: clientAddress.trustedProxyCIDRs in config.yaml is {got!r}, "
                       f"want {CLIENT_CIDRS!r}")
    for name, args, want in CLIENT_ADDRESS_RENDERS:
        res = helm([*CONSOLE, *args])
        if res.returncode != 0:
            bad.append(f"clientAddress {name}: did not render: {res.stderr.strip()}")
            continue
        got = (console_config(res.stdout) or {}).get("clientAddress")
        if got != want:
            bad.append(f"clientAddress {name}: clientAddress in config.yaml is {got!r}, want {want!r}")
    for name, args, want in WEBSOCKET:
        res = helm([*CONSOLE, *args])
        if res.returncode != 0:
            bad.append(f"websocket {name}: did not render: {res.stderr.strip()}")
            continue
        cfg = console_config(res.stdout)
        if cfg is None:
            bad.append(f"websocket {name}: no console config.yaml rendered")
            continue
        got = cfg.get("websocket")
        if got != want:
            bad.append(f"websocket {name}: websocket in config.yaml is {got!r}, want {want!r}")
    bad += duplicate_names()
    bad += pair_for_renders()
    bad += alerting_role()
    bad += leader_election_role()
    bad += account_id_digits()
    bad += notes()
    bad += runbook_anchors()
    bad += helm_test_log()
    bad += delivery()
    bad += agent_pod_uid()
    bad += agent_grace_period()
    bad += udp_burst()
    bad += tcp_block()
    bad += trace_config()
    bad += uplink_policy()
    bad += agent_host_ips()
    bad += sparse_topology()
    bad += detail_valve()
    bad += state_configmap()
    bad += departure_bound()
    bad += caller_binding()
    bad += presence_role()
    bad += agent_service_account()
    bad += agent_pod_selector()
    bad += agent_scheduling()
    bad += node_label()
    bad += controller_ha()
    bad += controller_grace_period()
    bad += removed_rules()
    bad += rule_frame()
    bad += rule_labels()
    bad += rule_helpers()
    bad += verdict_renders()
    bad += node_alert_renders()
    bad += group_alert_renders()
    bad += console_alert_renders()
    ci_bad, ci_count = ci_profiles()
    bad += ci_bad
    for b in bad:
        print("  " + b)
    print(f"{len(REFUSE)} refusals, {len(ACCEPT)} accepts, {len(PAIR_FOR_RENDERS)} pair for renders, {len(MODES)} auth modes, "
          f"{len(CLIENT_ADDRESS_RENDERS)} clientAddress renders, {len(WEBSOCKET)} websocket renders, "
          f"{len(ACCOUNT_ID_RENDERS)} accountId renders, {len(NOTES)} NOTES renders, {len(UDP_RENDERS)} udp renders, {len(TCP_RENDERS)} tcp renders, {len(TRACE_RENDERS)} trace config renders, {len(UPLINK_POLICY_RENDERS)} uplink policy renders, "
          f"{len(TOPOLOGY_RENDERS)} topology renders, "
          f"{len(GRACE_RENDERS)} grace period renders, {len(STATE_RENDERS)} state ConfigMap renders, {len(BOUND_RENDERS)} departure bound renders, "
          f"{len(BINDING_RENDERS)} caller binding renders, "
          f"{len(PRESENCE_RENDERS) + 1} presence Role renders, {len(SELECTOR_RENDERS)} agent selector renders, "
          f"{len(SCHEDULING_RENDERS)} agent scheduling renders, "
          f"{len(DETAIL_MODES)} node label renders, {len(HA_RENDERS)} controller HA renders, "
          f"{len(CONTROLLER_GRACE_RENDERS)} controller grace period renders, "
          f"{len(REMOVED_RULES)} removed rule blocks, {len(FRAME_RENDERS)} rule frame renders, "
          f"{len(LABEL_RENDERS) + 1} rule label renders, {len(HELPER_RENDERS)} rule helper renders, "
          f"{len(VERDICT_RENDERS)} verdict renders, {len(NODE_RENDERS)} node alert renders, {len(GROUP_RENDERS)} group alert renders, {ci_count} ci profiles, "
          f"{len(SCRAPE_OBJECTS) * 2 * len(DETAIL_MODES)} valve renders x {len(VALVE_SERIES)} series: "
          + ("PASS" if not bad else "FAIL"))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
