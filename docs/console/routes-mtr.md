# Routes · MTR

Loss appeared on a pair. Before blaming either endpoint, ask the question this page answers: which routes do packets actually take between these two points, and did the route change when the trouble started? Two views, switched at the top: **Explorer** for the recorded path history, **Runner** for starting new traces.

## Explorer

<figure markdown>
![MTR Explorer: the Destinations list with kc-accept-worker3 expanded (5 paths · 8 traces) to its five source rows, kc-accept-worker4 selected, and the Path history for kc-accept-worker4 → kc-accept-worker3: a loss chart per plane with icmp and udp flat at 0% from 06:21 to 06:33 and a marker for the recorded route, and one route of 2 hops, hash 43f35c5a92db, 2 traces between 9/26/2026 06:21:00 and 9/26/2026 06:31:55, ending with 1 path · 2 traces · nothing older is retained](../img/console-routes-mtr-explorer.png){ loading=lazy }
<figcaption>Explorer: destinations on the left, <code>kc-accept-worker3</code> expanded to its per-source rows, and the chosen pair's path history on the right: the per-plane loss chart with its route marker, then a single route (worker4 → * → 10.244.4.109 → worker3, 2 hops, 2 traces) with a tick box for comparing routes, and the line saying nothing older is retained.</figcaption>
</figure>

Three panes, left to right:

1. **Destinations**: every destination the recorded traces have reached, each card counting distinct paths and total traces ("{paths} · {traces}"). Expanding a destination lists the source nodes that traced it ("from {node}").
2. **Path history**: pick a source under a destination and this pane lists that pair's distinct routes over time, with per-route change summaries ("hop {hop}: {from} → {to}", "hop {hop} added: …", "{count} hops changed") and a *Load older* pager that names the end of retention when it reaches it. Its time axis prints `HH:mm`, and `HH:mm:ss` for a tick between whole minutes.
3. **Trace detail / Path diff**: one route's hops, or, after ticking two routes and pressing **Compare (2/2)**, a side-by-side diff. A third pick replaces the earlier of the two.

The history shows distinct routes, not raw traces: a pair with hundreds of traces may fold down to six paths. Every path change also lands as a timeline row in [Incidents](incidents.md) (kind *path change*), where route flaps can be read against loss.

**What makes two routes "the same path".** A route's identity is a hash over the sequence of hop addresses that answered. Silent hops are skipped, and a trace where *no* hop answered gets a fixed sentinel identity that no real address list can collide with. Latencies never enter the hash. A route is where the packets went; how fast they went varies per trace and is kept on the traces, not the identity.

**How long history is kept.** Path history is a database projection, so it needs the database: without one, a single card in place of both views says so. When the console cannot read its own configuration (`GET /api/v1/config` failed), that card says "Could not read the console configuration, so path history was not requested: {error}" instead. Stored history lives under the same daily pruner as everything else stored: rows older than `database.retentionDays` (default 90; `0` keeps everything) are swept. Reading it needs `mtr:read`, which every built-in role holds, viewer included.

For [Time Machine](time-machine.md) users: the destination and path-history endpoints take no time parameter, so the Explorer stays **live** even while the rest of the console is engaged, and the banner says so rather than implying a cut that never happened.

## Reading a trace

On Linux MTR reads Time Exceeded from the error queue of an ICMP
datagram socket (`IP_RECVERR` or `IPV6_RECVERR`). If the group cannot
open one, it uses UDP from destination port 33434 and listens for Port
Unreachable at the destination. Neither mode needs `NET_RAW`. Each
cycle spreads one probe per TTL over the interval. A probe unanswered
after 2s counts as lost.

In the text report the headers give version, mode, size, cycles,
interval, network, trigger and UTC start. The body follows `mtr -r`,
using wide output for long addresses. Read Loss%, Snt, Last, Avg,
Best, Wrst and StDev together. Silent hops show `???` and 100% loss.
Alternate ECMP addresses follow on separate lines. Check downstream
replies before attributing loss to a silent router.


A trace walks up to `checkers.mtr.maxHops` hops (Helm `config.checkers.mtr.maxHops`, default 30, valid 1–64). The hop table shows per-hop addresses with loss and latency statistics per hop. A hop that never answered (`*`) reads a dash in the Loss column, as in its latency columns, rather than a red 100%: no reply there says nothing about loss on the path.

With enrichment enabled, each hop row gains an expandable disclosure with up to three facts about the address: **Reverse DNS**, **Network** (from the MaxMind ASN database) and **Location** (city and country, from the City database). The facts are cached lookups, so a miss is simply an absent line and a partially-known address is a row with holes (a reverse DNS lookup that failed, rather than finding no PTR record, is retried after 5 minutes instead of `mtr.enrichment.ttl`, or after the TTL when that is shorter, whether or not GeoIP answered; the failure is kept in the console's memory, per replica, not in the cache table, so the `resolvedAt` that `GET /api/v1/mtr/snapshots/{id}?enrich=true` returns is the real lookup time, and after a console restart the first view of such a hop asks DNS again); the empty state distinguishes "enrichment is off" from "on, but no source knows this address". Everything is off by default (`console.mtr.enrichment` in the [Helm values](../reference/helm-values.md)) because reverse DNS is an egress footprint: rDNS and GeoIP gate independently, one lookup is bounded to 500 ms, and the GeoLite2 databases come either from a `geoipupdate` sidecar or a volume you mount.

## Reactive vs manual traces

**Episode traces.** The agent [selects paths during loss](../configuration.md#uplink-checks-and-episode-traces).
An `episode` badge shows the trigger on hover. Expand the trace and
choose **Copy as mtr report** to keep the headers and body intact.
Peers appear by node name, anchors by name or address. A reverse trace
appears under its tracing node with the affected node as destination.
Peer and reverse traces use addresses verified against Kubernetes Node
status. Both ends bound packet size, cycles and interval. Remote cycles
may span at most one hour.

With a database and the controller stream, the console saves each
`trace.completed` as a finished one-pair MTR run initiated by
`episode:<source>`, using the trace start and end. Success means
the destination answered. The report ID, or a stable UUID derived
from it, prevents duplicate runs. On reconnect to a controller
advertising `traces` the console reads its recent reports back over
`database.retentionDays` (24h when zero). Normal run retention applies.
These reports bypass the live feed and events table.

Episode runs require both `runs:read` and `mtr:read`. With only
`runs:read` the list omits them. An explicit `initiatorKind=episode`
filter or a request for one of their IDs returns 403.

**Manual.** The **Runner** tab is the same `POST /api/v1/runs` the [Run checks](run-checks.md) page uses, with the check type fixed to `mtr`; on-demand traces deliberately bypass the episode limits, since an operator asking explicitly is not a storm. Controls: **Duration** (*Instant* for one trace per pair, or an interval run with the cadence spelled out before you press Start), **Trace interval** (*Auto* or a preset), **Destination** kind (*Nodes* / *Target* / *Ad-hoc*), **Sources** and **Destinations** pickers, and a live "~{count} pairs" estimate. Starting a run needs `runs:create`.

An interval MTR is how you prove a flapping path: a route that alternates shows up as two distinct routes trading places in history, which a single instant trace cannot see.

<figure markdown>
![MTR Runner tab: Duration set to Instant with the caption One trace per pair, right now.; Destination kind Nodes; Sources and Destinations both All nodes (6); the estimate ~30 pairs; a Start MTR button](../img/console-routes-mtr-runner.png){ loading=lazy }
<figcaption>Runner: an instant run planned across every node the pickers list, with the duration caption and the "~30 pairs" estimate shown before Start.</figcaption>
</figure>

## Deep links

- The Explorer's empty state links to [Run checks](run-checks.md) for starting a first trace.
- Run permalinks link recorded routes back here ("Open in MTR Explorer").

<!-- verified against: web/src/pages/mtr.tsx, web/src/lib/i18n/dict/mtr.ts, web/src/components/mtr-hop-table.tsx
     (enrichmentFacts: rdns/network/location; geoText) + web/src/lib/i18n/dict/mtr-detail.ts (enrichment.empty),
     internal/console/checks/mtrproject.go (TraceFromResult) + internal/console/store HashPath/HashSilentPath,
     internal/console/enrich/enrich.go (ASN/City readers), internal/agent/episode_trace.go,
     charts/kconmon-ng/values.yaml (config.checkers.mtr.targetCooldown 15m, maxHops 30 (1-64), console.mtr.enrichment.*,
     database.retentionDays 90). APIs: GET /api/v1/mtr/destinations, /api/v1/mtr/snapshots, POST /api/v1/runs. -->
