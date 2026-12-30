{{/* NodeLost, NodeNetworkDown, NodeNetworkFlapping: the node terms and their records. */}}

{{/* The node alert blocks over their defaults, as JSON. nodeNetworkFlapping holds only the threshold
     NodeNetworkDown reads until the NodeNetworkFlapping alert joins it. */}}
{{- define "kconmon-ng.prometheusRule.nodeLost" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodeLost "defaults" (dict "enabled" true "for" "2m" "severity" "warning" "labels" (dict) "threshold" 0.5 "minPeers" 3)) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.nodeNetworkDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodeNetworkDown "defaults" (dict "enabled" true "for" "5m" "severity" "critical" "labels" (dict) "threshold" 0.5 "holdThreshold" 0.4 "minPeers" 3 "forWhenFlapping" "15m")) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.nodeNetworkFlapping" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodeNetworkFlapping "defaults" (dict "episodes" 3)) -}}
{{- end -}}

{{/* Whether an agent alert renders, and so reads kconmon:node_down:bool. */}}
{{/* "true" while kconmon:node_down:bool renders ($): every reader checks this one condition.
     NodeNetworkDown reads it too, for its condition before an agent restart. */}}
{{- define "kconmon-ng.node.downOn" -}}
{{- if or (and (include "kconmon-ng.node.pairVerdicts" .) (include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson).enabled) (include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson).enabled (include "kconmon-ng.agent.anyOn" .) (include "kconmon-ng.pair.anyOn" .) (include "kconmon-ng.node.degradedOn" .) (include "kconmon-ng.pmtu.pairs" .) (include "kconmon-ng.prometheusRule.dnsChecksFailing" . | fromJson).enabled (include "kconmon-ng.prometheusRule.externalChecksFailing" . | fromJson).enabled }}true{{ end -}}
{{- end -}}

{{/* "true" while kconmon:node_down:bool can hold 0.5 ($): NodeLost is off, or NodeNetworkDown is off with pair
     verdicts. A disabled alert explains nothing, so the alerts below read its condition as no silence (1
     only), while NodesUnreachable, the group arms and the attribution of a peer's pairs read either
     condition (above 0). A render with both node alerts on is as it was. */}}
{{- define "kconmon-ng.node.downHalf" -}}
{{- if and (include "kconmon-ng.node.downOn" .) (or (not (include "kconmon-ng.prometheusRule.nodeLost" . | fromJson).enabled) (and (include "kconmon-ng.node.pairVerdicts" .) (not (include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson).enabled))) }}true{{ end -}}
{{- end -}}

{{/* The comparison that reads kconmon:node_down:bool as either node condition, its alert on or off ($). */}}
{{- define "kconmon-ng.node.downAny" -}}
{{- ternary "> 0" "== 1" (eq (include "kconmon-ng.node.downHalf" .) "true") -}}
{{- end -}}

{{/* kconmon:node_down_restart:bool ($): 1 for a node whose agent restarted inside the NodeLost or
     NodeNetworkDown condition and cannot register again (an egress cut): the controller holds the agent
     lost while Prometheus scrapes it and the node stays Ready. It enters only with an agent process
     younger than W (factWindow, the record read and an evaluation) within W of the condition, so a lost
     agent that did not restart (a block towards the controller) stays KconmonAgentsMissing's; then a
     latch on its own last value until the agent registers again, is no longer scraped or the node turns
     NotReady. 0 for every other node expected to run an agent, so the latch releases. */}}
{{- define "kconmon-ng.node.downRestartRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $wMs := add $t.factWindowMs $t.groupReadMs $t.evaluationIntervalMs -}}
{{- $w := include "kconmon-ng.rules.duration" $wMs -}}
{{- $base := printf "%s == 1 and on (node) %s == 1 and on (node) %s == 1" (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "last" "")) (include "kconmon-ng.node.agentUp" .) (include "kconmon-ng.node.ctrl" (list . "node_ready" "min" $w)) -}}
{{- $start := printf "max_over_time(kconmon:node_down:bool[%s:%s]) %s and on (node) time() - max by (node) (%s) < %d" $w $t.evaluationInterval (include "kconmon-ng.node.downAny" .) (include "kconmon-ng.node.agentUpSelector" . | replace "up{" "process_start_time_seconds{") (div $wMs 1000) -}}
{{- include "kconmon-ng.compact" (printf "group by (node) ((%s) and on (node) (%s or last_over_time(kconmon:node_down_restart:bool[%s]) == 1)) or 0 * group by (node) (last_over_time(%s_node_agent{external=\"false\",state!=\"not_expected\"}[%s]) == 1)" $base $start $t.gapBridge $p $t.gapBridge) -}}
{{- end -}}

{{/* Whether the node verdicts can render: they read the pair records, which need TCP or ICMP and the
     per-pair series (agent.metrics.detail=zone-only drops them). */}}
{{- define "kconmon-ng.node.pairVerdicts" -}}
{{- $c := .Values.config.checkers -}}
{{- if and (ne (toString .Values.agent.metrics.detail) "zone-only") (or $c.tcp.enabled $c.icmp.enabled) }}true{{ end -}}
{{- end -}}

{{/* The agent scrape targets: up of the agent jobs (the chart's ServiceMonitor names the job after the
     agent Service; the documented hand-written jobs keep kconmon in the name), with the node label of
     the scrape relabel. The controller's targets have no node, external agents are external="true". */}}
{{- define "kconmon-ng.node.agentUpSelector" -}}
{{- $name := include "kconmon-ng.agent.fullname" . -}}
{{- $job := ".*kconmon.*" -}}
{{- if not (contains "kconmon" $name) -}}
{{- $job = printf "%s|%s" (regexQuoteMeta $name) $job -}}
{{- end -}}
up{job=~{{ $job | quote }}, node!="", external!="true"}
{{- end -}}

{{/* The agent's own scrape target per node; max: a restarted pod leaves its old target behind a while. */}}
{{- define "kconmon-ng.node.agentUp" -}}
max by (node) ({{ include "kconmon-ng.node.agentUpSelector" . }})
{{- end -}}

{{/* A controller gauge per node: (list $ "<selector>" "<function>" "<window>"). "last" with an empty
     window is the controller's last word: its newest sample within factBridge where there is one, else
     within gapBridge, so the last word holds through a scrape gap or a Prometheus restart up to 5 minutes
     and a fresh sample replaces it at once. "max"/"min" with a window read the extreme over it
     (factWindow for facts subtracted with unless). The leader exports these, a standby nothing, so
     max/min by node folds an old leader's last samples into the new one's for one factBridge. */}}
{{- define "kconmon-ng.node.ctrl" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $fn := index . 2 -}}
{{- $agg := ternary "min" "max" (eq $fn "min") -}}
{{- $sel := printf "%s_%s" $root.Values.config.metricsPrefix (index . 1) -}}
{{- if index . 3 -}}
{{- printf "%s by (node) (%s_over_time(%s[%s]))" $agg $fn $sel (index . 3) -}}
{{- else -}}
{{- printf "(%s by (node) (%s_over_time(%s[%s])) or %s by (node) (%s_over_time(%s[%s])))" $agg $fn $sel $t.factBridge $agg $fn $sel $t.gapBridge -}}
{{- end -}}
{{- end -}}

{{/* Nodes that explain the failures of their pairs, from kconmon:node_explained:bool (whose series are
     the nodes expected to run an in-cluster agent), while they are fewer than half of them: past that,
     an outage that large would mute itself. */}}
{{- define "kconmon-ng.node.explained" -}}
{{- $re := include "kconmon-ng.rec" (list . "kconmon:node_explained:bool") -}}
{{- printf "(%s == 1 and on () avg(%s) < 0.5)" $re $re -}}
{{- end -}}

{{/* The node's network was in a fast episode within gapBridge, per node (1 or 0). */}}
{{- define "kconmon-ng.node.recentEpisode" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
max_over_time(kconmon:node_episode:bool[{{ $t.gapBridge }}:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* The node's fast episode has held for NodeNetworkDown's `for` up to now, per node (1 or 0): the
     strict verdict long enough to have paged. */}}
{{- define "kconmon-ng.node.episodeHeldFor" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- $for := include "kconmon-ng.rules.duration" (max (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64) $t.recWindowMs) -}}
min_over_time(kconmon:node_episode:bool[{{ $for }}:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* The flapping nodes ($), by presence, as NodeNetworkDown reads them: the fall count read forWhenFlapping minus for back.
     Only finished episodes count, even with a long flapping hold. Empty when forWhenFlapping is for. */}}
{{- define "kconmon-ng.node.flapping" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- $hold := sub (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.forWhenFlapping" $b.forWhenFlapping) | int64) (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64) -}}
{{- if gt $hold 0 -}}
{{- printf "%s >= %d" (include "kconmon-ng.slowRec" (list . "kconmon:node_flaps:count7d" (include "kconmon-ng.rules.duration" (max $hold $t.recWindowMs)))) (int64 (include "kconmon-ng.prometheusRule.nodeNetworkFlapping" . | fromJson).episodes) -}}
{{- end -}}
{{- end -}}

{{/* The node's fast episode has held long enough to have paged NodeNetworkDown up to now, per node (1 or
     0): `for`, and forWhenFlapping on a flapping node. A shorter episode on a flapping node never pages,
     so it must not lower the bar either: the lowered bar would carry a cut that shrank to half past
     forWhenFlapping and page the node for a majority cut it never paged. */}}
{{- define "kconmon-ng.node.episodePaged" -}}
{{- $flapping := include "kconmon-ng.node.flapping" . -}}
{{- if $flapping -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- $fwf := include "kconmon-ng.rules.duration" (max (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.forWhenFlapping" $b.forWhenFlapping) | int64) $t.recWindowMs) -}}
(min_over_time(kconmon:node_episode:bool[{{ $fwf }}:{{ $t.evaluationInterval }}]) and {{ $flapping }} or {{ include "kconmon-ng.node.episodeHeldFor" . }} unless {{ $flapping }})
{{- else -}}
{{ include "kconmon-ng.node.episodeHeldFor" . }}
{{- end -}}
{{- end -}}

{{/* The nodes in NodeLost's own condition at one evaluation ($), {node} each, by presence: the agent lost
     on a NotReady node, or the agent not scraped while the controller has said nothing about the node
     for factBridge (NodeLost's branch without controller data). Raw facts, so a subquery reads it
     at every step. A hang's fast episode is NodeLost's: neither NodeNetworkDown's hold bar nor its band
     may arm on it, also while the controller is silent. The branch without controller data needs some
     agent scraped: a scrape gap of every target silences the controller and fails every agent's scrape
     at once, which is no NodeLost of every node (NodeLost's own branch also needs the peer verdict, held
     through the gap). */}}
{{- define "kconmon-ng.node.lostCond" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $p := .Values.config.metricsPrefix -}}
(max by (node) ({{ $p }}_node_agent{state="lost",external="false"}) == 1 and min by (node) ({{ $p }}_node_ready) == 0 or {{ include "kconmon-ng.node.agentUp" . }} == 0 unless max by (node) (last_over_time({{ $p }}_node_agent{external="false"}[{{ $t.factBridge }}])) and on () {{ include "kconmon-ng.node.agentUpSelector" . }} == 1)
{{- end -}}

{{/* NodeLost's own condition at any evaluation of the fast window, gapBridge and the record read ($): a
     node back from a hang holds NodeNetworkDown's verdict on the hang's episode for gapBridge past the
     fast window. */}}
{{- define "kconmon-ng.node.lostWithin" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
max_over_time({{ include "kconmon-ng.node.lostCond" . }}[{{ include "kconmon-ng.rules.duration" (add $t.fastMs $t.gapBridgeMs $t.groupReadMs) }}:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* Inputs for (list $ "in"|"out"|"both" <block>). A single direction groups
     the pairs by node. In "both" mode the strict verdict uses the same
     support in each direction, retaining the peer (p) and direction (d)
     until the caller excludes explained peers and counts each side.
     Pairs whose other end explains the failure are left out; of the rest more than threshold must be
     down, seen by at least min(minPeers, N-1) checkers and never fewer than two, so two nodes have no
     node verdict at all (N: the nodes expected to run an in-cluster agent). With holdThreshold in the
     block, a node whose fast episode held long enough to page (kconmon-ng.node.episodePaged) within gapBridge, out of
     NodeLost's condition within kconmon-ng.node.lostWithin, keeps the verdict while more than
     holdThreshold stay down: a pair coming and going at the threshold does not flap it, a recovery
     drops the share to nothing and releases it, and a stall, a blip or a hang never lowers the bar.
     NodeNetworkDown's hold past gapBridge is its band (kconmon-ng.node.networkDownBand). With "all" in
     the block every pair counts, those with an explained peer too, and a pair with an end away in a
     planned event keeps its last down verdict until that end is back (kconmon:pair_down_away:bool):
     the band only holds what a page armed, and a cut peer's planned reboot, however long, must not take
     its pairs out of the share and release it. */}}
{{- define "kconmon-ng.node.downInputs" -}}
{{- $root := index . 0 -}}
{{- $b := index . 2 -}}
{{- $self := ternary "destination_node" "source_node" (eq (index . 1) "in") -}}
{{- $other := ternary "source_node" "destination_node" (eq (index . 1) "in") -}}
{{- $pd := include "kconmon-ng.recHeld" (list $root "kconmon:pair_down:bool") -}}
{{- $re := printf "last_over_time(kconmon:node_explained:bool[%s])" (include "kconmon-ng.rules.timing" $root | fromJson).gapBridge -}}
{{- $pattern := printf "label_join(\n  %%s\n  unless on (%s)\n  label_join(%s, \"%s\", \"\", \"node\"),\n  \"node\", \"\", \"%s\"\n)" $other (include "kconmon-ng.node.explained" $root) $other $self -}}
{{- if $b.all -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- /* vmalert sees the new pair one evaluation before the membership
       record. Read the controller's new-node verdict for that first step. */ -}}
{{- $new := include "kconmon-ng.pair.newPeers" $root -}}
{{- $pattern = printf "label_join(\n  (%%s or max_over_time(kconmon:pair_down_away:bool[%s]) == 1) unless last_over_time(kconmon:pair_down_away:bool[%s]) == 0 unless on (%s) label_join(%s, %q, \"\", \"node\"),\n  \"node\", \"\", \"%s\"\n)" $t.gapBridge $t.groupRead $other $new $other $self -}}
{{- end -}}
{{- $both := eq (index . 1) "both" -}}
{{- $pairs := "" -}}
{{- if $both -}}
{{- $pairs = include "kconmon-ng.node.bothRoles" $pd -}}
{{- else -}}
{{- $pairs = printf $pattern $pd -}}
{{- end -}}
{{- /* A pair near the down boundary can alternate between zero and one.
       Only the network verdict may count it, with recent pair-down evidence,
       sustained UDP loss and matching TCP and ICMP failures in the same zones.
       A scrape gap may hold an existing verdict but cannot start one. */ -}}
{{- $votes := $pairs -}}
{{- $c := $root.Values.config.checkers -}}
{{- if and $both (hasKey $b "holdThreshold") $c.tcp.enabled $c.icmp.enabled $c.udp.enabled -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $w := include "kconmon-ng.rules.duration" (add $t.gapBridgeMs 300000) -}}
{{- /* The window in ms times 1e6 converts to ns. Take 20% of that
       duration and divide by each probe interval to obtain the minimum.
       At less than five probes one observed failure still suffices. */ -}}
{{- $budget := mulf $t.fastMs 200000 -}}
{{- $tcpMin := divf $budget (include "kconmon-ng.durationNanos" $c.tcp.interval | float64) -}}
{{- $icmpMin := divf $budget (include "kconmon-ng.durationNanos" $c.icmp.interval | float64) -}}
{{- /* Project the cheap pair-presence tests into both directions first.
       A live observation must agree on both endpoints and both zones.
       Only the gap fallback is directional, keyed by the node whose
       previous network-down record may still be held. */ -}}
{{- $now := include "kconmon-ng.node.bothRoles" (printf "last_over_time(kconmon:pair_down:bool[%s])" $t.groupRead) -}}
{{- $support := printf "%s and on (source_node, destination_node, source_zone, destination_zone) increase(%s_tcp_failures_total{reason=~\"timeout|unreachable|refused\"}[%s]) > %g and on (source_node, destination_node, source_zone, destination_zone) increase(%s_icmp_results_total{result=\"fail\"}[%s]) > %g" $now $root.Values.config.metricsPrefix $t.fast (float64 (printf "%.4f" $tcpMin)) $root.Values.config.metricsPrefix $t.fast (float64 (printf "%.4f" $icmpMin)) -}}
{{- if include "kconmon-ng.node.networkDownRecordOn" $root -}}
{{- $last := include "kconmon-ng.node.bothRoles" (printf "last_over_time(kconmon:pair_down:bool[%s])" $t.gapBridge) -}}
{{- $support = printf "(%s or (%s and on (node) last_over_time(kconmon:node_network_down:bool[%s]) == 1 unless on () sum_over_time(%s[%s]) >= 2))" $support $last $t.groupRead (include "kconmon-ng.node.agentUpSelector" $root) $t.fast -}}
{{- end -}}
{{- /* A first zero after a continuous cut marks recovery.
       Check for both zero and one before the two latest evaluations, keeping
       the original left boundary. Very slow groups need two evaluations in
       the range even if that leaves no room for an offset. */ -}}
{{- $history := printf "[%s]" $w -}}
{{- $prior := sub (add $t.gapBridgeMs 300000) $t.recWindowMs -}}
{{- if ge $prior (int64 $t.recWindowMs) -}}
{{- $history = printf "[%s] offset %s" (include "kconmon-ng.rules.duration" $prior) $t.recWindow -}}
{{- end -}}
{{- /* A healthy sample before a long outage must not turn its recovery into
       a new incident. Require the zero in the gap bridge. When the history
       fits inside that bridge, an average strictly between 0 and 1 checks
       both states with one range read. */ -}}
{{- $mixed := printf "ceil(avg_over_time(kconmon:pair_down:bool%s) < 1) > 0" $history -}}
{{- if gt $prior (int64 $t.gapBridgeMs) -}}
{{- $mixed = printf "max_over_time(kconmon:pair_down:bool%s) == 1 and min_over_time(kconmon:pair_down:bool[%s] offset %s) == 0" $history $t.gapBridge $t.recWindow -}}
{{- end -}}
{{- /* A support row supplies labels, not its old verdict. A confirmed
       mixed pair casts a one in place of its current vote. Match on
       the original pair labels, including both zones. */ -}}
{{- $votes = printf "(clamp_min(%s,1) and ignoring (node,p,d) (%s and quantile_over_time(0.5, kconmon:pair_udp_loss:ratio_fast[%s]) > 2/3 and last_over_time(kconmon:pair_udp_loss:ratio_fast[%s]) > 0.5) or %s)" $support $mixed $w $t.gapBridge $pairs -}}
{{- end -}}
{{- $thr := printf "%v" (float64 $b.threshold) -}}
{{- if hasKey $b "holdThreshold" -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $arm := printf "max_over_time(%s[%s:%s])" (include "kconmon-ng.node.episodePaged" $root) $t.gapBridge $t.evaluationInterval -}}
{{- $thr = printf "on (node) (%v - %v * ((%s unless on (node) %s or 0 * %s) == bool 1))" (float64 $b.threshold) (subf (float64 $b.threshold) (float64 $b.holdThreshold)) $arm (include "kconmon-ng.node.lostWithin" $root) (include "kconmon-ng.node.recentEpisode" $root) -}}
{{- end -}}
{{- dict "votes" $votes "pairs" $pairs "threshold" $thr "minimum" (printf "scalar(clamp(count(%s) - 1, 2, %d))" $re (int64 $b.minPeers)) | toJson -}}
{{- end -}}

{{/* Both roles of a directed pair, retaining source, destination and
     zone labels. node is the candidate, p the opposite endpoint. Always
     overwrite d, even for ingress, to clear any external label. */}}
{{- define "kconmon-ng.node.bothRoles" -}}
{{- printf "(label_replace(label_join(label_join(%[1]s, \"node\", \"\", \"destination_node\"), \"p\", \"\", \"source_node\"), \"d\", \"\", \"\", \"\") or label_replace(label_join(label_join(%[1]s, \"node\", \"\", \"source_node\"), \"p\", \"\", \"destination_node\"), \"d\", \"o\", \"\", \"\"))" . -}}
{{- end -}}

{{- define "kconmon-ng.node.down" -}}
{{- $inputs := include "kconmon-ng.node.downInputs" . | fromJson -}}
{{- printf "(\n  avg by (node) (\n%s\n  ) > bool %s\n)\n*\n(\n  count by (node) (\n%s\n  ) >= bool %s\n)" ($inputs.votes | indent 4) $inputs.threshold ($inputs.pairs | indent 4) $inputs.minimum -}}
{{- end -}}

{{/* Only the leader knows cordon order. Without its gauge a standby can still
     confirm planned shutdown, but a cordon alone never explains a live cut. */}}
{{- define "kconmon-ng.node.maintenance" -}}
{{- $root := index . 0 -}}
{{- $w := index . 1 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $fn := ternary "min" "last" (ne $w "") -}}
{{- printf "(%s == 1 or (%s == 0 and %s == 0 unless %s))" (include "kconmon-ng.node.ctrl" (list $root "node_maintenance" (ternary "max" "last" (ne $w "")) $w)) (include "kconmon-ng.node.ctrl" (list $root "node_schedulable" $fn $w)) (include "kconmon-ng.node.ctrl" (list $root "node_ready" $fn $w)) (include "kconmon-ng.node.ctrl" (list $root "node_maintenance" "last" $t.gapBridge)) -}}
{{- end -}}

{{/* The alert's hold completes the raw fact window after the return. */}}
{{- define "kconmon-ng.node.factsWindow" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $f := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" (include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson).for) | int64 -}}
{{- include "kconmon-ng.rules.duration" (max (add $t.groupReadMs $t.evaluationIntervalMs) (sub $t.factWindowMs $f)) -}}
{{- end -}}

{{/* A replacement or silence cannot change an active diagnosis. A zero from
     the strict verdict or a NotReady word releases it even through a gap. */}}
{{- define "kconmon-ng.node.keep" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- if include "kconmon-ng.node.networkDownRecordOn" . -}}
{{- /* Match controller data by node even if vmalert wrote external labels. */ -}}
{{- $prev := printf "max by (node) (last_over_time(kconmon:node_network_down:bool[%s])) == 1" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) -}}
{{- printf "(%s unless %s == 0)" $prev (include "kconmon-ng.node.ctrl" (list . "node_ready" "last" $t.gapBridge)) -}}
{{- else -}}
vector(0) == 1
{{- end -}}
{{- end -}}

{{/* Nodes the controller no longer reports while it still speaks for others: the Node is gone, so its last
     words (read over gapBridge for a silent controller) must not keep it in NodeLost's condition. */}}
{{- define "kconmon-ng.node.removed" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $sel := printf "%s_node_ready" .Values.config.metricsPrefix -}}
(max by (node) (last_over_time({{ $sel }}[{{ $t.gapBridge }}])) unless on (node) max by (node) (last_over_time({{ $sel }}[{{ $t.factBridge }}]))) and on () max(last_over_time({{ $sel }}[{{ $t.factBridge }}]))
{{- end -}}

{{/* NodeLost{node}, 1 per node: the agent lost and the node NotReady; or, where the controller has said
     nothing about the node for factBridge (no leader, not scraped, degraded), its agent not scraped while
     its peers cannot reach it. As in lostCond, at least one agent must still be scraped in that case.
     Never while the agent is scraped (the node answers), in maintenance, departed, or held as a
     NodeNetworkDown under way. */}}
{{- define "kconmon-ng.node.lost" -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeLost" . | fromJson -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $up := include "kconmon-ng.node.agentUp" . -}}
{{- $ctrl := printf "(\n  %s == 1\n  and on (node)\n  %s == 0\n)" (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "last" "")) (include "kconmon-ng.node.ctrl" (list . "node_ready" "last" "")) -}}
{{- $parts := list $ctrl -}}
{{- if include "kconmon-ng.node.pairVerdicts" . -}}
{{- $exclude := include "kconmon-ng.node.keep" . -}}
{{- if .Values.config.checkers.icmp.enabled -}}
{{- $exclude = printf "(%s or %s == 1)" $exclude (include "kconmon-ng.node.ctrl" (list . "node_ready" "last" $t.factBridge)) -}}
{{- end -}}
{{- $parts = append $parts (printf "(\n  (\n%s\n  ) == 1\n  and on (node)\n  %s == 0\n  and on () group(%s == 1)\n  unless on (node)\n  %s\n  unless on (node)\n%s\n)" (include "kconmon-ng.node.down" (list . "in" $b) | indent 4) $up (include "kconmon-ng.node.agentUpSelector" .) (include "kconmon-ng.node.ctrl" (list . "node_agent{external=\"false\"}" "last" $t.factBridge)) ($exclude | indent 2)) -}}
{{- end -}}
{{- $maint := include "kconmon-ng.node.maintenance" (list . $t.factWindow) -}}
{{- printf "(\n%s\n)\nunless on (node)\n(\n  %s == 1\n  or\n  %s\n  or\n  %s == 1\n  or\n  %s\n)" (join "\nor\n" $parts | indent 2) $up $maint (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"departed\",external=\"false\"}" "last" "")) (include "kconmon-ng.node.removed" .) -}}
{{- end -}}

{{/* NodeNetworkDown{node}, per node, the value saying what fails. The agent registered, scraped, or held
     alive through a controller silence (a): 1 peers cannot reach it, 2 it cannot reach its peers, 3 both.
     The agent lost while the node stays Ready and its pod runs (b): its inbound verdict plus 3, so 4:
     peers cannot reach the pod, its pod network is dead (an agent not scraped has no outbound pairs, a
     scraped one is (a)). With agent.hostNetwork the probes run node to node and still pass when the pod
     network dies; there 8 is that death seen from the other side: the agent lost and not scraped, the
     node Ready, enough peers reaching it. (b) and 8 need ICMP: without it a hung agent on a Ready node
     looks the same. Never in maintenance, departed, or with an agent restart the condition did not hold
     before; (a) and (b) on a flapping node only
     once the episode outlasts forWhenFlapping. Renders nothing without pair verdicts. */}}
{{- define "kconmon-ng.node.networkDown" -}}
{{- with include "kconmon-ng.node.networkDownStrict" . -}}
({{ . }}) {{ include "kconmon-ng.node.networkDownCommon" $ }}
{{- end -}}
{{- end -}}

{{- define "kconmon-ng.node.networkDownStrict" -}}
{{- if include "kconmon-ng.node.pairVerdicts" . -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- if gt (float64 $b.holdThreshold) (float64 $b.threshold) -}}
{{- fail (printf "prometheusRule.nodeNetworkDown.holdThreshold (%v) is above prometheusRule.nodeNetworkDown.threshold (%v): it is the share a node in an episode must stay above to keep the verdict, so at most the share that gives it. Set it to %v or less." $b.holdThreshold $b.threshold $b.threshold) -}}
{{- end -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $icmp := .Values.config.checkers.icmp.enabled -}}
{{- $up := include "kconmon-ng.node.agentUp" . -}}
{{- $re := include "kconmon-ng.rec" (list . "kconmon:node_explained:bool") -}}
{{- $lost := include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "last" $t.gapBridge) -}}
{{- $w := include "kconmon-ng.node.factsWindow" . -}}
{{- $keep := include "kconmon-ng.node.keep" . -}}
{{- /* The right side of unless on(node) tests existence. A single
       zero-ready or pending sample suffices, even across a leader change. */ -}}
{{- $unready := printf "min_over_time(%s_node_ready[%s]) == 0 or max_over_time(%s_node_agent_pod{state=~\"pending|none\"}[%s]) == 1" .Values.config.metricsPrefix $w .Values.config.metricsPrefix $w -}}
{{- $alive := printf "%s == 1 or %s == 1" $up (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"registered\",external=\"false\"}" "last" $t.factBridge)) -}}
{{- /* During a global scrape gap, keep the last registration for an existing
       cut while the pairs still confirm it. With NodeNetworkDown off, keep
       has no record to read, but node_down still counts the cut as 0.5. */ -}}
{{- $prior := printf "last_over_time(kconmon:node_down:bool[%s]) > 0" $t.groupRead -}}
{{- $registered := include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"registered\",external=\"false\"}" "last" $t.gapBridge) -}}
{{- $alive = printf "%s or (%s == 1 and on (node) %s unless on () %s == 1)" $alive $registered $prior (include "kconmon-ng.node.agentUpSelector" .) -}}
{{- /* A failed scrape concurrent with registration can precede a
       deduplicated pair verdict. Only bridge to a missing controller,
       never across an explicit reboot or loss report. */ -}}
{{- if and $icmp (gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs)) -}}
{{- $alive = printf "%s or (max_over_time((%s == 0 and %s == 1)[%s:%s]) unless %s)" $alive $up (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"registered\",external=\"false\"}" "last" $t.evaluationInterval)) $t.fast $t.evaluationInterval (include "kconmon-ng.node.ctrl" (list . "node_agent{external=\"false\"}" "last" $t.factBridge)) -}}
{{- end -}}
{{- $lostReady := printf "%s == 1\n  unless on (node)\n  (\n    %s\n  )" $lost ($unready | replace "\n" "\n  ") -}}
{{- /* The controller's last word NotReady outlives the shortened fact window while the controller is silent:
       `lost` is read over gapBridge, so without it a hung node would read as lost on a Ready node. */ -}}
{{- $lostGate := $lostReady -}}
{{- if lt (include "kconmon-ng.rules.ms" (list "factsWindow" $w) | int64) (int64 $t.gapBridgeMs) -}}
{{- $lostGate = printf "%s unless on (node) last_over_time(%s_node_ready[%s]) == 0" $lostReady .Values.config.metricsPrefix $t.gapBridge -}}
{{- end -}}
{{- /* A cut may leave only one direction. At the first evaluation after a group stall,
       a phased subquery still sees no verdicts. Read the current node set directly
       to fill the missing direction with zero. Limit it to groupRead so a stale
       node cannot keep the opposite direction firing for the entire gap. */ -}}
{{- /* The roster supplies presence only. Drop every other label before
       adding the direction so external labels cannot create extra rows. */ -}}
{{- $nodes := printf "max by (node) (max_over_time(kconmon:node_explained:bool[%s]))" $t.groupRead -}}
{{- $in := include "kconmon-ng.node.downInputs" (list . "both" $b) | fromJson -}}
{{- /* Share one episode threshold across both directions to fit the query limit.
       Each available direction contributes 4 plus its bit (1 in, 2 out).
       The roster contributes 8 once per node, enough to accept a single
       direction. Without the roster both rows must exist to score above 8.
       Modulo 4 recovers the bits. Zero never pages. */ -}}
{{- $mask := printf "unless on (p) label_join(%s, \"p\", \"\", \"node\")" (include "kconmon-ng.node.explained" .) -}}
{{- $shares := printf "avg by (node,d) (%s %s)" $in.votes $mask -}}
{{- $counts := printf "(count by (node,d) (%s %s) >= bool %s)" $in.pairs $mask $in.minimum -}}
{{- $weights := "(vector(1) or label_replace(vector(2), \"d\", \"o\", \"\", \"\"))" -}}
{{- $dir := printf "(sum by (node) (4 + ((%s > bool on (node) group_left () %s) * %s * on (d) group_left () %s or label_replace(4 + 0 * %s, \"d\", \"r\", \"\", \"\"))) > 8) %% 4 > 0" $shares (trimPrefix "on (node) " $in.threshold) $counts $weights $nodes -}}
{{- $gate := printf "0 * (\n    %s\n  )" ($alive | replace "\n" "\n  ") -}}
{{- if $icmp -}}
{{- $lostMax := (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "max" $t.factWindow)) -}}
{{- if ge (int64 $t.factWindowMs) (int64 $t.gapBridgeMs) -}}
{{- /* A kept node contributes two, its lost bit at most one. A loss
       without keep cannot reach two. If the kept node has no lost bit
       in factWindow, lostGate cannot hold inside the shorter gapBridge
       either, so the resulting zero is also the final keep fallback. */ -}}
{{- $gate = printf "3 * ((sum by (node) (label_replace(2 * %s, \"k\", \"y\", \"\", \"\") or %s == 1) >= 2) - 2) or %s or 3 * (%s)" $keep $lostMax $gate $lostGate -}}
{{- else -}}
{{- $gate = printf "3 * (%s and %s == 1) or %s or 3 * (%s)" $keep $lostMax $gate $lostGate -}}
{{- end -}}
{{- $gate = printf "%s or 0 * (%s == 1 and %s == 0 unless %s)" $gate (include "kconmon-ng.node.ctrl" (list . "node_ready" "last" $t.factBridge)) $up (include "kconmon-ng.node.ctrl" (list . "node_agent{external=\"false\"}" "last" $t.factBridge)) -}}
{{- end -}}
{{- if or (not $icmp) (lt (int64 $t.factWindowMs) (int64 $t.gapBridgeMs)) -}}
{{- $gate = printf "%s or 0 * (%s)" $gate $keep -}}
{{- end -}}
{{- $neg := include "kconmon-ng.node.networkDownNeg" . -}}
{{- $out := printf "(\n%s\n)\n+\n(\n  %s\n)" ($dir | indent 2) $gate -}}
{{- /* A flapping node pages only once its episode has lasted forWhenFlapping: the expression keeps it out
       until the episode has held for the difference, and `for` adds the rest. Whether the node flaps is
       read hold back, so the episode under way never counts towards it; the episode holds while every
       point of hold had a fast episode within gapBridge, so a dip at the threshold does not restart it.
       And an episode that held for `for` while the node was not flapping, within hold, has paged on its
       own: a flapping verdict landing after that (an earlier episode reaching the count late) leaves it
       be until the episode itself outlasts hold. */ -}}
{{- $hold := sub (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.forWhenFlapping" $b.forWhenFlapping) | int64) (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64) -}}
{{- if lt $hold 0 -}}
{{- fail (printf "prometheusRule.nodeNetworkDown.forWhenFlapping (%v) is shorter than prometheusRule.nodeNetworkDown.for (%v): it is how long an episode on a flapping node must last before it pages, the for included. Set it to %v or more." $b.forWhenFlapping $b.for $b.for) -}}
{{- end -}}
{{- /* The latch must bridge a paged episode from the flapping verdict's landing until the episode has
       lasted the hold (window >= hold - for) and must not carry into a separate episode (window <=
       gapBridge + for); both hold only up to forWhenFlapping = gapBridge + 3 x for. */ -}}
{{- $forMs := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64 -}}
{{- $fwfMax := sub (add $t.gapBridgeMs (mul 3 $forMs)) $t.evaluationIntervalMs -}}
{{- if gt (add $hold $forMs) $fwfMax -}}
{{- fail (printf "prometheusRule.nodeNetworkDown.forWhenFlapping (%v) is above %s, gapBridge (%s) + 3 x for (%v) - evaluationInterval (%s): past that, a NodeNetworkDown that paged before the node's flapping verdict landed would be held back mid-incident, or the hold would carry into the next, separate episode. Set forWhenFlapping to %s or less, or raise for." $b.forWhenFlapping (include "kconmon-ng.rules.duration" $fwfMax) $t.gapBridge $b.for $t.evaluationInterval (include "kconmon-ng.rules.duration" $fwfMax)) -}}
{{- end -}}
{{- if gt $hold 0 -}}
{{- $holdW := include "kconmon-ng.rules.duration" (max $hold $t.recWindowMs) -}}
{{- /* The latch outlives the episode that armed it by gapBridge at most (plus for, the time it took to
       arm): with a hold longer than that, a latch over the whole hold would carry into the next,
       separate episode. */ -}}
{{- $latchW := include "kconmon-ng.rules.duration" (min (max $hold $t.recWindowMs) (add $t.gapBridgeMs (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64))) -}}
{{- $flapping := include "kconmon-ng.node.flapping" . -}}
{{- /* A separate cut after a paged episode can start before its fall
       reaches the delayed count. The band distinguishes that page from
       a short stall whose slow verdict arrives during this cut. */ -}}
{{- if and (gt $hold (add $t.gapBridgeMs $forMs)) (include "kconmon-ng.pair.bandOn" .) -}}
{{- $flapping = printf "(%s or (%s >= %d and on (node) max_over_time(kconmon:node_down_band:bool[%s:%s]) > 0))" $flapping (include "kconmon-ng.slowRec" (list . "kconmon:node_flaps:count7d")) (int64 (include "kconmon-ng.prometheusRule.nodeNetworkFlapping" . | fromJson).episodes) $holdW $t.evaluationInterval -}}
{{- end -}}
{{- $out = printf "(\n%s\n)\nunless on (node)\n(\n  %s\n  unless\n  (\n    min_over_time(%s[%s:%s]) == 1\n    or\n    max_over_time((%s == 1 unless %s)[%s:%s])\n  )\n)" ($out | indent 2) $flapping (include "kconmon-ng.node.recentEpisode" .) $holdW $t.evaluationInterval (include "kconmon-ng.node.episodeHeldFor" .) $flapping $latchW $t.evaluationInterval -}}
{{- end -}}
{{- if and .Values.agent.hostNetwork $icmp -}}
{{- $reached := printf "label_join(\n    %s\n    + %s,\n    \"node\", \"\", \"destination_node\"\n  )" (include "kconmon-ng.recHeld" (list . "kconmon:pair_down:bool")) (include "kconmon-ng.recHeld" (list . "kconmon:pair_tcp_only_down:bool")) -}}
{{- $out = printf "(%s) or (8 * group by (node) (avg by (node) (%s) <= %v and count by (node) (%s) >= scalar(clamp(count(%s) - 1, 2, %d))) and on (node) (%s) unless on (node) %s == 1)" $out $reached (float64 $b.threshold) $reached $re (int64 $b.minPeers) $lostReady (include "kconmon-ng.node.agentUpSelector" .) -}}
{{- end -}}
{{- /* An agent that restarts during an egress cut cannot register again through it, and then nothing
       measures the node's outbound side: kconmon:node_down_restart:bool holds such a node, as egress,
       until the agent registers again. */ -}}
{{- $out = printf "(\n%s\n)\nor\n(\n  2 * (%s == 1)\n)" ($out | indent 2) (include "kconmon-ng.rec" (list . "kconmon:node_down_restart:bool")) -}}
{{- printf "(\n%s\n)\n%s" ($out | indent 2) $neg -}}
{{- end -}}
{{- end -}}

{{/* What NodeNetworkDown stays quiet under ($). The node down record says if the
     condition held before an agent restart. Maintenance is a cordon with the node NotReady (an agent departed is
     its own term): a cordon on a live node is often held for a later window, and its faults still page,
     a dead pod network included. An agent restart (its crashloop fact) holds the node out only while the
     condition did not hold before it, read from the record over the fact's window, the record's read
     and an evaluation: a crash that is the trouble pages as KconmonAgentsMissing, an OOM or liveness
     kill during a cut is no recovery. */}}
{{- define "kconmon-ng.node.networkDownNeg" -}}
{{- $root := . -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $w := include "kconmon-ng.rules.duration" (add $t.factWindowMs $t.groupReadMs $t.evaluationIntervalMs) -}}
{{- printf "unless on (node) (max_over_time(%s_node_agent_pod{state=\"crashloop\"}[%s]) == 1 unless on (node) max_over_time(kconmon:node_down:bool[%s:%s]) %s)" $root.Values.config.metricsPrefix $t.factWindow $w $t.evaluationInterval (include "kconmon-ng.node.downAny" $root) -}}
{{- end -}}

{{/* Planned departures and maintenance apply equally to strict and band pages.
     Read them once after the union. Crashloop history depends on the branch. */}}
{{- define "kconmon-ng.node.networkDownCommon" -}}
{{- $root := . -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $w := include "kconmon-ng.node.factsWindow" $root -}}
{{- $dep := printf "max_over_time(%s_node_agent{state=\"departed\",external=\"false\"}[%s])" $root.Values.config.metricsPrefix $w -}}
{{- $prev := "vector(0) == 1" -}}
{{- if include "kconmon-ng.node.networkDownRecordOn" $root -}}
{{- $prev = printf "last_over_time(kconmon:node_network_down:bool[%s]) == 1" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) -}}
{{- end -}}
{{- $planned := printf "(%s == 1 unless on (node) %s)" $dep $prev -}}
{{- printf "unless on (node) (%s or %s)" (include "kconmon-ng.node.maintenance" (list $root $w)) $planned -}}
{{- end -}}

{{/* NodeNetworkDown held through its band ($), per node: a node in kconmon:node_down_band:bool, which it
     paged (or NodesUnreachable counted, whose collapse keeps it quiet then), keeps the alert while more
     than holdThreshold of its pairs in one direction stay down,
     with no time cap, the value its direction (1 ingress, 2 egress, 3 both); quiet under the
     alert's own maintenance, departure and restart terms, a restart within the band no recovery. A
     share at or under holdThreshold releases it, and the pairs still down page on their own. */}}
{{- define "kconmon-ng.node.networkDownBand" -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- $hb := dict "threshold" $b.holdThreshold "minPeers" $b.minPeers "all" true -}}
{{- $re := include "kconmon-ng.rec" (list . "kconmon:node_explained:bool") -}}
{{- /* Use the same bit encoding and node key as the strict condition.
       An external recording label must not break a one-sided zero fill.
       The band already requires a positive sample in groupRead. That
       sample also proves the longer crashloop exception on the same
       evaluation grid, so only the strict condition needs the extra check. */ -}}
{{- $in := include "kconmon-ng.node.down" (list . "in" $hb) -}}
{{- $out := include "kconmon-ng.node.down" (list . "out" $hb) -}}
{{- printf "(sum by (node) (4 + (%s or label_replace(2 * %s, \"__d\", \"o\", \"\", \"\") or label_replace(4 + 0 * %s, \"__d\", \"r\", \"\", \"\"))) > 8) %% 4 > 0 and on (node) %s > 0" $in $out $re (include "kconmon-ng.rec" (list . "kconmon:node_down_band:bool")) -}}
{{- end -}}

{{/* The rule `for` of a node alert with for <own> (list $ "<own for>"): one evaluation, as the expression
     holds the condition for the rest (kconmon-ng.node.collapsed); <own> itself when shorter. */}}
{{- define "kconmon-ng.node.ruleFor" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- if lt (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64) (int64 $t.evaluationIntervalMs) -}}
{{- index . 1 -}}
{{- else -}}
{{- $t.evaluationInterval -}}
{{- end -}}
{{- end -}}

{{/* NodeLost's for as its hold counts it ($): the configured for plus the cascade wait, a resolution and at
     least one evaluation. A second node that hangs a minute or so after the first reaches
     kconmon:node_down:bool a resolution later than its own start says, and vmalert reads that record
     another evaluation late; without the wait the first node has held its for alone by then and pages
     NodeLost ahead of NodesUnreachable (or of the cluster or zone alert, whose records rise later at 60s),
     two pages for one trouble. The alert and the owner record's own latch read the same value, or the latch
     would lift the group's quiet from a node whose alert has not paged yet. A for under one evaluation is
     the rule's own and gets no wait. */}}
{{- define "kconmon-ng.node.lostFor" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeLost" . | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $f := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeLost.for" $b.for) | int64 -}}
{{- if ge $f $e -}}
{{- include "kconmon-ng.rules.duration" (add $f (max $e (int64 $t.resolutionMs))) -}}
{{- else -}}
{{- $b.for -}}
{{- end -}}
{{- end -}}

{{/* "true" while kconmon:node_network_down:bool renders ($): NodeNetworkDown holds its for on it. */}}
{{- define "kconmon-ng.node.networkDownRecordOn" -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- if and $b.enabled (include "kconmon-ng.node.pairVerdicts" .) (ge (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64) (int64 (include "kconmon-ng.rules.timing" . | fromJson).evaluationIntervalMs)) }}true{{ end -}}
{{- end -}}

{{/* An edge the node's own agent calls a short break: it counted a break that ended and none that reached
     minBreakRounds, within the two buckets an edge compares plus one resolution. Silence from the agent
     (unscraped, restarted, dead) is not evidence that the break was short, so those edges count. Rise and
     fall take the same term so that the pair stays matched. */}}
{{- define "kconmon-ng.node.shortBreak" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $w := max (int64 $t.resolutionMs) $e -}}
{{- $breakW := include "kconmon-ng.rules.duration" (add (mul 2 $w) $t.fastMs $t.groupReadMs) -}}
{{- $break := printf "max by (node) (label_replace(increase(%s_agent_peer_breaks%%s_total[%s]), \"node\", \"$1\", \"source_node\", \"(.*)\")) > 0" .Values.config.metricsPrefix $breakW -}}
{{- $short := printf $break "" -}}
unless on (node) ({{ $short }} unless on (node) {{ printf $break "_long" }})
{{- end -}}

{{/* Keep the phase and its threshold in the same units. */}}
{{- define "kconmon-ng.node.edgePhase" -}}
{{- $w := index . 0 -}}
{{- $e := index . 1 -}}
{{- $threshold := index . 2 -}}
{{- if or (mod $w 1000) (mod $e 1000) -}}
round(vector(time()) * 1000) % {{ $w }} {{ index . 3 }} {{ $threshold }}
{{- else -}}
vector(time()) % {{ div $w 1000 }} {{ index . 3 }} {{ div $threshold 1000 }}
{{- end -}}
{{- end -}}

{{/* For non-integral buckets the gated evaluations are not equally spaced.
     At a selected tick with phase p = time % W < E, the previous k-th
     selected tick is floor((kW + p) / E) evaluation steps back. Read the
     contiguous interval between those ticks, delayed floor(W/E) steps so
     the newest verdict is never needed. For a fall, max(previous,current)
     > current is identical to previous > current for binary words.
     The rise needs the last value just before the current interval. If
     that tick lies past the two-bucket offset limit, recover the older
     of two adjacent binary values by subtraction. If the newer is stale,
     the sum contains the older sample alone. A lone newer sample gives
     no information about the previous state. */}}
{{- define "kconmon-ng.node.edgeRead" -}}
{{- $t := index . 0 -}}
{{- $kind := index . 1 -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $w := max $e (int64 $t.resolutionMs) -}}
{{- $lag := mul $e (div $w $e) -}}
{{- $distance := ternary (mul 2 $w) $w (eq $kind "both") -}}
{{- $rem := mod $distance $e -}}
{{- $parts := list -}}
{{- range $i := until (ternary 1 2 (eq $rem 0)) -}}
  {{- $width := mul $e (add (div $distance $e) $i) -}}
  {{- $off := include "kconmon-ng.rules.duration" $lag -}}
  {{- $step := $t.evaluationInterval -}}
  {{- $x := printf "max_over_time(kconmon:node_episode:bool[%s:%s] offset %s)" (include "kconmon-ng.rules.duration" $width) $step $off -}}
  {{- if eq $kind "down" -}}
    {{- /* Sample the complete gated word at the preceding selected tick.
           Shifting its inputs separately by W can count a recovery twice. */ -}}
    {{- $x = printf "last_over_time((%s)[%s:%s] offset %s)" (index $ 2) $step $step (include "kconmon-ng.rules.duration" $width) -}}
  {{- else if eq $kind "before" -}}
    {{- $at := add $lag $width -}}
    {{- $over := gt $at (mul 2 $w) -}}
    {{- $off = include "kconmon-ng.rules.duration" (ternary (mul 2 $lag) $at $over) -}}
    {{- $x = printf "last_over_time(kconmon:node_episode:bool[%s:%s] offset %s)" $step $step $off -}}
    {{- if $over -}}
      {{- $pair := printf "kconmon:node_episode:bool[%s:%s] offset %s" (include "kconmon-ng.rules.duration" (mul 2 $e)) $step $off -}}
      {{- $x = printf "((sum_over_time(%s) - %s and count_over_time(%s) == 2) or (sum_over_time(%s) unless %s))" $pair $x $pair $pair $x -}}
    {{- end -}}
  {{- end -}}
  {{- if ne $rem 0 -}}
    {{- $phase := include "kconmon-ng.node.edgePhase" (list $w $e (sub $e $rem) (ternary "<" ">=" (eq $i 0))) -}}
    {{- $x = printf "(%s and on () (%s))" $x $phase -}}
  {{- end -}}
  {{- $parts = append $parts $x -}}
{{- end -}}
({{ join " or " $parts }})
{{- end -}}

{{/* Rising edges of a node's fast episode, counted once per bucket of max(resolution, evaluationInterval):
     at the one evaluation of each bucket whose time is within an evaluation of the bucket's end it is 1 if
     the bucket before last had a fast episode and the bucket before that ended without one, and 0 at
     every other evaluation. Comparing whole buckets one bucket back leaves the newest evaluation alone
     (vmalert reads records back late), and on VictoriaMetrics the emitting evaluation is stamped at the
     end of its -dedup.minScrapeInterval bucket, so dedup keeps exactly that sample and drops the zeros.
     Two edges inside one bucket count once: that is a break shorter than the resolution. The seam for
     the exclusions of NodeNetworkFlapping (a changed boot_time, a restarted agent): they join here as
     unless terms; the agent's short-break word is the first. */}}
{{- define "kconmon-ng.node.episodeRise" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $w := max (int64 $t.resolutionMs) $e -}}
{{- $W := include "kconmon-ng.rules.duration" $w -}}
{{- $W2 := include "kconmon-ng.rules.duration" (mul 2 $w) -}}
(
{{- if ne (mod $w $e) 0 }}
  {{ include "kconmon-ng.node.edgeRead" (list $t "current") }}
  > bool
  {{ include "kconmon-ng.node.edgeRead" (list $t "before") }}
{{- else }}
  max_over_time(kconmon:node_episode:bool[{{ $W }}:{{ $t.evaluationInterval }}] offset {{ $W }})
  > bool
  last_over_time(kconmon:node_episode:bool[{{ $W }}:{{ $t.evaluationInterval }}] offset {{ $W2 }})
{{- end }}
)
{{- if gt $w $e }}
* on () group_left ()
({{ include "kconmon-ng.node.edgePhase" (list $w $e $e "< bool") }})
{{- end }}
{{ include "kconmon-ng.node.shortBreak" . }}
{{- end -}}

{{/* The NodeNetworkFlapping and NodeNetworkLossChronic blocks over their defaults, as JSON. */}}
{{- define "kconmon-ng.prometheusRule.nodeNetworkFlappingAlert" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodeNetworkFlapping "defaults" (dict "enabled" true "for" "0s" "severity" "warning" "labels" (dict) "episodes" 3)) -}}
{{- end -}}

{{/* How long after its agent started an episode's end is the agent's: the agent came back from a reboot,
     a crash or a rollout, and the node's pairs with it. Its start up to the pairs' fast verdict clearing,
     two buckets of the edge marker and vmalert's delay fit in gapBridge + fast. */}}
{{- define "kconmon-ng.node.restartWindow" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.fastMs) -}}
{{- end -}}

{{/* Falling edges of a node's fast episode, on the bucket grid of kconmon-ng.node.episodeRise: 1 when the
     bucket before last held a fast episode and the last one none. Counted at the end so that the end can
     be checked: an episode the node's agent came back from (it started within restartWindow, which a
     changed boot_time implies) is a reboot or an agent restart, never a flap (spec 3.4). The controller start stamp
     covers returns where the agent scrape itself is still missing. An episode the level above explains is
     not the node's either (spec 2.1): ClusterNetworkDown's or ZonePartition's strict condition within
     span, or more than half of the nodes in an episode together. Not their hold bars: two dead nodes
     already pass the cluster's, and NodesUnreachable keeps its members' flaps (spec 4.1 #19). The share
     also takes lost peers: a blip that lost peers make a node majority puts (lost + 2) of N nodes in an
     episode, more than half, whatever N. */}}
{{- define "kconmon-ng.node.episodeFall" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $w := max (int64 $t.resolutionMs) $e -}}
{{- $W := include "kconmon-ng.rules.duration" $w -}}
{{- $W2 := include "kconmon-ng.rules.duration" (mul 2 $w) -}}
{{- $span := include "kconmon-ng.rules.duration" (add (mul 2 $w) (int64 $t.fastMs) (int64 $t.groupReadMs)) -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . -}}
{{- /* While NodeNetworkDown's hysteresis is armed (the episode held for its `for` within gapBridge), the
       episode lasts as long as kconmon:node_down:bool holds the node: a node hovering at the threshold
       drops its fast episode and raises it again while that hysteresis keeps one incident, which ends,
       and counts, when both are over. Short episodes never arm it and count one by one. node_down is
       read together with its gate at two instants one bucket apart. Extending both ranges
       instead can join a new node_down to the previous incident's expiring gate and count a
       fall even before the new rise. Each gate covers gapBridge plus its read's window:
       an incident the disarm itself ends (a partial cut outlasting
       gapBridge) drops node_down and the arm together, and the read still holding the last 1 must keep
       its gate. */ -}}
{{- $prev := printf "max_over_time(kconmon:node_episode:bool[%s:%s] offset %s)" $W $t.evaluationInterval $W2 -}}
{{- $last := printf "max_over_time(kconmon:node_episode:bool[%s:%s] offset %s)" $W $t.evaluationInterval $W -}}
{{- $lag := include "kconmon-ng.rules.duration" (mul $e (div $w $e)) -}}
{{- if ne (mod $w $e) 0 -}}
{{- $prev = include "kconmon-ng.node.edgeRead" (list $t "both") -}}
{{- $last = include "kconmon-ng.node.edgeRead" (list $t "current") -}}
{{- end -}}
{{- if eq (include "kconmon-ng.node.downOn" .) "true" -}}
{{- $wl := max (mul 2 $w) $t.groupReadMs -}}
{{- $ndr := "max_over_time(kconmon:node_down:bool[%s:%s]%s)" -}}
{{- if include "kconmon-ng.node.downHalf" . -}}
{{- $ndr = printf "ceil(%s)" $ndr -}}
{{- end -}}
{{- $nd := printf "label_replace(%s and on (node) max_over_time(%s[%%s:%%s]%%s) == 1, \"held\", \"down\", \"\", \"\")" $ndr (include "kconmon-ng.node.episodeHeldFor" .) -}}
{{- $offset := printf " offset %s" $W -}}
{{- $read := include "kconmon-ng.rules.duration" $wl -}}
{{- $gate := include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $wl) -}}
{{- $currentDown := printf $nd $read $t.evaluationInterval "" $gate $t.evaluationInterval "" -}}
{{- $previousDown := printf $nd $read $t.evaluationInterval $offset $gate $t.evaluationInterval $offset -}}
{{- if ne (mod $w $e) 0 -}}
{{- $previousDown = include "kconmon-ng.node.edgeRead" (list $t "down" $currentDown) -}}
{{- end -}}
{{- $prev = printf "max by (node) (label_replace(%s, \"held\", \"episode\", \"\", \"\") or %s)" $prev $previousDown -}}
{{- $last = printf "max by (node) (label_replace(%s, \"held\", \"episode\", \"\", \"\") or %s)" $last $currentDown -}}
{{- end -}}
(
  {{ $prev }}
  > bool
  {{ $last }}
)
{{- if gt $w $e }}
* on () group_left ()
({{ include "kconmon-ng.node.edgePhase" (list $w $e $e "< bool") }})
{{- end }}
{{ include "kconmon-ng.node.shortBreak" . }}
unless on (node)
(time() - max by (node) ({{ include "kconmon-ng.node.agentUpSelector" . | replace "up{" "process_start_time_seconds{" }}) < {{ div (include "kconmon-ng.rules.ms" (list "restartWindow" (include "kconmon-ng.node.restartWindow" .)) | int64) 1000 }})
unless on (node)
(time() - max by (node) (last_over_time({{ .Values.config.metricsPrefix }}_agent_container_started_seconds[{{ $t.gapBridge }}])) < {{ div (include "kconmon-ng.rules.ms" (list "restartWindow" (include "kconmon-ng.node.restartWindow" .)) | int64) 1000 }})
unless on ()
(avg(max_over_time(kconmon:node_episode:bool[{{ $span }}:{{ $t.evaluationInterval }}] offset {{ $lag }})) > 0.5)
{{- if and $pv (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled }}
unless on ()
(max_over_time(kconmon:cluster_down:bool[{{ $span }}:{{ $t.evaluationInterval }}]) == 1)
{{- end }}
{{- if and $pv (include "kconmon-ng.prometheusRule.zonePartition" . | fromJson).enabled }}
unless on ()
(max(max_over_time(kconmon:zone_split:bool[{{ $span }}:{{ $t.evaluationInterval }}])) == 1)
{{- end }}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.verdicts.node.explained" -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $unlessFast := printf "unless on (source_node)\n%s" (include "kconmon-ng.sourceStarved" (list . $t.fast)) -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" .) (or (include "kconmon-ng.prometheusRule.nodeLost" . | fromJson).enabled (include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson).enabled (include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson).enabled (include "kconmon-ng.node.degradedOn" .) (include "kconmon-ng.node.downOn" .)) }}
{{/* The nodes that explain the failures of their own pairs, 1 or 0 for every node expected to run an
     in-cluster agent (any state of the controller's but not_expected, else an agent scrape target, both
     within gapBridge): lost, or cordoned and NotReady, within factWindow, starving, or down both ways (more than
     threshold of its inbound pairs down, and its outbound ones down too or not reported, as when it is
     not scraped). The node alerts leave out a node's pairs with such a peer (spec 3.4), and count these
     series for the checker floor and the half guard; cordoned agentless nodes and external agents are
     not among them. A record and not a term of the alerts: they need it four times over, and inline it
     would take most of VictoriaMetrics' -search.maxQueryLen. */}}
- record: kconmon:node_explained:bool
  expr: |-
    {{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson }}
    {{- $down := printf "(\n%s\n)\n%s" (include "kconmon-ng.pairDown" (list . $t.fast) | indent 2) $unlessFast }}
    {{- $share := list }}
    {{- range $side := list "destination_node" "source_node" }}
    {{- $share = append $share (printf "avg by (node) (\n  label_replace(\n%s,\n    \"node\", \"$1\", \"%s\", \"(.*)\"\n  )\n)" ($down | indent 4) $side) }}
    {{- end }}
    {{- $facts := list (printf "max_over_time(%s_node_agent{state=\"lost\"}[%s]) == 1" $p $t.factWindow) (include "kconmon-ng.node.maintenance" (list . $t.factWindow)) (printf "label_replace(\n  %s,\n  \"node\", \"$1\", \"source_node\", \"(.*)\"\n)" (include "kconmon-ng.sourceStarved" (list . $t.factWindow) | indent 2)) (printf "(\n%s > %v\n  unless\n%s <= %v\n)" (index $share 0 | indent 2) (float64 $b.threshold) (index $share 1 | indent 2) (float64 $b.threshold)) }}
    {{- $expected := printf "(\n  group by (node) (last_over_time(%s_node_agent{external=\"false\",state!=\"not_expected\"}[%s]) == 1)\n  or\n  group by (node) (last_over_time(%s[%s]))\n)" $p $t.gapBridge (include "kconmon-ng.node.agentUpSelector" .) $t.gapBridge }}
    {{- printf "(\n  group by (node) (\n%s\n  )\n  or\n  0 * %s\n)\nand on (node)\n%s" (join "\nor\n" $facts | indent 4) ($expected | replace "\n" "\n  ") $expected | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.slow.node.flaps" -}}
{{- if include "kconmon-ng.node.pairVerdicts" . }}
{{/* Fast episodes of each node over 7d that end without its agent restarting, for NodeNetworkFlapping. */}}
- record: kconmon:node_flaps:count7d
  expr: sum_over_time(kconmon:node_episode_fall:bool[7d])
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.node.episodeRecords" -}}
{{- if include "kconmon-ng.node.pairVerdicts" . }}
{{/* Here and not in kconmon-verdicts, which reads raw series only; every evaluation, so kconmon-slow
     can count the edges over 7d with a plain range. */}}
- record: kconmon:node_episode_rise:bool
  expr: |-
    {{- include "kconmon-ng.node.episodeRise" . | nindent 4 }}

- record: kconmon:node_episode_fall:bool
  expr: |-
    {{- include "kconmon-ng.node.episodeFall" . | nindent 4 }}
{{- end }}
{{- end -}}

{{/* The controller can still observe a lone lost agent during a rule
     stall. The node must have been NotReady over its own timer, with
     a prior group count but no fresh one. The same proof protects the
     page from both the ordinary group gate and lostGap until ownership
     transfers. It never makes a node pass the NodeLost condition. */}}
{{- define "kconmon-ng.node.lostSolo" -}}
{{- $root := . -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $prior := printf "max by (node) (last_over_time(%s_node_agent{state=\"lost\",external=\"false\"}[%s])) == 1" $root.Values.config.metricsPrefix $t.groupRead -}}
{{- $w := include "kconmon-ng.node.lostFor" $root -}}
{{- $solo := printf "(%s and on () count(%s) == 1 and on (node) max_over_time(%s_node_ready[%s]) == 0 and on () last_over_time(kconmon:nodes_unreachable:count[%s]) unless on () last_over_time(kconmon:nodes_unreachable:count[%s]))" $prior $prior $root.Values.config.metricsPrefix $w $t.gapBridge $t.groupRead -}}
{{- printf "max_over_time(%s[%s:%s])" $solo $t.gapBridge $t.evaluationInterval -}}
{{- end -}}

{{/* After a hole in the node records, the raw loss timer may have run
     to completion before the group can read its first count. Keep only
     new node pages quiet if the controller already confirms a quorum.
     Require recent history so cold starts and prolonged recording failures
     cannot mute every lost node. Keep the original clock for a single
     loss and for nodes already paging on their own. */}}
{{- define "kconmon-ng.node.lostGap" -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson -}}
{{- if $nu.enabled -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $w := include "kconmon-ng.rules.duration" (add $t.groupReadMs (mul 2 $t.evaluationIntervalMs)) -}}
{{- /* A missing node_new during the same hole does not establish age.
       Require the controller observation that would make it an old node. */ -}}
{{- $age := include "kconmon-ng.group.newNodeAge" . -}}
unless on (node) (
  (
    last_over_time({{ .Values.config.metricsPrefix }}_node_agent{state="lost",external="false"}[{{ $t.factBridge }}]) == 1
    unless on (node) {{ include "kconmon-ng.levels.owner" . }} == 1
    unless on (node) {{ include "kconmon-ng.node.lostSolo" . }}
  )
  and on () count(
    {{ include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "last" $t.factBridge) }} == 1
    and on (node) {{ include "kconmon-ng.node.ctrl" (list . "node_ready" "last" $t.factBridge) }} == 0
    unless on (node) {{ include "kconmon-ng.node.agentUpSelector" . }} == 1
    and on (node) {{ include "kconmon-ng.node.ctrl" (list . "node_maintenance" "max" $t.factWindow) }} == 0
    and on (node) last_over_time({{ .Values.config.metricsPrefix }}_node_ready[{{ $t.gapBridge }}] offset {{ $age }})
    unless on (node) {{ include "kconmon-ng.levels.owner" . }} >= 2
  ) >= {{ int64 $nu.minNodes }}
  and on () last_over_time(kconmon:node_down:bool[{{ include "kconmon-ng.rules.duration" (add $t.gapBridgeMs (mul 2 $t.evaluationIntervalMs)) }}])
  and on () min_over_time((group(last_over_time(kconmon:node_down:bool[{{ $t.groupRead }}])) or vector(0))[{{ $w }}:{{ $t.evaluationInterval }}]) == 0
)
{{- end -}}
{{- end -}}

{{- define "kconmon-ng.alerts.node.downRecords" -}}
{{- if include "kconmon-ng.node.downOn" . }}
{{/* The NodeLost and NodeNetworkDown conditions per node, without any collapse term, 1 or 0: the
     NodesUnreachable count, its list, the node alerts' count term and the agent alerts read it through
     kconmon-ng.rec.
     Here and not in kconmon-verdicts: the conditions read its pair and node records. */}}
- record: kconmon:node_down:bool
  expr: |-
    {{- include "kconmon-ng.group.nodeDownRecord" . | nindent 4 }}
{{- if include "kconmon-ng.pair.bandOn" . }}
- record: kconmon:pair_down_away:bool
  expr: |-
    {{- include "kconmon-ng.pair.awayRecord" . | nindent 4 }}
- record: kconmon:node_down_band:bool
  expr: |-
    {{- include "kconmon-ng.pair.bandRecord" . | nindent 4 }}
{{- end }}
{{- if include "kconmon-ng.node.pairVerdicts" . }}
- record: kconmon:node_down_restart:bool
  expr: |-
    {{- include "kconmon-ng.node.downRestartRecord" . | nindent 4 }}
{{- end }}
{{- if include "kconmon-ng.node.networkDownRecordOn" . }}
{{/* NodeNetworkDown's strict condition, 1 or 0 per node with inbound pair verdicts: the alert holds its
     for on it (kconmon-ng.node.collapsed), kconmon:node_owner:state tells its nodes from NodeLost's.
     The zeros carry the breaks: a dip of one evaluation restarts the hold as it restarted a rule's
     for. */}}
- record: kconmon:node_network_down:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group by (node) (%s) or 0 * group by (node) (label_replace(%s, \"node\", \"$1\", \"destination_node\", \"(.*)\"))" (include "kconmon-ng.node.networkDown" $) (include "kconmon-ng.rec" (list $ "kconmon:pair_down:bool"))) | nindent 4 }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.node.alerts" -}}
{{- with include "kconmon-ng.prometheusRule.nodeLost" . | fromJson }}
{{- if .enabled }}
- alert: NodeLost
  expr: |-
    {{- include "kconmon-ng.node.collapsed" (list $ (include "kconmon-ng.node.lost" $) (include "kconmon-ng.node.lostFor" $)) | nindent 4 }}
    {{- with include "kconmon-ng.node.lostGap" $ }}
    {{- include "kconmon-ng.compact" . | nindent 4 }}
    {{- end }}
  for: {{ include "kconmon-ng.node.ruleFor" (list $ .for) }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodeLost" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    summary: >-
      Node {{`{{ $labels.node }}`}} is lost: dead or cut off whole
    description: >-
      Its agent stopped reporting and the node is NotReady; with no word from the controller, its agent
      is not scraped and most of its peers cannot reach it. Check the host from its console or the
      provider before the network.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodeLost" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson }}
{{- if and .enabled (include "kconmon-ng.node.pairVerdicts" $) }}
{{- $rec := "" }}
{{- if include "kconmon-ng.node.networkDownRecordOn" $ }}
{{- $rec = "kconmon:node_network_down:bool" }}
{{- end }}
{{- /* The band keeps a node that has paged, so it joins outside the hold of the for. */}}
{{- $band := "" }}
{{- if include "kconmon-ng.pair.bandOn" $ }}
{{- $band = include "kconmon-ng.node.networkDownBand" $ }}
{{- end }}
- alert: NodeNetworkDown
  expr: |-
    {{- $page := include "kconmon-ng.node.collapsed" (list $ (include "kconmon-ng.node.networkDownStrict" $) .for $rec $band) }}
    {{- $expr := include "kconmon-ng.compact" (printf "(%s) %s" $page (include "kconmon-ng.node.networkDownCommon" $)) }}
    {{- if gt (len $expr) 15000 }}
    {{- /* Use seconds for long mixed-unit durations. Only replace whole
           range bounds or offsets, never a duration suffix or selector. */}}
    {{- range regexFindAll "(\\[|:|offset )[0-9]+m[0-9]+s\\b" $expr -1 | uniq }}
    {{- $duration := regexFind "[0-9]+m[0-9]+s" . }}
    {{- $seconds := div (include "kconmon-ng.rules.ms" (list "window" $duration) | int64) 1000 }}
    {{- $expr = regexReplaceAll (printf "(\\[|:|offset )%s\\b" $duration) $expr (printf "${1}%ds" $seconds) }}
    {{- end }}
    {{- $expr = regexReplaceAll " *([+*/<>=-]=?) +" $expr "${1}" }}
    {{- end }}
    {{- $expr | nindent 4 }}
  for: {{ include "kconmon-ng.node.ruleFor" (list $ .for) }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodeNetworkDown" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    summary: >-
      Node {{`{{ $labels.node }}`}} is up and its network is down
    direction: >-
      {{`{{ if eq $value 1.0 }}ingress: its peers cannot reach it{{ else if or (eq $value 2.0) (eq $value 5.0) }}egress: it cannot reach its peers{{ else if or (eq $value 3.0) (eq $value 6.0) }}both: it and its peers cannot reach each other{{ else }}both: its pod network is dead, the agent lost while the node stays Ready{{ end }}`}}
    description: >-
      Most of its pairs fail on the network (TCP timeouts and lost pings) while the node stays up.
      The direction says which way; start with the node's interfaces, routes and CNI agent, then the
      firewall in that direction.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodeNetworkDown" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "node") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.nodeNetworkFlappingAlert" . | fromJson }}
{{- if and .enabled (include "kconmon-ng.node.pairVerdicts" $) }}
{{- /* Not held back by the upper alerts: a flap is a pattern over 7d, and the incidents that make it up
       page on their own. */}}
{{- $_ := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkFlapping.for" .for) }}
- alert: NodeNetworkFlapping
  expr: |-
    {{- printf "%s >= %d" (include "kconmon-ng.slowRec" (list $ "kconmon:node_flaps:count7d")) (int64 .episodes) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodeNetworkFlapping" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    summary: >-
      {{`{{ $labels.node }}`}}: network flapping, {{`{{ $value }}`}} episodes in 7d
    description: >-
      The node's network keeps breaking and recovering. Check its NIC, link, switch port and CNI agent.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodeNetworkFlapping" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "node") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- end -}}
