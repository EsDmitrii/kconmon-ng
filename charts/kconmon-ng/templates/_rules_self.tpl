{{/* kconmon's own rule path: the controller alerts and KconmonExternalAgentDown. */}}

{{- define "kconmon-ng.agent.externalHold" -}}
{{- $b := include "kconmon-ng.prometheusRule.externalAgentDown" . | fromJson -}}
{{- $lag := (include "kconmon-ng.agent.split" (list . "prometheusRule.externalAgentDown.for" $b.for) | fromJson).lagMs -}}
{{- include "kconmon-ng.rules.duration" (add (include "kconmon-ng.rules.timing" . | fromJson).factBridgeMs (include "kconmon-ng.rules.ms" (list "prometheusRule.externalAgentDown.for" $b.for) | int64) $lag) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonControllerDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonControllerDown "defaults" (dict "enabled" true "for" "5m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonControllerNotScraped" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonControllerNotScraped "defaults" (dict "enabled" true "for" "5m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonControllerDegraded" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonControllerDegraded "defaults" (dict "enabled" true "for" "5m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.externalAgentDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.externalAgentDown "defaults" (dict "enabled" true "for" "5m" "severity" "warning" "labels" (dict) "clusterShare" 0.5)) -}}
{{- end -}}

{{/* Without a block (--reuse-values from 2.x) for is two evaluations: the deadman reads its window
     already, for only rides out one late evaluation. */}}
{{- define "kconmon-ng.prometheusRule.kconmonRecordsMissing" -}}
{{- $b := include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonRecordsMissing "defaults" (dict "enabled" true "for" "" "severity" "critical" "labels" (dict))) | fromJson -}}
{{- if empty $b.for -}}
{{- $_ := set $b "for" (include "kconmon-ng.rules.duration" (mul 2 (int64 (include "kconmon-ng.rules.timing" . | fromJson).evaluationIntervalMs))) -}}
{{- end -}}
{{- toJson $b -}}
{{- end -}}

{{/* KconmonRecordsMissing's terms ($) as JSON: window, witnesses, absent (one test per witness) and expr.
     A witness per group that carries critical pages: kconmon:pair_down:bool has a sample whenever one
     scraped agent probes a peer; kconmon:node_down:bool writes a zero for every node and is the longest
     verdict expression, the likeliest victim of a query limit. They and up are read over gapBridge + E, so
     a hole in rule evaluation up to 5 minutes pages nothing, and a 0 where no agent answers keeps a fresh
     install and a scrape outage quiet: fewer than two scraped agents is the scrape's own trouble. A starved
     agent does not count: pair_down drops a starved source on the same fast reading, so a fleet starved
     whole has no pair verdict and is KconmonAgentStarved's.
     kconmon-records' witness is node_down or cluster_down, and only while cluster_down renders: on vmalert
     evaluating that group before the verdicts at a 60s resolution, node_down's zero writer reads no pair
     verdict and a healthy fleet has no node_down series at all, so node_down alone is no witness. */}}
{{- define "kconmon-ng.self.recordsMissing" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $w := include "kconmon-ng.rules.duration" (add (int64 $t.gapBridgeMs) (int64 $t.evaluationIntervalMs)) -}}
{{- $wit := list "kconmon:pair_down:bool" -}}
{{- $reads := list (list "kconmon:pair_down:bool") -}}
{{- $alertRecs := list -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled -}}
{{- if include "kconmon-ng.node.downOn" . -}}
{{- $alertRecs = append $alertRecs "kconmon:node_down:bool" -}}
{{- end -}}
{{- $alertRecs = append $alertRecs "kconmon:cluster_down:bool" -}}
{{- end -}}
{{- with $alertRecs -}}
{{- $wit = append $wit (first .) }}{{ $reads = append $reads . -}}
{{- end -}}
{{- $absent := list -}}
{{- range $reads -}}
{{- if eq (len .) 1 -}}
{{- $absent = append $absent (printf "absent_over_time(%s[%s])" (first .) $w) -}}
{{- else -}}
{{- $seen := list -}}
{{- range . -}}
{{- $seen = append $seen (printf "max_over_time(%s[%s])" . $w) -}}
{{- end -}}
{{- $absent = append $absent (printf "absent(%s)" (join " or " $seen)) -}}
{{- end -}}
{{- end -}}
{{- /* up is binary. Count successes after excluding starvation, with an
       explicit zero when no targets remain. Keep the absent witness on the
       left so the alert still has value one and no target labels. */ -}}
{{- $starved := printf "label_join(%s, \"node\", \"\", \"source_node\")" (include "kconmon-ng.sourceStarved" (list . $t.fast)) -}}
{{- $agents := printf "min_over_time((sum((%s) unless on (node) %s) or vector(0))[%s:%s])>1" (include "kconmon-ng.agent.up" .) $starved $w $t.evaluationInterval -}}
{{- /* Fresh agents can be scraped before they have a plan during a controller outage. */ -}}
{{- $agents = printf "%s and max(count_over_time(%s_probe_intended[%s]))>1" $agents .Values.config.metricsPrefix $t.fast -}}
{{- $expr := include "kconmon-ng.compact" (printf "(%s) and %s" (join " or " $absent) $agents) -}}
{{- toJson (dict "window" $w "witnesses" $wit "absent" $absent "expr" $expr) -}}
{{- end -}}


{{/* The controller's scrape targets ($). The job regex as for the agents: the chart's
     ServiceMonitor names the job after the controller Service, and hand-written jobs usually carry
     "kconmon" and "controller". */}}
{{- define "kconmon-ng.self.up" -}}
{{- $name := include "kconmon-ng.controller.fullname" . -}}
{{- $job := ".*kconmon.*controller.*" -}}
{{- if not (and (contains "kconmon" $name) (contains "controller" $name)) -}}
{{- $job = printf "%s|%s" (regexQuoteMeta $name) $job -}}
{{- end -}}
up{job=~{{ $job | quote }},{{ include "kconmon-ng.self.ns" . }}}
{{- end -}}

{{/* The release's own self and console series ($): the chart's ServiceMonitors put the release namespace
     on every target, so a second release in the same Prometheus neither masks nor doubles these alerts.
     A series without the label still matches: a scrape job of one's own that drops it keeps working. */}}
{{- define "kconmon-ng.self.ns" -}}
namespace=~{{ printf "%s|" .Release.Namespace | quote }}
{{- end -}}

{{/* KconmonAgentStarved's window ($): the fast window, as the verdicts read starvation, but never over
     max(4m, resolution + 30s), one sample at least: past a 1m resolution the fast window would hold a
     single spike longer than the default for, and the floor below would refuse the default. */}}
{{- define "kconmon-ng.self.starvedWindow" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- include "kconmon-ng.rules.duration" (min (int64 $t.fastMs) (max 240000 (add (int64 $t.resolutionMs) 30000))) -}}
{{- end -}}

{{/* `for` plus the factBridge the self conditions wait first, as a duration: (list $ "<for>"). */}}
{{- define "kconmon-ng.self.after" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- include "kconmon-ng.rules.duration" (add (int64 $t.factBridgeMs) (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64)) -}}
{{- end -}}

{{/* The self alerts' terms as JSON ($), and the `for` floors they need.
       noLeader      no controller reported leader at any sample of the last factBridge: a failover
                     (lease 17s) and a rollout are silent at any for.
       unscraped     a controller target still in service discovery failed a scrape within the longer
                     for + factBridge. With noLeader it is KconmonControllerNotScraped, without it
                     KconmonControllerDown: a crashed or deleted pod leaves service discovery (a stale
                     up), and a failure it had on the way out must not hold ControllerDown off. The
                     window outlasts for, so a crashloop that answers a scrape now and then cannot
                     restart both for timers.
       degraded      the degraded flag (any reason), an informer unsynced all of factBridge, or a
                     state store error within max(2m, 2 x resolution + 1m): two re-Loads of a failing
                     ConfigMap at 60s, so errors that keep coming hold it without a gap.
       externalSaid  the controller's last word on each external agent within factBridge: its registered
                     and lost gauges, at 0 or 1.
       externalLost  lost at that word.
       externalKnown registered or lost at that word: the count the cluster series' share is taken of.
       speaking      a leader scraped and not degraded at every evaluation of factWindow: a degraded leader
                     exports no agent gauges, and a leader fresh from its start says nothing for its sync
                     grace. Until one speaks, kconmon:external_agent_lost:bool keeps its last word. */}}
{{- define "kconmon-ng.self.terms" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $ns := include "kconmon-ng.self.ns" . -}}
{{- $leader := printf "max(max_over_time(%s_controller_leader{%s}[%s])) == 1" $p $ns $t.factBridge -}}
{{- /* A scrape gap or a Prometheus restart up to 5 minutes leaves both controller conditions true for
       up to gapBridge - factBridge; for must outlast that, with 30s for a late evaluation. */ -}}
{{- $floor := add (sub (int64 $t.gapBridgeMs) (int64 $t.factBridgeMs)) 30000 -}}
{{- $w := int64 $t.factBridgeMs -}}
{{- range $key := list "kconmonControllerDown" "kconmonControllerNotScraped" -}}
{{- $b := include (printf "kconmon-ng.prometheusRule.%s" $key) $ | fromJson -}}
{{- $w = max $w (add (int64 $t.factBridgeMs) (include "kconmon-ng.rules.ms" (list (printf "prometheusRule.%s.for" $key) $b.for) | int64)) -}}
{{- if and $b.enabled (lt (include "kconmon-ng.rules.ms" (list (printf "prometheusRule.%s.for" $key) $b.for) | int64) $floor) -}}
{{- fail (printf "prometheusRule.%s.for (%s) is under %s: a Prometheus restart or a scrape gap up to 5 minutes leaves no controller sample for up to %s (gapBridge %s - factBridge %s), and a shorter for pages it. Set for to %s or more." $key $b.for (include "kconmon-ng.rules.duration" $floor) (include "kconmon-ng.rules.duration" (sub (int64 $t.gapBridgeMs) (int64 $t.factBridgeMs))) $t.gapBridge $t.factBridge (include "kconmon-ng.rules.duration" $floor)) -}}
{{- end -}}
{{- end -}}
{{- $st := include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" . | fromJson -}}
{{- $sw := include "kconmon-ng.self.starvedWindow" . -}}
{{- $stFloor := add 90000 (include "kconmon-ng.rules.ms" (list "window" $sw) | int64) -}}
{{- if and $st.enabled (lt (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentStarved.for" $st.for) | int64) $stFloor) -}}
{{- fail (printf "prometheusRule.kconmonAgentStarved.for (%s) is under %s: KconmonAgentStarved reads each gauge's peak over %s, so a shorter for pages a starvation under a minute, such as an agent's start. Set for to %s or more." $st.for (include "kconmon-ng.rules.duration" $stFloor) $sw (include "kconmon-ng.rules.duration" $stFloor)) -}}
{{- end -}}
{{- $ext := include "kconmon-ng.prometheusRule.externalAgentDown" . | fromJson -}}
{{- if and $ext.enabled (lt (include "kconmon-ng.rules.ms" (list "prometheusRule.externalAgentDown.for" $ext.for) | int64) 60000) -}}
{{- fail (printf "prometheusRule.externalAgentDown.for (%s) is under 1m: an external agent that restarts for under a minute is evicted and reads lost meanwhile, and a shorter for pages the restart. Set for to 1m or more." $ext.for) -}}
{{- end -}}
{{- $sel := printf "%s_node_agent{external=\"true\",state=%%s,%s}" $p $ns -}}
{{- $last := printf "max by (node) (last_over_time(%%s[%s]))" $t.factBridge -}}
{{- $speaking := printf "min_over_time(((max(%s_controller_leader{%s}) == 1 unless on () max(%s_controller_degraded{%s}) == 1) or vector(0))[%s:%s]) == 1" $p $ns $p $ns $t.factWindow $t.evaluationInterval -}}
{{- $store := include "kconmon-ng.rules.duration" (max 120000 (add (mul 2 (int64 $t.resolutionMs)) 60000)) -}}
{{- $out := dict
    "noLeader" (printf "absent(%s)" $leader)
    "unscraped" (printf "group(min_over_time(%s[%s]) == 0 and on (job, instance) %s)" (include "kconmon-ng.self.up" .) (include "kconmon-ng.rules.duration" $w) (include "kconmon-ng.self.up" .))
    "degraded" (printf "max(%s_controller_degraded{%s}) == 1 or min(max_over_time(%s_controller_informer_synced{%s}[%s])) == 0 or sum(increase(%s_controller_state_store_errors_total{%s}[%s])) > 0" $p $ns $p $ns $t.factBridge $p $ns $store)
    "externalSaid" (printf $last (printf $sel "~\"registered|lost\""))
    "externalLost" (printf "%s == 1" (printf $last (printf $sel "\"lost\"")))
    "externalKnown" (printf "%s == 1" (printf $last (printf $sel "~\"registered|lost\"")))
    "speaking" $speaking -}}
{{- toJson $out -}}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.alerts.self.externalRecords" -}}
{{- $self := include "kconmon-ng.self.terms" . | fromJson }}
{{- with include "kconmon-ng.prometheusRule.externalAgentDown" . | fromJson }}
{{- if .enabled }}
{{- $self := include "kconmon-ng.self.terms" $ | fromJson }}
{{- $t := include "kconmon-ng.rules.timing" $ | fromJson }}
{{- $split := include "kconmon-ng.agent.split" (list $ "prometheusRule.externalAgentDown.for" .for) | fromJson }}
{{/* KconmonExternalAgentDown's per-agent condition, 1 or 0 for every external agent registered or
     lost, as kconmon:agent_missing:bool. While no leader speaks it keeps its own last value, with no
     time bound (owner, 15.11): a controller outage is nothing new about the agent. A speaking leader
     ends the keep, at once for an agent it has a word on, for the rest after factWindow. */}}
{{- $keep := printf "last_over_time(kconmon:external_agent_lost:bool[%s]) unless on (node) %s unless on () %s" (include "kconmon-ng.rules.duration" (add (int64 $t.gapBridgeMs) (int64 $t.evaluationIntervalMs))) $self.externalSaid $self.speaking }}
- record: kconmon:external_agent_lost:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group by (node) (%s or (%s) == 1) or 0 * group by (node) (%s or %s)" $self.externalLost $keep $self.externalKnown $keep) | nindent 4 }}
{{/* The external agents lost for the split's lag: what the alert counts and lists. */}}
- record: kconmon:external_agent_down:bool
  expr: |-
    {{- include "kconmon-ng.agent.held" (list $ "kconmon:external_agent_lost:bool" $split.window) | nindent 4 }}
- record: kconmon:external_agent_down_fleet:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or vector(0)" (include "kconmon-ng.agent.fleetCond" (list $ "kconmon:external_agent_down:bool" .clusterShare $split.for (include "kconmon-ng.agent.externalHold" $)))) | nindent 4 }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.self.alerts" -}}
{{- $prefix := .Values.config.metricsPrefix -}}
{{- $self := include "kconmon-ng.self.terms" . | fromJson }}
{{- with include "kconmon-ng.prometheusRule.kconmonControllerDown" . | fromJson }}
{{- if .enabled }}
- alert: KconmonControllerDown
  expr: |-
    {{- printf "%s unless on () %s" $self.noLeader $self.unscraped | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonControllerDown" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: >-
      kconmon-ng controller: no leader for {{ include "kconmon-ng.self.after" (list $ .for) }}
    description: >-
      Agents probe a frozen peer list, node and agent alerts lack controller data. Check the
      controller pods and lease.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonControllerDown" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonControllerNotScraped" . | fromJson }}
{{- if .enabled }}
{{- /* A zone split or a cluster outage that cuts Prometheus off the controller explains it. */}}
{{- $over := "" }}
{{- with include "kconmon-ng.group.overGroups" (list $ .for) }}
{{- $over = printf " unless on () (%s)" (include "kconmon-ng.compact" .) }}
{{- end }}
- alert: KconmonControllerNotScraped
  expr: |-
    {{- printf "%s and on () %s%s" $self.noLeader $self.unscraped $over | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonControllerNotScraped" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: >-
      kconmon-ng controller: not scraped for {{ include "kconmon-ng.self.after" (list $ .for) }}
    description: >-
      No controller data, so node and agent alerts are blind. Check the controller pods, then
      NetworkPolicy.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonControllerNotScraped" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonControllerDegraded" . | fromJson }}
{{- if .enabled }}
{{- $q := printf "max by (reason) (%s_controller_degraded{%s}) == 1" $prefix (include "kconmon-ng.self.ns" $) }}
{{- $_ := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonControllerDegraded.for" .for) }}
- alert: KconmonControllerDegraded
  expr: |-
    {{- $self.degraded | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonControllerDegraded" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: {{ printf "{{ $r := query `%s` }}kconmon-ng controller: degraded, {{ if $r }}{{ range $i, $s := $r }}{{ if $i }}, {{ end }}{{ $s.Labels.reason }}{{ end }}{{ else }}informer unsynced or store errors{{ end }}" $q | quote }}
    description: >-
      Without agent presence the leader plans from registrations and keeps a node whose registration
      ran out listed as lost. Check its RBAC on pods and ConfigMaps.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonControllerDegraded" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.externalAgentDown" . | fromJson }}
{{- if .enabled }}
{{- $q := include "kconmon-ng.compact" (printf "%s == 1" (include "kconmon-ng.rec" (list $ "kconmon:external_agent_down:bool"))) }}
{{- $split := include "kconmon-ng.agent.split" (list $ "prometheusRule.externalAgentDown.for" .for) | fromJson }}
- alert: KconmonExternalAgentDown
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.agent.fleet" (list $ "kconmon:external_agent_down:bool" .clusterShare $split.for (include "kconmon-ng.agent.externalHold" $))) | nindent 4 }}
  for: {{ $split.for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "externalAgentDown" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: {{ printf "{{ if $labels.node }}{{ $labels.node }}: external agent lost, no heartbeat{{ else }}{{ $n := query `%s` | sortByLabel \"node\" }}{{ len $n }} external agents lost, no heartbeat{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}{{ end }}" $q | quote }}
    nodes: {{ printf "{{ if not $labels.node }}{{ range $i, $s := query `%s` | sortByLabel \"node\" }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}" $q | quote }}
    description: >-
      The controller gets no heartbeat from the external agent. Check the host, then its route to the
      gateway.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonExternalAgentDown" }}
{{- end }}
{{- end }}
{{- if include "kconmon-ng.node.pairVerdicts" . }}
{{- with include "kconmon-ng.prometheusRule.kconmonRecordsMissing" . | fromJson }}
{{- if .enabled }}
{{- $rm := include "kconmon-ng.self.recordsMissing" $ | fromJson }}
{{- $_ := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonRecordsMissing.for" .for) }}
{{- $names := "{{ $s := \"\" }}" }}
{{- range $i, $a := $rm.absent }}
{{- $names = printf "%s{{ if query `%s` }}{{ if $s }}{{ $s = print $s \", \" }}{{ end }}{{ $s = print $s %q }}{{ end }}" $names $a (index $rm.witnesses $i) }}
{{- end }}
- alert: KconmonRecordsMissing
  expr: |-
    {{- $rm.expr | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonRecordsMissing" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: >-
      kconmon records: not written for {{ $rm.window }}, network alerts cannot fire
    records: {{ printf "%s{{ $s }}" $names | quote }}
    description: >-
      NodeNetworkDown, NodesUnreachable, ZonePartition and ClusterNetworkDown read these records. Check
      the rule engine for failing rules (query limits) and, on vmalert, -remoteWrite.url.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonRecordsMissing" }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}
