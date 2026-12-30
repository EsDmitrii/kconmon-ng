{{/* NodesUnreachable: its condition, count and the new-node record. */}}

{{- define "kconmon-ng.prometheusRule.nodesUnreachable" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodesUnreachable "defaults" (dict "enabled" true "for" "2m" "severity" "critical" "labels" (dict) "minNodes" 2)) -}}
{{- end -}}

{{/* Inbound losses or lost agents can reach the cluster floor. A whole
     zone, a forming split or either strict verdict also starts the wait.
     Empty if both upper alerts are off. */}}
{{- define "kconmon-ng.group.plausible" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $cnd := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson -}}
{{- $zp := include "kconmon-ng.prometheusRule.zonePartition" . | fromJson -}}
{{- $x := printf "(%s unless on (node) %s)" (include "kconmon-ng.rec" (list . "kconmon:node_down:bool")) (include "kconmon-ng.group.newNodes" .) -}}
{{- if include "kconmon-ng.node.downHalf" . -}}
{{- $x = printf "(ceil(%s) unless on (node) %s)" (include "kconmon-ng.rec" (list . "kconmon:node_down:bool")) (include "kconmon-ng.group.newNodes" .) -}}
{{- end -}}
{{- $terms := list -}}
{{- if include "kconmon-ng.node.pairVerdicts" . -}}
{{- if $cnd.enabled -}}
{{- /* A lost agent counts on a Ready node too: a node cut from the controller's side of the cluster loses
       its agent minutes before its pair verdicts show the cut, and at 60s NodesUnreachable's for ran out
       first (P13 C5, cluster-hover-partial-node). The wait only postpones NodesUnreachable by L. */ -}}
{{- $facts := printf "(last_over_time(%s_node_agent{state=\"lost\",external=\"false\"}[%s]) == 1)" .Values.config.metricsPrefix $t.factBridge -}}
{{- $inDown := printf "label_replace(%s, \"node\", \"$1\", \"destination_node\", \"(.*)\")" (include "kconmon-ng.group.clusterNodes" (list . "plain")) -}}
{{- $xl := printf "(group by (node) ((%s or on (node) %s) and on (node) %s) or 0 * %s)" $facts $inDown $x $x -}}
{{- $terms = append $terms (printf "(sum(%s) >= scalar(clamp_min(%v * count(%s), %d)) or sum(%s) > %v * scalar(count(%s) - 1)) and on () count(%s == 0) >= 2" $xl (float64 $cnd.nodesShare) $x (int64 $cnd.minNodes) $xl (float64 $cnd.pairsShare) $x $xl) -}}
{{- end -}}
{{- if $zp.enabled -}}
{{- $terms = append $terms (printf "group(%s)" (include "kconmon-ng.group.zonePairs" (list . "plain" "hold"))) -}}
{{- /* At coarse dedup two record hops outlast the group's hold. Look for
       two sources each losing multiple peers in the same other zone
       before the pair verdicts arrive. This can only postpone NU. */ -}}
{{- if gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) -}}
{{- $proto := ternary "tcp" "icmp" .Values.config.checkers.tcp.enabled -}}
{{- $failed := printf "increase(%s_%s_results_total{source_zone!=\"\",destination_zone!=\"\",result=\"fail\"}[%s]) > 0" .Values.config.metricsPrefix $proto $t.episodeWindow -}}
{{- $terms = append $terms (printf "group(count by (source_zone, destination_zone) (count by (source_zone, destination_zone, source_node) (group by (source_zone, destination_zone, source_node, destination_node) (%s)) >= 2) >= 2 unless on (source_zone, destination_zone) label_replace(%s, \"destination_zone\", \"$1\", \"source_zone\", \"(.*)\"))" $failed $failed) -}}
{{- end -}}
{{- $xz := printf "(%s * on (node) group_left (zone) group by (node, zone) (last_over_time(%s_node_ready{zone!=\"\"}[%s])))" $x .Values.config.metricsPrefix $t.gapBridge -}}
{{- $terms = append $terms (printf "group(sum by (zone) (%s) >= 2 and avg by (zone) (%s) == 1)" $xz $xz) -}}
{{- end -}}
{{- if $cnd.enabled -}}
{{- $terms = append $terms (printf "%s == 1" (include "kconmon-ng.rec" (list . "kconmon:cluster_down:bool"))) -}}
{{- end -}}
{{- if $zp.enabled -}}
{{- $terms = append $terms (printf "group(%s == 1)" (include "kconmon-ng.rec" (list . "kconmon:zone_split:bool"))) -}}
{{- end -}}
{{- end -}}
{{- if $terms -}}
({{ join " or " $terms }})
{{- end -}}
{{- end -}}

{{/* The nodes in the NodeLost or NodeNetworkDown condition (before their for), one series {node} each:
     (list $ ""|"on"|"off"), both conditions, or those of the alerts that are on, or off; recorded in
     kconmon:node_down:bool, which everything else reads. The snippets are disjoint per node. "" when no
     condition is left. */}}
{{- define "kconmon-ng.group.nodesDown" -}}
{{- $root := index . 0 -}}
{{- $want := index . 1 -}}
{{- $parts := list -}}
{{- if or (not $want) (eq $want (ternary "on" "off" (include "kconmon-ng.prometheusRule.nodeLost" $root | fromJson).enabled)) -}}
{{- $parts = append $parts (include "kconmon-ng.node.lost" $root) -}}
{{- end -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" $root) (or (not $want) (eq $want (ternary "on" "off" (include "kconmon-ng.prometheusRule.nodeNetworkDown" $root | fromJson).enabled))) -}}
{{- $parts = append $parts (include "kconmon-ng.node.networkDown" $root) -}}
{{- end -}}
{{- if $parts -}}
{{- printf "(\n%s\n)" (join "\n)\nor\n(\n" $parts) -}}
{{- end -}}
{{- end -}}

{{/* kconmon:node_down:bool: 1 for a node in the condition of a node alert that is on, 0 for every other
     node with inbound pair verdicts ($); without pair verdicts, 0 for the nodes whose agent the
     controller holds registered or lost. The zeros make the record's series the nodes a cluster count is
     taken over. 0.5 for a node only in the condition of an alert that is off: below 1 for the alerts that
     condition would have silenced (a disabled alert explains nothing), above 0 for every count and
     attribution that takes the condition whatever its alert does. The readers below the node alerts that
     NodesUnreachable explains stand down for a 0.5 node by its own condition (kconmon-ng.group.suppNu),
     not by a promotion here. */}}
{{- define "kconmon-ng.group.nodeDownRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $all := printf "last_over_time(%s_node_agent{external=\"false\",state=~\"registered|lost\"}[%s]) == 1" .Values.config.metricsPrefix $t.gapBridge -}}
{{- if include "kconmon-ng.node.pairVerdicts" . -}}
{{- $all = printf "label_replace(%s, \"node\", \"$1\", \"destination_node\", \"(.*)\")" (printf "last_over_time(kconmon:pair_down:bool[%s])" $t.groupRead) -}}
{{- end -}}
{{- if include "kconmon-ng.node.downHalf" . -}}
{{- $terms := list -}}
{{- with include "kconmon-ng.group.nodesDown" (list . "on") -}}
{{- $terms = append $terms (printf "group by (node) (%s)" .) -}}
{{- end -}}
{{- $terms = append $terms (printf "0.5 * group by (node) (%s)" (include "kconmon-ng.group.nodesDown" (list . "off"))) -}}
{{- include "kconmon-ng.compact" (printf "%s or 0 * group by (node) (%s)" (join " or " $terms) $all) -}}
{{- else -}}
{{- include "kconmon-ng.compact" (printf "group by (node) (%s) or 0 * group by (node) (%s)" (include "kconmon-ng.group.nodesDown" (list . "")) $all) -}}
{{- end -}}
{{- end -}}

{{/* Look back this far for evidence of membership before a group event.
     Both the new-node record and the post-gap count use the same age. */}}
{{- define "kconmon-ng.group.newNodeAge" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- include "kconmon-ng.rules.duration" (add (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDown.for" $b.for) | int64) $t.fastMs $t.recWindowMs) -}}
{{- end -}}

{{/* kconmon:node_new:bool: 1 for a node the controller has known for less than NodeNetworkDown's for
     plus the fast window and the record read, 0 for every other node it knows ($): a node pool scale-up
     whose datapath lags the agents meets the NodeNetworkDown condition for minutes, which is no group
     event. A node is new only while the controller was speaking X ago (it had node_ready samples then):
     after a controller silence every node would otherwise read as new. Without controller data nothing
     is new. */}}
{{- define "kconmon-ng.group.newNodeRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $x := include "kconmon-ng.group.newNodeAge" . -}}
{{- $sel := printf "%s_node_ready" .Values.config.metricsPrefix -}}
(group by (node) (last_over_time({{ $sel }}[{{ $t.factBridge }}])) unless on (node) group by (node) (last_over_time({{ $sel }}[{{ $t.gapBridge }}] offset {{ $x }})) and on () group(last_over_time({{ $sel }}[{{ $t.gapBridge }}] offset {{ $x }})))
or
0 * group by (node) (last_over_time({{ $sel }}[{{ $t.gapBridge }}]))
{{- end -}}

{{/* The new nodes, {node} each ($). */}}
{{- define "kconmon-ng.group.newNodes" -}}
{{ include "kconmon-ng.rec" (list . "kconmon:node_new:bool") }} == 1
{{- end -}}

{{/* The nodes NodesUnreachable counts ($): those in the NodeLost or NodeNetworkDown condition, new nodes
     left out. A node it counted stays counted through NodeNetworkDown's band while the
     count holds (kconmon:node_down_band:bool at 2, read for its newest sample like node_down so the
     band's release ends the count at once): a cut that settles under the strict share is the same
     event, not a resolve and a NodeNetworkDown per node. */}}
{{- define "kconmon-ng.group.nodesCounted" -}}
{{- $nd := include "kconmon-ng.rec" (list . "kconmon:node_down:bool") -}}
{{- /* A simultaneous recovery must release the same scrape tails as an
       individual one. Carrying them past resumed can finish NU's pending
       timer after the whole segment is back (group-cluster C7). */ -}}
{{- $any := include "kconmon-ng.node.downAny" . -}}
{{- $members := printf "%s %s" $nd $any -}}
{{- if include "kconmon-ng.pair.bandOn" . -}}
{{- /* A previously independent band can cross the majority again as
       another peer hangs. Require a fresh sustained strict verdict before
       folding that incident into the group. Group bands still count. */ -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $band := $nd | replace "node_down:" "node_down_band:" -}}
{{- $members = printf "%s unless (%s == 1 and min_over_time(kconmon:node_down:bool[%s]) == 0) or %s == 2" $members $band $t.gapBridge $band -}}
{{- end -}}
(({{ $members }}) unless on (node) {{ include "kconmon-ng.group.resumed" . }} unless {{ include "kconmon-ng.group.newNodes" . }})
{{- end -}}

{{/* Nodes whose agent is scraped again after its scrape failed within the fast window plus one evaluation ($). The count reads the tail (an evaluation
     late at a Prometheus group phase), measured from the last failed scrape. A node that stalled and
     resumed stays in the NodeNetworkDown condition until its pair verdicts age out of the fast window,
     a minute or more after it answers again; counted, that tail
     made a second node of a lone dead one (NodesUnreachable naming a healthy node) and held the dead
     node's NodeLost back. Only a node whose agent the controller held lost in the same window: a missed
     scrape during an event the node is still in is no recovery. Out of the count only: the record and
     the alerts keep the condition. A Prometheus gap writes no up at all and leaves the count alone. */}}
{{- define "kconmon-ng.group.resumed" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- /* Used only on the right of unless on (node), against named nodes.
       One failed target suffices. Unlabelled targets cannot match. */ -}}
{{- $sel := include "kconmon-ng.node.agentUpSelector" . | replace ", node!=\"\"" "" -}}
{{- $w := include "kconmon-ng.rules.duration" (add $t.fastMs $t.evaluationIntervalMs) -}}
(min_over_time({{ $sel }}[{{ $w }}]) == 0 and on (node) {{ $sel }} == 1 and on (node) max_over_time({{ .Values.config.metricsPrefix }}_node_agent{state="lost",external="false"}[{{ $w }}]) == 1)
{{- end -}}

{{/* NodesUnreachable's expression (list $ "<tail>"): its count and band, the tail or-ed in, under the
     upper alerts' terms, so the tail ends where an upper alert takes the event and never runs beside
     it. With no tail, its condition: kconmon:nodes_unreachable:bool; the alert computes it inline, as
     vmalert reads the record an evaluation late. */}}
{{- define "kconmon-ng.group.nuExpr" -}}
{{- $root := index . 0 -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- $over := include "kconmon-ng.group.clusterSupp" (list $root $nu.for) -}}
{{- /* Its own count from kconmon:node_down:bool like the band, so the two arrive together: inline it
       would lead the band by the record's evaluation in vmalert (a resolution at 60s). */ -}}
{{- /* Not the nodes an upper alert holds inside its cap: they are that alert's, which fires on them; counted,
       a cluster outage that recovers node by node paged NodesUnreachable for the last few. */ -}}
{{- $counted := include "kconmon-ng.group.nodesFree" $root -}}
{{- $count := printf "count(\n%s\n) >= %d" ($counted | indent 2) (int64 $nu.minNodes) -}}
{{- with include "kconmon-ng.group.band" $root -}}
{{- $count = printf "%s and on () (%s)" $count . -}}
{{- end -}}
{{- with index . 1 -}}
{{- $count = printf "(%s or %s)" $count . -}}
{{- /* While it holds a node (the tail) it has fired, and stands down only when an upper alert fires and
       takes its nodes: under the upper condition held for D alone it resolved, and paged again when
       that condition broke short of its for. */ -}}
{{- if $over -}}
{{- $over = printf "(%s) unless on () %s" $over . -}}
{{- end -}}
{{- end -}}
{{- if $over -}}
{{- include "kconmon-ng.compact" (printf "%s unless on () (%s)" $count $over) -}}
{{- else -}}
{{- include "kconmon-ng.compact" $count -}}
{{- end -}}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.verdicts.groupNu.newNodes" -}}
{{- if or (include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson).enabled (and (include "kconmon-ng.node.pairVerdicts" .) (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled) }}
{{/* The new nodes, from the controller's node_ready alone: NodesUnreachable's count and every arm of the
     cluster record leave them out. */}}
- record: kconmon:node_new:bool
  expr: |-
    {{- include "kconmon-ng.group.newNodeRecord" . | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.groupNu.alerts" -}}
{{- with include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson }}
{{- if .enabled }}
{{- $nodes := include "kconmon-ng.compact" (include "kconmon-ng.group.nodesFree" $) }}
{{- /* A missing verdict need not affect every node at once. Keep only the
       nodes still owned by this alert, never over a fresh zero or a node
       excluded from the count. The expression and its timers stay unchanged. */ -}}
{{- if include "kconmon-ng.group.tailOn" $ -}}
{{- $fresh := include "kconmon-ng.rec" (list $ "kconmon:node_down:bool") -}}
{{- $held := printf "(%s == 2 unless on (node) %s unless on (node) %s unless on (node) %s)" (include "kconmon-ng.levels.owner" $) $fresh (include "kconmon-ng.group.resumed" $) (include "kconmon-ng.group.newNodes" $) -}}
{{- with include "kconmon-ng.group.zoneNodes" (list $ .for) -}}
{{- $held = printf "(%s unless on (node) (%s))" $held . -}}
{{- end -}}
{{- $nodes = include "kconmon-ng.compact" (printf "(%s) or on (node) %s" $nodes $held) -}}
{{- end }}
- alert: NodesUnreachable
  expr: |-
    {{- include "kconmon-ng.group.nuExpr" (list $ (include "kconmon-ng.group.tail" (list $ 2))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodesUnreachable" "rule" . "scope" "nodes") | nindent 4 }}
  annotations:
    summary: {{ printf "{{ $n := query `%s` | sortByLabel \"node\" }}{{ len $n }} nodes unreachable{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}" $nodes | quote }}
    nodes: {{ printf "{{ range $i, $s := query `%s` | sortByLabel \"node\" }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}" $nodes | quote }}
    description: >-
      Several nodes dead or cut off at once. Check what they share first: switch, rack, provider
      segment, CNI.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodesUnreachable" }}
{{- end }}
{{- end }}
{{- end -}}
