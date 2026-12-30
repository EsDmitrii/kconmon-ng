{{/* ClusterNetworkDown and ZonePartition: the strict conditions, their records and alerts. */}}

{{/* The group alert blocks over their defaults, as JSON. */}}
{{- define "kconmon-ng.prometheusRule.clusterNetworkDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.clusterNetworkDown "defaults" (dict "enabled" true "for" "2m" "severity" "critical" "labels" (dict) "inboundShare" 0.5 "holdInboundShare" 0.4 "minNodes" 3 "nodesShare" 0.3 "pairsShare" 0.5 "spreadShare" 0.3)) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.zonePartition" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.zonePartition "defaults" (dict "enabled" true "for" "2m" "severity" "critical" "labels" (dict) "threshold" 0.5 "holdThreshold" 0.4)) -}}
{{- end -}}

{{/* The pair verdicts a group alert counts: (list $ "<matchers>" "plain"|"held"). Raw, every pair that
     has a verdict now: a dead, starving or unscraped source has none, and what is left is counted, so
     absence never reads as up. "held" keeps the last verdicts while there is no pair verdict at all,
     for gapBridge (a Prometheus gap or restart reads as nothing new); a source that vanishes alone is
     not held. Where the verdicts have a sample per evaluation they are read through a range, so a
     kconmon-verdicts group that evaluated earlier in the interval is seen at once (see
     kconmon-ng.rec): the newest of them, not the largest, so a recovery is seen an evaluation sooner and
     an onset no later (a verdict that dips for one evaluation is bridged by group.held, the hold bar and
     the latch). At a coarser resolution the range would have to span a resolution and an
     evaluation and would keep a dead source's last verdicts that long past their staleness marker,
     holding back the inbound share of the nodes they point at: the subquery read stays. */}}
{{- define "kconmon-ng.group.pairs" -}}
{{- $root := index . 0 -}}
{{- $sel := printf "kconmon:pair_down:bool%s" (index . 1) -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $r := include "kconmon-ng.rec" (list $root $sel) -}}
{{- if le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) -}}
{{- $r = printf "last_over_time(%s[%s])" $sel $t.recWindow -}}
{{- end -}}
{{- if eq (index . 2) "held" -}}
{{- /* One fresh pair (even zero) disables fallback fleet-wide. Collapse
       the presence check to avoid matching two full matrices on an empty key. */ -}}
({{ $r }} or (last_over_time({{ $sel }}[{{ $t.gapBridge }}]) unless on () group({{ $r }})))
{{- else -}}
{{ $r }}
{{- end -}}
{{- end -}}

{{/* Pair verdicts with the nodes the controller has just added left out, either way (list $
     "plain"|"held"): a planned scale-up whose datapath lags is no cluster event (spec 2.2). */}}
{{- define "kconmon-ng.group.pairsKnown" -}}
{{- $new := include "kconmon-ng.group.newNodes" (index . 0) -}}
({{ include "kconmon-ng.group.pairs" (list (index . 0) "" (index . 1)) }} unless on (destination_node) label_replace({{ $new }}, "destination_node", "$1", "node", "(.*)") unless on (source_node) label_replace({{ $new }}, "source_node", "$1", "node", "(.*)"))
{{- end -}}

{{/* The nodes ClusterNetworkDown counts, {destination_node} each (list $ "plain"|"held" ["hold"]): more
     than inboundShare (with "hold", holdInboundShare) of their inbound pairs down, seen by two checkers or
     more; new nodes left out. */}}
{{- define "kconmon-ng.group.clusterNodes" -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" (index . 0) | fromJson -}}
{{- $pd := include "kconmon-ng.group.pairsKnown" (list (index . 0) (index . 1)) -}}
avg by (destination_node) ({{ $pd }}) > {{ ternary (float64 $b.holdInboundShare) (float64 $b.inboundShare) (gt (len .) 2) }}
and
count by (destination_node) ({{ $pd }}) >= 2
{{- end -}}

{{/* ClusterNetworkDown's strict condition, one series {} while it holds (list $): at least
     max(minNodes, nodesShare x N) of those nodes, N the nodes with inbound pair verdicts; or more than
     pairsShare of the pairs from nodes that are not down themselves (a node cut off both ways and still
     scraped would count its outbound pairs too: two of them at N=7 read 52%), with two counted nodes at
     least (one node cut off both ways is two thirds of the pairs at N=3, and NodeNetworkDown's); or at
     least spreadShare of the pairs that touch no node past inboundShare either way, from three sources
     or more (at N=3 one node cut egress-only, one source, or one pair cut both ways, two, is already a
     third of the pairs). New nodes and their pairs are out of every arm. No attribution: lost and
     maintenance nodes count. One source alone, a Prometheus that reaches only its own node's agent, is
     that node's view and not the cluster's: a node counts only with two checkers. Read with the gap hold;
     recorded once per evaluation in kconmon:cluster_down:bool. */}}
{{- define "kconmon-ng.group.cluster" -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" (index . 0) | fromJson -}}
{{- $pd := include "kconmon-ng.group.pairsKnown" (list (index . 0) "held") -}}
{{- $in := printf "avg by (destination_node) (%s) > %v" $pd (float64 $b.inboundShare) -}}
{{- $out := printf "unless on (source_node) label_replace(%s, \"source_node\", \"$1\", \"destination_node\", \"(.*)\")" $in -}}
{{- $sp := printf "(%s unless on (destination_node) (%s) %s)" $pd $in $out -}}
(
  count(
{{ include "kconmon-ng.group.clusterNodes" (list (index . 0) "held") | indent 4 }}
  )
  >= scalar(clamp_min({{ float64 $b.nodesShare }} * count(count by (destination_node) ({{ $pd }})), {{ int64 $b.minNodes }}))
  or
  avg({{ $pd }} {{ $out }}) > {{ float64 $b.pairsShare }}
  and
  count(
{{ include "kconmon-ng.group.clusterNodes" (list (index . 0) "held") | indent 4 }}
  ) >= 2
  or
  avg({{ $sp }}) >= {{ float64 $b.spreadShare }}
  and
  count(count by (source_node) ({{ $sp }} == 1)) >= 3
  or
{{ include "kconmon-ng.group.clusterArm" (index . 0) | indent 2 }}
)
{{- end -}}

{{/* The agents ClusterNetworkDown's controller arm counts ($), {node} each: lost on a node that stayed Ready,
     at every sample of factBridge across every leader's series (a lost transient after a leader change leaves
     a 0 in it), else the controller's last word within gapBridge (a scrape gap or a Prometheus restart);
     new nodes left out. No pod term: a lost agent on a Ready node had a pod that went silent, and one the
     kubelet restarts on a dead pod network must not leave the count. */}}
{{- define "kconmon-ng.group.lostOn" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $f := "(min by (node) (min_over_time(%s[%s])) or min by (node) (last_over_time(%s[%s]))) == 1" -}}
{{- $lost := printf "%s_node_agent{state=\"lost\",external=\"false\"}" $p -}}
{{- $ready := printf "%s_node_ready" $p -}}
({{ printf $f $lost $t.factBridge $lost $t.gapBridge }} and on (node) {{ printf $f $ready $t.factBridge $ready $t.gapBridge }} unless on (node) {{ include "kconmon-ng.group.newNodes" . }})
{{- end -}}

{{/* The nodes ClusterNetworkDown's page names under the controller arm ($), {node} each: an agent lost at some
     sample within gapBridge on a node Ready at the controller's last word, new nodes left out. Wider than the
     arm's count, so the page keeps its list through a hole in rule evaluation, while the stalled alert reads
     the agents registering again. */}}
{{- define "kconmon-ng.group.lostPage" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
({{ include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "max" $t.gapBridge) }} == 1 and on (node) {{ include "kconmon-ng.node.ctrl" (list . "node_ready" "last" "") }} == 1 unless on (node) {{ include "kconmon-ng.group.newNodes" . }})
{{- end -}}

{{/* The pair verdicts the controller arm reads (list $ "<lost nodes>"): the held ones less the sources whose
     agents are lost. A scrape gap or a rule hole falls back to every verdict within gapBridge, the dead
     sources' last ones from before the event too; the sources still measured are those the controller hears. */}}
{{- define "kconmon-ng.group.armPairs" -}}
({{ include "kconmon-ng.group.pairsKnown" (list (index . 0) "held") }} unless on (source_node) label_replace({{ index . 1 }}, "source_node", "$1", "node", "(.*)"))
{{- end -}}

{{/* ClusterNetworkDown's controller arm, one series {} while it holds ($): at least max(minNodes, nodesShare x
     N) agents lost (kconmon-ng.group.lostOn), N the nodes the controller expects an agent on, while the pair
     verdicts come from one source and more than pairsShare of them are down. Prometheus then reaches one
     agent, which sees most of the cluster down: the pod network is dead on every other node, or that node is
     cut off from the rest (owner, 15.11: both page, as a view from one node). No node has two checkers there,
     so the raw arms cannot count; with two sources they decide. A healthy network gives the one source live
     pairs, a crashloop or a controller nobody reaches does not take Prometheus down to one agent. */}}
{{- define "kconmon-ng.group.clusterArm" -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $pd := include "kconmon-ng.group.armPairs" (list . (include "kconmon-ng.group.lostOn" .)) -}}
{{- $n := printf "count(group by (node) (last_over_time(%s_node_agent{external=\"false\",state!=\"not_expected\"}[%s]) == 1) unless on (node) %s)" .Values.config.metricsPrefix $t.gapBridge (include "kconmon-ng.group.newNodes" .) -}}
count({{ include "kconmon-ng.group.lostOn" . }}) >= scalar(clamp_min({{ float64 $b.nodesShare }} * {{ $n }}, {{ int64 $b.minNodes }}))
and on ()
avg({{ $pd }}) > {{ float64 $b.pairsShare }}
and on ()
count(count by (source_node) ({{ $pd }})) < 2
{{- end -}}

{{/* ClusterNetworkDown's hold bar, one series {} while it holds (list $): the nodes past
     holdInboundShare (two checkers or more, new nodes out) against one node fewer than the floor, never
     under two. Recorded in kconmon:cluster_down_hold:bool. */}}
{{- define "kconmon-ng.group.clusterHold" -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" (index . 0) | fromJson -}}
{{- if gt (float64 $b.holdInboundShare) (float64 $b.inboundShare) -}}
{{- fail (printf "prometheusRule.clusterNetworkDown.holdInboundShare (%v) is above prometheusRule.clusterNetworkDown.inboundShare (%v): it is the share a node must stay past to keep ClusterNetworkDown once it held, so at most the share that gives it. Set it to %v or less." $b.holdInboundShare $b.inboundShare $b.inboundShare) -}}
{{- end -}}
{{- $pd := include "kconmon-ng.group.pairsKnown" (list (index . 0) "held") -}}
count(
{{ include "kconmon-ng.group.clusterNodes" (list (index . 0) "held" "hold") | indent 2 }}
) >= scalar(clamp_min(clamp_min({{ float64 $b.nodesShare }} * count(count by (destination_node) ({{ $pd }})), {{ int64 $b.minNodes }}) - 1, 2))
{{- end -}}

{{/* kconmon:cluster_nodes:count ($): N, the nodes with inbound pair verdicts now, or the smallest N since
     ClusterNetworkDown's latch armed while that event goes on: kept while the latch is armed, and past it while
     N now is larger and the nodes over the hold bar still reach the kept N's floor less one (never under two),
     as the hold bar does. Nodes that stop being new during an outage (a scale-up under way) lift the strict
     record's floor past the event and the latch lapses with it; the kept N carries ClusterNetworkDown's own
     condition to the event's end (kconmon-ng.group.clusterKept). No N from one source: the nodes it probes are
     not the cluster, and when the controller arm's event ends every node is probed again, which would read as
     a scale-up and hold the alert. The self-read spans the group read and an evaluation, so one skipped
     evaluation keeps it. */}}
{{- define "kconmon-ng.group.clusterNRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson -}}
{{- $pd := include "kconmon-ng.group.pairsKnown" (list . "held") -}}
{{- $n := printf "(count(count by (destination_node) (%s)) and on () count(count by (source_node) (%s)) >= 2)" $pd $pd -}}
{{- $prev := printf "min_over_time(kconmon:cluster_nodes:count[%s])" (include "kconmon-ng.rules.duration" (add $t.groupReadMs $t.evaluationIntervalMs)) -}}
{{- $holds := printf "count(%s) >= scalar(clamp_min(clamp_min(%v * %s, %d) - 1, 2)) and on () %s < on () %s" (include "kconmon-ng.group.clusterNodes" (list . "held" "hold")) (float64 $b.nodesShare) $prev (int64 $b.minNodes) $prev $n -}}
{{- /* Release the armed floor only if every pair seen over the latch and its read
       window is fresh and healthy or points to a removed Node. Missing pairs cannot prove recovery. */ -}}
{{- $span := include "kconmon-ng.rules.duration" (add (mul 2 $t.fastMs) $t.evaluationIntervalMs $t.groupReadMs) -}}
{{- /* A returning source can still report paths to a deleted Node. Require
       controller coverage now, prior presence and no recent node facts. A
       reboot or a missing agent alone cannot establish deletion. Count only
       fresh pair verdicts, including for the removed destination. */ -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $seen := printf "%s_node_agent{external=\"false\",state=\"registered\"}" $p -}}
{{- $current := printf "count(max by (node) (last_over_time(%s_node_schedulable[%s])) == 1) == max(last_over_time(%s_controller_expected_agents[%s]))" $p $t.groupRead $p $t.groupRead -}}
{{- $gone := printf "((group by (node) (last_over_time(%s[%s])) unless on (node) last_over_time(%s[%s]) unless on (node) last_over_time(%s_node_ready[%s]) unless on (node) last_over_time(%s_node_schedulable[%s])) and on () (%s))" $seen (include "kconmon-ng.levels.cap" .) $seen $t.gapBridge $p $t.gapBridge $p $t.gapBridge $current -}}
{{- $fresh := printf "last_over_time(kconmon:pair_down:bool[%s])" $t.groupRead -}}
{{- $recovered := printf "(count((%s == 0) or (%s and on (destination_node) label_replace(%s, \"destination_node\", \"$1\", \"node\", \"(.*)\"))) == count(last_over_time(kconmon:pair_down:bool[%s])))" $fresh $fresh $gone $span -}}
min({{ $n }} or label_replace({{ $prev }} and on () (({{ include "kconmon-ng.group.armed" (list . "cluster") }} unless on () {{ $recovered }}) or {{ $holds }}), "held", "1", "", ""))
{{- end -}}

{{/* ClusterNetworkDown's condition on a kept N ($), one series {} while it holds: kconmon:cluster_nodes:count
     under the nodes now, which the record keeps only while the nodes over the hold bar reach the kept N's
     floor, within the cap of a cluster record at 1 (vmalert reads the record an evaluation late, so a
     scale-up with no event would read as kept for that evaluation). */}}
{{- define "kconmon-ng.group.clusterKept" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $pd := include "kconmon-ng.group.pairsKnown" (list . "held") -}}
(last_over_time(kconmon:cluster_nodes:count[{{ $t.groupRead }}]) < on () count(count by (destination_node) ({{ $pd }})) and on () {{ include "kconmon-ng.levels.within" (list . "kconmon:cluster_down:bool") }})
{{- end -}}

{{/* The pairs within zones down past pairsShare (or the share given), from two sources or more, one
     series {} (list $ "plain"|"held" [share]): then a cross-zone picture does not explain the event, the
     cluster's network is down inside the zones too. In a cluster without zones every pair is within. */}}
{{- define "kconmon-ng.group.intra" -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" (index . 0) | fromJson -}}
{{- $pd := include "kconmon-ng.group.pairs" (list (index . 0) "" (index . 1)) -}}
{{- $in := printf "(%s and on (source_zone, destination_zone) label_replace(%s, \"destination_zone\", \"$1\", \"source_zone\", \"(.*)\"))" $pd $pd -}}
{{- $share := float64 $b.pairsShare -}}
{{- if gt (len .) 2 }}{{ $share = index . 2 }}{{ end -}}
(
  avg({{ $in }}) > {{ $share }}
  and
  count(count by (source_node) ({{ $in }})) >= 2
)
{{- end -}}

{{/* ZonePartition's raw condition per zone pair {source_zone, destination_zone}, the value its share of
     cross-zone pairs down (list $ "plain"|"held"): at least threshold of the pairs from one real zone to
     another down (lost and maintenance nodes count), the down ones from two sources or more towards two
     destinations or more, and the pairs the other way down as well or without a verdict (a zone whose
     nodes died still reaches out; one cut off does not, or is not scraped). */}}
{{- define "kconmon-ng.group.zonePairs" -}}
{{- $b := include "kconmon-ng.prometheusRule.zonePartition" (index . 0) | fromJson -}}
{{- $pz := include "kconmon-ng.group.pairs" (list (index . 0) "{source_zone!=\"\",destination_zone!=\"\"}" (index . 1)) -}}
{{- $zz := "source_zone, destination_zone" -}}
{{- if gt (float64 $b.holdThreshold) (float64 $b.threshold) -}}
{{- fail (printf "prometheusRule.zonePartition.holdThreshold (%v) is above prometheusRule.zonePartition.threshold (%v): it is the share a zone pair must stay past to keep ZonePartition once it held, so at most the share that gives it. Set it to %v or less." $b.holdThreshold $b.threshold $b.threshold) -}}
{{- end -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $reverse := printf "avg by (%s) (%s)" $zz $pz -}}
{{- if gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) -}}
{{- /* A missing reverse zone can still publish zeroes from probes sent
       before the cut. Ignore that veto only when every reverse source
       was explicitly unscrapable through the three intervals between
       the four fast samples, ending one verdict read ago. */ -}}
{{- $window := include "kconmon-ng.rules.duration" (mul 3 $t.resolutionMs) -}}
{{- $up := printf "%s[%s] offset %s" (include "kconmon-ng.node.agentUpSelector" (index . 0)) $window $t.evaluationInterval -}}
{{- $down := printf "(max by (node) (max_over_time(%s)) == 0 and max by (node) (count_over_time(%s)) >= 3)" $up $up -}}
{{- $fresh := printf "group by (source_node) (last_over_time(kconmon:pair_down:bool[%s]) == 0) and on (source_node) label_replace(max by (node) (last_over_time(%s[%s])) == 1, \"source_node\", \"$1\", \"node\", \"(.+)\")" $t.recWindow (include "kconmon-ng.node.agentUpSelector" (index . 0)) $t.recWindow -}}
{{- $down = printf "(%s unless on (node) label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.+)\"))" $down $fresh -}}
{{- /* No reverse evidence is dropped in a hole. A fresh verdict is
       required and every source of this direction must be down. */ -}}
{{- $recent := printf "last_over_time(kconmon:pair_down:bool{source_zone!=\"\",destination_zone!=\"\"}[%s])" $t.groupRead -}}
{{- $off := printf "label_replace(%s, \"source_node\", \"$1\", \"node\", \"(.+)\")" $down -}}
{{- $reverse = printf "(%s unless on (%s) (%s unless on (%s) (%s unless on (source_node) %s)))" $reverse $zz $recent $zz $recent $off -}}
{{- end -}}
{{- $thr := ternary (float64 $b.holdThreshold) (float64 $b.threshold) (gt (len .) 2) -}}
(
  avg by ({{ $zz }}) ({{ $pz }}) >= {{ $thr }}
  and
  count by ({{ $zz }}) (count by ({{ $zz }}, source_node) ({{ $pz }} == 1)) >= 2
  and
  count by ({{ $zz }}) (count by ({{ $zz }}, destination_node) ({{ $pz }} == 1)) >= 2
  unless on ({{ $zz }})
  label_replace(
    label_replace(
      label_replace({{ $reverse }} < {{ $thr }}, "zone", "$1", "source_zone", "(.*)"),
      "source_zone", "$1", "destination_zone", "(.*)"
    ),
    "destination_zone", "$1", "zone", "(.*)"
  )
)
unless on ({{ $zz }})
label_replace({{ $pz }}, "destination_zone", "$1", "source_zone", "(.*)")
{{- end -}}

{{/* kconmon:cluster_down_wins:bool ($): which of ClusterNetworkDown and ZonePartition owns an event both
     conditions explain. 2 ClusterNetworkDown, 3 ZonePartition; 1 and 0 the plain arbitration (the pairs within
     zones past pairsShare or not) while nobody owns. Nobody owns until both conditions hold, or one holds with
     its latch armed; then the owner is set by the plain arbitration of that evaluation (the alert alone, when
     only one condition holds). Both conditions usually rise at the onset, when a within-zone share that hovers
     at the bar still reads as it began; one direction of a split, or vmalert's read, can bring the zone record
     an evaluation or two after the cluster record, so a cluster condition alone owns nothing before its latch.
     The owner keeps the event while either condition holds, so a zone split inside a running outage, a share
     hovering at the bar, or a cluster condition that outlasts a healed zone does not hand it over. The
     self-read spans an evaluation more than the group read, so one skipped evaluation keeps the owner. */}}
{{- define "kconmon-ng.group.winsRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $prev := printf "last_over_time(kconmon:cluster_down_wins:bool[%s])" (include "kconmon-ng.rules.duration" (add $t.groupReadMs $t.evaluationIntervalMs)) -}}
{{- $cc := include "kconmon-ng.group.cond" (list . "cluster") -}}
{{- $cz := printf "group(%s)" (include "kconmon-ng.group.cond" (list . "zone" "winner")) -}}
{{- $i := include "kconmon-ng.group.intra" (list . "held") -}}
{{- $any := printf "(%s or %s)" $cc $cz -}}
{{- $both := printf "%s and on () %s" $cc $cz -}}
{{- $w := printf "%s == 1" (include "kconmon-ng.rec" (list . "kconmon:cluster_down_within:bool")) -}}
2 * group({{ $prev }} == 2 and on () {{ $any }}) or 3 * group({{ $prev }} == 3 and on () {{ $any }}) or 2 * group({{ $both }} and on () ({{ $i }} or {{ $w }})) or 3 * group({{ $both }}) or 2 * group({{ $cc }} and on () {{ include "kconmon-ng.group.armed" (list . "cluster") }}) or 3 * group({{ $cz }} and on () group({{ include "kconmon-ng.group.armed" (list . "zone") }})) or group({{ $i }}) or vector(0)
{{- end -}}

{{/* kconmon:cluster_down_within:bool ($), 1 while at least ClusterNetworkDown's floor of nodes (nodesShare x N,
     never under minNodes; new nodes out) is down from every checker in its own zone, two checkers or more; 0
     otherwise. A cluster outage shows inside the zones, a zone split does not: a split leaves every node
     reachable from its own zone, and pairs cut inside a zone (a share at the bar) leave a node some of its own
     zone. vmalert reads a zone record that rises a minute into an outage the same way as one that rises with a
     split; this record tells the two apart where both conditions first hold (kconmon:cluster_down_wins:bool).
     In a cluster without zones every pair is within. */}}
{{- define "kconmon-ng.group.withinRecord" -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson -}}
{{- $pd := include "kconmon-ng.group.pairsKnown" (list . "held") -}}
{{- $in := printf "(%s and on (source_zone, destination_zone) label_replace(%s, \"destination_zone\", \"$1\", \"source_zone\", \"(.*)\"))" $pd $pd -}}
group(count(min by (destination_node) ({{ $in }}) == 1 and count by (destination_node) ({{ $in }}) >= 2) >= scalar(clamp_min({{ float64 $b.nodesShare }} * count(count by (destination_node) ({{ $pd }})), {{ int64 $b.minNodes }}))) or vector(0)
{{- end -}}

{{/* When one of ClusterNetworkDown and ZonePartition does not yield to the other (list $ "cluster"|"zone"
     "<tail>"), one series {} while it does not: the owner is ClusterNetworkDown, or nobody owns and the
     pairs within zones say so (the plain arbitration). While ZonePartition owns, ClusterNetworkDown takes
     the event only with the share past pairsShare + 0.1 (the alert also while it holds a node it took), and
     ZonePartition yields only once ClusterNetworkDown's condition record has held its for: the two hand over
     at that firing, with no evaluation between them. Not on the owner record's takes: under deduplication
     its read of the condition record can take a node a minute early. */}}
{{- define "kconmon-ng.group.winsGate" -}}
{{- $root := index . 0 -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson -}}
{{- $w := include "kconmon-ng.rec" (list $root "kconmon:cluster_down_wins:bool") -}}
{{- $i := include "kconmon-ng.group.intra" (list $root "held") -}}
{{- $took := list -}}
{{- if eq (index . 1) "cluster" -}}
{{- $took = append $took (include "kconmon-ng.group.intra" (list $root "held" (addf (float64 $b.pairsShare) 0.1))) -}}
{{- else if include "kconmon-ng.group.tailOn" $root -}}
{{- /* levels.fired, plus what a resolution coarser than the evaluation interval drops: under deduplication its
       range holds a sample a resolution, too few to tell a for that has run. */ -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $f := include "kconmon-ng.rules.ms" (list "for" $b.for) | int64 -}}
{{- $f = add (mul (div (add $f $e -1) $e) $e) $e (div $e 2) (max 0 (sub (int64 $t.resolutionMs) $e)) -}}
{{- $took = append $took (printf "min_over_time(kconmon:cluster_network_down:bool[%s]) == 1" (include "kconmon-ng.rules.duration" $f)) -}}
{{- end -}}
{{- if and (index . 2) (eq (index . 1) "cluster") -}}
{{- $took = append $took (include "kconmon-ng.group.tail" (list $root 3)) -}}
{{- end -}}
{{- $g := printf "%s == 2 or (%s unless on () %s == 3)" $w $i $w -}}
{{- if $took -}}
{{- $g = printf "%s or %s == 3 and on () (%s)" $g $w (join " or " $took) -}}
{{- end -}}
({{ $g }})
{{- end -}}

{{/* ClusterNetworkDown's expression (list $ "<tail>"): its condition with hysteresis, the tail or-ed in,
     under ZonePartition's arbitration. With no tail, its condition: kconmon:cluster_network_down:bool. */}}
{{- define "kconmon-ng.group.cndExpr" -}}
{{- $root := index . 0 -}}
{{- $b := include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson -}}
{{- $c := include "kconmon-ng.group.cond" (list $root "cluster") -}}
{{- $c = printf "(%s or %s)" $c (include "kconmon-ng.group.clusterKept" $root) -}}
{{- with index . 1 -}}
{{- $c = printf "(%s or %s)" $c . -}}
{{- end -}}
{{- if (include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson).enabled -}}
{{- $zs := include "kconmon-ng.group.suppCross" (list $root "zone" $b.for) -}}
{{- $ct := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- /* At a resolution coarser than the evaluation interval the zone record can rise two evaluations
       after the cluster record (one direction of a split lands a scrape later), past suppCross's
       range: there, until its own record has held for `for`, the zone record now silences it too.
       At a finer resolution suppCross alone covers the staggered onsets, and the extra term would
       restart a real outage's `for` on a short split at its onset. */ -}}
{{- if gt (int64 $ct.resolutionMs) (int64 $ct.evaluationIntervalMs) -}}
{{- $zs = printf "(%s or %s == 1 unless on () %s)" $zs (include "kconmon-ng.rec" (list $root "kconmon:zone_split:bool")) (include "kconmon-ng.group.held" (list $root "cluster" (include "kconmon-ng.rules.duration" (max $ct.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.clusterNetworkDown.for" $b.for) | int64))))) -}}
{{- end -}}
{{- include "kconmon-ng.compact" (printf "%s unless on () (%s unless on () %s)" $c $zs (include "kconmon-ng.group.winsGate" (list $root "cluster" (index . 1)))) -}}
{{- else -}}
{{- include "kconmon-ng.compact" $c -}}
{{- end -}}
{{- end -}}

{{/* The share of pairs down per zone pair between two different zones, {source_zone, destination_zone}
     ($): what ZonePartition's tail is valued by and names. The pairs within a zone are left out as the
     condition leaves them out (kconmon-ng.group.zonePairs): a node left down after the split would
     otherwise give the share of its own zone. */}}
{{- define "kconmon-ng.group.crossShares" -}}
{{- $pz := include "kconmon-ng.group.pairs" (list . "{source_zone!=\"\",destination_zone!=\"\"}" "held") -}}
{{- include "kconmon-ng.compact" (printf "(avg by (source_zone, destination_zone) (%s) unless on (source_zone, destination_zone) label_replace(group by (source_zone) (%s), \"destination_zone\", \"$1\", \"source_zone\", \"(.*)\"))" $pz $pz) -}}
{{- end -}}

{{/* ZonePartition's expression (list $ "<tail>"): the largest share of cross-zone pairs down among the
     zone pairs that hold, the tail or-ed in (valued by the largest cross-zone share left), under
     ClusterNetworkDown's arbitration. With no tail, its condition: kconmon:zone_partition:bool. */}}
{{- define "kconmon-ng.group.zpExpr" -}}
{{- $root := index . 0 -}}
{{- $b := include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson -}}
{{- $pz := include "kconmon-ng.group.pairs" (list $root "{source_zone!=\"\",destination_zone!=\"\"}" "held") -}}
{{- $z := printf "max(avg by (source_zone, destination_zone) (%s) and on (source_zone, destination_zone) %s)" $pz (include "kconmon-ng.group.cond" (list $root "zone")) -}}
{{- $tail := index . 1 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- if and $tail (gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs)) -}}
{{- /* The owner and node verdict can trail a measured recovery by two
       write-back buckets. All previously measured pairs must be healthy
       and all zone owners must still be scraped before dropping the tail. */ -}}
{{- $up := printf "max by (node) (last_over_time(%s[%s])) == 1" (include "kconmon-ng.node.agentUpSelector" $root) $t.resolution -}}
{{- $pairs := "source_node, destination_node, source_zone, destination_zone" -}}
{{- $seen := printf "last_over_time(kconmon:pair_down:bool{source_zone!=\"\",destination_zone!=\"\"}[%s])" $t.groupRead -}}
{{- $cross := printf "(%s unless on(source_zone, destination_zone) label_replace(%s, \"destination_zone\", \"$1\", \"source_zone\", \"(.+)\"))" $seen $seen -}}
{{- $both := printf "(%s and on (node) label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.+)\") and on (node) label_replace(%s, \"node\", \"$1\", \"destination_node\", \"(.+)\"))" $up $cross $cross -}}
{{- $prev := printf "group by (%s) (last_over_time(kconmon:pair_down:bool[%s]))" $pairs $t.gapBridge -}}
{{- $live := printf "label_replace(%s, \"source_node\", \"$1\", \"node\", \"(.+)\")" $up -}}
{{- $terms := list -}}
{{- range $proto := list "tcp" "icmp" -}}
{{- if (get $root.Values.config.checkers $proto).enabled -}}
{{- $m := printf "%s_%s_results_total" $root.Values.config.metricsPrefix $proto -}}
{{- $fail := printf "%s{result=\"fail\"}[%s]" $m (include "kconmon-ng.rules.duration" (mul 3 $t.resolutionMs)) -}}
{{- /* A single failed-counter sample cannot prove it was steady.
       Keep the preceding maximum too, so a reset into a flat positive
       count cannot look like the tail of a recovery. */ -}}
{{- $prior := printf "%s{result=\"fail\"}[%s]" $m $t.fast -}}
{{- $terms = append $terms (printf "(sum by (%s) (irate(%s{result=\"success\"}[%s])) <= bool 0) + (sum by (%s) (max_over_time(%s) - min_over_time(%s) + (count_over_time(%s) < bool 3)) > bool 0)" $pairs $m (include "kconmon-ng.rules.duration" (mul 2 $t.resolutionMs)) $pairs $prior $fail $fail) -}}
{{- end -}}
{{- end -}}
{{- /* A missing old pair contributes 1. Include new pairs too. */ -}}
{{- $ok := printf "(max((%s) or on (%s) %s) == 0 unless on () (%s unless on (source_node) %s) unless on () (%s == 4 unless on (node) %s))" (join " + " $terms) $pairs $prev $prev $live (include "kconmon-ng.levels.owner" $root) $both -}}
{{- $tail = printf "(%s unless on () %s)" $tail $ok -}}
{{- end -}}
{{- with $tail -}}
{{- $z = printf "(%s or (max(%s) or vector(0)) and on () %s)" $z (include "kconmon-ng.group.crossShares" $root) . -}}
{{- end -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson).enabled -}}
{{- include "kconmon-ng.compact" (printf "%s unless on () (%s and on () %s)" $z (include "kconmon-ng.group.suppCross" (list $root "cluster" $b.for)) (include "kconmon-ng.group.winsGate" (list $root "zone" (index . 1)))) -}}
{{- else -}}
{{- include "kconmon-ng.compact" $z -}}
{{- end -}}
{{- end -}}

{{/* Keep a split visible from both ends even if one direction cannot
     be scraped. Do the reverse projection once here, before the pair
     alerts fold the two paths into one series. */}}
{{- define "kconmon-ng.group.zoneRecord" -}}
{{- $pairs := index . 0 -}}
{{- $yes := printf "group by (source_zone, destination_zone) (%s)" $pairs -}}
group by (source_zone, destination_zone) (
  {{ $yes }} or label_replace(label_replace(label_replace({{ $yes }}, "z", "$1", "source_zone", "(.+)"),
    "source_zone", "$1", "destination_zone", "(.+)"), "destination_zone", "$1", "z", "(.+)"))
or 0 * group by (source_zone, destination_zone) ({{ index . 1 }})
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.alerts.groupCluster.records" -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . }}
{{- $cnd := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson }}
{{- $zp := include "kconmon-ng.prometheusRule.zonePartition" . | fromJson }}
{{- if and $cnd.enabled $pv }}
{{/* ClusterNetworkDown's strict condition and hold bar, 1 or 0 at every evaluation: the latch and every
     lower alert read their history through kconmon-ng.rec instead of computing the pair picture again.
     Here and not in kconmon-verdicts: they read its pair records. */}}
- record: kconmon:cluster_nodes:count
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.group.clusterNRecord" $) | nindent 4 }}
- record: kconmon:cluster_down:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or vector(0)" (include "kconmon-ng.group.cluster" (list $))) | nindent 4 }}
- record: kconmon:cluster_down_hold:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or vector(0)" (include "kconmon-ng.group.clusterHold" (list $))) | nindent 4 }}
{{- end }}
{{- if and $zp.enabled $pv }}
{{- $pz := include "kconmon-ng.group.pairs" (list $ "{source_zone!=\"\",destination_zone!=\"\"}" "plain") }}
{{/* ZonePartition's strict condition and hold bar per zone pair, write zero only for
     measured pairs. On a scrape gap, held verdicts can reintroduce a stale
     healthy reverse path. Let group.cond retain the last decision then. */}}
- record: kconmon:zone_split:bool
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.group.zoneRecord" (list (include "kconmon-ng.group.zonePairs" (list $ "held")) $pz)) | nindent 4 }}
- record: kconmon:zone_split_hold:bool
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.group.zoneRecord" (list (include "kconmon-ng.group.zonePairs" (list $ "held" "hold")) $pz)) | nindent 4 }}
{{/* Keep the latch on the ordered pair until after evaluating the hold.
     Either end can be the only scraped side. Retain zeroes for zones with
     no split, so an earlier split cannot satisfy a later D window. */}}
- record: kconmon:node_zone_cut:state
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.group.nodeZoneCut" $) | nindent 4 }}
{{- end }}
{{- if and $cnd.enabled $zp.enabled $pv }}
- record: kconmon:cluster_down_within:bool
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.group.withinRecord" $) | nindent 4 }}
- record: kconmon:cluster_down_wins:bool
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.group.winsRecord" $) | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.groupCluster.alerts" -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . }}
{{- $cnd := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson }}
{{- $zp := include "kconmon-ng.prometheusRule.zonePartition" . | fromJson }}
{{- with $cnd }}
{{- if and .enabled $pv }}
{{- /* The lists read the held verdicts, so a Prometheus gap does not print an empty list; the nodes are
       those past the hold bar, which holds the alert as well as the strict share. */}}
{{- $nodes := include "kconmon-ng.compact" (include "kconmon-ng.group.clusterNodes" (list $ "held" "hold")) }}
{{- $pd := include "kconmon-ng.compact" (include "kconmon-ng.group.pairs" (list $ "" "held")) }}
{{- /* With no node past the hold bar and one source the controller still hears, the controller arm's view:
       its lost agents, and that source as the node to start with. */}}
{{- $lp := include "kconmon-ng.group.lostPage" $ }}
{{- $lostOn := include "kconmon-ng.compact" (printf "label_replace(%s, \"destination_node\", \"$1\", \"node\", \"(.*)\")" $lp) }}
{{- $ap := include "kconmon-ng.compact" (include "kconmon-ng.group.armPairs" (list $ $lp)) }}
{{- $src := printf "group by (source_node) (%s)" $ap }}
{{- $nq := printf "{{ $n := query `%s` }}{{ $src := query `%s` }}{{ $one := and (not $n) (eq (len $src) 1) }}{{ if $one }}{{ $n = query `%s` }}{{ end }}{{ $n = $n | sortByLabel \"destination_node\" }}" $nodes $src $lostOn }}
- alert: ClusterNetworkDown
  expr: |-
    {{- include "kconmon-ng.group.cndExpr" (list $ (include "kconmon-ng.group.tail" (list $ 3))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "clusterNetworkDown" "rule" . "scope" "cluster") | nindent 4 }}
  annotations:
    summary: {{ printf "%sCluster network down{{ if $one }}{{ range $src }}, view from one node, start with {{ .Labels.source_node }}{{ end }}: {{ range query `avg(%s)` }}{{ .Value | humanizePercentage }}{{ end }} of its pairs{{ else }}: {{ range query `avg(%s)` }}{{ .Value | humanizePercentage }}{{ end }} of pairs{{ end }}, {{ len $n }} nodes{{ if and $n (le (len $n) 5) }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.destination_node }}{{ end }}{{ end }}" $nq $ap $pd | quote }}
    nodes: {{ printf "%s{{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.destination_node }}{{ end }}" $nq | quote }}
    description: >-
      Most of the cluster cannot reach these nodes. Check the CNI and its last rollout, the overlay, the
      core switches. A view from one node: the pod network is down on the others, or that node is cut off.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "ClusterNetworkDown" }}
{{- end }}
{{- end }}
{{- with $zp }}
{{- if and .enabled $pv }}
{{- $pairs := include "kconmon-ng.compact" (include "kconmon-ng.group.cond" (list $ "zone")) }}
{{- /* Each unordered zone pair once (both ways split, or one way with the other unmeasured); the summary
       names three and counts the rest (string lengths count: templates have no arithmetic). */}}
{{- $each := "{{ range $p := $zp }}{{ $rev := false }}{{ range $q := $zp }}{{ if and (eq $q.Labels.source_zone $p.Labels.destination_zone) (eq $q.Labels.destination_zone $p.Labels.source_zone) }}{{ $rev = true }}{{ end }}{{ end }}{{ if or (not $rev) (lt $p.Labels.source_zone $p.Labels.destination_zone) }}" }}
{{- /* Through its tail the condition is empty: then the zone pair with the largest share left, the
       alert's value, plus that pair turned round, so the loop prints it once and in zone order, as a
       split both ways printed it. */}}
{{- $top := printf "topk(1, %s)" (include "kconmon-ng.group.crossShares" $) }}
{{- $left := include "kconmon-ng.compact" (printf "%s or label_replace(label_replace(label_replace(%s, \"zone\", \"$1\", \"source_zone\", \"(.*)\"), \"source_zone\", \"$1\", \"destination_zone\", \"(.*)\"), \"destination_zone\", \"$1\", \"zone\", \"(.*)\")" $top $top) }}
{{- $zpq := printf "{{ $zp := query `%s` }}{{ if not $zp }}{{ $zp = query `%s` }}{{ end }}{{ $zp = $zp | sortByLabel \"destination_zone\" | sortByLabel \"source_zone\" }}" $pairs $left }}
- alert: ZonePartition
  expr: |-
    {{- include "kconmon-ng.group.zpExpr" (list $ (include "kconmon-ng.group.tail" (list $ 4))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "zonePartition" "rule" . "scope" "zones") | nindent 4 }}
  annotations:
    {{- /* One line per unordered zone pair: a pair split both ways is printed once. */}}
    summary: {{ printf "%s{{ $c := \"\" }}{{ $more := \"\" }}%s{{ if lt (len $c) 3 }}{{ if $c }}, {{ end }}{{ $p.Labels.source_zone }} ↔ {{ $p.Labels.destination_zone }}{{ $c = print $c \"x\" }}{{ else }}{{ $more = print $more \"x\" }}{{ end }}{{ end }}{{ end }}{{ if $more }} +{{ len $more }} more{{ end }} split: {{ $value | humanizePercentage }} of cross-zone pairs down" $zpq $each | quote }}
    zones: {{ printf "%s{{ $c := \"\" }}%s{{ if $c }}, {{ end }}{{ $p.Labels.source_zone }} ↔ {{ $p.Labels.destination_zone }}{{ $c = \"x\" }}{{ end }}{{ end }}" $zpq $each | quote }}
    description: >-
      Nodes in these zones cannot reach each other. Check the links, routes and firewalls between the
      zones.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "ZonePartition" }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.group.nodeZoneCut" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $members := printf `group by (destination_node, destination_zone) (last_over_time(kconmon:pair_down:bool{destination_zone!=""}[%s]))` $t.gapBridge -}}
{{- $cut := printf "(2 * (max_over_time(kconmon:zone_split_hold:bool[%s:%s]) == 1 and on (source_zone, destination_zone) %s) or max_over_time(kconmon:zone_split:bool[%s:%s]) == 1)" $t.groupRead $t.evaluationInterval (include "kconmon-ng.group.armed" (list . "zone")) $t.groupRead $t.evaluationInterval -}}
max by (node) (label_replace(
  ({{ $members }} * on (destination_zone) group_left
    max by (destination_zone) ({{ $cut }})
  or 0 * {{ $members }}), "node", "$1", "destination_node", "(.+)"))
{{- end -}}
