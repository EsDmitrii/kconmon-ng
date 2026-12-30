{{/* PairNetworkDown, TCPChecksFailing, UDPLossHigh and the pair terms other families read. */}}

{{/* The pair alert blocks over their defaults, as JSON. A 2.5.2 tcpChecksFailing block keeps its
     threshold under --reuse-values: it compared the 5m rate of failed TCP probes, and 3.0 reads the pair
     verdict instead, whose bar is verdicts.tcpOnlyShare, so a tuned one fails the render (spec 8). A
     2.5.2 udpLossHigh block has no holdThreshold; its own threshold sets the default then. Under a reused
     2.5.2 release (kconmon-ng.reused252) the 2.5.2 default for, 5m, reads as the 3.0 default 3m, and a
     longer one fails: spec 2.4 pages a pair 3-5 minutes after the start. A values file passed with -f
     is 3.0-shaped whatever keys it kept, so its for is taken as written. */}}
{{- define "kconmon-ng.reused252" -}}
{{- /* --reuse-values renders over the old release's values alone, so a key every 3.0 values file has
       is missing only there; a leftover 2.5.2 key is not a marker, a -f copy of the old file has it too. */ -}}
{{- if not (hasKey (.Values.prometheusRule | default dict) "verdicts") }}true{{ end -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.pairNetworkDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.pairNetworkDown "defaults" (dict "enabled" true "for" "3m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.tcpChecksFailing" -}}
{{- $b := include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.tcpChecksFailing "defaults" (dict "enabled" true "for" "3m" "severity" "warning" "labels" (dict))) | fromJson -}}
{{- if and (hasKey $b "threshold") (include "kconmon-ng.reused252" .) -}}
{{- $b = include "kconmon-ng.pair.for252" (list $b "tcpChecksFailing") | fromJson -}}
{{- end -}}
{{- if and (hasKey $b "threshold") (not (kindIs "invalid" $b.threshold)) (not (and (regexMatch "^[0-9]+(\\.[0-9]*)?$" (toString $b.threshold)) (eq (float64 $b.threshold) 0.05))) -}}
{{- fail (printf "prometheusRule.tcpChecksFailing.threshold (%v) is removed in 3.0.0: it was the share of failed TCP probes over a 5m rate, and TCPChecksFailing now reads the pair verdict kconmon:pair_tcp_only_down:bool, TCP failing while pings answer, whose bar is prometheusRule.verdicts.tcpOnlyShare (default 0.5, of the pair's TCP probes over the fast window; KconmonAgentUnresponsive reads it too). Set that instead and delete prometheusRule.tcpChecksFailing.threshold; only the 2.5.2 default, 0.05, is accepted and ignored." $b.threshold) -}}
{{- end -}}
{{- toJson (omit $b "threshold") -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.udpLossHigh" -}}
{{- $u := .Values.prometheusRule.udpLossHigh | default dict -}}
{{- $b := include "kconmon-ng.prometheusRule.block" (dict "block" $u "defaults" (dict "enabled" true "threshold" 0.5 "for" "3m" "severity" "warning" "labels" (dict))) | fromJson -}}
{{- if or (not (hasKey $u "holdThreshold")) (kindIs "invalid" $u.holdThreshold) -}}
{{- $_ := set $b "holdThreshold" (mulf (float64 $b.threshold) 0.8) -}}
{{- if include "kconmon-ng.reused252" . -}}
{{- $b = include "kconmon-ng.pair.for252" (list $b "udpLossHigh") | fromJson -}}
{{- end -}}
{{- end -}}
{{- if gt (float64 $b.holdThreshold) (float64 $b.threshold) -}}
{{- fail (printf "prometheusRule.udpLossHigh.holdThreshold (%v) is above prometheusRule.udpLossHigh.threshold (%v): it is the loss a firing pair must stay above to keep the alert, so at most the loss that raises it. Set it to %v or less." $b.holdThreshold $b.threshold $b.threshold) -}}
{{- end -}}
{{- toJson $b -}}
{{- end -}}

{{/* A 2.5.2 pair block's for (list <block> "<key>"), as the block in JSON: 2.5.2 defaulted it to 5m and
     3.0 pages within 5m, so 5m reads as 3m and over 4m fails. */}}
{{- define "kconmon-ng.pair.for252" -}}
{{- $b := index . 0 -}}
{{- $ms := include "kconmon-ng.rules.ms" (list (printf "prometheusRule.%s.for" (index . 1)) $b.for) | int64 -}}
{{- if eq $ms 300000 -}}
{{- $_ := set $b "for" "3m" -}}
{{- else if gt $ms 240000 -}}
{{- fail (printf "prometheusRule.%s.for (%v) comes from a 2.5.2 block kept by helm upgrade --reuse-values: 3.0.0 pages a pair 3-5 minutes after the trouble starts (for 3m by default, on verdicts over the fast window), and a for over 4m pages later. Set for to 4m or less (the 2.5.2 default 5m is read as 3m)." (index . 1) $b.for) -}}
{{- end -}}
{{- toJson $b -}}
{{- end -}}

{{/* Which pair alerts render ($), as JSON: PairNetworkDown reads kconmon:pair_down:bool (TCP or ICMP on),
     TCPChecksFailing and TCPProbesFailingClusterWide kconmon:pair_tcp_only_down:bool (TCP and ICMP on),
     UDPLossHigh the UDP loss ratio; none with agent.metrics.detail=zone-only. */}}
{{- define "kconmon-ng.pair.on" -}}
{{- $c := .Values.config.checkers -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . -}}
{{- $tcpOnly := and $pv $c.tcp.enabled $c.icmp.enabled -}}
{{- toJson (dict "pnd" (and $pv (include "kconmon-ng.prometheusRule.pairNetworkDown" . | fromJson).enabled | toString | eq "true") "tcf" (and $tcpOnly (include "kconmon-ng.prometheusRule.tcpChecksFailing" . | fromJson).enabled | toString | eq "true") "udp" (and (ne (toString .Values.agent.metrics.detail) "zone-only") $c.udp.enabled (include "kconmon-ng.prometheusRule.udpLossHigh" . | fromJson).enabled | toString | eq "true") "wide" (and $tcpOnly (include "kconmon-ng.prometheusRule.tcpProbesFailingClusterWide" . | fromJson).enabled | toString | eq "true")) -}}
{{- end -}}

{{/* Whether a pair alert renders that reads kconmon:node_down:bool. */}}
{{- define "kconmon-ng.pair.anyOn" -}}
{{- $on := include "kconmon-ng.pair.on" . | fromJson -}}
{{- if or $on.pnd $on.tcf $on.udp }}true{{ end -}}
{{- end -}}

{{/* The nodes that explain the failures of their pairs, {node} each: (list $ "<window>" "facts"|"protocol"|"" "<own for>" <destination already checks lost>),
     the last three optional. In the NodeLost or NodeNetworkDown condition of a node alert that is on, or a fast
     episode with NodeNetworkDown on, at any evaluation of the window
     (kconmon-ng.pair.nodeEnds, left out with "facts", limited to the current node verdict for an
     independent "protocol" failure), lost, departed for 2m or cordoned and NotReady
     within factWindow, or new (a scale-up whose datapath lags). A cordon alone is no maintenance: a
     cordoned live node is often held for a later window, and its faults still page. A pod replacement
     departs the node only until the new pod registers, which must not explain a pair that stays down. */}}
{{- define "kconmon-ng.pair.ends" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- $terms := list (printf "max by (node) (max_over_time(min_over_time(%s_node_agent{external=\"false\",state=\"departed\"}[2m])[%s:%s])) == 1" $p $t.factWindow $t.evaluationInterval) (include "kconmon-ng.node.maintenance" (list $root $t.factWindow)) -}}
{{- /* Destination agentDown already covers lost over the same factWindow.
       Keep the two-minute departure test, which also reads older samples. */ -}}
{{- if not (and (gt (len .) 4) (index . 4)) -}}
{{- $terms = prepend $terms (printf "max by (node) (max_over_time(%s_node_agent{external=\"false\",state=\"lost\"}[%s])) == 1" $p $t.factWindow) -}}
{{- end -}}
{{- $facts := false -}}
{{- if gt (len .) 2 -}}{{- $facts = eq (index . 2) "facts" -}}{{- end -}}
{{- $own := "" -}}
{{- if gt (len .) 3 -}}{{- $own = index . 3 -}}{{- end -}}
{{- if not $facts -}}
{{- $nodes := include "kconmon-ng.pair.nodeEnds" (list $root (index . 1) "" $own) -}}
{{- if and (gt (len .) 2) (eq (index . 2) "protocol") (include "kconmon-ng.pair.bandOn" $root) -}}
{{- /* A held cut owns the paths it took down. Its long node window must
       not delay a new protocol fault on another, reachable path. */ -}}
{{- $nodes = printf "(%s unless on (node) %s > 0)" (include "kconmon-ng.pair.nodeEnds" (list $root $t.groupRead "" $own)) (include "kconmon-ng.rec" (list $root "kconmon:node_down_band:bool")) -}}
{{- end -}}
{{- $terms = prepend $terms $nodes -}}
{{- end -}}
{{- if or (include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson).enabled (and (include "kconmon-ng.node.pairVerdicts" $root) (include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson).enabled) -}}
{{- $terms = append $terms (include "kconmon-ng.group.newNodes" $root) -}}
{{- end -}}
({{ join " or " $terms }})
{{- end -}}

{{/* The nodes whose node alert explains their pairs, {node} each: (list $ "<window>" "band"|"" "<own for>"
     [true]), the last two optional (NodesUnreachable's for; true: not the nodes that just entered a group
     event, which PairNetworkDown reads pair by pair). In the NodeLost or NodeNetworkDown condition of a node
     alert that is on at any evaluation of the window (NodesUnreachable's nodes among them, from the start
     of its pending), with "band" also in NodeNetworkDown's band (kconmon:node_down_band:bool): its down
     pairs are its trouble, a TCP-only or UDP verdict on its pairs is not. A node whose alert is off
     explains its pairs only under NodesUnreachable (kconmon-ng.group.nuHalf). With NodeNetworkDown on, a
     node in a fast episode explains its pairs too: on a flapping node it waits forWhenFlapping, and an
     episode it holds back must not page per pair instead. */}}
{{- define "kconmon-ng.pair.nodeEnds" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $nd := printf "%s == 1" (include "kconmon-ng.rec" (list $root "kconmon:node_down:bool")) -}}
{{- if and (index . 2) (include "kconmon-ng.pair.bandOn" $root) -}}
{{- $nd = printf "max by (node) (%s or %s > bool 0)" $nd (include "kconmon-ng.rec" (list $root "kconmon:node_down_band:bool")) -}}
{{- end -}}
{{- $terms := list (printf "max_over_time((%s)[%s:%s]) == 1" $nd (index . 1) $t.evaluationInterval) -}}
{{- $own := (include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson).for -}}
{{- if gt (len .) 3 -}}{{- if index . 3 -}}{{- $own = index . 3 -}}{{- end -}}{{- end -}}
{{- $old := false -}}
{{- if gt (len .) 4 -}}{{- $old = index . 4 -}}{{- end -}}
{{- with include "kconmon-ng.group.nuHalf" (list $root (index . 1) $own $old) -}}
{{- $terms = append $terms . -}}
{{- end -}}
{{- if include "kconmon-ng.pair.bandOn" $root -}}
{{- $terms = append $terms (printf "max_over_time(%s[%s:%s]) == 1" (include "kconmon-ng.rec" (list $root "kconmon:node_episode:bool")) (index . 1) $t.evaluationInterval) -}}
{{- end -}}
({{ join " or " $terms }})
{{- end -}}

{{/* "true" while kconmon:node_down_band:bool renders ($): NodeNetworkDown, whose hold through its band it
     is, renders. */}}
{{- define "kconmon-ng.pair.bandOn" -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" .) (include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson).enabled }}true{{ end -}}
{{- end -}}

{{/* The new-node verdict is recorded only when the group alerts need it.
     With both off, apply the same controller test directly to the band. */}}
{{- define "kconmon-ng.pair.newPeers" -}}
{{- if include "kconmon-ng.verdicts.groupNu.newNodes" . | trim -}}
{{- include "kconmon-ng.group.newNodes" . -}}
{{- else -}}
{{- printf "((%s) == 1)" (include "kconmon-ng.group.newNodeRecord" .) -}}
{{- end -}}
{{- end -}}

{{/* kconmon:pair_down_away:bool ($): 1 for a pair down at its last verdict while one of its ends is away,
     departed (a graceful Deregister) or in maintenance (cordoned and NotReady), by the controller's last
     word. During an active band, also 1 for a removed cut peer while another path still fails in
     that direction, and 0 for a peer joining the incident's node. Both changes leave the original
     vote intact. A departed agent leaves the probe plan both ways, a node in maintenance probes nothing, and
     kconmon-ng.recHeld drops their pairs gapBridge later: a cut peer away longer than that would take
     its down pairs out of NodeNetworkDown's band share and release the band. Enters from the held
     verdict, then latches on its own last value within
     gapBridge where no verdict is left, so a pair whose fresh verdict came back up never latches again;
     the band reads it gapBridge more, until the returned peer's fresh verdict replaces it. */}}
{{- define "kconmon-ng.pair.awayRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $pd := include "kconmon-ng.recHeld" (list . "kconmon:pair_down:bool") -}}
{{- $away := printf "%s == 1 or %s" (include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"departed\",external=\"false\"}" "last" "")) (include "kconmon-ng.node.maintenance" (list . "")) -}}
{{- $down := printf "(%s == 1 or max_over_time(kconmon:pair_down_away:bool[%s]) == 1 unless %s)" $pd $t.gapBridge $pd -}}
{{- $terms := list -}}
{{- $band := printf "last_over_time(kconmon:node_down_band:bool[%s]) > 0" $t.gapBridge -}}
{{- $ready := printf "last_over_time(%s_node_ready[%s])" .Values.config.metricsPrefix $t.factBridge -}}
{{- $new := include "kconmon-ng.pair.newPeers" . -}}
{{- range $end := list "source_node" "destination_node" -}}
{{- $terms = append $terms (printf "%s and on (%s) label_replace(%s, \"%s\", \"$1\", \"node\", \"(.*)\")" $down $end $away $end) -}}
{{- $self := ternary "source_node" "destination_node" (eq $end "destination_node") -}}
{{- $held := printf "label_join(%s, %q, \"\", \"node\")" $band $self -}}
{{- /* Silence of the entire controller cannot establish a removal. */ -}}
{{- $terms = append $terms (printf "(%s and on (%s) %s and on (%s) %s == 1 and on () group(%s) unless on (%s) label_join(%s, %q, \"\", \"node\"))" $down $self $held $self $pd $ready $end $ready $end) -}}
{{- $terms = append $terms (printf "((0 * (%s and on (%s) label_join(%s, %q, \"\", \"node\")) or last_over_time(kconmon:pair_down_away:bool[%s]) == 0) and on (%s) %s)" $pd $end $new $end $t.gapBridge $self $held) -}}
{{- end -}}
{{- include "kconmon-ng.compact" (join " or " $terms) -}}
{{- end -}}

{{/* kconmon:node_down_band:bool ($): above 0 for a node that held the NodeNetworkDown condition for its
     for (paged, or counted by NodesUnreachable), from then on while more than its holdThreshold of the
     node's pairs in one direction stay down (kconmon-ng.node.down with "all"); 0 for every other node of
     kconmon:node_down:bool. 2 while NodesUnreachable's count is at minNodes and the node entered it in
     that count, 1 otherwise: NodesUnreachable keeps counting its own nodes through their bands, and a
     node in its band beside an unrelated event is no node of that event. A count under minNodes takes
     the 2 away for good, so a node left over from an event that shrank stands alone. NodeNetworkDown's
     own hold bar runs out gapBridge after its strict episode; the alert holds through this band
     instead, however long the cut lasts, and its pairs stay
     its trouble. Armed by node_down held for for and the record read (vmalert reads the newest point an
     evaluation or a resolution late, so a condition one evaluation short of for would read as held;
     on a flapping node node_down rises only after the flapping hold), and not where NodeLost's own
     condition held within kconmon-ng.node.lostWithin: node_down carries NodeLost too, also without
     controller data, and a node back from a hang holds NodeNetworkDown's condition on the hang's
     episode for gapBridge, neither of them NodeNetworkDown's page. A lost agent on a Ready node is
     NodeNetworkDown's dead pod network and arms it. A latch on its own last value within gapBridge, so
     a rule evaluation gap does not drop it, released by the zeros it writes and by NodeLost's own
     condition (a node in the band that then hangs is NodeLost's). */}}
{{- define "kconmon-ng.pair.bandRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- $hb := dict "threshold" $b.holdThreshold "minPeers" $b.minPeers "all" true -}}
{{- $nd := include "kconmon-ng.rec" (list . "kconmon:node_down:bool") -}}
{{- $for := include "kconmon-ng.rules.duration" (add (max $t.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64)) $t.groupReadMs) -}}
{{- $band := printf "(%s) == 1 or (%s) == 1" (include "kconmon-ng.node.down" (list . "in" $hb)) (include "kconmon-ng.node.down" (list . "out" $hb)) -}}
{{- $arm := printf "group by (node) (min_over_time(%s[%s:%s]) %s unless on (node) %s)" $nd $for $t.evaluationInterval (include "kconmon-ng.node.downAny" .) (include "kconmon-ng.node.lostWithin" .) -}}
{{- $last := printf "last_over_time(kconmon:node_down_band:bool[%s]) > 0" $t.gapBridge -}}
{{- /* The share gates the arm too: the arm reads node_down a record late (vmalert), and a cut that
       ends takes node_down and the share down together; the arm alone would keep the band, and
       NodesUnreachable's count with it, an evaluation past both. */ -}}
{{- $gate := printf "and on (node) (%s) unless on (node) %s" $band (include "kconmon-ng.node.lostCond" .) -}}
{{- /* A reboot must disarm the latch itself. Otherwise stale pair
       failures restore it as soon as the departure window ends. */ -}}
{{- $gate = printf "%s unless on (node) %s == 0" $gate (include "kconmon-ng.node.ctrl" (list . "node_ready" "last" $t.factBridge)) -}}
{{- $held := printf "((%s or %s) %s)" $arm $last $gate -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson -}}
{{- if $nu.enabled -}}
{{- $held = printf "clamp_max((%s * 2 or %s) %s, scalar(1 + ((count(%s) or vector(0)) >= bool %d)))" $arm $last $gate (include "kconmon-ng.group.nodesCounted" .) (int64 $nu.minNodes) -}}
{{- end -}}
{{- include "kconmon-ng.compact" (printf "max by (node) (%s) or 0 * group by (node) (%s)" $held $nd) -}}
{{- end -}}

{{/* The destination agents that explain a TCP or UDP failure toward them, {node} each ($): the pod not
     running or the agent not registered within factWindow (KconmonAgentsMissing's), as
     KconmonAgentUnresponsive leaves them out. */}}
{{- define "kconmon-ng.pair.agentDown" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $p := .Values.config.metricsPrefix -}}
(max by (node) (max_over_time({{ $p }}_node_agent_pod{state=~"pending|crashloop|none"}[{{ $t.factWindow }}]) or max_over_time({{ $p }}_node_agent{external="false",state=~"lost|absent|departed"}[{{ $t.factWindow }}])) == 1)
{{- end -}}

{{/* KconmonAgentUnresponsive's verdict per node, {node}, at any evaluation of a window: (list $
     "<window>" ["destination"]). Keep destination_node for a direct pair match.
     Empty while that alert does not render. */}}
{{- define "kconmon-ng.pair.unresponsive" -}}
{{- $root := index . 0 -}}
{{- if include "kconmon-ng.agent.unresponsiveOn" $root -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" $root | fromJson -}}
{{- $r := include "kconmon-ng.rec" (list $root "kconmon:pair_tcp_only_down:bool") -}}
{{- $dest := and (gt (len .) 2) (eq (index . 2) "destination") -}}
{{- if not $dest }}max by (node) (label_join({{ end -}}
max_over_time((avg by (destination_node) ({{ $r }}) >= bool {{ float64 $b.threshold }} and sum by (destination_node) ({{ $r }}) >= scalar(clamp(count(count by (destination_node) ({{ $r }})) - 1, 2, {{ int64 $b.minPeers }})))[{{ index . 1 }}:{{ $t.evaluationInterval }}]) == 1
{{- if not $dest }}, "node", "", "destination_node")){{ end -}}
{{- end -}}
{{- end -}}

{{/* A pair expression with the pairs whose ends explain it left out: (list "<expression>" "<source
     side>" "<destination side>"), each a {node} vector or "". */}}
{{- define "kconmon-ng.pair.unlessEnds" -}}
{{- $out := index . 0 -}}
{{- range $side := list (list "source_node" (index . 1)) (list "destination_node" (index . 2)) -}}
{{- if index $side 1 -}}
{{- $out = printf "%s unless on (%s) label_join(%s, \"%s\", \"\", \"node\")" $out (index $side 0) (index $side 1) (index $side 0) -}}
{{- end -}}
{{- end -}}
{{- $out -}}
{{- end -}}

{{/* A pair alert's finished condition on one series per unordered pair (list $ "<expression>" "node"|"zone" [window],
     spec 11 of 14.11), the name that sorts first in byte order as source_*. No rule can compare two label
     values, so the order comes from the agent's (zone_)pair_order gauge; a pair without it (an agent older
     than 3.0) reads 1 and keeps its direction. The unless terms stay inside: they are per direction. max
     must fold before anything empties k, or the two directions collide inside label_replace. */}}
{{- define "kconmon-ng.pair.canon" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- $l := list "source_node" "destination_node" "source_zone" "destination_zone" -}}
{{- $order := printf "%s_pair_order" $p -}}
{{- $any := printf "%s_probe_intended" $p -}}
{{- if eq (index . 2) "zone" -}}
{{- $l = list "source_zone" "destination_zone" -}}
{{- $order = printf "%s_zone_pair_order" $p -}}
{{- $any = printf "%s_zone_pmtu_results_total" $p -}}
{{- end -}}
{{- $by := printf "%s,%s" (index $l 0) (index $l 1) -}}
{{- /* Match the lifetime of the directional verdict, including PMTU with no probes. */ -}}
{{- $window := default $t.gapBridge (first (slice . 3)) -}}
{{- $first := printf "count_values by(%s)(\"k\",last_over_time(%s[%s])or on(%s)last_over_time(%s[%s])^0)^0" $by $order $window $by $any $window -}}
{{- $re := printf "0%s" (repeat (len $l) ",(.*)") -}}
{{- $out := printf "label_join((%s)*on(%s)group_left(k)%s,\"k\",\",\",\"k\",\"%s\")" (index . 1) $by $first (join "\",\"" $l) -}}
{{- range $i, $n := $l -}}
{{- $out = printf "label_replace(%s,\"%s\",\"$%d\",\"k\",\"%s\")" $out $n (ternary (add $i 2) $i (eq (mod $i 2) 0)) $re -}}
{{- end -}}
max by({{ join "," $l }})({{ $out }})
{{- end -}}

{{/* The start of a pair alert's summary (list $ "<verdict record>" "<comparison>" "node"|"zone"), as alert
     template text: the directions whose verdict held within the slow window, "a ↔ b" for both or neither
     (the alert holding on). The window keeps a pair at its threshold, whose verdicts dip one direction at
     a time, from flipping the text. */}}
{{- define "kconmon-ng.pair.direction" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := index . 3 -}}
{{- $q := printf "max_over_time(%s{source_%s=\"%%s\",destination_%s=\"%%s\"}[%s])%s" (index . 1) $k $k $t.slow (index . 2) -}}
{{- printf "{{ $a := $labels.source_%s }}{{ $b := $labels.destination_%s }}{{ $f := 0 }}{{ $r := 0 }}{{ range query (printf `%s` $a $b) }}{{ $f = 1 }}{{ end }}{{ range query (printf `%s` $b $a) }}{{ $r = 1 }}{{ end }}{{ if eq $f $r }}{{ $a }} ↔ {{ $b }}{{ else if eq $f 1 }}{{ $a }} → {{ $b }}{{ else }}{{ $b }} → {{ $a }}{{ end }}" $k $k $q $q -}}
{{- end -}}

{{/* Zone-only renders have no directional record. Query the unfurled condition
     once and match both orientations against the canonical alert labels. */}}
{{- define "kconmon-ng.pair.zoneDirection" -}}
{{- printf "{{ $a := $labels.source_zone }}{{ $b := $labels.destination_zone }}{{ $f := 0 }}{{ $r := 0 }}{{ range query `%s` }}" (include "kconmon-ng.compact" .) -}}
{{- `{{ if and (eq .Labels.source_zone $a) (eq .Labels.destination_zone $b) }}{{ $f = 1 }}{{ end }}` -}}
{{- `{{ if and (eq .Labels.source_zone $b) (eq .Labels.destination_zone $a) }}{{ $r = 1 }}{{ end }}{{ end }}` -}}
{{- `{{ if eq $f $r }}{{ $a }} ↔ {{ $b }}{{ else if eq $f 1 }}{{ $a }} → {{ $b }}{{ else }}{{ $b }} → {{ $a }}{{ end }}` -}}
{{- end -}}

{{/* A pair alert's for, refused below its floor: (list $ "<rule block key>" "<for>" ["cluster"]). A
     verdict needs more than half of the fast window failing, so a break of 60s raises it for
     2 x 60s - fast (60s at a 1m fast window). From a 2m fast window Prometheus's increase() covers about
     fast - resolution of samples and extrapolates, so the break raises it for 2 x 60s - (fast -
     resolution) there (30s at resolution 30s, never from 60s up). The record read adds two
     evaluations, TCPChecksFailing's hold half a fast window, and a for under that plus an evaluation
     would page the break (spec 2.4). The cluster alert reads its own record for its newest sample and
     keeps no evaluation of margin: its 2m default is spec 2.4's group bound. */}}
{{- define "kconmon-ng.pair.forFloor" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $raised := sub 120000 (int64 $t.fastMs) -}}
{{- if ge (int64 $t.fastMs) 120000 -}}
{{- $raised = sub 120000 (sub (int64 $t.fastMs) (int64 $t.resolutionMs)) -}}
{{- end -}}
{{- if gt $raised 0 -}}
{{- $floor := add $raised $t.recWindowMs (ternary 0 $t.evaluationIntervalMs (gt (len .) 3)) (ternary (div $t.fastMs 2) 0 (eq (index . 1) "tcpChecksFailing")) -}}
{{- if lt (include "kconmon-ng.rules.ms" (list (printf "prometheusRule.%s.for" (index . 1)) (index . 2)) | int64) $floor -}}
{{- fail (printf "prometheusRule.%s.for (%v) is under %s: a network break of 60s raises the pair verdict for %s at the %s fast window, and the record read adds %s (2 x evaluationInterval)%s, so the alert would page a break that spec 2.4 says pages nothing. Set for to %s or more." (index . 1) (index . 2) (include "kconmon-ng.rules.duration" $floor) (include "kconmon-ng.rules.duration" $raised) $t.fast $t.recWindow (ternary (printf ", its hold %s (half the fast window)" (include "kconmon-ng.rules.duration" (div $t.fastMs 2))) "" (eq (index . 1) "tcpChecksFailing")) (include "kconmon-ng.rules.duration" $floor)) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Unless terms UDPLossHigh and PairNetworkDown append to stay quiet for the pairs of a node whose loss
     is the node's ($): NodeNetworkDegraded's record read like node_down, over groupRead, or, before its
     15m median has formed, more than half of the node's pairs in one direction (out of at least
     min(minPeers, N-1), never fewer than two) losing over half of UDPLossHigh's threshold in the fast
     window. "" without NodeNetworkDegraded. A cut pair is a network failure,
     so it cannot vote for degradation and hide an independent UDP loss. */}}
{{- define "kconmon-ng.pair.overNodeDegraded" -}}
{{- $protocol := index . 1 -}}
{{- with index . 0 -}}
{{- if include "kconmon-ng.node.degradedOn" . -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson -}}
{{- $r := include "kconmon-ng.rec" (list . "kconmon:pair_udp_loss:ratio_fast") -}}
{{- $lossy := printf "%s > %v" $r (divf (float64 (include "kconmon-ng.prometheusRule.udpLossHigh" . | fromJson).threshold) 2) -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" .) (or $protocol (not (include "kconmon-ng.pair.bandOn" .))) -}}
{{- $lossy = printf "%s unless on (source_node, destination_node) %s == 1" $lossy (include "kconmon-ng.rec" (list . "kconmon:pair_down:bool")) -}}
{{- end -}}
{{- $node := list (printf "max_over_time(kconmon:node_degraded:ratio[%s:%s]) > 0" $t.groupRead $t.evaluationInterval) -}}
{{- range $l := list "source_node" "destination_node" -}}
{{- $all := printf "count by (%s) (%s)" $l $r -}}
{{- /* A non-bool comparison keeps the measured peer count for the majority test. */ -}}
{{- $node = append $node (printf "label_join(count by (%s) (%s) > 0.5 * (%s >= scalar(clamp(count(count by (source_node) (%s)) - 1, 2, %d))), \"node\", \"\", %q)" $l $lossy $all $r (int64 $b.minPeers) $l) -}}
{{- end -}}
{{- range $l := list "source_node" "destination_node" }} unless on ({{ $l }}) label_join(group by (node) ({{ join " or " $node }}), "{{ $l }}", "", "node"){{ end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* An unless term TCPChecksFailing appends (list $ "<explanation window>") to stay quiet for the pairs of a
     node whose outbound TCP fails as a whole, one trouble and not one page per peer: the node in
     kconmon:node_tcp_degraded:ratio (read over groupRead), or, before its 15m have formed, more than half
     of its outbound pairs (out of at least min(minPeers, N-1), never fewer than two) TCP-only down at any
     evaluation of the window. "" without that record. */}}
{{- define "kconmon-ng.pair.overNodeTcp" -}}
{{- $root := index . 0 -}}
{{- if include "kconmon-ng.node.tcpDegradedOn" $root -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" $root | fromJson -}}
{{- $to := include "kconmon-ng.rec" (list $root "kconmon:pair_tcp_only_down:bool") -}}
{{- $all := printf "count by (source_node) (%s)" $to -}}
 unless on (source_node) (label_join(max_over_time(kconmon:node_tcp_degraded:ratio[{{ $t.groupRead }}:{{ $t.evaluationInterval }}]) > 0, "source_node", "", "node") or max_over_time((avg by (source_node) ({{ $to }}) > 0.5 and {{ $all }} >= scalar(clamp(count({{ $all }}) - 1, 2, {{ int64 $b.minPeers }})))[{{ index . 1 }}:{{ $t.evaluationInterval }}]))
{{- end -}}
{{- end -}}

{{/* Join before canonicalisation. The one live direction of a split
     explains paths in both directions, including old directional agents. */}}
{{- define "kconmon-ng.pair.groupSupp" -}}
{{- $root := index . 0 -}}
{{- with include "kconmon-ng.group.clusterSupp" . }} unless on () {{ replace "and on ()" "and" . }}{{ end -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" $root) (include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson).enabled -}}
{{- $z := include "kconmon-ng.group.supp" (list $root "zone" (index . 1) "pair") -}}
{{- /* Both records have exactly the zone key and the same external labels. */ -}}
{{- $both := replace "and on (source_zone, destination_zone)" "and" $z -}}
 unless on (source_zone, destination_zone) {{ $both }}
{{- end -}}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.alerts.pair.alerts" -}}
{{- $pon := include "kconmon-ng.pair.on" . | fromJson }}
{{- $pt := include "kconmon-ng.rules.timing" . | fromJson }}
{{- /* The pair alerts' explanations hold over the slow window or factWindow, whichever is longer: past
       the pair verdict's own hold, so a pair alert does not take over from a node alert that resolves. */}}
{{- $pw := include "kconmon-ng.rules.duration" (max $pt.slowMs $pt.factWindowMs) }}
{{- $latchW := include "kconmon-ng.rules.duration" (add (mul 2 $pt.fastMs) $pt.evaluationIntervalMs) }}
{{- with include "kconmon-ng.prometheusRule.pairNetworkDown" . | fromJson }}
{{- if and .enabled $pon.pnd }}
{{- $pd := include "kconmon-ng.rec" (list $ "kconmon:pair_down:bool") }}
{{- /* The fast verdict goes absent with the raw data a fast window into a scrape gap or a Prometheus
       outage. Require two minutes of positive samples before bridging a missing verdict.
       A short loss followed by silence must not finish pending on its last sample alone. */}}
{{- $samples := ceil (divf 120000 (max $pt.evaluationIntervalMs $pt.resolutionMs)) | int }}
{{- $forW := include "kconmon-ng.rules.duration" (max $pt.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.pairNetworkDown.for" .for) | int64)) }}
{{- $observed := printf "sum_over_time(kconmon:pair_down:bool[%s])" $forW }}
{{- if gt (int64 $pt.resolutionMs) (int64 $pt.evaluationIntervalMs) }}
{{- /* Multiple ticks can repeat the last scrape after the whole fleet
       disappears. Without a live scrape require two full minutes of
       evaluation ticks instead of the smaller number of scrape intervals. */}}
{{- $ticks := ceil (divf 120000 $pt.evaluationIntervalMs) | int }}
{{- $observed = printf "(%s >= scalar(group(last_over_time(%s[%s]) == 1) * %d or vector(%d)))" $observed (include "kconmon-ng.node.agentUpSelector" $) $pt.resolution $samples $ticks }}
{{- end }}
{{- $pdHeld := printf "(%s or (last_over_time(kconmon:pair_down:bool[%s]) and max_over_time(%s[%s:%s]) >= %d))" $pd $pt.gapBridge $observed $pt.gapBridge $pt.evaluationInterval $samples }}
{{- /* Raised by the fast verdict; once that has held for `for`, held by the slow one while it lasts, so
       a pair at the threshold pages once. A node alert that ends while the pair stays down hands it
       over on the fast verdict, after the record read: the pair is the smaller trouble left (a cut that
       drops below NodeNetworkDown's band), and its for runs from there. Only the slow hold waits out the
       explanation's window: a pair that came back with its node keeps the slow verdict for half the
       slow window, its fast one only as long as the node record does. */}}
{{- $fast := include "kconmon-ng.pair.nodeEnds" (list $ $pt.groupRead "band" .for true) }}
{{- $held := include "kconmon-ng.pair.nodeEnds" (list $ $pw "band" .for true) }}
{{- $deg := include "kconmon-ng.pair.overNodeDegraded" (list $ false) }}
{{- $fastArm := printf "%s == 1" $pdHeld }}
{{- /* With NodeNetworkDown off, a node that enters a cut beside a running page loses UDP packets an
       evaluation before its pairs read down: that quiets the pairs it shares with the running page for one
       evaluation, and the page starts over. The slow arm holds a pair that has paged, so the lossy-node
       term reads the fast arm alone. */}}
{{- if not (include "kconmon-ng.pair.bandOn" $) }}
{{- $fastArm = printf "%s%s" $fastArm $deg }}
{{- /* A second cut first looks like a lossy source on the way to an
       already cut destination. Keep the first path's timer after two
       minutes of down samples. The node and group gates still apply. */}}
{{- if and $deg (include "kconmon-ng.node.downHalf" $) (include "kconmon-ng.group.tailOn" $) (include "kconmon-ng.prometheusRule.nodesUnreachable" $ | fromJson).enabled }}
{{- $armMs := max 120000 $pt.recWindowMs }}
{{- $ticks := ceil (divf $armMs $pt.evaluationIntervalMs) | int }}
{{- $cut := printf "sum_over_time(kconmon:pair_down:bool[%s]) >= %d and on (destination_node) label_join(%s == 0.5, \"destination_node\", \"\", \"node\")" (include "kconmon-ng.rules.duration" $armMs) $ticks (include "kconmon-ng.rec" (list $ "kconmon:node_down:bool")) }}
{{- $cut = printf "%s unless on (source_node) label_join(max_over_time(kconmon:node_degraded:ratio[%s:%s]) > 0, \"source_node\", \"\", \"node\")" $cut $pt.groupRead $pt.evaluationInterval }}
{{- $fastArm = printf "(%s or %s)" $fastArm $cut }}
{{- end }}
{{- $deg = "" }}
{{- end }}
{{- $fastArm = include "kconmon-ng.pair.unlessEnds" (list $fastArm $fast $fast) }}
{{- /* The slow verdict keeps a page only after an eligible fast run. Time while
       either end was new cannot finish the timer after the fast verdict clears. */}}
{{- $run := printf "min_over_time(%s[%s:%s]) == 1" $pd $forW $pt.evaluationInterval }}
{{- if ne (include "kconmon-ng.verdicts.groupNu.newNodes" $ | trim) "" }}
{{- $ageW := include "kconmon-ng.rules.duration" (add $pt.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.pairNetworkDown.for" .for) | int64)) }}
{{- $young := printf "max_over_time(kconmon:node_new:bool[%s:%s]) == 1" $ageW $pt.evaluationInterval }}
{{- $run = include "kconmon-ng.pair.unlessEnds" (list $run $young $young) }}
{{- end }}
{{- $slowArm := printf "(%s == 1 and max_over_time((%s)[%s:%s]))" (include "kconmon-ng.rec" (list $ "kconmon:pair_down_slow:bool")) $run $latchW $pt.evaluationInterval }}
{{- $cond := printf "(%s or %s)" $fastArm (include "kconmon-ng.pair.unlessEnds" (list $slowArm $held $held)) }}
{{- $facts := include "kconmon-ng.pair.ends" (list $ $pw "facts") }}
{{- /* On a coarse scrape the aligned node read can lag the first
       write after a gap. A down endpoint already explains both arms
       of the pair alert when the read holds no healthy tick. The
       disabled alert value 0.5 still needs the ordinary group arbitration. */}}
{{- if gt (int64 $pt.resolutionMs) (int64 $pt.evaluationIntervalMs) }}
{{- $facts = printf "(%s or min_over_time(kconmon:node_down:bool[%s]) == 1)" $facts $pt.groupRead }}
{{- end }}
{{- $cond = include "kconmon-ng.pair.unlessEnds" (list $cond $facts $facts) }}
{{- /* A node that enters a group event beside a running page explains its own pairs from the event's start,
       but not the pairs it shares with an older node of that page (kconmon-ng.group.youngPairs). */}}
{{- with include "kconmon-ng.group.youngPairs" (list $ .for $pd) }}
{{- $cond = printf "%s unless on (source_node, destination_node) (%s)" $cond . }}
{{- end }}
{{- $cond = printf "%s %s" $cond (include "kconmon-ng.pair.groupSupp" (list $ .for)) }}
{{- $cond = printf "%s%s" $cond $deg }}
{{- include "kconmon-ng.pair.forFloor" (list $ "pairNetworkDown" .for) }}
- alert: PairNetworkDown
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.pair.canon" (list $ $cond "node")) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "pairNetworkDown" "rule" . "scope" "pair") | nindent 4 }}
  annotations:
    summary: >-
      {{ include "kconmon-ng.pair.direction" (list $ "kconmon:pair_down:bool" "==1" "node") }}{{`: network down, TCP and pings fail`}}
    description: >-
      TCP times out and pings are lost on this pair alone. Check routes, firewalls and policies between
      the nodes.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "PairNetworkDown" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "pair") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.tcpChecksFailing" . | fromJson }}
{{- if and .enabled $pon.tcf }}
{{- /* A destination whose agent is down, or KconmonAgentUnresponsive's, explains TCP failing towards it. */}}
{{- $ends := include "kconmon-ng.pair.ends" (list $ $pw "protocol" .for) }}
{{- $dst := printf "(%s or %s)" (include "kconmon-ng.pair.ends" (list $ $pw "protocol" .for true)) (include "kconmon-ng.pair.agentDown" $) }}
{{- /* A starved destination cannot accept or answer a probe in time: its inbound failures come one peer
       at a time, under Unresponsive's quorum, and are the agent's own, as a starved source's are left out of
       the verdicts. KconmonAgentStarved's per-node record says it from the first starved reading. */}}
{{- if (include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" $ | fromJson).enabled }}
{{- $dst = printf "(%s or max_over_time((%s == 1)[%s:%s]))" $dst (printf "last_over_time(kconmon:agent_starving:bool[%s:%s])" $pt.groupRead $pt.evaluationInterval) $pw $pt.evaluationInterval }}
{{- end }}
{{- $to := include "kconmon-ng.rec" (list $ "kconmon:pair_tcp_only_down:bool") }}
{{- $forW := include "kconmon-ng.rules.duration" (max $pt.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.tcpChecksFailing.for" .for) | int64)) }}
{{- /* Raised by the verdict. Once the verdict has been up a fifth of the last 10m (two minutes, more than
       a 60s break raises it), held while TCP still fails on more than half of tcpOnlyShare of the
       pair's probes over the slow window with pings answering, so a share hovering at the bar pages
       once: there the verdict's own fast window dips below the bar for minutes at a time. */}}
{{- $v := include "kconmon-ng.prometheusRule.verdicts" $ | fromJson }}
{{- $p := $.Values.config.metricsPrefix }}
{{- /* The hold reads max(2m, fast), not the slow window: at 60s the slow window (8m) kept the page 5-6
       minutes past a fix (row 69); at 15s it is 2m as before. */}}
{{- $hw := include "kconmon-ng.rules.duration" (max 120000 $pt.fastMs) }}
{{- /* Use the same observed TCP increments as the entry verdict. MetricsQL
       rate can otherwise keep a pre-window failure for one extra evaluation
       and turn intermittent loss into a firing pair. */}}
{{- $failed := include "kconmon-ng.pairObserved" (list (printf "%s_tcp_results_total{result=\"fail\"}" $p) $hw) }}
{{- $total := include "kconmon-ng.pairObserved" (list (printf "%s_tcp_results_total" $p) $hw) }}
{{- $hold := printf "(%s > %.4g and %s < %v unless on (source_node) %s)" (printf "%s / (%s > 0)" $failed $total) (divf (float64 $v.tcpOnlyShare) 2) (include "kconmon-ng.pairShare" (list (printf "%s_icmp_results_total{result=\"fail\"}" $p) (printf "%s_icmp_results_total" $p) $hw)) (float64 $v.icmpAliveShare) (include "kconmon-ng.sourceStarved" (list $ $hw)) }}
{{- $cond := printf "(%s == 1 or (%s and avg_over_time(kconmon:pair_tcp_only_down:bool[10m:%s]) >= 0.2))" $to $hold $pt.evaluationInterval }}
{{- if and (gt (int64 $pt.resolutionMs) (int64 $pt.evaluationIntervalMs)) (lt (float64 $v.tcpOnlyShare) 1.0) (gt (float64 $v.icmpAliveShare) 0.0) }}
{{- /* A delayed record read at coarse resolution can cost the entire
       detection margin. Start the same timer directly for an unambiguous
       filter: every TCP probe failed and every ping answered. */}}
{{- $w := include "kconmon-ng.rules.duration" (mul 3 $pt.resolutionMs) }}
{{- $tcp := include "kconmon-ng.pairShare" (list (printf "%s_tcp_results_total{result=\"fail\"}" $p) (printf "%s_tcp_results_total" $p) $w) }}
{{- $icmp := include "kconmon-ng.pairShare" (list (printf "%s_icmp_results_total{result=\"fail\"}" $p) (printf "%s_icmp_results_total" $p) $w) }}
{{- $cond = printf "(%s or (%s == 1 and %s == 0 unless on (source_node) %s))" $cond $tcp $icmp (include "kconmon-ng.sourceStarved" (list $ $pt.fast)) }}
{{- end }}
{{- /* Either end whose uplink loses packets explains TCP failing on the pair (30.11: 09->10 and 10->08
       at clean UDP and ICMP). */}}
{{- $src := $ends }}
{{- with include "kconmon-ng.uplinkDegraded.explains" $ }}
{{- $src = printf "(%s or %s)" $ends . }}
{{- $dst = printf "(%s or %s)" $dst . }}
{{- end }}
{{- /* Keep the native destination label on the two TCP-specific
       exclusions. Both are existence tests, independent of the value. */}}
{{- $dest := printf "label_join(%s, \"destination_node\", \"\", \"node\")" $dst }}
{{- with include "kconmon-ng.pair.unresponsive" (list $ $pw "destination") }}
{{- $dest = printf "%s or %s" $dest . }}
{{- end }}
{{- with include "kconmon-ng.tcpWide.tail" (list $ $pw) }}
{{- $dest = printf "%s or %s" $dest . }}
{{- end }}
{{- $cond = printf "%s unless on (destination_node) (%s)" (include "kconmon-ng.pair.unlessEnds" (list $cond $src "")) $dest }}
{{- $cond = printf "%s%s" $cond (include "kconmon-ng.pair.overNodeTcp" (list $ $pw)) }}
{{- $cond = printf "%s %s" $cond (include "kconmon-ng.pair.groupSupp" (list $ .for)) }}
{{- with include "kconmon-ng.tcpWide.supp" (list $ .for) }}
{{- $cond = printf "%s unless on () (%s)" $cond . }}
{{- end }}
{{- include "kconmon-ng.pair.forFloor" (list $ "tcpChecksFailing" .for) }}
- alert: TCPChecksFailing
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.pair.canon" (list $ $cond "node")) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "tcpChecksFailing" "rule" . "scope" "pair") | nindent 4 }}
  annotations:
    summary: >-
      {{ include "kconmon-ng.pair.direction" (list $ "kconmon:pair_tcp_only_down:bool" "==1" "node") }}{{`: TCP probes fail, pings answer`}}
    description: >-
      TCP to the agent fails on this pair while ping works. Check NetworkPolicies and firewalls on the
      probe port.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "TCPChecksFailing" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "pair") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.udpLossHigh" . | fromJson }}
{{- if and .enabled $pon.udp }}
{{- $ul := include "kconmon-ng.rec" (list $ "kconmon:pair_udp_loss:ratio_fast") }}
{{- $forW := include "kconmon-ng.rules.duration" (max $pt.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.udpLossHigh.for" .for) | int64)) }}
{{- /* Above threshold; once the loss averaged over `for` has been above it, above holdThreshold. A
       loss just over the threshold seldom stays over it for a whole `for` again, so a latch on that
       would run out mid-episode. The value is the loss. */}}
{{- $cond := printf "(%s > %v or (%s > %v and max_over_time((avg_over_time(%s[%s:%s]) > bool %v)[%s:%s]) == 1))" $ul (float64 .threshold) $ul (float64 .holdThreshold) $ul $forW $pt.evaluationInterval (float64 .threshold) $latchW $pt.evaluationInterval }}
{{- /* A pair down on the network is PairNetworkDown's, TCP failing while pings answer an agent's or a
       filter's: UDP is lost with them. Over the slow window, PairNetworkDown's hold. */}}
{{- $own := list }}
{{- if include "kconmon-ng.node.pairVerdicts" $ }}
{{- $own = append $own (printf "max_over_time(%s[%s:%s]) == 1" (include "kconmon-ng.rec" (list $ "kconmon:pair_down:bool")) $pw $pt.evaluationInterval) }}
{{- end }}
{{- if and (include "kconmon-ng.node.pairVerdicts" $) $.Values.config.checkers.tcp.enabled $.Values.config.checkers.icmp.enabled }}
{{- $own = append $own (printf "max_over_time(%s[%s:%s]) == 1" (include "kconmon-ng.rec" (list $ "kconmon:pair_tcp_only_down:bool")) $pw $pt.evaluationInterval) }}
{{- end }}
{{- if $own }}
{{- $cond = printf "%s unless (%s)" $cond (join " or " $own) }}
{{- end }}
{{- $ends := include "kconmon-ng.pair.ends" (list $ $pw "protocol" .for) }}
{{- $dst := printf "(%s or %s)" (include "kconmon-ng.pair.ends" (list $ $pw "protocol" .for true)) (include "kconmon-ng.pair.agentDown" $) }}
{{- with include "kconmon-ng.pair.unresponsive" (list $ $pw) }}
{{- $dst = printf "(%s or %s)" $dst . }}
{{- end }}
{{- $cond = include "kconmon-ng.pair.unlessEnds" (list $cond $ends $dst) }}
{{- $cond = printf "%s %s" $cond (include "kconmon-ng.pair.groupSupp" (list $ .for)) }}
{{- with include "kconmon-ng.tcpWide.supp" (list $ .for) }}
{{- $cond = printf "%s unless on () (%s)" $cond . }}
{{- end }}
{{- $cond = printf "%s%s" $cond (include "kconmon-ng.pair.overNodeDegraded" (list $ true)) }}
{{- include "kconmon-ng.pair.forFloor" (list $ "udpLossHigh" .for) }}
- alert: UDPLossHigh
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.pair.canon" (list $ $cond "node")) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "udpLossHigh" "rule" . "scope" "pair") | nindent 4 }}
  annotations:
    summary: >-
      {{ include "kconmon-ng.pair.direction" (list $ "kconmon:pair_udp_loss:ratio_fast" (printf ">%v" (float64 .holdThreshold)) "node") }}{{`: UDP loss {{ $value | humanizePercentage }}`}}
    description: >-
      UDP echoes are lost on this pair while TCP works. Check the path for UDP filters, rate limits, a
      lossy link.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "UDPLossHigh" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "pair") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- end -}}
