{{/* TCPProbesFailingClusterWide, DNS and external targets. */}}

{{- define "kconmon-ng.prometheusRule.tcpProbesFailingClusterWide" -}}
{{- $b := include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.tcpProbesFailingClusterWide "defaults" (dict "enabled" true "threshold" 0.5 "holdThreshold" 0.4 "for" "2m" "severity" "warning" "labels" (dict))) | fromJson -}}
{{- if gt (float64 $b.holdThreshold) (float64 $b.threshold) -}}
{{- fail (printf "prometheusRule.tcpProbesFailingClusterWide.holdThreshold (%v) is above prometheusRule.tcpProbesFailingClusterWide.threshold (%v): it is the share a firing alert must stay above, so at most the share that raises it. Set it to %v or less." $b.holdThreshold $b.threshold $b.threshold) -}}
{{- end -}}
{{- toJson $b -}}
{{- end -}}

{{/* A record kconmon-alerts writes for TCPProbesFailingClusterWide, read in that group: (list $
     "<record>"). Its newest sample, as kconmon:node_down:bool's: a maximum would stretch a 60s break by
     an evaluation on top of the pair record's read, past the alert's for. Within gapBridge and an
     evaluation (vmalert reads its own records an evaluation late), a range and not a subquery: the
     three records are written at every evaluation where pair data exists, so a missing sample is a gap
     (a rule hole, the pairs unwritten) and reads as nothing new. */}}
{{- define "kconmon-ng.tcpWide.rec" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
last_over_time({{ index . 1 }}[{{ include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs) }}])
{{- end -}}

{{/* The pairs TCPProbesFailingClusterWide counts (list $ ["<explained nodes>"]): every pair with a
     TCP-only verdict, but those toward an agent that is not running or not registered
     (KconmonAgentsMissing's, one at a time or fleet-wide); with the second, those with an end in it too. */}}
{{- define "kconmon-ng.tcpWide.pairs" -}}
{{- $dst := include "kconmon-ng.pair.agentDown" (index . 0) -}}
{{- $src := "" -}}
{{- if gt (len .) 1 }}{{ $src = index . 1 }}{{ $dst = printf "(%s or %s)" $dst $src }}{{ end -}}
{{- include "kconmon-ng.pair.unlessEnds" (list (include "kconmon-ng.rec" (list (index . 0) "kconmon:pair_tcp_only_down:bool")) $src $dst) -}}
{{- end -}}

{{/* TCPProbesFailingClusterWide's strict condition (list $ "<share>" ["<explained nodes>"]): at least
     that share of the pairs fail TCP while pings answer, from two sources and towards two destinations at
     least, so one agent of a two-node cluster is not the cluster. */}}
{{- define "kconmon-ng.tcpWide.cond" -}}
{{- $pairs := include "kconmon-ng.tcpWide.pairs" (ternary (list (index . 0) (last .)) (list (index . 0)) (gt (len .) 2)) -}}
avg({{ $pairs }}) >= {{ float64 (index . 1) }} and on () count(count by (source_node) (({{ $pairs }}) == 1)) >= 2 and on () count(count by (destination_node) (({{ $pairs }}) == 1)) >= 2
{{- end -}}

{{/* The latch ($): the strict record held for the alert's for at some evaluation within twice the fast
     window and an evaluation, as the group alerts' (kconmon-ng.group.armed). */}}
{{- define "kconmon-ng.tcpWide.armed" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.tcpProbesFailingClusterWide" . | fromJson -}}
{{- $for := include "kconmon-ng.rules.duration" (max $t.recWindowMs (include "kconmon-ng.rules.ms" (list "prometheusRule.tcpProbesFailingClusterWide.for" $b.for) | int64)) -}}
max_over_time((min_over_time({{ include "kconmon-ng.tcpWide.rec" (list . "kconmon:tcp_wide:bool") }}[{{ $for }}:{{ $t.evaluationInterval }}]) == 1)[{{ include "kconmon-ng.rules.duration" (add (mul 2 $t.fastMs) $t.evaluationIntervalMs) }}:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* What a lower alert with for <own> stays quiet under (list $ "<own for>"): the strict record held for
     D = min(the alert's for, own for), or its hold bar while the latch is armed, as kconmon-ng.group.supp;
     "" while TCPProbesFailingClusterWide does not render. */}}
{{- define "kconmon-ng.tcpWide.supp" -}}
{{- $root := index . 0 -}}
{{- if (include "kconmon-ng.pair.on" $root | fromJson).wide -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.tcpProbesFailingClusterWide" $root | fromJson -}}
{{- $d := max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "prometheusRule.tcpProbesFailingClusterWide.for" $b.for) | int64) (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64)) -}}
min_over_time({{ include "kconmon-ng.tcpWide.rec" (list $root "kconmon:tcp_wide:bool") }}[{{ include "kconmon-ng.rules.duration" $d }}:{{ $t.evaluationInterval }}]) == 1 or ({{ include "kconmon-ng.tcpWide.rec" (list $root "kconmon:tcp_wide_hold:bool") }} == 1 and on () {{ include "kconmon-ng.tcpWide.armed" $root }})
{{- end -}}
{{- end -}}

{{/* The share of a destination's checkers the tail reads ($): half, or KconmonAgentUnresponsive's
     share where that is lower, so a destination left to that alert's bar is never one the tail lets
     go of. */}}
{{- define "kconmon-ng.tcpWide.bar" -}}
{{- $bar := 0.5 -}}
{{- if include "kconmon-ng.agent.unresponsiveOn" . -}}
{{- $bar = minf $bar (float64 (include "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" . | fromJson).threshold) -}}
{{- end -}}
{{- $bar -}}
{{- end -}}

{{/* A destination TCP fails to while pings answer ($), {destination_node}, on the tail's bar. */}}
{{- define "kconmon-ng.tcpWide.dest" -}}
avg by (destination_node) ({{ include "kconmon-ng.tcpWide.pairs" (list .) }}) >= {{ include "kconmon-ng.tcpWide.bar" . }}
{{- end -}}

{{/* The tail of a fired TCPProbesFailingClusterWide (list $ ["<window>"]): the destinations it covered,
     {destination_node} > 0 (measured or carried), now or at any evaluation of the window; "" while it
     does not render. A policy lifted one destination at a time, slower than the latch, leaves the last
     ones failing under the hold bar: they stay this alert's and not one KconmonAgentUnresponsive or
     TCPChecksFailing each. TCPChecksFailing's slow-window hold outlasts the verdict the tail ends on,
     so it reads the tail over the window its other explanations hold for. */}}
{{- define "kconmon-ng.tcpWide.tail" -}}
{{- $root := index . 0 -}}
{{- if (include "kconmon-ng.pair.on" $root | fromJson).wide -}}
{{- $r := include "kconmon-ng.tcpWide.rec" (list $root "kconmon:tcp_wide_tail:bool") -}}
{{- if gt (len .) 1 -}}
max_over_time({{ $r }}[{{ index . 1 }}:{{ (include "kconmon-ng.rules.timing" $root | fromJson).evaluationInterval }}]) > 0
{{- else -}}
{{ $r }} > 0
{{- end -}}
{{- end -}}
{{- end -}}

{{/* The target alert blocks over their defaults, as JSON. A 2.5.2 dnsChecksFailing or
     externalChecksFailing block keeps its threshold and for under --reuse-values with the same meaning:
     the share of failed probes, and how long the failure lasts before it pages. */}}
{{- define "kconmon-ng.prometheusRule.dnsChecksFailing" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.dnsChecksFailing "defaults" (dict "enabled" true "threshold" 0.05 "for" "3m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.dnsFailingClusterWide" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.dnsFailingClusterWide "defaults" (dict "enabled" true "for" "2m" "severity" "warning" "labels" (dict) "nodesShare" 0.5)) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.externalChecksFailing" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.externalChecksFailing "defaults" (dict "enabled" true "threshold" 0.1 "for" "3m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.externalTargetDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.externalTargetDown "defaults" (dict "enabled" true "for" "2m" "severity" "warning" "labels" (dict) "sourcesShare" 0.5 "minSources" 2)) -}}
{{- end -}}

{{/* A target family, (list $ "dns"|"external"), as JSON: its counter, the labels of one target, the
     per-node block, the cluster block and their keys. */}}
{{- define "kconmon-ng.target.kind" -}}
{{- $root := index . 0 -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- if eq (index . 1) "dns" -}}
{{- toJson (dict "metric" (printf "%s_dns_results_total" $p) "by" "host, resolver" "nodeKey" "dnsChecksFailing" "clusterKey" "dnsFailingClusterWide" "node" (include "kconmon-ng.prometheusRule.dnsChecksFailing" $root | fromJson) "cluster" (include "kconmon-ng.prometheusRule.dnsFailingClusterWide" $root | fromJson)) -}}
{{- else -}}
{{- toJson (dict "metric" (printf "%s_external_results_total" $p) "by" "target" "nodeKey" "externalChecksFailing" "clusterKey" "externalTargetDown" "node" (include "kconmon-ng.prometheusRule.externalChecksFailing" $root | fromJson) "cluster" (include "kconmon-ng.prometheusRule.externalTargetDown" $root | fromJson)) -}}
{{- end -}}
{{- end -}}

{{/* How long a node's failure must hold before it counts, in ms (list $ kind "node"|"cluster"): the
     block's for, and never less than the fast window + 60s + a resolution, the longest a 60 s outage
     keeps the ratio over the fast window up (spec 2.4: a break up to 60 s pages nothing). A node's hold
     outlasts the cluster's by a resolution and an evaluation while the cluster alert is on: the nodes
     cross their hold up to a resolution apart, and the cluster condition must be there first. */}}
{{- define "kconmon-ng.target.holdMs" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- $b := ternary $k.node $k.cluster (eq (index . 2) "node") -}}
{{- $key := printf "prometheusRule.%s.for" (ternary $k.nodeKey $k.clusterKey (eq (index . 2) "node")) -}}
{{- $h := max (include "kconmon-ng.rules.ms" (list $key $b.for) | int64) (add $t.fastMs 60000 $t.resolutionMs) -}}
{{- if and (eq (index . 2) "node") $k.cluster.enabled -}}
{{- $h = max $h (add (include "kconmon-ng.target.holdMs" (list (index . 0) (index . 1) "cluster") | int64) $t.resolutionMs $t.evaluationIntervalMs) -}}
{{- end -}}
{{- $h -}}
{{- end -}}

{{/* The failed share of each node's probes of one target over the fast window, {node, <target labels>}
     (list $ kind). With a third argument "measured", return only positive total probe rates
     so recovery requires evidence of traffic. node comes from source_node, so a scrape without
     the node relabel works too. The
     fail counter appears with the first failure; until then the share is 0, not absent, or the hold
     below would count only the evaluations since the failure began. A window without a probe reads 0,
     not NaN: MetricsQL drops NaN points, and the hold would then read the failed windows alone. A window
     without a sample reads nothing: MetricsQL's rate takes the sample before the window and reads such a
     scrape gap as 0, which a hold's subquery would count as an evaluation without failures. */}}
{{- define "kconmon-ng.target.ratio" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- $r := "sum by (node, %s) (label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.*)\"))" -}}
{{- $w := printf "%s[%s]" $k.metric $t.fast -}}
{{- $fail := printf "rate(%s{result=\"fail\"}[%s])" $k.metric $t.fast -}}
{{- $seen := printf "min_over_time(%s)" $w -}}
{{- /* MetricsQL can count a failure before the window. Two or more flat
       samples disprove a new failure. A lone sample after a scrape gap
       cannot establish recovery, so preserve the rate in that case. */ -}}
{{- if eq (index . 1) "dns" -}}
{{- $f := printf "%s{result=\"fail\"}[%s]" $k.metric $t.fast -}}
{{- $fail = printf "(%s and (max_over_time(%s) > min_over_time(%s) or count_over_time(%s) < 2))" $fail $f $f $f -}}
{{- end -}}
{{- if eq (index . 1) "external" -}}
{{- /* MetricsQL can use the point before the window. Require two scrapes of
       the same probe, matching all labels except result on both operands. */ -}}
{{- $seen = printf "ignoring (result) (count_over_time(%s) >= 2)" $w -}}
{{- $fail = printf "(%s and %s)" $fail $seen -}}
{{- end -}}
{{- $total := printf $r $k.by (printf "rate(%s) and %s" $w $seen) -}}
{{- if and (gt (len .) 2) (eq (index . 2) "measured") -}}
({{ $total }} > 0)
{{- else -}}
({{ printf $r $k.by (printf "%s or 0 * rate(%s)" $fail $w) }} / clamp_min({{ $total }}, 1e-9))
{{- end -}}
{{- end -}}

{{/* A node failing one target for a hold (list $ kind "<hold>"), with hysteresis: above the threshold at
     half the evaluations of the hold and above half of it at every one, so a ratio hovering at the
     threshold is one episode and a dip does not end it. */}}
{{- define "kconmon-ng.target.held" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- $ratio := include "kconmon-ng.target.ratio" (list (index . 0) (index . 1)) -}}
{{- $release := $ratio -}}
{{- if and (eq (index . 1) "external") (eq (len .) 4) (eq (index . 3) "rollout") -}}
{{- /* A rollout can leave two flat counter fragments in the same fast
       window. With failures from both pods but no measurable increment,
       keep this evaluation at zero for the majority, without treating it
       as a recovery in the release check. Measured successes still clear. */ -}}
{{- $half := include "kconmon-ng.rules.duration" (div $t.fastMs 2) -}}
{{- $before := printf "max_over_time(%s{pod!=\"\"}[%s] offset %s)" $k.metric $half $half -}}
{{- $after := printf "max_over_time(%s{pod!=\"\"}[%s])" $k.metric $half -}}
{{- $bad := printf "%s{pod!=\"\", result=\"fail\"}[%s]" $k.metric $half -}}
{{- $old := printf "(max_over_time(%s offset %s) > 0 unless on (source_node, target, pod) %s)" $bad $half $after -}}
{{- $new := printf "(max_over_time(%s) > 0 unless on (source_node, target, pod) %s)" $bad $before -}}
{{- $pods := printf "group by (node, target) (label_replace(%s and on (source_node, target) %s, \"node\", \"$1\", \"source_node\", \"(.*)\"))" $old $new -}}
{{- $measured := include "kconmon-ng.target.ratio" (list (index . 0) "external" "measured") -}}
{{- $release = printf "(%s unless (%s unless %s))" $ratio $pods $measured -}}
{{- end -}}
(avg_over_time(({{ $ratio }} > bool {{ float64 $k.node.threshold }})[{{ index . 2 }}:{{ $t.evaluationInterval }}]) >= 0.5 and min_over_time(({{ $release }} > bool {{ divf (float64 $k.node.threshold) 2 }})[{{ index . 2 }}:{{ $t.evaluationInterval }}]) == 1)
{{- end -}}

{{/* The DNS lookups of one scrape interval (list $ "<matcher>" <offset in ms>), {source_node, host,
     resolver}: the per-second increase between the interval's two samples. Every term of the DNS record
     sums these per interval, so Prometheus and vmalert count the same lookups whatever the phases. */}}
{{- define "kconmon-ng.target.interval" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $o := index . 2 | int64 -}}
sum by (source_node, host, resolver) (irate({{ (index . 0).Values.config.metricsPrefix }}_dns_results_total{{ index . 1 }}[{{ $t.fast }}]{{ if $o }} offset {{ include "kconmon-ng.rules.duration" $o }}{{ end }}))
{{- end -}}

{{/* kconmon:dns_failing:state read in kconmon-alerts ($), {node, host, resolver}: its newest sample within
     gapBridge and an evaluation, so the value written before a rule hole is still read after it. Zeros are
     written at every evaluation with data, so the newest is today's. */}}
{{- define "kconmon-ng.target.dnsState" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
max by (node, host, resolver) (last_over_time(kconmon:dns_failing:state[{{ include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs) }}]))
{{- end -}}

{{/* The same, only while a lookup of the series arrived within gapBridge, as the record's own carry: a
     crashlooping agent stops the lookups, the record ends a gapBridge after the last one, and the plain read
     would carry its last 2 a gapBridge more, to page a node whose failures are all history. */}}
{{- define "kconmon-ng.target.dnsNow" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
max by (node, host, resolver) (last_over_time(kconmon:dns_failing:state[{{ include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs) }}]) and on (node, host, resolver) label_replace(count_over_time({{ .Values.config.metricsPrefix }}_dns_results_total[{{ $t.gapBridge }}]), "node", "$1", "source_node", "(.*)"))
{{- end -}}

{{/* The nodes failing one target family for a hold (list $ kind "<hold>" ["<gate>"]), {node, <target
     labels>}: the hold, and for DNS the record's failing state, which sees the failures the hold cannot,
     unless the gate holds. */}}
{{- define "kconmon-ng.target.failing" -}}
{{- $held := include "kconmon-ng.target.held" . -}}
{{- if eq (index . 1) "dns" -}}
({{ $held }} or {{ include (ternary "kconmon-ng.target.dnsState" "kconmon-ng.target.dnsNow" (gt (len .) 4)) (index . 0) }} == 2{{ if gt (len .) 3 }}{{ with index . 3 }} unless on (host, resolver) {{ . }}{{ end }}{{ end }})
{{- else -}}
{{ $held }}
{{- end -}}
{{- end -}}

{{/* The nodes DNS is counted against ($), {node}: those with a registered agent (the nodes probing at
     all); while the controller exports nothing, the nodes reporting DNS. */}}
{{- define "kconmon-ng.target.population" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $reg := printf "max by (node) (last_over_time(%s_node_agent{state=\"registered\",external=\"false\"}[%s])) == 1" .Values.config.metricsPrefix $t.factBridge -}}
{{- printf "(%s or on () group by (node) (label_replace(rate(%s_dns_results_total[%s]), \"node\", \"$1\", \"source_node\", \"(.*)\")))" $reg .Values.config.metricsPrefix $t.fast -}}
{{- end -}}

{{/* The cluster gate of DNSChecksFailing ($): the pending form of DNSFailingClusterWide's count. While
     the share of the nodes resolving with this resolver that DNSFailingClusterWide needs fails more than
     half the threshold over K, a node's failure can still be the cluster's, so no node pages alone. ""
     while that alert is off. */}}
{{- define "kconmon-ng.target.gate" -}}
{{- $k := include "kconmon-ng.target.kind" (list . "dns") | fromJson -}}
{{- if $k.cluster.enabled -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $share := printf "sum by (source_node, host, resolver) (rate(%s_dns_results_total{result=\"fail\"}[5m])) / sum by (source_node, host, resolver) (rate(%s_dns_results_total[5m]))" $p $p -}}
{{- printf "count by (host, resolver) (%s > %v) >= clamp_min(count by (host, resolver) (sum by (source_node, host, resolver) (rate(%s_dns_results_total[5m]))) * %v, 2)" $share (divf (float64 $k.node.threshold) 2) $p (float64 $k.cluster.nodesShare) -}}
{{- end -}}
{{- end -}}

{{/* kconmon:dns_failing:state ($), {node, host, resolver}: 2 while a node fails DNS to one host and
     resolver on evidence the node hold cannot see, 1 on the hold alone, 0 while it resolves (its rate
     exists); it reads itself. The alerts read 2 only and keep the hold inline: vmalert reads the record an
     evaluation late, and a copy of the hold would stretch every dense page by that evaluation. Per scrape interval i, from the lookups of the
     interval (one interval late, so i+1 is there): a burst fails half of them or more, a full interval
     all. Failing: by the node hold (a dense failure, today's page); or started, when the failed lookups
     outside bursts and their neighbours (sparse) are more than the threshold of all lookups over L, in
     five intervals at least and one of the last two, and the node's lookups reach back L; or kept, while
     an interval within K holds failed and answered lookups (mixed) with no full neighbour and the failed
     share over K stays above half the threshold (pages at the bar, holds above half); or carried, while
     the last minute is short of samples (a gap, and at 15s the minute after it, before the hold has data
     again) and a lookup arrived within gapBridge, unless the newest scrape interval failed none (a gap
     that opens while the hold winds down after a recovery carries nothing). An outage's
     intervals are bursts and its edges sit beside full ones, so it adds nothing to the sparse share and
     ends on the hold alone. */}}
{{- define "kconmon-ng.target.record" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list . "dns") | fromJson -}}
{{- $m := printf "%s_dns_results_total" .Values.config.metricsPrefix -}}
{{- $r := int64 $t.resolutionMs -}}
{{- $step := $t.resolution -}}
{{- $hn := include "kconmon-ng.target.holdMs" (list . "dns" "node") | int64 -}}
{{- $l := include "kconmon-ng.rules.duration" (max 600000 (mul 2 $hn)) -}}
{{- $by := "source_node, host, resolver" -}}
{{- $f := dict -}}
{{- range $i, $o := list 0 $r (mul 2 $r) -}}
{{- $_ := set $f (printf "f%d" $i) (include "kconmon-ng.target.interval" (list $ "{result=\"fail\"}" $o)) -}}
{{- $_ := set $f (printf "s%d" $i) (include "kconmon-ng.target.interval" (list $ "{result!=\"fail\"}" $o)) -}}
{{- $_ := set $f (printf "a%d" $i) (include "kconmon-ng.target.interval" (list $ "" $o)) -}}
{{- $_ := set $f (printf "b%d" $i) (printf "(%s > 0) * 2 >= %s" (get $f (printf "f%d" $i)) (get $f (printf "a%d" $i))) -}}
{{- $_ := set $f (printf "u%d" $i) (printf "(%s > 0 unless %s > 0)" (get $f (printf "f%d" $i)) (get $f (printf "s%d" $i))) -}}
{{- end -}}
{{- $sparse := printf "(%s unless (%s or %s or %s))" $f.f1 $f.b0 $f.b1 $f.b2 -}}
{{- $mixed := printf "((%s > 0 and %s > 0) unless (%s or %s))" $f.f1 $f.s1 $f.u0 $f.u2 -}}
{{- $dense := printf "label_replace(%s, \"source_node\", \"$1\", \"node\", \"(.*)\")" (include "kconmon-ng.target.held" (list . "dns" (include "kconmon-ng.rules.duration" $hn))) -}}
{{- $start := printf "sum_over_time(%s[%s:%s]) / sum_over_time((%s)[%s:%s]) > %v and count_over_time((%s > 0)[%s:%s]) >= 5 and count_over_time((%s > 0)[%s:%s]) > 0 and on (%s) count_over_time(%s[%s] offset %s)" $sparse $l $step $f.a1 $l $step (float64 $k.node.threshold) $sparse $l $step $sparse (include "kconmon-ng.rules.duration" (mul 2 $r)) $step $by $m $t.fast (include "kconmon-ng.rules.duration" (sub (max 600000 (mul 2 $hn)) $t.fastMs)) -}}
{{- $prev := printf "label_replace(last_over_time(kconmon:dns_failing:state[%s]), \"source_node\", \"$1\", \"node\", \"(.*)\") > 0" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) -}}
{{- $keep := printf "%s and on (%s) count_over_time(%s[5m:%s]) and on (%s) sum by (%s) (rate(%s{result=\"fail\"}[5m])) / sum by (%s) (rate(%s[5m])) > %v" $prev $by $mixed $step $by $by $m $by $m (divf (float64 $k.node.threshold) 2) -}}
{{- $carry := printf "%s unless on (%s) count_over_time(%s[1m]) >= %d and on (%s) count_over_time(%s[%s]) unless on (%s) sum by (%s) (irate(%s{result=\"fail\"}[%s])) == 0" $prev $by $m (max 1 (div 60000 $r)) $by $m $t.gapBridge $by $by $m $t.gapBridge -}}
max by (node, host, resolver) (label_replace(2 * group by ({{ $by }}) ({{ $start }} or {{ $keep }} or {{ $carry }}) or group by ({{ $by }}) ({{ $dense }}) or 0 * group by ({{ $by }}) (rate({{ $m }}[{{ $t.fast }}])), "node", "$1", "source_node", "(.*)"))
{{- end -}}

{{/* The nodes a cluster count of failing nodes leaves out: those in the NodeLost or NodeNetworkDown
     condition over factWindow, their failure is the node's. "" while the record does not render. */}}
{{- define "kconmon-ng.target.nodeDown" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- if include "kconmon-ng.node.downOn" . -}}
unless on (node) max_over_time({{ include "kconmon-ng.rec" (list . "kconmon:node_down:bool") }}[{{ $t.factWindow }}:{{ $t.evaluationInterval }}]) {{ include "kconmon-ng.node.downAny" . }}
{{- end -}}
{{- end -}}

{{/* The nodes the cluster alert of one target family counts, {node, <target labels>} (list $ kind):
     failing for the cluster hold, the NodeLost and NodeNetworkDown ones left out. Its annotations
     name them from this set. */}}
{{- define "kconmon-ng.target.clusterNodes" -}}
{{- $root := index . 0 -}}
{{- printf "(%s %s)" (include "kconmon-ng.target.failing" (list $root (index . 1) (include "kconmon-ng.rules.duration" (include "kconmon-ng.target.holdMs" (list $root (index . 1) "cluster") | int64)) "" "plain")) (include "kconmon-ng.target.nodeDown" $root) -}}
{{- end -}}

{{/* The cluster condition of one target family (list $ kind "<hold>" ["node"]), the count of failing
     nodes as its value: at least the share of the population, and two at least, or, once that held within a
     node's hold, the fast window and an evaluation, any node still failing (nodes recovering one at a
     time stay one series; one failing that much longer than the others is its own trouble). DNS counts against the nodes with a registered agent (the nodes probing at all; while the
     controller exports nothing, the nodes reporting DNS), external targets against the sources that
     probe the target. "node": the form the per-node alert subtracts. A node's own evidence outlasts its
     failure (the hold by the fast window and an evaluation, the DNS record's keep by K), so its latch
     counts every node the alert would page and runs that much longer: a node the cluster counted pages
     only if its failure, not its evidence, outlasts the cluster's latch (spec 2.1). */}}
{{- define "kconmon-ng.target.cluster" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list $root (index . 1)) | fromJson -}}
{{- /* The latch keeps nodes their own alert's hold still counts, so it ends with the last of them and
       hands no node an evaluation of its own; a node the DNS record keeps on a residual under the threshold
       is its own page once the cluster's ends. The latch and the count read the plain record (the state
       budget): only the node alert needs current evidence of its own failure. */ -}}
{{- $node := and (gt (len .) 3) (eq (index . 3) "node") -}}
{{- $fh := printf "(%s %s)" (include (ternary "kconmon-ng.target.failing" "kconmon-ng.target.held" $node) (list $root (index . 1) (include "kconmon-ng.rules.duration" (include "kconmon-ng.target.holdMs" (list $root (index . 1) "node") | int64)) "" "plain")) (include "kconmon-ng.target.nodeDown" $root) -}}
{{- $s := include "kconmon-ng.target.clusterCount" (list $root (index . 1) (index . 2)) -}}
{{- $latch := add (include "kconmon-ng.target.holdMs" (list $root (index . 1) "node") | int64) $t.fastMs $t.evaluationIntervalMs -}}
{{- if $node }}{{ $latch = add $latch $t.fastMs $t.evaluationIntervalMs }}{{ end -}}
{{- /* An external target's count is its record: the latch needs the evaluations before the newest one, and
       the newest is the count itself, on the left. */ -}}
{{- $hist := printf "max_over_time((%s)[%s:%s])" $s (include "kconmon-ng.rules.duration" $latch) $t.evaluationInterval -}}
{{- if ne (index . 1) "dns" }}{{ $hist = printf "max_over_time(kconmon:external_cluster:count[%s])" (include "kconmon-ng.rules.duration" $latch) }}{{ end -}}
({{ $s }} or (count by ({{ $k.by }}) {{ $fh }} and on ({{ $k.by }}) {{ $hist }}))
{{- end -}}

{{/* The count of failing nodes the cluster alert of one target family tests (list $ kind "<hold>"), {<target
     labels>}: at least the share of the population, and two at least. The value is the count where the share
     is met and no series where it is not. */}}
{{- define "kconmon-ng.target.clusterCount" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list $root (index . 1)) | fromJson -}}
{{- $f := printf "(%s %s)" (include "kconmon-ng.target.failing" (list $root (index . 1) (index . 2) "" "plain")) (include "kconmon-ng.target.nodeDown" $root) -}}
{{- $seen := printf "group by (node, %s) (label_replace(rate(%s[%s]), \"node\", \"$1\", \"source_node\", \"(.*)\"))" $k.by $k.metric $t.fast -}}
{{- if eq (index . 1) "dns" -}}
{{- $pop := include "kconmon-ng.target.population" $root -}}
{{- printf "count by (%s) (%s and on (node) %s) >= scalar(clamp_min(count(%s) * %v, 2))" $k.by $f $pop $pop (float64 $k.cluster.nodesShare) -}}
{{- else -}}
{{- printf "count by (%s) (%s) >= on (%s) clamp_min(count by (%s) (%s) * %v, %d)" $k.by $f $k.by $k.by $seen (float64 $k.cluster.sourcesShare) (int64 $k.cluster.minSources) -}}
{{- end -}}
{{- end -}}

{{/* What a target alert stays quiet under from ClusterNetworkDown and ZonePartition (list $ kind
     "node"|"cluster"), as unless terms; "" when neither renders. Their firing condition always; their strict
     record at once (they start from the pair verdicts, a fast window after the first failed query) only for
     a series that had not held through the upper's for: a spike that sets the record under a target page
     resolves nothing, and the same event never pages twice. DNS reads its record (held: never 0 over the
     upper's for), an external target its hold over hold + the upper's for. The node alerts take the firing
     condition from kconmon-ng.agent.over. */}}
{{- define "kconmon-ng.target.over" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list $root (index . 1)) | fromJson -}}
{{- $node := eq (index . 2) "node" -}}
{{- with include "kconmon-ng.group.overGroups" (list $root "24h") -}}
{{- $u := 0 -}}
{{- range list "clusterNetworkDown" "zonePartition" -}}
{{- $b := include (printf "kconmon-ng.prometheusRule.%s" .) $root | fromJson -}}
{{- if $b.enabled }}{{ $u = max $u (include "kconmon-ng.rules.ms" (list (printf "prometheusRule.%s.for" .) $b.for) | int64) }}{{ end -}}
{{- end -}}
{{- $young := "" -}}
{{- if eq (index $ 1) "dns" -}}
{{- $u = max $u $t.groupReadMs -}}
{{- $young = ternary (printf "min_over_time(kconmon:dns_failing:state[%s]) < 1" (include "kconmon-ng.rules.duration" $u)) (printf "sum by (host, resolver) (min_over_time(kconmon:dns_failing:state[%s]) > bool 0) < 2" (include "kconmon-ng.rules.duration" $u)) $node -}}
{{- else -}}
{{- $long := include "kconmon-ng.target.held" (list $root "external" (include "kconmon-ng.rules.duration" (add (include "kconmon-ng.target.holdMs" (list $root "external" "node") | int64) $u))) -}}
{{- $r := include "kconmon-ng.target.ratio" (list $root "external") -}}
{{- $young = ternary (printf "%s unless on (node, target) %s" $r $long) (printf "group by (target) (%s) unless on (target) count by (target) (%s) >= 2" $r $long) $node -}}
{{- end -}}
{{ if not $node }}unless on () ({{ . }}) {{ end }}unless on ({{ ternary (printf "node, %s" $k.by) $k.by $node }}) (({{ $young }}) and on () ({{ include "kconmon-ng.group.overGroups" (list $root $t.evaluationInterval) }}))
{{- end -}}
{{- end -}}

{{/* A target family's two alerts (list $ kind): the cluster one, unless ClusterNetworkDown or
     ZonePartition explain it, and the per-node one, unless the cluster alert's own condition (while
     that alert is on), the node, group or agent levels, a new node or the source's starvation explain
     it. Both have a one-evaluation for: the hold is in the
     expression. */}}
{{- define "kconmon-ng.target.alerts" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $k := include "kconmon-ng.target.kind" (list $root (index . 1)) | fromJson -}}
{{- $hn := include "kconmon-ng.target.holdMs" (list $root (index . 1) "node") | int64 -}}
{{- $hc := include "kconmon-ng.target.holdMs" (list $root (index . 1) "cluster") | int64 -}}
{{- $dns := eq (index . 1) "dns" -}}
{{- with $k.cluster }}
{{- if .enabled }}
{{- $cond := include "kconmon-ng.target.cluster" (list $root (index $ 1) (include "kconmon-ng.rules.duration" $hc)) }}
{{- /* The upper alerts start from the pair verdicts, a fast window after the first failed query: they
       suppress from their strict record at once (the shortest D), not after their own for. */}}
{{- with include "kconmon-ng.target.over" (list $root (index $ 1) "cluster") }}
{{- $cond = printf "%s %s" $cond . }}
{{- end }}
{{- /* NodeUplinkDegraded's cluster series, its fast form counted, explains a target the agents reach
       through their gateways (the cluster's egress); a target inside the cluster's networks still pages. */}}
{{- if and (not $dns) (include "kconmon-ng.uplinkDegraded.on" $root) }}
{{- $u := printf "max_over_time(kconmon:uplink_degraded:bool[%s])" $t.factWindow }}
{{- $cond = printf "%s unless on (target) (group by (target) (%s_external_target_via{via=\"gateway\"}) and on () count(%s > 0) >= scalar(clamp_min(%v * count(%s), 2)))" $cond $root.Values.config.metricsPrefix $u (float64 (include "kconmon-ng.prometheusRule.nodeUplinkDegraded" $root | fromJson).clusterShare) $u }}
{{- end }}
{{- /* Through a scrape gap, a Prometheus outage or a rule hole of up to gapBridge the condition's last
       value holds while no probe of the target arrives (0 marks an evaluation with probes and without the
       condition): the population the count needs is gone with the probes. */}}
{{- $cond = printf "last_over_time((%s or 0 * group by (%s) (rate(%s[%s])))[%s:%s]) > 0" $cond $k.by $k.metric $t.fast (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) $t.evaluationInterval }}
{{- if not $dns }}
{{- /* The cluster count, written once: both external alerts' latch reads its earlier evaluations here and
       takes the newest from the count itself (vmalert reads a record an evaluation late). */}}
- record: kconmon:external_cluster:count
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.target.clusterCount" (list $root (index $ 1) (include "kconmon-ng.rules.duration" $hc))) | nindent 4 }}
{{- end }}
- alert: {{ ternary "DNSFailingClusterWide" "ExternalTargetDown" $dns }}
  expr: |-
    {{- include "kconmon-ng.compact" $cond | nindent 4 }}
  for: {{ $t.evaluationInterval }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $root "key" $k.clusterKey "rule" . "scope" "target") | nindent 4 }}
  annotations:
    {{- /* The nodes of this series from the set the count reads: the query returns every target's, so
           the template keeps this one's and counts them (string lengths count: no arithmetic). */}}
    {{- $match := ternary "and (eq $s.Labels.host $labels.host) (eq $s.Labels.resolver $labels.resolver)" "eq $s.Labels.target $labels.target" $dns }}
    {{- $names := printf "{{ $c := \"\" }}{{ $l := \"\" }}{{ range $s := query `%s` | sortByLabel \"node\" }}{{ if %s }}{{ if $c }}{{ $l = print $l \", \" }}{{ end }}{{ $l = print $l $s.Labels.node }}{{ $c = print $c \"x\" }}{{ end }}{{ end }}" (include "kconmon-ng.compact" (include "kconmon-ng.target.clusterNodes" (list $root (index $ 1)))) $match }}
    {{- if $dns }}
    summary: {{ printf "%s{{ $labels.host }} via {{ $labels.resolver }}: DNS failing on {{ len $c }} nodes{{ if and $c (le (len $c) 5) }}: {{ $l }}{{ end }}" $names | quote }}
    description: >-
      Most nodes fail to resolve this name with this resolver. Check the DNS pods and their endpoints.
    {{- else }}
    summary: {{ printf "%s{{ $labels.target }}: unreachable from {{ len $c }} sources{{ if and $c (le (len $c) 5) }}: {{ $l }}{{ end }}" $names | quote }}
    description: >-
      Most sources fail their probes to this external target. Check the target, then the cluster's egress.
    {{- end }}
    nodes: {{ printf "%s{{ $l }}" $names | quote }}
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" (ternary "DNSFailingClusterWide" "ExternalTargetDown" $dns) }}
{{- end }}
{{- end }}
{{- with $k.node }}
{{- if .enabled }}
{{- $ratio := include "kconmon-ng.target.ratio" (list $root (index $ 1)) }}
{{- $gb := include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs) }}
{{- /* DNS: the hold or the record's failing state; through a gap the record carries the state, and the
       value is 0 for want of a share. */}}
{{- if $dns }}
{{- $ratio = printf "(%s or 0 * %s)" $ratio (include "kconmon-ng.target.dnsState" $root) }}
{{- end }}
{{- /* The gate holds a node's sparse start only: a dense failure pages on its hold, which the cluster
       alert's shorter hold precedes, and a node whose failures are short breaks (they never add up)
       may hold the share up for good. */}}
{{- if not $dns }}
{{- /* A rollout with no increment has no current share to publish. */}}
{{- $ratio = printf "(%s > 0)" $ratio }}
{{- end }}
{{- $cond := printf "(%s and on (node, %s) %s)" $ratio $k.by (include "kconmon-ng.target.failing" (list $root (index $ 1) (include "kconmon-ng.rules.duration" $hn) (ternary (include "kconmon-ng.target.gate" $root) "rollout" $dns))) }}
{{- /* The cluster alert's own condition, not a weaker one: a count that reaches the share for less than
       the cluster hold pages per node. Its latch in the node form. An alert that is off explains nothing. */}}
{{- if $k.cluster.enabled }}
{{- $cond = printf "%s unless on (%s) %s" $cond $k.by (include "kconmon-ng.target.cluster" (list $root (index $ 1) (include "kconmon-ng.rules.duration" $hc) "node")) }}
{{- end }}

{{- $cond = printf "%s %s unless on (node) label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.*)\")" $cond (printf "%s %s" (include "kconmon-ng.agent.over" (list $root $t.factWindow "24h")) (include "kconmon-ng.target.over" (list $root (index $ 1) "node"))) (include "kconmon-ng.sourceStarved" (list $root $t.factWindow)) }}
{{- /* A node in NodeNetworkDegraded's pending form loses its own probes with its packets: that alert is
       the page (spec 2.1: suppression in pending). Its record takes the 15m loss median and rises minutes
       after a lookup failure pages. Until then, count each direction separately: more than threshold
       of the node's pairs past lossFloor for 2m or a fast window. A single evaluation can pass on noise.
       The stand-in holds only while that alert can still come, for B: the median window, the alert's
       for, two fast windows and an evaluation. A failure older than B with the record still at 0 is not that
       alert's (loss in bursts, or under the entry band, never raises it), and only the record explains it.
       The fast form is remembered for all of B, not the record's keep, so a burst lapse inside B opens no
       short page (accepted: a failure that starts after a burst waits until it is B old). An alert that is
       off explains nothing. */}}
{{- if include "kconmon-ng.node.degradedOn" $root }}
{{- $nd := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" $root | fromJson }}
{{- $keep := include "kconmon-ng.rules.duration" (max $t.factWindowMs (add 300000 $t.groupReadMs)) }}
{{- $bMs := add 900000 (include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDegraded.for" $nd.for) | int64) (mul 2 $t.fastMs) $t.evaluationIntervalMs }}
{{- $b := include "kconmon-ng.rules.duration" $bMs }}
{{- /* Compare the first fast-loss evidence, in either direction, with the last healthy target
       evaluation plus its hold. A later burst cannot explain an established failure. The share per
       direction is kconmon:node_fast_loss:ratio: the pair matrix inside this history exhausts
       promtool's sample budget at 12 nodes, when ExternalChecksFailing also bridges a scrape gap. */}}
{{- $first := printf "min_over_time((time() + 0 * group by (node) (last_over_time(kconmon:node_fast_loss:ratio[%s]) > %v))[%s:%s])" $t.groupRead (float64 $nd.threshold) $b (include "kconmon-ng.rules.duration" (max $t.resolutionMs $t.evaluationIntervalMs)) }}
{{- $clean := printf "last_over_time(kconmon:dns_failing:state[%s]) < 1" $t.groupRead }}
{{- $span := $b }}
{{- $lag := int64 $t.evaluationIntervalMs }}
{{- if not $dns }}
{{- /* The external condition already checks its hold and entry threshold.
       Only a dip to the release threshold can end that run. */}}
{{- $clean = printf "%s <= %v" (include "kconmon-ng.target.ratio" (list $root "external")) (divf (float64 $k.node.threshold) 2) }}
{{- $span = include "kconmon-ng.rules.duration" (add $hn $bMs) }}
{{- $lag = add $hn $lag }}
{{- end }}
{{- /* Compare DNS health and provisional loss on the same grid. At coarse
       dedup an intervening evaluation repeats the previous healthy state.
       Dating it a second time lets a later restart burst take a live page. */}}
{{- $step := include "kconmon-ng.rules.duration" (max $t.resolutionMs $t.evaluationIntervalMs) }}
{{- $quiet := printf "max_over_time((time() + 0 * (%s))[%s:%s]) + %v >= on (node) group_left () %s" $clean $span $step (divf $lag 1000) $first }}
{{- if not $dns }}
{{- /* The last healthy evaluation inside span, as above: the record for the evaluations before the newest. */}}
- record: kconmon:external_healthy:time
  expr: |-
    {{- include "kconmon-ng.compact" (printf "time() + 0 * (%s)" $clean) | nindent 4 }}
{{- $lastOk := printf "(time() + 0 * (%s)) or max by (node, target) (max_over_time(kconmon:external_healthy:time[%s]))" $clean $span }}
{{- $quiet = printf "(%s) + %v >= on (node) group_left () %s" $lastOk (divf $lag 1000) $first }}
{{- end }}
{{- $cond = printf "%s unless on (node) max_over_time(kconmon:node_degraded:ratio[%s]) > 0 unless on (node, %s) (%s)" $cond $keep $k.by $quiet }}
{{- end }}
{{- /* A node whose uplink loses packets loses its lookups and probes with them: NodeUplinkDegraded's,
       its fast form included (the failures start with the loss, its 15m median minutes later). */}}
{{- with include "kconmon-ng.uplinkDegraded.explains" $root }}
{{- $cond = printf "%s unless on (node) %s" $cond . }}
{{- end }}
{{- /* A node joining the cluster resolves nothing until its pod network is up (spec 2.2: planned). */}}
{{- if or (include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson).enabled (and (include "kconmon-ng.node.pairVerdicts" $root) (include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson).enabled) }}
{{- $cond = printf "%s unless on (node) %s" $cond (include "kconmon-ng.group.newNodes" $root) }}
{{- end }}
{{- if not $dns }}
{{- /* A window without probes still counts as zero for entry. It cannot
       clear a firing alert without a measurement. */ -}}
{{- $cond = printf "last_over_time((%s or 0 * %s)[%s:%s]) > 0" $cond (include "kconmon-ng.target.ratio" (list $root (index $ 1) "measured")) $gb $t.evaluationInterval }}
{{- end }}
- alert: {{ ternary "DNSChecksFailing" "ExternalChecksFailing" $dns }}
  expr: |-
    {{- include "kconmon-ng.compact" $cond | nindent 4 }}
  for: {{ $t.evaluationInterval }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $root "key" $k.nodeKey "rule" . "scope" "target") | nindent 4 }}
  annotations:
    {{- if $dns }}
    summary: >-
      {{`{{ $labels.node }}: DNS {{ $labels.host }} via {{ $labels.resolver }} failing, {{ $value | humanizePercentage }}`}}
    description: >-
      One node fails to resolve while the cluster resolves. Check its resolv.conf, then its egress to DNS.
    {{- else }}
    summary: >-
      {{`{{ $labels.node }} → {{ $labels.target }}: external probes failing, {{ $value | humanizePercentage }}`}}
    description: >-
      One source fails probes to an external target others reach. Check its egress rules and routes.
    {{- end }}
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" (ternary "DNSChecksFailing" "ExternalChecksFailing" $dns) }}
{{- end }}
{{- end }}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.alerts.target.tcpWide" -}}
{{- $pon := include "kconmon-ng.pair.on" . | fromJson }}
{{- $pt := include "kconmon-ng.rules.timing" . | fromJson }}
{{- with include "kconmon-ng.prometheusRule.tcpProbesFailingClusterWide" . | fromJson }}
{{- if and .enabled $pon.wide }}
{{/* TCPProbesFailingClusterWide's strict condition and hold bar, 1 or 0 at every evaluation with pair
     data: its latch and the lower alerts it explains read their history instead of the pair picture
     again, and through a gap their last value. */}}
- record: kconmon:tcp_wide:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or 0 * group(%s)" (include "kconmon-ng.tcpWide.cond" (list $ .threshold)) (include "kconmon-ng.rec" (list $ "kconmon:pair_tcp_only_down:bool"))) | nindent 4 }}
- record: kconmon:tcp_wide_hold:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or 0 * group(%s)" (include "kconmon-ng.tcpWide.cond" (list $ .holdThreshold)) (include "kconmon-ng.rec" (list $ "kconmon:pair_tcp_only_down:bool"))) | nindent 4 }}
{{/* The destinations a fired alert covers: failing on the tail's bar while the hold record and the
     latch hold (1), kept while each still fails, 0 for the others so the keep reads a drop at once. A
     restart can hide a destination after the strict threshold falls. While the fleet latch
     is armed a recent failure below that threshold can start a carry (0.5). Once it expires,
     a new carry requires a measured 1 below the hold threshold. An existing carry continues
     for at most factWindow + gapBridge from the last qualifying measurement.
     A share below the destination bar and fresh successes from two distinct checkers
     end the carry even during a rollout. A carried value cannot renew its own timer. */}}
- record: kconmon:tcp_wide_tail:bool
  expr: |-
    {{- $dest := include "kconmon-ng.tcpWide.dest" $ }}
    {{- $hold := include "kconmon-ng.tcpWide.rec" (list $ "kconmon:tcp_wide_hold:bool") }}
    {{- $down := printf "label_replace(%s, \"destination_node\", \"$1\", \"node\", \"(.*)\")" (include "kconmon-ng.pair.agentDown" $) }}
    {{- $bound := include "kconmon-ng.rules.duration" (add $pt.factWindowMs $pt.gapBridgeMs) }}
    {{- $keep := printf "last_over_time(kconmon:tcp_wide_tail:bool[%s]) > 0" $pt.gapBridge }}
    {{- $strict := include "kconmon-ng.tcpWide.rec" (list $ "kconmon:tcp_wide:bool") }}
    {{- $raw := include "kconmon-ng.rec" (list $ "kconmon:pair_tcp_only_down:bool") }}
    {{- $ok := printf "(avg by (destination_node) (%s) < %s and on (destination_node) count by (destination_node) (group by (source_node, destination_node) (irate(%s_tcp_results_total{result=\"success\"}[%s]) > 0)) >= 2)" $raw (include "kconmon-ng.tcpWide.bar" $) $.Values.config.metricsPrefix $pt.fast }}
    {{- $carry := printf "(%s unless on (destination_node) %s)" $down $ok }}
    {{- $measured := "max_over_time((kconmon:tcp_wide_tail:bool == 1 and on () %s == 0)[%s:%s]) == 1" }}
    {{- $outside := printf "(last_over_time(kconmon:tcp_wide_tail:bool[%s]) == 1 unless on () %s)" $pt.gapBridge (include "kconmon-ng.tcpWide.armed" $) }}
    {{- $eligible := printf "%s or (%s unless on (destination_node) %s)" (printf $measured $hold $bound $pt.evaluationInterval) (printf $measured $strict $bound $pt.evaluationInterval) $outside }}
    {{- include "kconmon-ng.compact" (printf "group by (destination_node) (%s and on () %s == 1 and on () %s) or (group by (destination_node) (%s) or 0.5 * group by (destination_node) (%s) and on (destination_node) (%s)) and on (destination_node) (%s) or 0 * group by (destination_node) (%s or %s)" $dest $hold (include "kconmon-ng.tcpWide.armed" $) $dest $carry $eligible $keep (include "kconmon-ng.tcpWide.pairs" (list $)) $down) | nindent 4 }}
{{- include "kconmon-ng.pair.forFloor" (list $ "tcpProbesFailingClusterWide" .for "cluster") }}
- alert: TCPProbesFailingClusterWide
  {{- /* on (): vmalert's -external.label lands on the records the other branches read, not on
         group()'s {}, and two rows would reach the same labelset once it is added to the alert. */}}
  expr: |-
    {{- $expr := printf "%s == 1 or (%s == 1 and on () %s) or on () group(%s)" (include "kconmon-ng.tcpWide.rec" (list $ "kconmon:tcp_wide:bool")) (include "kconmon-ng.tcpWide.rec" (list $ "kconmon:tcp_wide_hold:bool")) (include "kconmon-ng.tcpWide.armed" $) (include "kconmon-ng.tcpWide.tail" (list $)) }}
    {{- /* Pairs with an end whose uplink loses packets are NodeUplinkDegraded's (30.11: on three nodes the
           four pairs of one lossy uplink are most of the cluster). Quiet while such a node exists and the
           pairs left fail under the hold bar. Here and not in the records, which TCPChecksFailing,
           UDPLossHigh and KconmonAgentUnresponsive read: the verdict would add its depth to all three. */}}
    {{- $ht := .holdThreshold }}
    {{- with include "kconmon-ng.uplinkDegraded.explains" $ }}
    {{- $expr = printf "(%s) unless on () (group(%s) unless on () (%s))" $expr . (include "kconmon-ng.tcpWide.cond" (list $ $ht .)) }}
    {{- end }}
    {{- include "kconmon-ng.compact" $expr | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "tcpProbesFailingClusterWide" "rule" . "scope" "target") | nindent 4 }}
  annotations:
    {{- /* The destinations still failing, from the tail: up to five in the summary, all in nodes. */}}
    {{- $names := printf "{{ $c := \"\" }}{{ $l := \"\" }}{{ range $s := query `%s` | sortByLabel \"destination_node\" }}{{ if $c }}{{ $l = print $l \", \" }}{{ end }}{{ $l = print $l $s.Labels.destination_node }}{{ $c = print $c \"x\" }}{{ end }}" (include "kconmon-ng.compact" (include "kconmon-ng.tcpWide.tail" (list $))) }}
    summary: {{ printf "%sCluster: TCP probes fail on {{ range query `avg(%s)` }}{{ .Value | humanizePercentage }}{{ end }} of pairs, pings answer{{ if and $c (le (len $c) 5) }}, to {{ $l }}{{ end }}" $names (include "kconmon-ng.compact" (include "kconmon-ng.tcpWide.pairs" (list $))) | quote }}
    nodes: {{ printf "%s{{ $l }}" $names | quote }}
    description: >-
      TCP probes fail across the cluster while pings answer. Check NetworkPolicies and firewalls on the
      probe port.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "TCPProbesFailingClusterWide" }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.target.dnsExternal" -}}
{{- $k := include "kconmon-ng.target.kind" (list $ "dns") | fromJson }}
{{- /* The share of each node's pairs past lossFloor for 2m or a fast window, per direction (the series
       keep source_node or destination_node), read by the node alerts' stand-in
       and by the node page when a stalled rules group restarts. */}}
{{- if and (include "kconmon-ng.node.degradedOn" .) (or $k.node.enabled (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" . | fromJson).enabled (include "kconmon-ng.prometheusRule.externalChecksFailing" . | fromJson).enabled) }}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson }}
{{- $nd := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson }}
{{- $loss := printf "min_over_time(kconmon:pair_udp_loss:ratio_fast[%s:%s]) > bool %v" (include "kconmon-ng.rules.duration" (max 120000 $t.fastMs)) $t.evaluationInterval (float64 $nd.lossFloor) }}
{{- /* With NodeNetworkDown off a pair that is down is no loss of the node: it pages on its own, and a node
       whose pairs are all down must not hold the stand-in (its DNS failure would wait out the median). */}}
{{- if and (include "kconmon-ng.node.pairVerdicts" .) (not (include "kconmon-ng.pair.bandOn" .)) }}
{{- $loss = printf "(%s) unless on (source_node, destination_node) %s == 1" $loss (include "kconmon-ng.rec" (list . "kconmon:pair_down:bool")) }}
{{- end }}
{{- $dirs := list }}
{{- range $dir := list "source_node" "destination_node" }}
{{- $dirs = append $dirs (printf "label_replace(avg by (%s) (%s), \"node\", \"$1\", \"%s\", \"(.*)\")" $dir $loss $dir) }}
{{- end }}
- record: kconmon:node_fast_loss:ratio
  expr: |-
    {{ join " or " $dirs }}
{{- end }}
{{- if or $k.node.enabled $k.cluster.enabled }}
- record: kconmon:dns_failing:state
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.target.record" $) | nindent 4 }}
{{- end }}
{{- include "kconmon-ng.target.alerts" (list $ "dns") }}
{{- include "kconmon-ng.target.alerts" (list $ "external") }}
{{- end -}}
