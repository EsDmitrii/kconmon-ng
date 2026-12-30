# Roadmap

Direction, not dates. [RELEASE_NOTES.md](RELEASE_NOTES.md) has what has shipped.

## 3.1

- A Service plane: probe peers through a ClusterIP and kube-proxy, not only pod to pod.
- A CoreDNS plane: resolution from every node as a first-class plane, with the DNS response code
  in the results.
- Kubernetes Events and a NodeCondition on the Node for the node verdicts, so `kubectl describe node`
  shows what kconmon-ng sees.
- Alertmanager silences created from maintenance windows, so a window also quiets alerts that do
  not go through console webhooks.
- A delivery log for console webhooks.
- Console: a path MTU alert template in the rule builder (the chart's rules cover it today), and a
  growing incident handed from a node alert to `NodesUnreachable` without a resolve and a second
  page.
- Security: console sessions in the Redis-compatible store, more entropy in the external-agent
  gateway token, a private-address filter.
- Scale: backoff for peers that stay lost, and FULL_SYNC deltas instead of full peer lists.
- SLOs computed from the probe results.

## 4.0

- One console for several clusters.

## Later

- DCO sign-off on every commit and a move to a dedicated GitHub organisation, once the project is
  accepted into the CNCF Sandbox.

## Not planned

- ICMP and MTR from Windows hosts (see the FAQ for why).
- A certificate-signing flow or SPIFFE identities for external agents.
- apt and yum repositories: GitHub Releases carry the deb and rpm packages.
- Recording rules as the way to scale: they make queries cheaper but do not reduce what Prometheus
  scrapes. `topology.mode: sparse` and `agent.metrics.detail` cut series at the source.
- Aggregating results in the controller: results never pass through it, and routing them there
  would make the leader a throughput bottleneck.
- Zone loss from averaged per-pair ratios: an average of ratios misweights pairs, so the loss rules
  use packet counters.
