{{/* Built-in alert rules, emitted as YAML and parsed back by templates/observability/prometheusrule.yaml; see
     README.md. The rule text is split by family (_rules_<family>.tpl); this file holds the shared helpers, the
     windows, the record reads, the pair primitives and the three rule lists, which include the families' runs. */}}

{{/* Threshold ratio as a percentage, for annotation text. */}}
{{- define "kconmon-ng.prometheusRule.pct" -}}
{{- printf "%g" (round (mulf . 100) 3) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.runbook" -}}
https://esdmitrii.github.io/kconmon-ng/reference/alerts/#{{ lower . }}
{{- end -}}

{{/* A rule block over its defaults, as JSON for fromJson. `helm upgrade --reuse-values` renders the
     templates over the OLD release's values, where a block added since is absent, so a block new in
     a release carries its values.yaml defaults here too. Per key and not sprig merge: merge
     overwrites a user's `enabled: false` with the default true. */}}
{{- define "kconmon-ng.prometheusRule.block" -}}
{{- $out := dict -}}
{{- range $k, $v := .defaults }}{{ $_ := set $out $k $v }}{{ end -}}
{{- range $k, $v := (.block | default dict) }}{{ $_ := set $out $k $v }}{{ end -}}
{{- toJson $out -}}
{{- end -}}

{{/* A label map from the values, checked and with string values, as JSON: (list "<values key>" <map>).
     A number from a -f values file arrives as float64, which prints as 1.234567e+06, so a whole one is
     printed as its digits. */}}
{{- define "kconmon-ng.rules.labelMap" -}}
{{- $where := index . 0 -}}
{{- $out := dict -}}
{{- range $k, $v := (index . 1 | default dict) -}}
{{- if has $k (list "severity" "scope" "namespace") -}}
{{- fail (printf "%s.%s is reserved: the chart sets severity (prometheusRule.<rule>.severity), scope and namespace on every built-in alert, and routes and inhibitions key on them. Use another label name." $where $k) -}}
{{- end -}}
{{- if not (regexMatch "^[a-zA-Z_][a-zA-Z0-9_]*$" $k) -}}
{{- fail (printf "%s.%s is not a Prometheus label name: letters, digits and underscores, not starting with a digit" $where $k) -}}
{{- end -}}
{{- $str := toString $v -}}
{{- if and (kindIs "float64" $v) (eq $v (floor $v)) -}}
{{- $str = printf "%.0f" $v -}}
{{- end -}}
{{- $_ := set $out $k $str -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}

{{/* An alert's labels: prometheusRule.additionalLabels, the rule block's own labels over them, then
     severity, scope and namespace, which routes and inhibitions key on and nothing may override.
     Takes (dict "root" $ "key" "<rule block key>" "rule" <rule block> "scope" "<scope>"). */}}
{{- define "kconmon-ng.rules.labels" -}}
{{- $out := include "kconmon-ng.rules.labelMap" (list "prometheusRule.additionalLabels" .root.Values.prometheusRule.additionalLabels) | fromJson -}}
{{- range $k, $v := include "kconmon-ng.rules.labelMap" (list (printf "prometheusRule.%s.labels" .key) .rule.labels) | fromJson -}}
{{- $_ := set $out $k $v -}}
{{- end -}}
{{- $_ := set $out "severity" (toString .rule.severity) -}}
{{- $_ := set $out "scope" .scope -}}
{{- $_ := set $out "namespace" .root.Release.Namespace -}}
{{- toYaml $out -}}
{{- end -}}

{{/* A Prometheus duration in milliseconds; takes (list "<values key>" <value>). */}}
{{- define "kconmon-ng.rules.ms" -}}
{{- $key := index . 0 -}}
{{- $v := toString (index . 1) -}}
{{- if not (regexMatch "^([0-9]+(ms|s|m|h|d|w|y))+$" $v) -}}
{{- fail (printf "%s (%q) is not a Prometheus duration such as 15s, 1m or 1m30s" $key $v) -}}
{{- end -}}
{{- $units := dict "ms" 1 "s" 1000 "m" 60000 "h" 3600000 "d" 86400000 "w" 604800000 "y" 31536000000 -}}
{{- $total := 0 -}}
{{- range regexFindAll "[0-9]+(ms|s|m|h|d|w|y)" $v -1 -}}
{{- $n := regexFind "^[0-9]+" . -}}
{{- $total = add $total (mul (atoi $n) (get $units (trimPrefix $n .))) -}}
{{- end -}}
{{- $total -}}
{{- end -}}

{{/* Milliseconds as a Prometheus duration, largest unit first: 90000 is 1m30s. */}}
{{- define "kconmon-ng.rules.duration" -}}
{{- $ms := int64 . -}}
{{- $out := "" -}}
{{- range list (list "h" 3600000) (list "m" 60000) (list "s" 1000) (list "ms" 1) -}}
{{- $n := div $ms (index . 1) -}}
{{- if gt $n 0 -}}
{{- $out = printf "%s%d%s" $out $n (index . 0) -}}
{{- $ms = sub $ms (mul $n (index . 1)) -}}
{{- end -}}
{{- end -}}
{{- $out | default "0s" -}}
{{- end -}}

{{/* Rule timing as JSON: each value as a Prometheus duration, and in ms under <name>Ms.
       resolution          prometheusRule.resolution, else serviceMonitor.interval while the chart's
                           ServiceMonitor is on, else the render fails: on VictoriaMetrics the data
                           resolution is max(scrape, dedup), and the chart cannot see dedup.
       evaluationInterval  kconmon-verdicts, kconmon-records and kconmon-alerts; slowInterval: kconmon-slow.
       fast, slow          the windows: fast = max(1m, 4 x resolution), so a window holds four samples;
                           slow = 2 x fast.
       episode             max(30s, 2 x resolution): the span used to measure the failed share.
                           A shorter break can cross the share threshold.
       episodeWindow       episode + resolution, the range node_episode counts failures over: Prometheus
                           leaves the range's first sample out, so it still sees the whole episode.
       recWindow           2 x evaluationInterval, what kconmon-ng.rec reads a record over.
       groupRead           max(recWindow, resolution + evaluationInterval): deduplication to a resolution
                           coarser than the interval keeps one record sample per resolution, and the newest
                           may not be seen yet, so this window always holds one (kconmon-ng.recRead).
       evalDelay           prometheusRule.evalDelay: how far behind vmalert queries (its -rule.evalDelay,
                           30s by default, meant to equal vmselect's -search.latencyOffset).
       slowRead            2 x slowInterval + evalDelay, what kconmon-ng.slowRec reads a slow record over:
                           one slow interval of margin, plus the delay of a vmalert query.
       factWindow          K' of spec 3.4 for raw facts an alert subtracts with unless (maintenance,
                           departed, crashloop, NotReady): 2m of alert hold + fast + recWindow, so a fact
                           outlives the pair verdicts it explains (4m at 15s, 7m at 60s).
       factBridge          max(1m, 2 x resolution + 30s): a controller silent this long has nothing to say
                           about a node (a crashed leader's 17s lease, a new leader's informer sync, two
                           scrapes), and NodeLost may decide from the network instead.
       gapBridge           5m + 2 x resolution: how long the last word of a record or of the controller holds
                           while fresh data is missing; spec 2.2 asks Prometheus gaps up to 5 minutes to page
                           nothing, plus a scrape on either side.
     The defaults are repeated here because `helm upgrade --reuse-values` from 2.x renders over values
     without these keys. */}}
{{- define "kconmon-ng.rules.timing" -}}
{{- $pr := .Values.prometheusRule | default dict -}}
{{- $sm := .Values.serviceMonitor | default dict -}}
{{- $resKey := "prometheusRule.resolution" -}}
{{- $res := $pr.resolution -}}
{{- if empty $res -}}
{{- if not (and $sm.enabled $sm.interval) -}}
{{- fail "prometheusRule.resolution is empty and the chart's ServiceMonitor is off or has no interval: the alert windows are sized from the data resolution, so set prometheusRule.resolution to max(scrape interval, dedup interval), e.g. 15s or 1m. On VictoriaMetrics with -dedup.minScrapeInterval that is at least the dedup interval, which the chart cannot see." -}}
{{- end -}}
{{- $resKey = "serviceMonitor.interval" -}}
{{- $res = $sm.interval -}}
{{- end -}}
{{- $r := include "kconmon-ng.rules.ms" (list $resKey $res) | int64 -}}
{{- $e := include "kconmon-ng.rules.ms" (list "prometheusRule.evaluationInterval" ($pr.evaluationInterval | default "30s")) | int64 -}}
{{- $s := include "kconmon-ng.rules.ms" (list "prometheusRule.slowInterval" ($pr.slowInterval | default "5m")) | int64 -}}
{{- $d := include "kconmon-ng.rules.ms" (list "prometheusRule.evalDelay" ($pr.evalDelay | default "30s")) | int64 -}}
{{- if le $r 0 -}}
{{- fail (printf "%s is zero: it is the data resolution, max(scrape interval, dedup interval), and the alert windows are sized from it" $resKey) -}}
{{- end -}}
{{- if le $e 0 -}}
{{- fail "prometheusRule.evaluationInterval is zero" -}}
{{- end -}}
{{- $fast := max 60000 (mul 4 $r) -}}
{{- /* Two evaluations per fast window: with one, a single late or skipped evaluation (a vmalert
       restart, a slow query) loses an episode that lasted the whole window. */ -}}
{{- if gt (mul 2 $e) $fast -}}
{{- fail (printf "prometheusRule.evaluationInterval (%s) is more than half the fast window (%s, max(1m, 4 x the %s resolution from %s)): an episode as long as the window would be seen by one evaluation at most, and one late or skipped evaluation would lose it. Set evaluationInterval to %s or less." (include "kconmon-ng.rules.duration" $e) (include "kconmon-ng.rules.duration" $fast) (include "kconmon-ng.rules.duration" $r) $resKey (include "kconmon-ng.rules.duration" (div $fast 2))) -}}
{{- end -}}
{{- /* The slow group exists to run the 24h and 7d windows less often than the alerts that read
       them; faster would multiply its cost and change nothing the alerts see. */ -}}
{{- if lt $s $e -}}
{{- fail (printf "prometheusRule.slowInterval (%s) is shorter than prometheusRule.evaluationInterval (%s): the slow group runs the 24h and 7d windows, which change slowly and cost the most, so it may not evaluate more often than the alerts that read it. Set slowInterval to %s or more." (include "kconmon-ng.rules.duration" $s) (include "kconmon-ng.rules.duration" $e) (include "kconmon-ng.rules.duration" $e)) -}}
{{- end -}}
{{- $out := dict -}}
{{- range $name, $ms := dict "resolution" $r "evaluationInterval" $e "slowInterval" $s "evalDelay" $d "fast" $fast "slow" (mul 2 $fast) "episode" (max 30000 (mul 2 $r)) "episodeWindow" (add (max 30000 (mul 2 $r)) $r) "recWindow" (mul 2 $e) "groupRead" (max (mul 2 $e) (add $r $e)) "slowRead" (add (mul 2 $s) $d) "factWindow" (add 120000 $fast (mul 2 $e)) "factBridge" (max 60000 (add (mul 2 $r) 30000)) "gapBridge" (add 300000 (mul 2 $r)) -}}
{{- $_ := set $out $name (include "kconmon-ng.rules.duration" $ms) -}}
{{- $_ := set $out (printf "%sMs" $name) $ms -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}

{{/* Refuses a sparse plan that gives a node fewer probers than an alert's checker floor: the node
     alerts ask for min(minPeers, N-1) checkers, and under sparse every node has exactly probersPerNode
     in each direction once the fleet is larger than that, so such an alert could never fire and a node
     whose network is cut would page nothing. */}}
{{- define "kconmon-ng.rules.sparseFloor" -}}
{{- $topo := .Values.topology | default dict -}}
{{- if eq (toString $topo.mode) "sparse" -}}
{{- $sparse := $topo.sparse | default dict -}}
{{- $probers := ternary $sparse.probersPerNode 6 (hasKey $sparse "probersPerNode") | int -}}
{{- $on := dict
      "nodeLost" (and (include "kconmon-ng.node.pairVerdicts" .) (include "kconmon-ng.prometheusRule.nodeLost" . | fromJson).enabled)
      "nodeNetworkDown" (include "kconmon-ng.pair.bandOn" .)
      "nodeNetworkDegraded" (include "kconmon-ng.node.degradedOn" .)
      "kconmonAgentUnresponsive" (include "kconmon-ng.agent.unresponsiveOn" .) -}}
{{- range $key := list "nodeLost" "nodeNetworkDown" "nodeNetworkDegraded" "kconmonAgentUnresponsive" -}}
{{- if get $on $key -}}
{{- $min := (include (printf "kconmon-ng.prometheusRule.%s" $key) $ | fromJson).minPeers | int -}}
{{- if lt $probers $min -}}
{{- fail (printf "topology.sparse.probersPerNode (%d) is below prometheusRule.%s.minPeers (%d): under topology.mode=sparse a node has %d probers, and the alert waits for min(minPeers, N-1) checkers, so it could never fire. Raise topology.sparse.probersPerNode to %d or more, lower prometheusRule.%s.minPeers to %d or less, or disable the alert." $probers $key $min $probers $min $key $probers) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* The fast and slow windows, from the resolution. */}}
{{- define "kconmon-ng.window.fast" -}}
{{- (include "kconmon-ng.rules.timing" . | fromJson).fast -}}
{{- end -}}

{{- define "kconmon-ng.window.slow" -}}
{{- (include "kconmon-ng.rules.timing" . | fromJson).slow -}}
{{- end -}}

{{- define "kconmon-ng.window.episode" -}}
{{- (include "kconmon-ng.rules.timing" . | fromJson).episode -}}
{{- end -}}

{{/* Reads a kconmon-verdicts record on the alert path: (list $ "<record>{<matchers>}"). vmalert writes
     records back through remote write and sees them latencyOffset later, so the newest evaluation may
     be missing; two evaluations at an explicit step (vmalert would step a bare [W:] at
     -datasource.queryStep, 5m) hold one, or kconmon-ng.recRead falls back to groupRead. The records
     kconmon-records writes are read over a resolution and an evaluation at least (groupRead), by the
     alerts and by the later records of that group alike: either group may run first in the interval,
     vmalert sees its write-back late, and deduplication to a resolution coarser than the evaluation
     interval keeps one of their samples per resolution, so the newest may not be there yet.
     kconmon:node_down:bool and the agent records are read for their newest sample: their readers
     measure how long a condition has held, which a maximum would stretch by an evaluation. So are the
     cluster and zone records, through a range rather than a subquery: Prometheus puts subquery points
     on multiples of the step since the epoch, and a group evaluating past the start of its interval
     would see them there one evaluation late even where kconmon-records ran first; and a maximum would
     hold ClusterNetworkDown and ZonePartition an evaluation past the recovery, which their hold bar
     and latch already bridge while the event lasts. The group alert conditions and kconmon:node_owner:state hand a node
     from one alert to another and are read the same way, by every side of the handover. */}}
{{- define "kconmon-ng.rec" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- if regexMatch "^kconmon:(cluster_down|zone_split|cluster_network_down|zone_partition|nodes_unreachable|node_owner)" (index . 1) -}}
last_over_time({{ index . 1 }}[{{ $t.groupRead }}])
{{- else -}}
{{- $last := "^kconmon:(node_down|agent_missing|agent_not_reporting|agent_starved|external_agent_down|uplink_degraded)" -}}
{{- if regexMatch $last (index . 1) -}}
{{ ternary "last" "max" (regexMatch (printf "%s(_fleet)?:" $last) (index . 1)) }}_over_time({{ index . 1 }}[{{ $t.groupRead }}:{{ $t.evaluationInterval }}])
{{- else if hasPrefix "kconmon:pair_pmtu_blackhole:ratio" (index . 1) -}}
{{- /* On the first alert evaluation after a stall the pair group can still be
       one evaluation behind. Read a fresh unaligned sample only while every
       pair is missing on the aligned grid. Never extend the freshness window. */ -}}
(max_over_time({{ index . 1 }}[{{ $t.recWindow }}:{{ $t.evaluationInterval }}]) or (last_over_time({{ index . 1 }}[{{ $t.groupRead }}]) unless on () group(max_over_time(kconmon:pair_pmtu_blackhole:ratio[{{ $t.recWindow }}:{{ $t.evaluationInterval }}]))))
{{- else if regexMatch "^kconmon:node_new:" (index . 1) -}}
{{- /* No fallback: the new nodes only leave nodes out, so a read with nothing visible counts a new node
       for that evaluation, and these reads repeat in kconmon:cluster_down:bool. A fallback per read
       exceeds vmselect's query limit in the 60s records-only hole copy (D2F). */ -}}
max_over_time({{ index . 1 }}[{{ $t.recWindow }}:{{ $t.evaluationInterval }}])
{{- else -}}
{{ include "kconmon-ng.recRead" (list (index . 0) "max" (index . 1)) }}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* A kconmon-verdicts record over recWindow: (list $ "max"|"last" "<record>{<matchers>}"). Where the
     resolution is coarser than the evaluation interval, deduplication keeps one sample per resolution and
     the newest may not be seen yet (kconmon-alerts or kconmon-records can run first in either engine, vmalert sees its
     write-back latencyOffset later), so two evaluations can hold none: then the read falls back to the
     same function over groupRead, which always holds one (SWEEP D2). The fallback is gated on the whole
     group, not per series: only when a record of kconmon-verdicts (kconmon:node_new:bool where it renders,
     else the record itself) has at most one sample in a resolution and two evaluations. That is the
     deduplicated record whose newest sample is not visible yet; without deduplication (Prometheus, a
     sample per evaluation) it never opens, nor in the first evaluations of an outage. Per series it would
     bring back for a resolution the verdicts of every source that just went unscraped, and the cluster
     and zone shares and the pair alerts count those (D2F). A "last" read is one read over groupRead: the
     newest sample of the wider window is the narrower one's whenever that has one. */}}
{{- define "kconmon-ng.recRead" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $fn := index . 1 -}}
{{- $sel := index . 2 -}}
{{- if and (gt (int64 $t.groupReadMs) (int64 $t.recWindowMs)) (eq $fn "last") -}}
last_over_time({{ $sel }}[{{ $t.groupRead }}:{{ $t.evaluationInterval }}])
{{- else if gt (int64 $t.groupReadMs) (int64 $t.recWindowMs) -}}
{{- $probe := ternary "kconmon:node_new:bool" (regexReplaceAll "\\{.*$" $sel "") (ne (include "kconmon-ng.verdicts.groupNu.newNodes" (index . 0) | trim) "") -}}
({{ $fn }}_over_time({{ $sel }}[{{ $t.recWindow }}:{{ $t.evaluationInterval }}]) or {{ $fn }}_over_time({{ $sel }}[{{ $t.groupRead }}]) unless on () count_over_time({{ $probe }}[{{ include "kconmon-ng.rules.duration" (add $t.resolutionMs (mul 2 $t.evaluationIntervalMs)) }}]) > 1)
{{- else -}}
{{ $fn }}_over_time({{ $sel }}[{{ $t.recWindow }}:{{ $t.evaluationInterval }}])
{{- end -}}
{{- end -}}

{{/* Reads a kconmon-slow record anywhere else: (list $ "<record>{<matchers>}" ["<offset>"]). The record
     changes once per slowInterval; the window keeps the last value through the next evaluation and
     vmalert's delay (prometheusRule.evalDelay). The offset reads it that much earlier. */}}
{{- define "kconmon-ng.slowRec" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
last_over_time({{ index . 1 }}[{{ $t.slowRead }}]{{ if gt (len .) 2 }} offset {{ index . 2 }}{{ end }})
{{- end -}}

{{/* CPU starvation of a source, one series per starving source_node: (list $ "<window>"), the window of
     the verdict it is subtracted from. Any one gauge above its threshold anywhere in the window is
     enough by default. With the optional "sustained" argument, every observed value
     of one gauge must exceed its threshold on at least three samples. An unreadable gauge is absent. */}}
{{- define "kconmon-ng.sourceStarved" -}}
{{- $root := index . 0 -}}
{{- $w := index . 1 -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- $st := include "kconmon-ng.prometheusRule.block" (dict "block" $root.Values.prometheusRule.kconmonAgentStarved "defaults" (dict "schedLatencyP99" 0.1 "throttledRatio" 0.5 "pressureRatio" 0.5)) | fromJson -}}
{{- $latest := and (eq (len .) 3) (eq (index . 2) "latest") -}}
{{- $sustained := and (eq (len .) 3) (eq (index . 2) "sustained") -}}
{{- $checks := list -}}
{{- range $g := list (list "sched_latency_p99_seconds" $st.schedLatencyP99) (list "cpu_throttled_ratio" $st.throttledRatio) (list "cpu_pressure_some_ratio" $st.pressureRatio) -}}
{{- $samples := printf "%s_agent_%s[%s]" $p (index $g 0) $w -}}
{{- $threshold := float64 (index $g 1) -}}
{{- if $latest -}}
{{- $checks = append $checks (printf "last_over_time(%s) > %v" $samples $threshold) -}}
{{- else if $sustained -}}
{{- /* Missing PSI or throttling data cannot borrow samples from another gauge. */ -}}
{{- $checks = append $checks (printf "(min_over_time(%s) > %v and count_over_time(%s) >= 3)" $samples $threshold $samples) -}}
{{- else -}}
{{- $checks = append $checks (printf "max_over_time(%s) > %v" $samples $threshold) -}}
{{- end -}}
{{- end -}}
group by (source_node) (
    {{ join "\n  or\n    " $checks }}
)
{{- end -}}

{{/* Per pair, the increase of a counter over a window: (list "<selector>" "<window>"). */}}
{{- define "kconmon-ng.pairIncrease" -}}
sum by (source_node, destination_node, source_zone, destination_zone) (increase({{ index . 0 }}[{{ index . 1 }}]))
{{- end -}}

{{/* A TCP filter can hover exactly at the majority. Count only probes
     between the first and last samples inside the window in both engines.
     For a monotone counter the first value is the minimum. Use only
     observed growth since the minimum when the agent restarts. */}}
{{- define "kconmon-ng.pairObserved" -}}
{{- $range := printf "%s[%s]" (index . 0) (index . 1) -}}
sum by (source_node, destination_node, source_zone, destination_zone) (
  last_over_time({{ $range }}) - min_over_time({{ $range }})
)
{{- end -}}

{{/* Per pair, failures over probes in a window: (list "<failure selector>" "<probe selector>" "<window>"
     ["<present selector>"]). With the fourth, the failure series may not exist yet (the agent creates a
     tcp_failures reason on its first failure), and a pair reads 0 wherever that one-series-per-pair
     selector is present. A pair without probes in the window has no share. */}}
{{- define "kconmon-ng.pairShare" -}}
{{- $probes := include "kconmon-ng.pairIncrease" (list (index . 1) (index . 2)) -}}
{{- $fails := include "kconmon-ng.pairIncrease" (list (index . 0) (index . 2)) -}}
{{- if gt (len .) 3 -}}
({{ $fails }} or 0 * {{ include "kconmon-ng.pairIncrease" (list (index . 3) (index . 2)) }})
{{- else -}}
{{ $fails }}
{{- end }}
/ ({{ $probes }} > 0)
{{- end -}}

{{/* The network verdict of a pair over a window, 1 or 0: network-class TCP failures and lost pings,
     each above its share. Network-class is timeout, unreachable and refused: with pings lost as well,
     refused is an iptables REJECT on the path. Without ICMP refused cannot be told from a dead agent,
     so it is timeout and unreachable alone; with TCP off, lost pings alone. Takes (list $ "<window>");
     renders nothing with TCP and ICMP both off. */}}
{{- define "kconmon-ng.pairDown" -}}
{{- $root := index . 0 -}}
{{- $w := index . 1 -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- $c := $root.Values.config.checkers -}}
{{- $v := include "kconmon-ng.prometheusRule.verdicts" $root | fromJson -}}
{{- $terms := list -}}
{{- if $c.tcp.enabled -}}
{{- $reasons := ternary "timeout|unreachable|refused" "timeout|unreachable" (and $c.icmp.enabled true) -}}
{{- $terms = append $terms (printf "(\n%s\n  > bool %v\n)" (include "kconmon-ng.pairShare" (list (printf "%s_tcp_failures_total{reason=~\"%s\"}" $p $reasons) (printf "%s_tcp_results_total" $p) $w (printf "%s_tcp_results_total{result=\"fail\"}" $p)) | indent 2) (float64 $v.tcpDownShare)) -}}
{{- end -}}
{{- if $c.icmp.enabled -}}
{{- $terms = append $terms (printf "(\n%s\n  > bool %v\n)" (include "kconmon-ng.pairShare" (list (printf "%s_icmp_results_total{result=\"fail\"}" $p) (printf "%s_icmp_results_total" $p) $w) | indent 2) (float64 $v.icmpDownShare)) -}}
{{- end -}}
{{- join "\n*\n" $terms -}}
{{- end -}}

{{/* The pairs pairDown gives a verdict for, as a vector (values meaningless): (list $ "<window>"). The
     same presence for a fraction of the reads. */}}
{{- define "kconmon-ng.pairProbed" -}}
{{- $root := index . 0 -}}
{{- $w := index . 1 -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- $c := $root.Values.config.checkers -}}
{{- $terms := list -}}
{{- range $proto := list "tcp" "icmp" -}}
{{- if (get $c $proto).enabled -}}
{{- $terms = append $terms (printf "%s > 0" (include "kconmon-ng.pairIncrease" (list (printf "%s_%s_results_total" $p $proto) $w))) -}}
{{- end -}}
{{- end -}}
{{- join "\nand\n" $terms -}}
{{- end -}}

{{/* The verdict thresholds over their defaults, as JSON. */}}
{{- define "kconmon-ng.prometheusRule.verdicts" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.verdicts "defaults" (dict "tcpDownShare" 0.5 "icmpDownShare" 0.5 "tcpOnlyShare" 0.5 "icmpAliveShare" 0.2 "episodeShare" 0.5 "episodeMinPairs" 2)) -}}
{{- end -}}

{{/* A verdict record that holds through missing data: (list $ "<record>"). Where the record is fresh, the
     usual read over two evaluations; where it is absent (a scrape gap, a Prometheus restart) its last
     value within gapBridge, so a gap reads as nothing new rather than as recovery, and the first fresh
     evaluation after it decides again. */}}
{{- define "kconmon-ng.recHeld" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
(max_over_time({{ index . 1 }}[{{ $t.recWindow }}:{{ $t.evaluationInterval }}]) or last_over_time({{ index . 1 }}[{{ $t.gapBridge }}]))
{{- end -}}

{{/* An expression on one line, without the blanks PromQL does not need. The collapse terms inline the
     node conditions more than once, and vmselect refuses a query over -search.maxQueryLen (16384 bytes
     by default). No string in a rule expression holds a blank or a bracket. */}}
{{- define "kconmon-ng.compact" -}}
{{- regexReplaceAll "\\s*([(),{}\\[\\]])\\s*" (regexReplaceAll "\\s+" . " ") "${1}" | trim -}}
{{- end -}}

{{/* kconmon-verdicts: verdicts and ratios per pair and per node, from the raw agent series only; no
     record reads another, so no evaluation waits on a write vmalert has not seen, and the shared
     pieces are the snippets above. Every pair record keeps the four pair labels and leaves out the
     pairs whose source starved within its window. agent.metrics.detail=zone-only exports no pair
     series, so there is nothing to record. */}}
{{- define "kconmon-ng.prometheusRule.verdictRules" -}}
{{- include "kconmon-ng.verdicts.core.pairVerdicts" . }}
{{- include "kconmon-ng.verdicts.node.explained" . }}
{{- include "kconmon-ng.verdicts.groupNu.newNodes" . }}
{{- include "kconmon-ng.verdicts.degraded.uplink" . }}
{{- end -}}

{{/* kconmon-slow: the 24h and 7d windows. Read its records only through kconmon-ng.slowRec. */}}
{{- define "kconmon-ng.prometheusRule.slowRules" -}}
{{- include "kconmon-ng.slow.node.flaps" . }}
{{- include "kconmon-ng.slow.degraded.chronic" . }}
{{- include "kconmon-ng.slow.degraded.baselines" . }}
{{- include "kconmon-ng.slow.degraded.uplink" . }}
{{- end -}}

{{/* The alert path in its order: observability/prometheusrule.yaml puts the records in kconmon-records
     and the alerts in kconmon-alerts. */}}
{{- define "kconmon-ng.prometheusRule.builtinRules" -}}
{{- include "kconmon-ng.alerts.node.episodeRecords" . }}
{{- include "kconmon-ng.alerts.groupCluster.records" . }}
{{- include "kconmon-ng.alerts.node.downRecords" . }}
{{- include "kconmon-ng.alerts.agent.records" . }}
{{- include "kconmon-ng.alerts.self.externalRecords" . }}
{{- include "kconmon-ng.alerts.agent.unresponsiveRecord" . }}
{{- include "kconmon-ng.alerts.levels.records" . }}
{{- include "kconmon-ng.alerts.degraded.uplinkLocus" . }}
{{- include "kconmon-ng.alerts.groupCluster.alerts" . }}
{{- include "kconmon-ng.alerts.groupNu.alerts" . }}
{{- include "kconmon-ng.alerts.degraded.clusterAlert" . }}
{{- include "kconmon-ng.alerts.node.alerts" . }}
{{- include "kconmon-ng.alerts.degraded.nodeAlerts" . }}
{{- include "kconmon-ng.alerts.target.tcpWide" . }}
{{- include "kconmon-ng.alerts.pair.alerts" . }}
{{- include "kconmon-ng.alerts.pmtu.alerts" . }}
{{- include "kconmon-ng.alerts.target.dnsExternal" . }}
{{- include "kconmon-ng.alerts.agent.alerts" . }}
{{- include "kconmon-ng.alerts.self.alerts" . }}
{{- include "kconmon-ng.console.rules" . }}
{{- include "kconmon-ng.group.forOrder" . }}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.verdicts.core.pairVerdicts" -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $v := include "kconmon-ng.prometheusRule.verdicts" . | fromJson -}}
{{- $c := .Values.config.checkers -}}
{{- $unlessFast := printf "unless on (source_node)\n%s" (include "kconmon-ng.sourceStarved" (list . $t.fast)) -}}
{{- if ne (toString .Values.agent.metrics.detail) "zone-only" }}
{{- if or $c.tcp.enabled $c.icmp.enabled }}
{{/* The network verdict over the fast and the slow window: alerts react on the first and hold on
     the second. */}}
- record: kconmon:pair_down:bool
  expr: |-
    {{- printf "(\n%s\n)\n%s" (include "kconmon-ng.pairDown" (list . $t.fast) | indent 2) $unlessFast | nindent 4 }}
- record: kconmon:pair_down_slow:bool
  expr: |-
    {{- printf "(\n%s\n)\nunless on (source_node)\n%s" (include "kconmon-ng.pairDown" (list . $t.slow) | indent 2) (include "kconmon-ng.sourceStarved" (list . $t.slow)) | nindent 4 }}
{{- end }}
{{- if and $c.tcp.enabled $c.icmp.enabled }}
{{/* The agent verdict: TCP fails, whatever the reason, while ICMP answers. Not rendered without ICMP,
     the only thing that tells a dead agent or a TCP filter from a dead path. */}}
- record: kconmon:pair_tcp_only_down:bool
  expr: |-
    {{- $failed := include "kconmon-ng.pairObserved" (list (printf "%s_tcp_results_total{result=\"fail\"}" $p) $t.fast) }}
    {{- $all := include "kconmon-ng.pairObserved" (list (printf "%s_tcp_results_total" $p) $t.fast) }}
    {{- $tcp := printf "%s / (%s > 0)" $failed $all }}
    {{- $icmp := include "kconmon-ng.pairShare" (list (printf "%s_icmp_results_total{result=\"fail\"}" $p) (printf "%s_icmp_results_total" $p) $t.fast) }}
    {{- printf "(\n%s\n  > bool %v\n)\n*\n(\n%s\n  < bool %v\n)\n%s" ($tcp | indent 2) (float64 $v.tcpOnlyShare) ($icmp | indent 2) (float64 $v.icmpAliveShare) $unlessFast | nindent 4 }}
{{- end }}
{{- if $c.udp.enabled }}
{{/* Loss from the packet counters. A burst whose every write failed sent nothing and is no loss (it
     is a failed probe, in pair_fail); a pair that sent nothing in the window has no ratio. */}}
{{- range $rec := list (list "kconmon:pair_udp_loss:ratio_fast" $t.fast) (list "kconmon:pair_loss:ratio_15m" "15m") }}
- record: {{ index $rec 0 }}
  expr: |-
    {{- $sent := include "kconmon-ng.pairIncrease" (list (printf "%s_udp_packets_sent_total" $p) (index $rec 1)) }}
    {{- $recv := include "kconmon-ng.pairIncrease" (list (printf "%s_udp_packets_received_total" $p) (index $rec 1)) }}
    {{- printf "clamp_min(1 - %s / (%s > 0), 0)\nunless on (source_node)\n%s" $recv $sent (include "kconmon-ng.sourceStarved" (list $ (index $rec 1))) | nindent 4 }}
{{- end }}
{{- end }}
{{- if include "kconmon-ng.pmtu.pairs" . }}
- record: kconmon:pair_pmtu_blackhole:ratio
  expr: |-
    {{- include "kconmon-ng.pmtu.pairRecord" . | nindent 4 }}
{{- end }}
{{- $fails := list }}
{{- $probes := list }}
{{- range $proto := list "tcp" "udp" "icmp" }}
{{- if (get $c $proto).enabled }}
{{- $fails = append $fails (include "kconmon-ng.pairIncrease" (list (printf "%s_%s_results_total{result=\"fail\"}" $p $proto) $t.fast)) }}
{{- $probes = append $probes (include "kconmon-ng.pairIncrease" (list (printf "%s_%s_results_total" $p $proto) $t.fast)) }}
{{- end }}
{{- end }}
{{- if $fails }}
{{/* Every failed probe over every probe, TCP, UDP and ICMP alike: a UDP probe fails when no echo came
     back, the bursts that never left the host included. */}}
- record: kconmon:pair_fail:ratio_fast
  expr: |-
    {{- printf "(\n  %s\n)\n/\n(\n  (\n    %s\n  ) > 0\n)\n%s" (join "\n  + " $fails) (join "\n    + " $probes) $unlessFast | nindent 4 }}
{{- end }}
{{- if or $c.tcp.enabled $c.icmp.enabled }}
{{/* The fast episode of a node, 1 or 0 for every node with pairs: more than episodeShare of its pairs
     in one direction down over the episode window, out of at least episodeMinPairs (counted from the
     pair set alone, which needs fewer reads than the verdict). One direction at
     a time, so a cut of one direction is a full majority rather than half of both. Taken at every
     resolution step of the evaluation interval: evaluated only every 30s, a 30s break split evenly
     between two evaluations would be half of each. NodeNetworkFlapping counts its rising edges. */}}
- record: kconmon:node_episode:bool
  expr: |-
    {{- $down := printf "(\n%s\n)\n%s" (include "kconmon-ng.pairDown" (list . $t.episodeWindow) | indent 2) $unlessFast }}
    {{- $probed := printf "(\n%s\n)\n%s" (include "kconmon-ng.pairProbed" (list . $t.episodeWindow) | indent 2) $unlessFast }}
    {{- $dirs := list }}
    {{- range $dir := list (list "out" "source_node") (list "in" "destination_node") }}
    {{- $byNode := printf "label_replace(\n%s,\n  \"node\", \"$1\", \"%s\", \"(.*)\"\n)" ($down | indent 2) (index $dir 1) }}
    {{- $countNode := printf "label_replace(\n%s,\n  \"node\", \"$1\", \"%s\", \"(.*)\"\n)" ($probed | indent 2) (index $dir 1) }}
    {{- $dirs = append $dirs (printf "label_replace(\n  (\n    avg by (node) (\n%s\n    )\n    > bool %v\n  )\n  *\n  (\n    count by (node) (\n%s\n    )\n    >= bool %d\n  ),\n  \"direction\", \"%s\", \"\", \"\"\n)" ($byNode | indent 6) (float64 $v.episodeShare) ($countNode | indent 6) (int64 $v.episodeMinPairs) (index $dir 0)) }}
    {{- end }}
    {{- printf "max_over_time(\n  (\n    max by (node) (\n%s\n    )\n  )[%s:%s]\n)" (join "\nor\n" $dirs | indent 6) (include "kconmon-ng.rules.duration" (max $t.evaluationIntervalMs $t.resolutionMs)) $t.resolution | nindent 4 }}
{{- end }}
{{- end }}
{{- end -}}
