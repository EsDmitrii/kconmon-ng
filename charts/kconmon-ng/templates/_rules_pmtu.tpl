{{/* PathMTUBlackHole, NodePathMTUBlackHole, ZonePathMTUBlackHole. */}}

{{/* The pathMtuBlackHole block over its defaults, as JSON: it drives NodePathMTUBlackHole,
     PathMTUBlackHole and ZonePathMTUBlackHole. */}}
{{- define "kconmon-ng.prometheusRule.pathMtuBlackHole" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.pathMtuBlackHole "defaults" (dict "enabled" true "threshold" 0.5 "sustainedThreshold" 0.1 "nodeShare" 0.5 "zoneShare" 0.5 "sizeOutlier" true "for" "5m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{/* "true" while the PMTU alerts render ($); "pairs" too while they read per-pair series. */}}
{{- define "kconmon-ng.pmtu.on" -}}
{{- if and (include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson).enabled .Values.config.checkers.pmtu.enabled }}true{{ end -}}
{{- end -}}

{{- define "kconmon-ng.pmtu.pairs" -}}
{{- if and (include "kconmon-ng.pmtu.on" .) (ne (toString .Values.agent.metrics.detail) "zone-only") }}true{{ end -}}
{{- end -}}

{{/* kconmon:pair_pmtu_blackhole:ratio ($): per pair with a PMTU verdict in 30m, the failed share of
     full-size probes where it makes a black hole, else 0. Counters only: an unreachable probe counts
     nothing and deletes pmtu_bytes, so a size gauge in the condition would resolve the alert while the
     peer is down and page again when it is back; a reduced path (ICMP frag-needed came back) counts as
     success and never pages. The second arm is the ECMP case: each probe dials a fresh source port, so
     one bad next hop of N fails about 1/N of probes for good; the floor of two losses in 30m is for
     windows with few probes, where a single loss alone reads above sustainedThreshold. The same arm
     keeps the 30m verdict of a pair with no result in 10m: an unreachable pair is not a fixed one.
     No starvation guard, unlike the other pair records: a starved source counts nothing either, and
     a burst under the window would resolve a firing alert and page it again. A fixed full hole
     (pmtu.fixed) writes 0 at once instead of draining the 10m arm: the record reads its own last 10m,
     because "three passed" alone also holds for an ECMP hole between its failures, and its last 30m
     while the last 10m hold at most two failures, so a stray failure after the fix clears too; an ECMP
     hole fails more often than that, and a run of ten failures in it is not remembered longer. A source
     that left the cluster (pmtu.gone) has no verdict: its counters would hold every arm for up to 30m,
     while a hung source stays lost and keeps them. */}}
{{- define "kconmon-ng.pmtu.pairRecord" -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $b := include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson -}}
{{- $fail := printf "%s_pmtu_results_total{result=\"fail\"}" $p -}}
{{- $all := printf "%s_pmtu_results_total" $p -}}
{{- $by := "sum by (source_node, destination_node, source_zone, destination_zone)" -}}
{{- $k := "(source_node, destination_node, source_zone, destination_zone)" -}}
{{- $on := printf "and on %s" $k -}}
{{- $ivMs := int64 (ceil (divf (include "kconmon-ng.durationNanos" .Values.config.checkers.pmtu.interval | float64) 1000000.0)) -}}
{{- /* A pair younger than 30m has less than 30m of probes in the share's window, so a few failures read as a large share. Its denominator is floored at the probes of a full window; a pair that was there 30m ago, a hung one included, is read as it is. Counts, not rates: vmalert divides a rate by the time the samples cover. */ -}}
{{- $iall := printf "%s (increase(%s[30m]))" $by $all -}}
{{- $den := printf "((%s + on %s clamp_min(%v - (%s unless on %s %s (%s offset 30m)), 0)) or %s)" $iall $k (divf 1800000.0 (float64 $ivMs)) $iall $k $by $all $iall -}}
{{- $sus := printf "%s (increase(%s[30m])) / on %s %s > %v\n%s %s (increase(%s[30m])) >= 2" $by $fail $k $den (float64 $b.sustainedThreshold) $on $by $fail -}}
{{- $a1 := printf "%s (rate(%s[10m])) / %s (rate(%s[10m])) > %v" $by $fail $by $all (float64 $b.threshold) -}}
{{- /* Both sustained cases use the same 30m verdict. Reject only a pair
       with recent results but no failures, so the expensive young-pair
       denominator is evaluated once even when the path is unreachable. */ -}}
{{- $healthy := printf "(%s (increase(%s[10m])) > 0 unless on %s %s (increase(%s[10m])) > 0)" $by $all $k $by $fail -}}
{{- $zero := printf "0 * (%s (increase(%s[30m])) > 0)" $by $all -}}
{{- $long := printf "max_over_time(kconmon:pair_pmtu_blackhole:ratio[30m]) >= 0.95 unless on %s %s (increase(%s[10m])) >= 3" $k $by $fail -}}
{{- $fixed := include "kconmon-ng.pmtu.fixed" (list . $fail $all $by $k "max_over_time(kconmon:pair_pmtu_blackhole:ratio[10m])" $long) -}}
0 * ({{ $fixed }})
or
(
{{ $a1 }}
or
{{ $sus }}
unless on {{ $k }} {{ $healthy }}
)
unless on (source_node) label_replace({{ include "kconmon-ng.pmtu.gone" . }}, "source_node", "$1", "node", "(.*)")
unless on (destination_node) label_replace({{ include "kconmon-ng.pmtu.deleted" . }}, "destination_node", "$1", "node", "(.*)")
or
{{ $zero }}
{{- end -}}

{{/* The nodes that left the cluster ($), {node}: reported by the controller within 30m, not registered or
     lost within gapBridge (departed, absent, not_expected, or no Node), while it reports presence at all.
     Controller silence cannot establish or reverse a departure. A replacement during rollout is
     back before it counts. A planned reboot of a destination must not cut its source. */}}
{{- define "kconmon-ng.pmtu.gone" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $a := printf "%s_node_agent{external=\"false\"" .Values.config.metricsPrefix -}}
{{- /* node_agent emits all states together, including explicit zeros.
       For existence alone one state witnesses each scrape, even across
       leader changes. Only the value test needs both registered and lost. */ -}}
{{- $seen := printf "%s,state=\"registered\"}" $a -}}
{{- /* Remember the last classification while the controller cannot speak.
       A later controller outage must not revive the source's retained counters. */ -}}
last_over_time((
  (max by (node) (max_over_time({{ $a }},state=~"registered|lost"}[{{ $t.gapBridge }}]))
   or 0 * group by (node) (last_over_time({{ $seen }}[30m])))
  and on () group(last_over_time({{ $seen }}[{{ $t.gapBridge }}]))
)[30m:{{ $t.evaluationInterval }}]) == 0
{{- end -}}

{{/* The nodes whose Node was deleted ($), {node}: they had a presence series within 30m and none within
     gapBridge, while the controller reports presence at all. A drained and removed destination: its pairs
     get no results, and the 30m verdict they hold would page once the node's own alert is over. A
     planned reboot keeps the Node and its series (departed), so a reboot of a destination is not cut. */}}
{{- define "kconmon-ng.pmtu.deleted" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $a := printf "%s_node_agent{external=\"false\",state=\"registered\"}" .Values.config.metricsPrefix -}}
last_over_time((
  0 * (group by (node) (last_over_time({{ $a }}[30m])) unless on (node) group by (node) (last_over_time({{ $a }}[{{ $t.gapBridge }}])))
  and on () group(last_over_time({{ $a }}[{{ $t.gapBridge }}]))
)[30m:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* A PMTU hole that failed every probe is fixed (list $ FAIL ALL BY ON MEMORY [LONG]): three probes or
     more and no failure within three probe intervals plus a resolution and an evaluation, while MEMORY
     (the failed share at its highest over the last 10m) read a full hole, or the condition LONG holds.
     An ECMP share stays under it, so its clean runs never clear it; MEMORY empty: no such condition. */}}
{{- define "kconmon-ng.pmtu.fixed" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $passes := 3 -}}
{{- $iv := int64 (ceil (divf (include "kconmon-ng.durationNanos" $root.Values.config.checkers.pmtu.interval | float64) 1000000.0)) -}}
{{- $w := include "kconmon-ng.rules.duration" (add (mul $passes $iv) $t.resolutionMs $t.evaluationIntervalMs) -}}
{{- $by := index . 3 -}}
{{- $on := index . 4 -}}
{{- $mem := index . 5 -}}
{{- $long := "" -}}
{{- if gt (len .) 6 }}{{ $long = index . 6 }}{{ end -}}
{{ $by }} (increase({{ index . 2 }}[{{ $w }}])) >= {{ $passes }} unless {{ $by }} (increase({{ index . 1 }}[{{ $w }}])) > 0{{ if $mem }} and{{ with $on }} on {{ . }}{{ end }} ({{ $mem }} >= 0.95{{ if $long }} or {{ $long }}{{ end }}){{ end }}
{{- end -}}

{{/* The zone pairs in a PMTU black hole ($): zoneShare of their probed pairs or more failing, from two
     sources or more towards two destinations or more (one node's black hole is the node's), the share
     as the value. */}}
{{- define "kconmon-ng.pmtu.zones" -}}
{{- $r := include "kconmon-ng.rec" (list . "kconmon:pair_pmtu_blackhole:ratio{source_zone!=\"\",destination_zone!=\"\"}") -}}
{{- /* Only the share needs the nonempty-zone filter. Both cardinality
       tests match that share on the exact same pair of zone labels. */ -}}
{{- $pairs := include "kconmon-ng.rec" (list . "kconmon:pair_pmtu_blackhole:ratio") -}}
{{- $by := "count by (source_zone, destination_zone)" -}}
{{- $b := include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson -}}
(avg by (source_zone, destination_zone) ({{ $r }} > bool 0) >= {{ float64 $b.zoneShare }} and {{ $by }} (count by (source_zone, destination_zone, source_node) ({{ $pairs }} > 0)) >= 2 and {{ $by }} (count by (source_zone, destination_zone, destination_node) ({{ $pairs }} > 0)) >= 2)
{{- end -}}

{{/* The sources in a PMTU black hole ($), {source_node}: nodeShare of their probed pairs or more failing,
     two at least (one bad path is the path's, also on a node with two peers), the share as the value;
     pairs in a zone pair's black hole now or within the pair verdict's 10m tail left out. */}}
{{- define "kconmon-ng.pmtu.nodes" -}}
{{- $b := include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson -}}
{{- $x := printf "(%s unless on (source_zone, destination_zone) (%s or %s))" (include "kconmon-ng.rec" (list . "kconmon:pair_pmtu_blackhole:ratio")) (include "kconmon-ng.pmtu.zones" .) (include "kconmon-ng.pmtu.held" (list . "kconmon:pmtu_zone_blackhole:ratio")) -}}
((count by (source_node) ({{ $x }} > 0) >= 2) / count by (source_node) ({{ $x }}) >= {{ float64 $b.nodeShare }})
{{- end -}}

{{/* The size arm of NodePathMTUBlackHole ($), {source_node}: the node's paths carry less than the usual
     probe size of its zone (the median over the zone's sources of their largest pmtu_probe_bytes) on
     every probe of the last three, nodeShare of its probed pairs or more and two at least, the share as
     the value. A black-holed pair is below too (pmtu_bytes is the size that still crossed). Zone pairs
     with zoneShare of their pairs below, from two sources or more with most of their pairs there below,
     are a site's, a link's or a zone's configuration, not the node's: one node is half a two-node zone,
     and its inbound paths are half the pairs of a cluster of four.
     A gap reads the last size within gapBridge. */}}
{{- define "kconmon-ng.pmtu.size" -}}
{{- $b := include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson -}}
{{- $r := include "kconmon-ng.pmtu.sizeReads" . | fromJson -}}
{{- $sz := printf "(%s and %s)" $r.size $r.probed -}}
{{- $x := printf "(%s < bool on (source_zone) group_left () %s)" $sz $r.ref -}}
{{- $y := printf "(%s unless on (source_zone, destination_zone) (avg by (source_zone, destination_zone) (%s) >= %v and count by (source_zone, destination_zone) (avg by (source_zone, destination_zone, source_node) (%s) > 0.5) >= 2))" $x $x (float64 $b.zoneShare) $x -}}
{{- $set := printf "(avg by (source_node, source_zone) (%s) >= %v and sum by (source_node, source_zone) (%s) >= 2)" $y (float64 $b.nodeShare) $y -}}
{{- /* A singleton site's only paths may all reach the other sites' configured MTUs. */ -}}
{{- $dest := printf "label_replace(%s, \"destination_zone\", \"$1\", \"source_zone\", \"(.*)\")" $r.ref -}}
{{- $single := printf "count by (source_zone) (group by (source_zone,source_node) (last_over_time(%s_pmtu_probe_bytes[%s]))) == 1" .Values.config.metricsPrefix (include "kconmon-ng.rules.timing" . | fromJson).gapBridge -}}
max by (source_node) ({{ $set }} unless (min by (source_node,source_zone) ({{ $r.size }} >= bool on (destination_zone) group_left () {{ $dest }}) == 1 and on (source_zone) {{ $single }}))
{{- end -}}

{{/* The size arm's reads ($), as JSON: size, per pair the largest pmtu_bytes of the last three probes
     (three probe intervals plus a resolution and an evaluation); ref, per source zone the median of
     its sources' largest pmtu_probe_bytes; probed, the pairs with three probes or more in 10m (or in
     the three probes' window when it is longer), so that after a hang or on a new series one probe
     does not read as three, while a scrape gap, which holds no probe, keeps the older ones. */}}
{{- define "kconmon-ng.pmtu.sizeReads" -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $iv := int64 (ceil (divf (include "kconmon-ng.durationNanos" .Values.config.checkers.pmtu.interval | float64) 1000000.0)) -}}
{{- $w3 := add (mul 3 $iv) $t.resolutionMs $t.evaluationIntervalMs -}}
{{- $w := include "kconmon-ng.rules.duration" $w3 -}}
{{- dict "size" (printf "max by (source_node, destination_node, source_zone, destination_zone) (max_over_time(%s_pmtu_bytes[%s]) or last_over_time(%s_pmtu_bytes[%s]))" $p $w $p $t.gapBridge) "ref" (printf "quantile by (source_zone) (0.5, max by (source_node, source_zone) (last_over_time(%s_pmtu_probe_bytes[%s])))" $p $t.gapBridge) "probed" (printf "sum by (source_node, destination_node, source_zone, destination_zone) (increase(%s_pmtu_results_total[%s])) >= 3" $p (include "kconmon-ng.rules.duration" (max 600000 $w3))) | toJson -}}
{{- end -}}

{{/* "true" while the size arm renders ($): sizeOutlier on and per-pair gauges read. */}}
{{- define "kconmon-ng.pmtu.sizeOn" -}}
{{- if and (include "kconmon-ng.pmtu.pairs" .) (include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson).sizeOutlier }}true{{ end -}}
{{- end -}}

{{/* A PMTU set record of kconmon-alerts held over the pair verdict's 10m tail (list $ "<record>"): a
     lower alert stays quiet while the paths of an upper hole recover one at a time, and over a step the
     upper set missed. */}}
{{- define "kconmon-ng.pmtu.held" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
max_over_time({{ index . 1 }}[10m:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.alerts.pmtu.alerts" -}}
{{- $pt := include "kconmon-ng.rules.timing" . | fromJson }}
{{- with include "kconmon-ng.prometheusRule.pathMtuBlackHole" . | fromJson }}
{{- if include "kconmon-ng.pmtu.on" $ }}
{{- $over := include "kconmon-ng.group.overGroups" (list $ .for) }}
{{- if include "kconmon-ng.pmtu.pairs" $ }}
{{- /* At the onset of a zone pair's hole each source's pair verdicts form at its own probe phase, up to a
       probe interval apart; the first source's alone reads as that node's or those pairs' hole until the
       second source's land and the zone set holds them. Never above the 5m default: from a resolution
       of minutes one scrape carries every source's first failures. */}}
{{- $pmtuFloor := min 300000 (add (int64 (ceil (divf (include "kconmon-ng.durationNanos" $.Values.config.checkers.pmtu.interval | float64) 1000000.0))) $pt.resolutionMs $pt.evaluationIntervalMs) }}
{{- if lt (include "kconmon-ng.rules.ms" (list "prometheusRule.pathMtuBlackHole.for" .for) | int64) $pmtuFloor }}
{{- fail (printf "prometheusRule.pathMtuBlackHole.for (%v) is under %s, config.checkers.pmtu.interval (%v) + resolution (%s) + evaluationInterval (%s): at the start of a black hole between zones the pairs of one source fail up to a probe interval before the others, and NodePathMTUBlackHole or PathMTUBlackHole would page before ZonePathMTUBlackHole holds them. Set for to %s or more." .for (include "kconmon-ng.rules.duration" $pmtuFloor) $.Values.config.checkers.pmtu.interval $pt.resolution $pt.evaluationInterval (include "kconmon-ng.rules.duration" $pmtuFloor)) }}
{{- end }}
{{/* The zone and node sets, so the lower PMTU alerts can hold them; the node set reads the zone one. */}}
- record: kconmon:pmtu_zone_blackhole:ratio
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.pmtu.zones" $) | nindent 4 }}
{{- $nodes := include "kconmon-ng.pmtu.nodes" $ }}
{{- if include "kconmon-ng.pmtu.sizeOn" $ }}{{ $nodes = printf "%s or %s" $nodes (include "kconmon-ng.pmtu.size" $) }}{{ end }}
- record: kconmon:pmtu_node_blackhole:ratio
  expr: |-
    {{- include "kconmon-ng.compact" $nodes | nindent 4 }}
- alert: NodePathMTUBlackHole
  expr: |-
    {{- /* No quiet after NodeLost or NodeNetworkDown: an unreachable probe writes no counter, so an
           outage builds no verdict, and the pair record keeps the verdict of a pair with no result. */}}
    {{- $npmtu := printf "max by (node) (label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.*)\"))" $nodes }}
    {{- if $over }}{{ $npmtu = printf "%s unless on () (%s)" $npmtu $over }}{{ end }}
    {{- include "kconmon-ng.compact" $npmtu | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "pathMtuBlackHole" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    summary: >-
      {{- if include "kconmon-ng.pmtu.sizeOn" $ }}
      {{- /* The first arm's text while it holds for the node, else the size arm's numbers. */}}
      {{- $r := include "kconmon-ng.pmtu.sizeReads" $ | fromJson }}
      {{- $below := printf "%s < on (source_zone) group_left () %s" $r.size $r.ref }}
      {{ printf "{{ $node := $labels.node }}{{ $first := false }}{{ $zone := \"\" }}{{ range query `%s` }}{{ if eq .Labels.source_node $node }}{{ $first = true }}{{ end }}{{ end }}{{ $node }}: {{ if $first }}path MTU black hole, {{ $value | humanizePercentage }} of peers{{ else }}path MTU {{ range query `min by (source_node, source_zone) (%s)` }}{{ if eq .Labels.source_node $node }}{{ .Value }}{{ $zone = .Labels.source_zone }}{{ end }}{{ end }}, fleet {{ range query `%s` }}{{ if eq .Labels.source_zone $zone }}{{ .Value }}{{ end }}{{ end }}, {{ range query `count by (source_node) (%s)` }}{{ if eq .Labels.source_node $node }}{{ .Value }}{{ end }}{{ end }} of {{ range query `count by (source_node) (%s)` }}{{ if eq .Labels.source_node $node }}{{ .Value }}{{ end }}{{ end }} paths{{ end }}" (include "kconmon-ng.compact" (include "kconmon-ng.pmtu.nodes" $)) (include "kconmon-ng.compact" $below) (include "kconmon-ng.compact" $r.ref) (include "kconmon-ng.compact" $below) (include "kconmon-ng.compact" $r.size) }}
      {{- else }}
      {{`{{ $labels.node }}: path MTU black hole, {{ $value | humanizePercentage }} of peers`}}
      {{- end }}
    description: >-
      Full-size packets from the node vanish without ICMP frag-needed. Check its MTU against the CNI overhead.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodePathMTUBlackHole" }}
- alert: PathMTUBlackHole
  expr: |-
    {{- $e := printf "%s > 0 unless on (source_node) (%s or %s) unless on (source_zone, destination_zone) (%s or %s)" (include "kconmon-ng.rec" (list $ "kconmon:pair_pmtu_blackhole:ratio")) (include "kconmon-ng.pmtu.nodes" $) (include "kconmon-ng.pmtu.held" (list $ "kconmon:pmtu_node_blackhole:ratio")) (include "kconmon-ng.pmtu.zones" $) (include "kconmon-ng.pmtu.held" (list $ "kconmon:pmtu_zone_blackhole:ratio")) }}
    {{- if $over }}{{ $e = printf "%s unless on () (%s)" $e $over }}{{ end }}
    {{- include "kconmon-ng.compact" (include "kconmon-ng.pair.canon" (list $ $e "node" "30m")) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "pathMtuBlackHole" "rule" . "scope" "pair") | nindent 4 }}
  annotations:
    summary: >-
      {{ include "kconmon-ng.pair.direction" (list $ "kconmon:pair_pmtu_blackhole:ratio" ">0" "node") }}{{`: path MTU black hole, {{ $value | humanizePercentage }} of probes`}}
    description: >-
      Full-size packets on this path vanish without ICMP frag-needed. Compare interface MTUs with the CNI overhead.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "PathMTUBlackHole" }}
{{- end }}
{{- /* Per zone pair: from the pair record where per-pair series exist, else from the zone family
       (agent.metrics.detail=zone-only, or a relabel that drops the pairs), which never doubles it. */}}
{{- $zf := printf "%s_zone_pmtu_results_total" $.Values.config.metricsPrefix }}
{{- $zfail := printf "%s_zone_pmtu_results_total{result=\"fail\"}" $.Values.config.metricsPrefix }}
{{- $zby := "sum by (source_zone, destination_zone)" }}
- alert: ZonePathMTUBlackHole
  expr: |-
    {{- /* Younger than 30m the window holds fewer probes than a full one: the denominator is floored at the last 10m's rate over 30m (a hung source's lower rate never raises it). Counts, not rates: vmalert divides a rate by the time its samples cover. */}}
    {{- $zi := printf "%s (increase(%s[30m]))" $zby $zf }}
    {{- /* Scale each rate to a 30m count before summing. Summing small rates first can
           round a 36/360 share just above 10% depending on the order of the sources. */}}
    {{- $zden := printf "(%s + clamp_min(%s (rate(%s[10m]) * 1800) - %s, 0))" $zi $zby $zf $zi }}
    {{- $z := printf "(%s (rate(%s[10m])) / %s (rate(%s[10m])) > %v or %s (increase(%s[30m])) / %s > %v and %s (increase(%s[30m])) >= 2 and %s (increase(%s[10m])) > 0) unless count by (source_zone, destination_zone) (%s_pmtu_results_total)" $zby $zfail $zby $zf (float64 .threshold) $zby $zfail $zden (float64 .sustainedThreshold) $zby $zfail $zby $zfail $.Values.config.metricsPrefix }}
    {{- /* The pair record's clear from the zone counters; no record exists here to remember the full hole. */}}
    {{- /* The pair record's 30m memory with its guard per pair averaged over the zone pair: three failed
           probes of a pair's last 10m are this share of them. */}}
    {{- $zshare := printf "%s (rate(%s[10m])) / %s (rate(%s[10m]))" $zby $zfail $zby $zf }}
    {{- $zlong := printf "max_over_time((%s)[30m:%s]) >= 0.95 unless %s >= %v" $zshare $pt.evaluationInterval $zshare (divf (mul 3 (int64 (ceil (divf (include "kconmon-ng.durationNanos" $.Values.config.checkers.pmtu.interval | float64) 1000000.0)))) 600000.0) }}
    {{- $zfixed := include "kconmon-ng.pmtu.fixed" (list $ $zfail $zf $zby "" (printf "max_over_time((%s (rate(%s[10m])) / %s (rate(%s[10m])))[10m:%s])" $zby $zfail $zby $zf $pt.evaluationInterval) $zlong) }}
    {{- $z = printf "%s unless (%s)" $z $zfixed }}
    {{- if include "kconmon-ng.pmtu.pairs" $ }}{{ $z = printf "%s or %s" (include "kconmon-ng.pmtu.zones" $) $z }}{{ end }}
    {{- if $over }}{{ $z = printf "(%s) unless on () (%s)" $z $over }}{{ end }}
    {{- include "kconmon-ng.compact" (include "kconmon-ng.pair.canon" (list $ $z "zone" "30m")) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "pathMtuBlackHole" "rule" . "scope" "zones") | nindent 4 }}
  annotations:
    summary: >-
      {{ if include "kconmon-ng.pmtu.pairs" $ }}{{ include "kconmon-ng.pair.direction" (list $ "kconmon:pmtu_zone_blackhole:ratio" "" "zone") }}{{ else }}{{ include "kconmon-ng.pair.zoneDirection" $z }}{{ end }}{{`: path MTU black hole, {{ $value | humanizePercentage }}`}}
    description: >-
      Full-size packets between the zones vanish without ICMP frag-needed. Check the inter-zone links' MTU.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "ZonePathMTUBlackHole" }}
    investigateUrl: >-
      /investigate?kind=zone-pair&scope={{`{{ $labels.source_zone }}`}}->{{`{{ $labels.destination_zone }}`}}
{{- end }}
{{- end }}
{{- end -}}
