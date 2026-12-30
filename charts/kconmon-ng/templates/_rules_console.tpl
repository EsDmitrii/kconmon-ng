{{/* The console's alerts. */}}

{{/* The console's own alert blocks over their defaults, as JSON. */}}
{{- define "kconmon-ng.prometheusRule.kconmonConsoleDown" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonConsoleDown "defaults" (dict "for" "2m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{/* Whether KconmonConsoleDown renders ($): as set, or, unset, while the chart's ServiceMonitor scrapes the
     console. A console nothing scrapes reads as down for good. */}}
{{- define "kconmon-ng.console.downOn" -}}
{{- if .Values.console.enabled -}}
{{- $on := (include "kconmon-ng.prometheusRule.kconmonConsoleDown" . | fromJson).enabled -}}
{{- if kindIs "invalid" $on }}{{ $on = .Values.serviceMonitor.enabled }}{{ end -}}
{{- if $on }}true{{ end -}}
{{- end -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonConsoleIngesterDisconnected" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonConsoleIngesterDisconnected "defaults" (dict "enabled" true "for" "5m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonConsoleStoreErrors" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonConsoleStoreErrors "defaults" (dict "enabled" true "for" "10m" "severity" "warning" "labels" (dict) "window" "5m" "minErrors" 10 "errorShare" 0)) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonConsoleWebhookDeliveryFailing" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonConsoleWebhookDeliveryFailing "defaults" (dict "enabled" true "for" "1m" "severity" "warning" "labels" (dict))) -}}
{{- end -}}

{{/* What a console alert with for <own> stays quiet under, (list $ "<own for>"), as an unless term to
     append: ClusterNetworkDown and ZonePartition cut the paths a console trouble shows on (its scrape,
     its stream to the controller, its database, its webhook egress). */}}
{{- define "kconmon-ng.console.over" -}}
{{- with include "kconmon-ng.group.overGroups" (list (index . 0) (index . 1)) }} unless on () ({{ . }}){{ end -}}
{{- end -}}

{{/* The same, latched over (list $ "<own for>" "<window>"): for a condition that outlives the cut by up to
     the window, as a count over that window does. */}}
{{- define "kconmon-ng.console.overLatched" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- with include "kconmon-ng.group.overGroups" (list (index . 0) (index . 1)) }} unless on () max_over_time(({{ . }})[{{ index $ 2 }}:{{ $t.evaluationInterval }}]){{ end -}}
{{- end -}}

{{/* A condition that holds down to its hold bar once its strict form was met within the window:
     (list $ "<hold>" "<strict>" "<window>"). An outage hovering at a threshold pages once. */}}
{{- define "kconmon-ng.console.held" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{ index . 1 }} and on () max_over_time(({{ index . 2 }})[{{ index . 3 }}:{{ $t.evaluationInterval }}])
{{- end -}}

{{/* The console's alerts, scope self, one series each: its replicas share one database, one webhook
     pool and one controller, so one trouble is one page. They render with the console. */}}
{{- define "kconmon-ng.console.rules" -}}
{{- if .Values.console.enabled }}
{{- $p := .Values.config.metricsPrefix }}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson }}
{{- with include "kconmon-ng.prometheusRule.kconmonConsoleDown" $ | fromJson }}
{{- if include "kconmon-ng.console.downOn" $ }}
{{- /* build_info and not up: it is the console's under any scrape job name. Down is the console scraped on
       fewer than half of the scrapes over 2 x gapBridge and over S = max(3m, 3 x resolution): a
       Prometheus gap or a rollout up to 5 minutes never reaches the first bar at any for, a crashloop
       does, the second holds it over runs under half of S and clears it once the console is back on
       half of S. A resolution step counts once whichever replicas were scraped in it: a sum over pods
       counts two replicas twice, a max over pods splits one replica at a rollout's pod rename. A step
       counts once it has closed: the first scrape after an absence longer than a window sits in a step
       still open, so the window holds no step until it closes; `or vector(0)` reads that as zero steps,
       else the condition drops for an evaluation and pages again. The bars wait for a scrape older
       than S, so a new install's first scrapes do not stretch the absence before them into a page. The
       long bar counts as missing only steps where the console was seen within the day, so the steps before
       a young console's first scrape are not an outage. */}}
{{- $bi := printf "%s_console_build_info{%s}" $p (include "kconmon-ng.self.ns" $) }}
{{- $lMs := mul 2 $t.gapBridgeMs }}
{{- $l := include "kconmon-ng.rules.duration" $lMs }}
{{- $sMs := max 180000 (mul 3 $t.resolutionMs) }}
{{- $s := include "kconmon-ng.rules.duration" $sMs }}
{{- $slots := printf "(count_over_time(group(count_over_time(%s[%s]))[%%s:%s]) or vector(0)) * 2 < %%d" $bi $t.resolution $t.resolution }}
{{- $missing := printf "(count_over_time(group(present_over_time(%s[24h]) unless on () count_over_time(%s[%s]))[%%s:%s]) or vector(0)) * 2 > %%d" $bi $bi $t.resolution $t.resolution }}
{{- $cond := printf "(absent_over_time(%s[%s]) or %s and on () (absent_over_time(%s[%s]) or %s) and on () present_over_time(%s[24h] offset %s))" $bi $l (printf $missing $l (div $lMs $t.resolutionMs)) $bi $s (printf $slots $s (div $sMs $t.resolutionMs)) $bi $s }}
{{- /* A console on a node in the NodeLost or NodeNetworkDown condition is that node's trouble until
       Kubernetes reschedules it, and a NodeNetworkDown node is never drained: the node is remembered for
       a day. A node NotReady within gapBridge (a reboot, then eviction and an image pull elsewhere) holds
       it while the console was there within 2 x gapBridge. */}}
{{- $quiet := list (printf "max by (node) (last_over_time(%s[%s])) and on (node) %s == 0" $bi $l (include "kconmon-ng.node.ctrl" (list $ "node_ready" "min" $t.gapBridge))) }}
{{- if include "kconmon-ng.node.downOn" $ }}
{{- $quiet = prepend $quiet (printf "max by (node) (last_over_time(%s[24h])) and on (node) max_over_time(%s[%s:%s]) == 1" $bi (include "kconmon-ng.rec" (list $ "kconmon:node_down:bool")) $t.gapBridge $t.evaluationInterval) }}
{{- end }}
{{- $cond = printf "%s unless on () (%s)" $cond (join " or " $quiet) }}
- alert: KconmonConsoleDown
  expr: |-
    {{- include "kconmon-ng.compact" (printf "%s%s" $cond (include "kconmon-ng.console.overLatched" (list $ .for $t.gapBridge))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonConsoleDown" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: {{ printf "console: down, no metrics for %s of %s" $t.gapBridge $l | quote }}
    description: >-
      Console mostly unscraped: pods down, crashlooping or pending. Check the console Deployment and
      target.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonConsoleDown" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonConsoleIngesterDisconnected" $ | fromJson }}
{{- if .enabled }}
{{- /* Every replica at 0 over the fast window and a scrape: a reconnect takes the 15s backoff ceiling and a
       2s grace, and a break under a minute reads 0 on at most four 15s scrapes.
       A replica with ingestion off exports no series. Quiet while the controller had no leader within
       factWindow, or was not scraped (absent): a failover or a controller outage is the controller
       alerts' page, and the reconnect after it lands inside the window. */}}
{{- $ns := include "kconmon-ng.self.ns" $ }}
{{- $cond := printf "max(max_over_time(%s_console_ingester_connected{%s}[%s])) == 0 unless on () max_over_time(absent(%s_controller_leader{%s} == 1)[%s:%s]) == 1" $p $ns (include "kconmon-ng.rules.duration" (add $t.fastMs $t.resolutionMs)) $p $ns $t.factWindow $t.evaluationInterval }}
- alert: KconmonConsoleIngesterDisconnected
  expr: |-
    {{- include "kconmon-ng.compact" (printf "%s%s" $cond (include "kconmon-ng.console.over" (list $ .for))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonConsoleIngesterDisconnected" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: "console: controller event stream down, all replicas"
    description: >-
      Live events and incident history stop. Check console logs, then its egress to the controller
      gRPC port.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonConsoleIngesterDisconnected" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonConsoleStoreErrors" $ | fromJson }}
{{- if .enabled }}
{{- $cfgMs := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonConsoleStoreErrors.window" .window) | int64 }}
{{- $wMs := max $cfgMs (int64 $t.fastMs) }}
{{- $w := include "kconmon-ng.rules.duration" $wMs }}
{{- /* A burst stays in the window for the window's length, held at half the bars, so only for keeps a
       break under a minute (a database switchover) quiet: for under window + 1m is refused, and raised
       to it where a long resolution stretches the window, as the window itself is. */}}
{{- $forMs := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonConsoleStoreErrors.for" .for) | int64 }}
{{- if lt $forMs (add $cfgMs 60000) }}
{{- fail (printf "prometheusRule.kconmonConsoleStoreErrors.for (%v) is shorter than its window (%v) + 1m: a burst of errors under a minute, a database switchover, stays in the window for the window's length and would page. Set for to %s or more." .for .window (include "kconmon-ng.rules.duration" (add $cfgMs 60000))) }}
{{- end }}
{{- $for := ternary (include "kconmon-ng.rules.duration" (add $wMs 60000)) .for (lt $forMs (add $wMs 60000)) }}
{{- $minErrors := int64 .minErrors }}
{{- $share := float64 .errorShare }}
{{- if lt $minErrors 1 }}
{{- fail "prometheusRule.kconmonConsoleStoreErrors.minErrors must be 1 or more: at 0 every evaluation without a query would count" }}
{{- end }}
{{- $ns := include "kconmon-ng.self.ns" $ }}
{{- $q := printf "%s_console_store_queries_total" $p }}
{{- /* A caller that gave up (result="canceled", a closed browser tab) is neither an error nor a query
       the database answered, so it is out of the share. Every error left is the database failing, and
       a lasting one pages whatever its share of the traffic: errorShare defaults to 0, a bar only for a
       console whose own sporadic errors are noise. Once both bars were met within the window, it holds
       down to half of each. */}}
{{- $ratio := printf "sum(increase(%s{result=\"error\",%s}[%s])) / sum(increase(%s{result!=\"canceled\",%s}[%s]))" $q $ns $w $q $ns $w }}
{{- $errs := printf "sum(increase(%s{result=\"error\",%s}[%s]))" $q $ns $w }}
{{- $strict := printf "%s >= %v and on () %s >= %d" $ratio $share $errs $minErrors }}
{{- $hold := printf "%s >= %v and on () %s >= %d" $ratio (divf $share 2) $errs (div (add $minErrors 1) 2) }}
- alert: KconmonConsoleStoreErrors
  expr: |-
    {{- include "kconmon-ng.compact" (printf "%s%s" (include "kconmon-ng.console.held" (list $ $hold $strict $w)) (include "kconmon-ng.console.over" (list $ $for))) | nindent 4 }}
  for: {{ $for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonConsoleStoreErrors" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: {{ printf "console store: {{ $value | humanizePercentage }} of queries failing, %s" $w | quote }}
    description: >-
      Console database queries fail; history, users and audit suffer. Check the database, then console
      logs.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonConsoleStoreErrors" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonConsoleWebhookDeliveryFailing" $ | fromJson }}
{{- if .enabled }}
{{- /* Per endpoint, from its row: failing from its first delivery that failed after all retries until
       its next success, whichever replica delivered (every replica exports the same row). Both gauges
       are held per endpoint over gapBridge + a scrape + an evaluation, so a rollout, a failed scrape or
       a database blip up to gapBridge neither resolves a page nor pages it again: a blip keeps the
       series away up to its length and a scrape (the replica's minute of exporting after its last read
       covers its 15s reads on both sides), and the hold's steps sit off the scrapes by up to an
       evaluation. Per endpoint, not per series, so a gone pod's last 1 does not outlive the success the
       next pod reads. A switched-off or deleted endpoint reads 0 before its series go, so it resolves
       at once. */}}
{{- $ns := include "kconmon-ng.self.ns" $ }}
{{- $hold := include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.resolutionMs $t.evaluationIntervalMs) }}
{{- $held := printf "last_over_time((max by (endpoint) (%s_console_webhook_endpoint_%%s{%s}))[%s:%s])" $p $ns $hold $t.evaluationInterval }}
{{- $last := printf $held "last_delivery_timestamp_seconds" }}
{{- $failing := printf "%s == 1" (printf $held "failing") }}
{{- $cond := $failing }}
{{- with include "kconmon-ng.group.overGroups" (list $ .for) }}
{{- /* A delivery ClusterNetworkDown or ZonePartition broke stays the endpoint's last outcome after the cut,
       until its next delivery, however long that takes, and a cut can take the console's scrape with it.
       So the cut's span is kept from the group records alone: when the condition began and when it last
       held, cuts less than gapBridge apart counting as one. begin reads end as the previous evaluation
       left it, so it comes first: Prometheus shows a rule what the rules before it wrote in the same
       evaluation. An endpoint whose last outcome falls in [begin - gapBridge, end] is the cut's (the retry
       ladder ends 4.5-6.5m after the first try, the 60s group condition up to ~2m later), whenever its
       series is seen; it stays latched while that outcome is its last, a later one releases it, so the
       next failure pages. The span keeps only the latest cut, so the latch carries itself while the
       endpoint's series are away, however long, and a later cut does not turn it into a page. A
       switched-off endpoint keeps its last outcome, so it is still the cut's when switched on again; an
       endpoint deleted while latched leaves an idle latch series (ids are never reused, nothing else
       reads it). The other endpoints read 0. The alert also tests the span
       itself: when the console's scrape returns after the cut, vmalert sees the latch written in the
       same evaluation only on the next one. */}}
{{- $gb := div $t.gapBridgeMs 1000 }}
{{- $begin := "kconmon:console_cut_begin:timestamp" }}
{{- $end := "kconmon:console_cut_end:timestamp" }}
{{- $latch := "kconmon:console_webhook_cut_failure:timestamp" }}
- record: {{ $begin }}
  expr: |-
    {{- include "kconmon-ng.compact" (printf "last_over_time(%s[%s]) and on () last_over_time(%s[%s]) > time() - %d or vector(time()) and on () (%s) or last_over_time(%s[%s])" $begin $t.gapBridge $end $t.gapBridge $gb . $begin $t.gapBridge) | nindent 4 }}
- record: {{ $end }}
  expr: |-
    {{- include "kconmon-ng.compact" (printf "vector(time()) and on () (%s) or last_over_time(%s[%s])" . $end $t.gapBridge) | nindent 4 }}
{{- $inCut := printf "%s >= scalar(last_over_time(%s[%s])) - %d <= scalar(last_over_time(%s[%s]))" $last $begin $t.groupRead $gb $end $t.groupRead }}
- record: {{ $latch }}
  expr: |-
    {{- include "kconmon-ng.compact" (printf "%s or last_over_time(%s[%s]) >= on (endpoint) %s or 0 * %s or last_over_time(%s[%s]) > 0" $inCut $latch $t.gapBridge $last $last $latch $t.gapBridge) | nindent 4 }}
{{- $cond = printf "%s unless on (endpoint) (last_over_time(%s[%s]) > 0 or %s)" $cond $latch $t.groupRead $inCut }}
{{- end }}
- alert: KconmonConsoleWebhookDeliveryFailing
  expr: |-
    {{- include "kconmon-ng.compact" (printf "%s%s" $cond (include "kconmon-ng.console.over" (list $ .for))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonConsoleWebhookDeliveryFailing" "rule" . "scope" "self") | nindent 4 }}
  annotations:
    summary: {{ "webhook {{ $labels.endpoint }}: last delivery failed after retries" | quote }}
    description: >-
      Notifications to this endpoint are lost. Check its last status under Settings, Webhooks, then
      console egress.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonConsoleWebhookDeliveryFailing" }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}
