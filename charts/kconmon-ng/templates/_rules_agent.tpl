{{/* KconmonAgentUnresponsive, KconmonAgentsMissing, KconmonAgentNotReporting, KconmonAgentStarved. */}}

{{/* The agent alert blocks over their defaults, as JSON. A 2.5.2 kconmonAgentsMissing block keeps its
     for under --reuse-values; the windows below come from these defaults. */}}
{{- define "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonAgentUnresponsive "defaults" (dict "enabled" true "for" "3m" "severity" "warning" "labels" (dict) "threshold" 0.5 "minPeers" 3)) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonAgentsMissing" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonAgentsMissing "defaults" (dict "enabled" true "for" "1m" "severity" "warning" "labels" (dict) "podWindow" "15m" "lostFor" "10m" "clusterShare" 0.5)) -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.kconmonAgentNotReporting" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonAgentNotReporting "defaults" (dict "enabled" true "for" "1m" "severity" "warning" "labels" (dict) "notScrapedFor" "10m" "clusterShare" 0.5)) -}}
{{- end -}}

{{/* Whether KconmonAgentUnresponsive renders: it reads kconmon:pair_tcp_only_down:bool, which needs TCP,
     ICMP and the per-pair series. */}}
{{- define "kconmon-ng.agent.unresponsiveOn" -}}
{{- $c := .Values.config.checkers -}}
{{- if and (include "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" . | fromJson).enabled (include "kconmon-ng.node.pairVerdicts" .) $c.tcp.enabled $c.icmp.enabled }}true{{ end -}}
{{- end -}}

{{- define "kconmon-ng.agent.anyOn" -}}
{{- if or (include "kconmon-ng.agent.unresponsiveOn" .) (include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson).enabled (include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson).enabled (include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" . | fromJson).enabled }}true{{ end -}}
{{- end -}}

{{/* kconmon-ng.tcpWide.supp for this alert, whose condition reads the pair verdicts itself while
     kconmon:tcp_wide:bool comes from kconmon-records. That group may run ahead of kconmon-verdicts, and
     at a resolution coarser than the interval the record is then built from a verdict one resolution
     older than the ones the condition reads, so the record's hold counts that trail (resolution -
     interval) less: otherwise the condition's `for` can run out an evaluation before the policy's
     record has held, and a false page goes out for an evaluation. Reading the record through
     kconmon-ng.recRead does not help: a record built from older verdicts has no earlier sample to find. */}}
{{- define "kconmon-ng.agent.tcpWideSupp" -}}
{{- if (include "kconmon-ng.pair.on" . | fromJson).wide -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.tcpProbesFailingClusterWide" . | fromJson -}}
{{- $own := include "kconmon-ng.rules.ms" (list "for" (include "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" . | fromJson).for) | int64 -}}
{{- $trail := max 0 (sub (int64 $t.groupReadMs) (mul 2 (int64 $t.evaluationIntervalMs))) -}}
{{- $d := max (int64 $t.recWindowMs) (sub (min (include "kconmon-ng.rules.ms" (list "prometheusRule.tcpProbesFailingClusterWide.for" $b.for) | int64) $own) $trail) -}}
{{- $window := include "kconmon-ng.rules.duration" $d -}}
{{- $strict := printf "min_over_time(%s[%s:%s]) == 1" (include "kconmon-ng.tcpWide.rec" (list . "kconmon:tcp_wide:bool")) $window $t.evaluationInterval -}}
{{- /* A phase-aligned subquery can miss this evaluation's strict record.
       A full set of positive writes also counts. A zero between evaluation
       steps vetoes both paths, including after an interval change. */ -}}
{{- if ge $d (int64 $t.groupReadMs) -}}
{{- $samples := div (add $d (sub $t.evaluationIntervalMs 1)) $t.evaluationIntervalMs -}}
{{- $strict = printf "(%s or sum_over_time(kconmon:tcp_wide:bool[%s]) >= %d) unless min_over_time(kconmon:tcp_wide:bool[%s]) == 0" $strict $window $samples $window -}}
{{- end -}}
{{ $strict }} or ({{ include "kconmon-ng.tcpWide.rec" (list . "kconmon:tcp_wide_hold:bool") }} == 1 and on () {{ include "kconmon-ng.tcpWide.armed" . }})
{{- end -}}
{{- end -}}

{{/* A single graceful exit can briefly leave a replacement unregistered.
     After a recovery the old majority can still hold. Let the pending
     timer expire no earlier than two raw reads after the exit. A
     second departure, a lost or absent verdict, or more than one evaluation
     of bad pod samples beyond the exit lets the normal timer finish. Keep
     the original verdict for the fleet and for readers of agent_missing. */}}
{{- define "kconmon-ng.agent.missingGrace" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $prefix := (index . 0).Values.config.metricsPrefix -}}
{{- $sel := printf "%s_node_agent{external=\"false\",state=%%q}" $prefix -}}
{{- $res := int64 $t.resolutionMs -}}
{{- $timer := include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64 -}}
{{- if and (ge $timer $res) (ge $timer (int64 $t.evaluationIntervalMs)) -}}
{{- $wait := max 0 (sub (mul 2 $res) $timer) -}}
{{- $late := include "kconmon-ng.rules.duration" (add $wait $timer) -}}
{{- $window := include "kconmon-ng.rules.duration" (add $res $res (mul 2 $timer) $t.evaluationIntervalMs) -}}
{{- $depart := printf $sel "departed" -}}
{{- $history := include "kconmon-ng.rules.duration" (add $t.gapBridgeMs (max 60000 (mul 2 $res)) $res) -}}
{{- $step := include "kconmon-ng.rules.duration" (max (int64 $t.evaluationIntervalMs) $res) -}}
{{- /* Require an observed transition out of registration. Never interfere
       with a fault that was already active before the departure. */ -}}
{{- $transition := printf "max_over_time((max by (node) (max_over_time(%s[%s])) == 1 and on (node) max by (node) (max_over_time(%s[%s] offset %s)) == 1)[%s:%s]) == 1" $depart $t.groupRead (printf $sel "registered") $t.groupRead $t.groupRead $history $step -}}
{{- $once := printf "(max by (node) (sum_over_time(%s[%s])) == 1 and on (node) %s)" $depart $history $transition -}}
{{- $confirmed := printf "max by (node) (max_over_time(%s_node_agent{external=\"false\",state=~\"absent|lost\"}[%s])) == 1" $prefix $window -}}
{{- $pending := printf "max by (node) (max_over_time(%s[%s])) == 1" $depart $late -}}
{{- if gt $wait 0 -}}
{{- $pending = printf "(%s unless on (node) max by (node) (max_over_time(%s[%s])) == 1)" $pending $depart (include "kconmon-ng.rules.duration" $wait) -}}
{{- end -}}
{{- $n := add 2 (div (int64 $t.evaluationIntervalMs) $res) -}}
{{- $pod := printf "sum by (node) (sum_over_time(%s_node_agent_pod{state=~\"pending|not_ready|crashloop\"}[%s])) >= %d" $prefix $window $n -}}
{{- /* An active crash loop can last six minutes beyond the last back-off.
       A graceful restart in that hold must not end the page. */ -}}
{{- $loop := printf "max by (node) (max_over_time(%s_node_agent_pod{state=\"crashloop\"}[6m])) == 1" $prefix -}}
{{- printf "(%s unless on (node) (%s or %s or %s or %s))" $once $confirmed $pending $pod $loop -}}
{{- end -}}
{{- end -}}

{{/* An agent alert from its per-node record, turning into one series for the cluster ({}, the count
     as its value) once the record holds for clusterShare of its series (N: it writes 0 for every other
     node it counts), and two at least: (list $ "<record>" <share> "<own for>" "<hold>"). Reading N from
     the record keeps the hold's nested window inside promtool's 10,000-sample cap at 125 nodes. One
     cause behind half the fleet is one trouble. Once
     that share has held for the alert's for, the cluster series holds while any node is in the record,
     for up to hold after the share last held, and the per-node series stay out: a fleet trouble that
     recovers node by node is still one page (the T4.3b latch, with one node as the hold bar).
     After a gap in rule evaluation the alert reads its own group's record one evaluation late (subquery
     points; vmalert's read-back), and in vmalert a record that reads another record of the group comes
     back one more evaluation late, so the per-node read is empty there; the record's last sample within
     gapBridge + 2 x E stands in, and a hole up to 5m keeps one page. */}}
{{- define "kconmon-ng.agent.fleet" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $fleet := include "kconmon-ng.agent.fleetCond" . -}}
{{- $last := printf "last_over_time(%s[%s])" (index . 1) (include "kconmon-ng.rules.duration" (add (int64 $t.gapBridgeMs) (mul 2 (int64 $t.evaluationIntervalMs)))) -}}
{{/* The fleet series wins on the empty key. Only an absent fleet lets the per-node series through. */}}
{{- printf "(%s or on () ((%s or %s) == 1))" $fleet (include "kconmon-ng.rec" (list (index . 0) (index . 1))) $last -}}
{{- end -}}

{{/* The cluster series of kconmon-ng.agent.fleet, same arguments. The hold ends at the first evaluation
     the record is empty, which its _fleet record (kconmon:agent_missing_fleet:bool) remembers: a node
     entering the record after the fleet trouble cleared is its own page, not the cluster series again.
     A missing fleet record (a gap in rule evaluation) leaves the hold to the time bound alone. */}}
{{- define "kconmon-ng.agent.fleetCond" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- /* Count only explicit ones, even if an extra record writes a nonbinary
       value. The count is also the alert value. While armed, one remaining node
       suffices until an explicit zero clears the fleet. Only the normal
       threshold arms a new incident. */ -}}
{{- $rn := printf "count(%s == 1)" (include "kconmon-ng.rec" (list $root (index . 1))) -}}
{{- $bar := printf "clamp_min(%v * count(%s), 2)" (float64 (index . 2)) (include "kconmon-ng.rec" (list $root (index . 1))) -}}
{{- $held := include "kconmon-ng.rules.duration" (max $t.recWindowMs (include "kconmon-ng.rules.ms" (list "for" (index . 3)) | int64)) -}}
{{- $armed := printf "max_over_time((min_over_time(((%s or vector(0)) >= bool scalar(%s))[%s:%s]))[%s:%s]) == 1" $rn $bar $held $t.evaluationInterval (index . 4) $t.evaluationInterval -}}
{{- $self := include "kconmon-ng.rec" (list $root (regexReplaceAll ":bool$" (index . 1) "_fleet:bool")) -}}
{{- $cond := printf "%s >= (group(%s unless on () %s == 0) or %s)" $rn $armed $self $bar -}}
{{- if eq (index . 1) "kconmon:agent_missing:bool" -}}
{{- /* On the first evaluation after a stall the group read can still be empty.
       Keep the previous fleet decision only until the per-node record returns.
       Bound both reads so the fleet record cannot keep itself alive. */ -}}
{{- $bridge := include "kconmon-ng.rules.duration" (add (int64 $t.gapBridgeMs) (mul 2 (int64 $t.evaluationIntervalMs))) -}}
{{- $cond = printf "(%s or (last_over_time(kconmon:agent_missing_fleet:bool[%s]) == 1 and on () last_over_time(%s[%s]) == 1 unless on () %s))" $cond $bridge (index . 1) $bridge (include "kconmon-ng.rec" (list $root (index . 1))) -}}
{{- end -}}
{{- $cond -}}
{{- end -}}

{{/* The hold of the agent alerts' cluster series ($): for + the window the per-node condition reads,
     the longer one for KconmonAgentsMissing; factBridge for KconmonExternalAgentDown. The alerts that
     count a node only after the lag of kconmon-ng.agent.split hold that much longer: a node still in
     the condition when the hold ends is counted already and pages a minute later, so without it a
     straggler would page a lag sooner than its own series did before it was counted. */}}
{{- define "kconmon-ng.agent.missingHold" -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson -}}
{{- $pw := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.podWindow" $b.podWindow) | int64 -}}
{{- $lf := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.lostFor" $b.lostFor) | int64 -}}
{{- include "kconmon-ng.rules.duration" (add (max $pw $lf) (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.for" $b.for) | int64)) -}}
{{- end -}}

{{- define "kconmon-ng.agent.notReportingHold" -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson -}}
{{- include "kconmon-ng.rules.duration" (add (include "kconmon-ng.rules.ms" (list "window" (include "kconmon-ng.agent.notReportingWindow" .)) | int64) (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentNotReporting.for" $b.for) | int64)) -}}
{{- end -}}

{{/* KconmonAgentStarved's per-node condition ($): starved within every starvedWindow. The verdicts
     leave a starving source's probes out on the same reading, so this is the page for what they
     drop. A source with no gauge sample in that window is not scraped: a starved agent answers
     /metrics in runs (a CPU quota of a few ms a period leaves minutes without one), and the page
     must not end while the quota holds. For those the starved reading of the last bridge stands, the
     alert's for or gapBridge, whichever is longer; one sample in the window and the window rules. */}}
{{- define "kconmon-ng.agent.starvedCond" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" . | fromJson -}}
{{- $w := include "kconmon-ng.self.starvedWindow" . -}}
{{- $bridge := include "kconmon-ng.rules.duration" (max (int64 $t.gapBridgeMs) (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentStarved.for" $b.for) | int64)) -}}
{{- $now := include "kconmon-ng.sourceStarved" (list . $w) -}}
{{- $held := printf "(%s)\nunless on (source_node)\ngroup by (source_node) (count_over_time(%s_agent_sched_latency_p99_seconds[%s]))" (include "kconmon-ng.sourceStarved" (list . $bridge)) .Values.config.metricsPrefix $w -}}
{{- printf "group by (node) (label_replace((%s)\nor\n(%s), \"node\", \"$1\", \"source_node\", \"(.*)\")) %s" $now $held (include "kconmon-ng.agent.over" (list . $t.factWindow $b.for)) -}}
{{- end -}}

{{- define "kconmon-ng.agent.starvedHold" -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" . | fromJson -}}
{{- $lag := (include "kconmon-ng.agent.split" (list . "prometheusRule.kconmonAgentStarved.for" $b.for) | fromJson).lagMs -}}
{{- include "kconmon-ng.rules.duration" (add (include "kconmon-ng.rules.ms" (list "window" (include "kconmon-ng.self.starvedWindow" .)) | int64) (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentStarved.for" $b.for) | int64) $lag) -}}
{{- end -}}

{{/* An agent alert whose `for` is the whole wait, split between its counted record and the rule:
     (list $ "<values key>" "<for>") as JSON. lag: how long a node holds the condition before it is
     counted, for less a minute (never under groupRead - evaluationInterval, so window is a valid read
     of the record); window: the range that reads it, lag plus the evaluation a rule's own for counts
     first, so the page lands at for as before; for: what the rule waits after that. The fleet form
     restarts the rule's for whenever a series turns from a node's into the cluster's or back, so a
     count hovering at the bar would never page with the whole wait there; now a switch costs a minute. */}}
{{- define "kconmon-ng.agent.split" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $f := include "kconmon-ng.rules.ms" (list (index . 1) (index . 2)) | int64 -}}
{{- $lag := max (sub (int64 $t.groupReadMs) (int64 $t.evaluationIntervalMs)) (sub $f 60000) -}}
{{- toJson (dict "lagMs" $lag "window" (include "kconmon-ng.rules.duration" (add $lag (int64 $t.evaluationIntervalMs))) "for" (include "kconmon-ng.rules.duration" (max 0 (sub $f $lag)))) -}}
{{- end -}}

{{/* The record an agent alert of kconmon-ng.agent.split counts, from its per-node record: (list $
     "<per-node record>" "<window>"). 1 for a node at 1 in every sample of the window that also has a
     sample within gapBridge before it: a series that just appeared (a new agent, a fresh install) has
     no window behind it, and would otherwise count from its first sample. gapBridge, not one
     evaluation, because a Prometheus or vmalert restart leaves the same hole in every node's record,
     and every node failing at once would resolve the alert and page it again. A node's window must also
     be as full as the fullest node's less one sample: a restart's hole is in every node's series, a node's
     own absence (a reboot) only in its own, so that node counts a full window after its return. 0 for
     every other node of the record. */}}
{{- define "kconmon-ng.agent.held" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $r := index . 1 -}}
{{- $w := index . 2 -}}
{{- $back := include "kconmon-ng.rules.duration" (add (include "kconmon-ng.rules.ms" (list "window" $w) | int64) (int64 $t.gapBridgeMs)) -}}
{{- printf "(min_over_time(%s[%s]) == 1 and on (node) count_over_time(%s[%s]) > count_over_time(%s[%s]) and on (node) count_over_time(%s[%s]) >= scalar(max(count_over_time(%s[%s]))) - 1) or 0 * last_over_time(%s[%s])" $r $w $r $back $r $w $r $w $r $w $r $t.groupRead -}}
{{- end -}}

{{/* A short back-off can fall entirely between controller scrapes. Compare starts
     within one target, so replacing a pod during rollout cannot look like a crash.
     Require a recent registration loss too. Restarts during an established
     overload with uninterrupted registration must not advance the handoff. */}}
{{- define "kconmon-ng.agent.restarting" -}}
{{- $start := include "kconmon-ng.node.agentUpSelector" . | replace "up{" "process_start_time_seconds{" -}}
(group by (node) (max_over_time({{ $start }}[6m]) > min_over_time({{ $start }}[6m])) and on (node) max by (node) ({{ .Values.config.metricsPrefix }}_node_agent_pod{state="not_ready"}) == 1 and on (node) max by (node) (max_over_time({{ .Values.config.metricsPrefix }}_node_agent{state="lost",external="false"}[6m])) == 1)
{{- end -}}

{{/* KconmonAgentsMissing's per-node condition ($): a pod not running on a Ready node for more than half
     of podWindow and Ready now (a NotReady node takes its pod with it), or the agent lost for lostFor. A not ready
     pod whose agent is registered still works and talks to the controller; if its peers cannot reach
     it, that is KconmonAgentUnresponsive. Each state is aggregated per node before they meet, and the
     raw reads step at max(evaluation, resolution): stepping finer than the data changes buys nothing,
     and the matrix of a 125-node fleet at [15m:30s] stays inside promtool's 10,000-sample cap. */}}
{{- define "kconmon-ng.agent.missingCond" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson -}}
{{- $prefix := .Values.config.metricsPrefix -}}
{{- $pw := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.podWindow" $b.podWindow) | int64 -}}
{{- $lf := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.lostFor" $b.lostFor) | int64 -}}
{{- $sel := printf "%s_node_agent{external=\"false\",state=%%q}" $prefix -}}
{{- $one := printf "max by (node) (last_over_time(%%s[%s]))" $t.factBridge -}}
{{- /* The pod arm reads the controller's last word within gapBridge: a scrape gap or a Prometheus restart
       is nothing new about a pod, and the one-hot gauges change value at once on a real change. */ -}}
{{- $held := printf "max by (node) (last_over_time(%%s[%s]))" $t.gapBridge -}}
{{- $bad := printf "clamp_max(%s + (%s unless on (node) %s == 1 or 0 * %s) + %s, 1)" (printf $held (printf "%s_node_agent_pod{state=~\"pending|crashloop\"}" $prefix)) (printf $held (printf "%s_node_agent_pod{state=\"not_ready\"}" $prefix)) (printf $held (printf $sel "registered")) (printf $held (printf "%s_node_agent_pod{state=~\"pending|crashloop\"}" $prefix)) (printf $held (printf $sel "absent")) -}}
{{- $step := include "kconmon-ng.rules.duration" (max (int64 $t.evaluationIntervalMs) (int64 $t.resolutionMs)) -}}
{{- /* Out of service within the last max(1m, 2 x resolution) too, so a pod back in service resolves it
       at once rather than once the window's majority passes. A CrashLoopBackOff within 6m counts as out
       of service, in the majority as well: the kubelet's back-off caps at 5m, and an agent that works
       4-5 minutes between crashes is out only half of each cycle. So a crashloop is over about 6
       minutes after its last restart. Only a crashloop that persists counts so ($loop): a
       CrashLoopBackOff seen for max(1m, 3 x resolution) in all within podWindow, a back-off that holds
       or restarts that repeat. Without it an agent restart's 10-20s back-off is out of service only
       while it lasts, and two restarts minutes apart are not most of the window. Both arms need the
       node known to the controller the whole window: a joining node's first pull would otherwise be
       all of its short history. */ -}}
{{- $recent := include "kconmon-ng.rules.duration" (max 60000 (mul 2 (int64 $t.resolutionMs))) -}}
{{- $crash := printf "max by (node) (max_over_time(%s_node_agent_pod{state=\"crashloop\"}[6m])) == 1" $prefix -}}
{{- $loop := printf "max by (node) (sum_over_time(%s_node_agent_pod{state=\"crashloop\"}[%s])) >= %d" $prefix $b.podWindow (max 3 (div (add 60000 (sub (int64 $t.resolutionMs) 1)) (int64 $t.resolutionMs))) -}}
{{- /* Reconstruct only the history of a confirmed loop. For entry and recovery
       still require an actual recent back-off or a bad pod. Five replacements
       in one pod span the kubelet's short back-offs (10, 20, 40, 80, 160s).
       Require repeated lost registration while unready as independent evidence.
       Compare adjacent held starts so a failed scrape neither hides a restart
       nor counts it twice. */ -}}
{{- $history := printf "(%s or %s)" $crash (include "kconmon-ng.agent.restarting" .) -}}
{{- $starts := printf "%s[%s]" (include "kconmon-ng.node.agentUpSelector" . | replace "up{" "process_start_time_seconds{") $t.gapBridge -}}
{{- $start := printf "last_over_time(%s)" $starts -}}
{{- $prior := printf "last_over_time(%s offset %s)" $starts $step -}}
{{- $lostPod := printf "(max by (node) (%s) == 1 and on (node) max by (node) (%s_node_agent_pod{state=\"not_ready\"}) == 1)" (printf $sel "lost") $prefix -}}
{{- $restarts := printf "(max by (node) (count_over_time((%s > %s)[%s:%s])) >= 5 and on (node) count_over_time(%s[%s:%s]) >= 3)" $start $prior $b.podWindow $step $lostPod $b.podWindow $step -}}
{{- $loop = printf "(%s or %s)" $loop $restarts -}}
{{- /* Held for the crash hold once it has held: early back-offs are seen in one sample each, and the
       first leaving podWindow before the next is seen would break a lasting crashloop's page in two. */ -}}
{{- $loop = printf "group by (node) (max_over_time((%s)[6m:%s]))" $loop $step -}}
{{- $known := printf "group by (node) (last_over_time(%s_node_ready[%s] offset %%s))" $prefix $t.factBridge -}}
{{- /* A scrape gap at the age boundary does not make an old node new.
       Never borrow age from a previous node that departed under the same name.
       Keep the actual lost and Ready checks on their original windows. */ -}}
{{- $age := printf "group by (node) (last_over_time(%s_node_ready[%s] offset %s))" $prefix $t.gapBridge $b.lostFor -}}
{{- $departed := printf "last_over_time(%s[%s] offset %s) == 1" (printf $sel "departed") $t.gapBridge $b.lostFor -}}
{{- $lostKnown := printf "(%s unless on (node) %s)" $age $departed -}}
{{- /* The majority counts evaluations out of service on a Ready node, against half of podWindow's steps,
       not a share of the Ready ones: a reboot's own NotReady time counts for nothing, and a pod stuck
       after the return pages as a rollout's stuck pod does, not a podWindow of Ready time later. */ -}}
{{- /* Ready now is the last word within gapBridge: a scrape gap is nothing new about the node. */ -}}
{{- $ready := printf "min by (node) (%s_node_ready) == 1" $prefix -}}
{{- $readyNow := printf "min by (node) (last_over_time(%s_node_ready[%s])) == 1" $prefix $t.gapBridge -}}
{{- $bar := divf $pw (mul 2 (max (int64 $t.evaluationIntervalMs) (int64 $t.resolutionMs))) -}}
{{- $podArm := printf "(sum_over_time(((%s or %s) and on (node) %s)[%s:%s]) > %v and on (node) %s or sum_over_time((%s and on (node) %s)[%s:%s]) > %v) and on (node) (max_over_time((%s)[%s:%s]) == 1 or %s and on (node) %s) and on (node) %s and on (node) %s" $history $bad $ready $b.podWindow $step $bar $loop $bad $ready $b.podWindow $step $bar $bad $recent $step $crash $loop $readyNow (printf $known $b.podWindow) -}}
{{- /* A NotReady node with a lost agent is NodeLost's, or maintenance, which pages nothing. */ -}}
{{- $lostArm := printf "min_over_time((%s)[%s:%s]) == 1 and on (node) min by (node) (min_over_time(%s_node_ready[%s])) == 1 and on (node) %s" (printf $one (printf $sel "lost")) $b.lostFor $step $prefix $b.lostFor $lostKnown -}}
{{- /* A lost agent in a node's fast episode is NodeNetworkDown's while it is on, also while it holds a
       flapping node's episode back: lostFor and that hold end close together, and vmalert, reading
       kconmon:node_down:bool an evaluation late, would page here first. */ -}}
{{- $episodeOwner := include "kconmon-ng.pair.bandOn" . -}}
{{- if and .Values.config.checkers.icmp.enabled $episodeOwner -}}
{{- $lostArm = printf "(%s unless on (node) max_over_time(%s[%s:%s]) == 1)" $lostArm (include "kconmon-ng.rec" (list . "kconmon:node_episode:bool")) $b.lostFor $t.evaluationInterval -}}
{{- end -}}
{{- /* The node record over lostFor: the pod arm needs a Ready node, which NodeLost never is. */ -}}
{{- printf "group by (node) (%s or %s) %s" $podArm $lostArm (include "kconmon-ng.agent.over" (list . $b.lostFor $b.for)) -}}
{{- end -}}

{{/* KconmonAgentUnresponsive's per-node condition ($), the value the share of its checkers that fail. The
     agent's own trouble is KconmonAgentsMissing's while its pod is not running or its agent is not
     registered (a crashlooping agent refuses connects while the node answers pings), and
     KconmonAgentStarved's while it starves; factWindow, as for every raw fact. A restart within it holds
     the node back unless the condition had held for `for` before it, read from its record over the fact's
     window, the record's read and an evaluation: a liveness kill of an overloaded agent that paged is no
     recovery, while a hung agent the controller calls lost before `for` runs out stays
     KconmonAgentsMissing's. */}}
{{- define "kconmon-ng.agent.unresponsiveCond" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" . | fromJson -}}
{{- $prefix := .Values.config.metricsPrefix -}}
{{- /* A scrape gap removes the fast verdict. At 60s dedup the alerts group
       can also run before the next surviving write. Keep each checker's last
       verdict through the gap, including a fresh zero on recovery. Use the
       same population for the share, failed count and checker floor. */ -}}
{{- $tcp := printf "last_over_time(kconmon:pair_tcp_only_down:bool[%s:%s])" $t.gapBridge $t.evaluationInterval -}}
{{- /* A node whose uplink loses packets fails TCP towards its peers too (30.11): its pairs out, not a
       dead agent on the other end; the node itself below. */ -}}
{{- $up := include "kconmon-ng.uplinkDegraded.explains" . -}}
{{- if $up }}{{ $tcp = printf "%s unless on (source_node) label_join(%s, \"source_node\", \"\", \"node\")" $tcp $up }}{{ end -}}
{{- $inb := printf "label_join(%s, \"node\", \"\", \"destination_node\")" $tcp -}}
{{- /* Held for `for` as the alert counts it: evaluations from the first pending one up to `for` later,
       so the window is `for` rounded up to an evaluation, plus one. */ -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $held := max $t.groupReadMs (add (mul (div (add (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentUnresponsive.for" $b.for) | int64) (sub $e 1)) $e) $e) $e) -}}
{{- /* Each exclusion matches only on node. Keep the controller facts
       disjoint by state and union every matching series before the join. */ -}}
{{- $pod := printf "max_over_time(%s_node_agent_pod{state=~\"pending|crashloop|none\"}[%s]) == 1" $prefix $t.factWindow -}}
{{- $agent := printf "max_over_time(%s_node_agent{external=\"false\",state=~\"lost|absent|departed\"}[%s]) == 1" $prefix $t.factWindow -}}
{{- $grace := include "kconmon-ng.rules.duration" (add $t.factWindowMs $t.groupReadMs $t.evaluationIntervalMs) -}}
{{- $prior := printf "max_over_time(min_over_time(kconmon:agent_unresponsive:bool[%s:%s])[%s:%s]) == 1" (include "kconmon-ng.rules.duration" $held) $t.evaluationInterval $grace $t.evaluationInterval -}}
{{- $starved := include "kconmon-ng.sourceStarved" (list . $t.factWindow) -}}
{{- $facts := printf "((%s or %s) unless on (node) %s) or label_join(%s, \"node\", \"\", \"source_node\")" $pod $agent $prior $starved -}}
{{- /* KconmonAgentsMissing owns the node once it holds it: an overload whose liveness kills turn into a
       crashloop hands over instead of paging both. */ -}}
{{- if (include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson).enabled -}}
{{- $facts = printf "%s or %s == 1" $facts (include "kconmon-ng.rec" (list . "kconmon:agent_missing:bool")) -}}
{{- end -}}
{{- with $up }}{{ $facts = printf "%s or %s" $facts . }}{{ end -}}
{{- with include "kconmon-ng.tcpWide.tail" (list .) }}
{{- $facts = printf "%s or label_join(%s, \"node\", \"\", \"destination_node\")" $facts . -}}
{{- end -}}
{{- printf "(avg by (node) (%s) >= %v and sum by (node) (%s) >= scalar(clamp(count(count by (destination_node) (%s)) - 1, 2, %d)))" $inb (float64 $b.threshold) $inb $tcp (int64 $b.minPeers) -}}
{{- printf " unless on (node) (%s) %s" $facts (include "kconmon-ng.agent.over" (list . $t.factWindow $b.for)) -}}
{{- with include "kconmon-ng.agent.tcpWideSupp" . }}{{ printf " unless on () (%s)" . }}{{ end -}}
{{- end -}}

{{/* KconmonAgentNotReporting's window ($): notScrapedFor, never under 5m + 2 x resolution, so a
     Prometheus restart or a scrape gap up to 5 minutes pages nothing. */}}
{{- define "kconmon-ng.agent.notReportingWindow" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson -}}
{{- include "kconmon-ng.rules.duration" (max (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentNotReporting.notScrapedFor" $b.notScrapedFor) | int64) (int64 $t.gapBridgeMs)) -}}
{{- end -}}

{{/* KconmonAgentNotReporting's per-node condition ($): registered at every controller sample of the
     window, without one successful scrape in it; a target that left service discovery has no up at all
     and counts too. External agents are in: they register through the gateway and are scraped like the
     rest. With NodeNetworkDown on, a node in a fast episode within the window has a network trouble that
     alert owns, also while it holds a flapping node's short episode back. */}}
{{- define "kconmon-ng.agent.notReportingCond" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson -}}
{{- $w := include "kconmon-ng.agent.notReportingWindow" . -}}
{{- $reg := printf "%s_node_agent{state=\"registered\"}" .Values.config.metricsPrefix -}}
{{- $episode := "" -}}
{{- if include "kconmon-ng.pair.bandOn" . -}}
{{- $episode = printf " unless on (node) max_over_time(%s[%s:%s]) == 1" (include "kconmon-ng.rec" (list . "kconmon:node_episode:bool")) $w $t.evaluationInterval -}}
{{- if (include "kconmon-ng.pair.on" . | fromJson).pnd -}}
{{- /* The ends of a pair down within the window that no node alert and no down agent explains: a node
       Prometheus is cut off from is that pair's trouble, PairNetworkDown's. A pair with an explained end
       quiets neither end. A cut counts once it has held PairNetworkDown's for, so the pair alert can page
       it: blips under that page nothing and must not quiet an agent that is unscraped of its own. The
       hold is never under two evaluations, the least a verdict read may span (a for under the interval
       pages at the second true evaluation anyway). */ -}}
{{- $why := printf "(%s or %s)" (include "kconmon-ng.pair.nodeEnds" (list . $w "" $b.for)) (include "kconmon-ng.pair.agentDown" .) -}}
{{- $pndFor := include "kconmon-ng.rules.ms" (list "prometheusRule.pairNetworkDown.for" (include "kconmon-ng.prometheusRule.pairNetworkDown" . | fromJson).for) | int64 -}}
{{- $hold := include "kconmon-ng.rules.duration" (max $pndFor (mul 2 (int64 $t.evaluationIntervalMs))) -}}
{{- $held := printf "min_over_time(kconmon:pair_down:bool[%s]) == 1" $hold -}}
{{- $cut := include "kconmon-ng.pair.unlessEnds" (list (printf "max_over_time((%s)[%s:%s]) == 1" $held $w $t.evaluationInterval) $why $why) -}}
{{- $episode = printf "%s unless on (node) (label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.*)\") or label_replace(%s, \"node\", \"$1\", \"destination_node\", \"(.*)\"))" $episode $cut $cut -}}
{{- end -}}
{{- end -}}
{{- printf "max by (node) (min_over_time(%s[%s])) == 1 unless on (node) max by (node) (max_over_time(%s[%s])) == 1%s %s" $reg $w (include "kconmon-ng.agent.up" .) $w $episode (include "kconmon-ng.agent.over" (list . $w $b.for)) -}}
{{- end -}}

{{/* The agent scrape targets, in-cluster and external, per node: (list $). */}}
{{- define "kconmon-ng.agent.up" -}}
{{- $name := include "kconmon-ng.agent.fullname" . -}}
{{- $job := ".*kconmon.*|.*agent-external.*" -}}
{{- if not (contains "kconmon" $name) -}}
{{- $job = printf "%s|%s" (regexQuoteMeta $name) $job -}}
{{- end -}}
{{- if include "kconmon-ng.scrapeConfig.externalAgents.enabled" . -}}
{{- $ext := include "kconmon-ng.scrapeConfig.externalAgents.jobName" . -}}
{{- if not (or (contains "agent-external" $ext) (contains "kconmon" $ext)) -}}
{{- $job = printf "%s|%s" (regexQuoteMeta $ext) $job -}}
{{- end -}}
{{- end -}}
up{job=~{{ $job | quote }}, node!=""}
{{- end -}}

{{/* The self alert blocks and KconmonAgentStarved's alert keys over their defaults, as JSON. A 2.5.2
     kconmonControllerDown or externalAgentDown block keeps its values under --reuse-values (severity
     critical, externalAgentDown off); kconmonAgentStarved's thresholds come in through
     kconmon-ng.sourceStarved. */}}
{{- define "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.kconmonAgentStarved "defaults" (dict "enabled" true "for" "10m" "severity" "warning" "labels" (dict) "clusterShare" 0.5)) -}}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.alerts.agent.records" -}}
{{- $prefix := .Values.config.metricsPrefix -}}
{{- if (include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson).enabled }}
{{/* KconmonAgentsMissing's per-node condition, 1 or 0 for every node expected to run an agent: the
     alert, its cluster series and the hold of that series read it through kconmon-ng.rec instead of
     computing it four times. Here and not in kconmon-verdicts: it reads kconmon:node_down:bool. */}}
- record: kconmon:agent_missing:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group by (node) (%s) or 0 * group by (node) (last_over_time(%s_node_agent{external=\"false\",state!=\"not_expected\"}[%s]) == 1)" (include "kconmon-ng.agent.missingCond" .) .Values.config.metricsPrefix (include "kconmon-ng.rules.timing" . | fromJson).gapBridge) | nindent 4 }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson }}
{{/* Whether KconmonAgentsMissing's cluster series held at this evaluation, 1 or 0: its hold reads it. */}}
- record: kconmon:agent_missing_fleet:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or vector(0)" (include "kconmon-ng.agent.fleetCond" (list $ "kconmon:agent_missing:bool" .clusterShare .for (include "kconmon-ng.agent.missingHold" $)))) | nindent 4 }}
{{- end }}
{{- end }}
{{- if (include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson).enabled }}
{{/* KconmonAgentNotReporting's per-node condition, 1 or 0 for every node whose agent is registered, as
     kconmon:agent_missing:bool. */}}
- record: kconmon:agent_not_reporting:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group by (node) (%s) or 0 * group by (node) (last_over_time(%s_node_agent{state=\"registered\"}[%s]) == 1)" (include "kconmon-ng.agent.notReportingCond" .) .Values.config.metricsPrefix (include "kconmon-ng.rules.timing" . | fromJson).gapBridge) | nindent 4 }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson }}
- record: kconmon:agent_not_reporting_fleet:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or vector(0)" (include "kconmon-ng.agent.fleetCond" (list $ "kconmon:agent_not_reporting:bool" .clusterShare .for (include "kconmon-ng.agent.notReportingHold" $)))) | nindent 4 }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" . | fromJson }}
{{- if .enabled }}
{{- $split := include "kconmon-ng.agent.split" (list $ "prometheusRule.kconmonAgentStarved.for" .for) | fromJson }}
{{/* KconmonAgentStarved's per-node condition, 1 or 0 for every agent that reports its scheduling
     latency (the Go runtime gives every agent that gauge), as kconmon:agent_missing:bool. */}}
- record: kconmon:agent_starving:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "%s or 0 * group by (node) (label_replace(last_over_time(%s_agent_sched_latency_p99_seconds[%s]), \"node\", \"$1\", \"source_node\", \"(.*)\"))" (include "kconmon-ng.agent.starvedCond" $) $prefix (include "kconmon-ng.rules.timing" $ | fromJson).gapBridge) | nindent 4 }}
{{/* A fast-window maximum can outlive a short starvation. Require the
     last sample at admission to agree with the held condition. Missing
     scrapes are not evidence of recovery. Keep the admission while the
     held condition lasts, allowing one evaluation for faster scrapes.
     For long windows two healthy scrapes before the current window also
     separate bursts that would otherwise add up to a fleet incident. */}}
- record: kconmon:agent_starved:bool
  expr: |-
    {{- $held := include "kconmon-ng.agent.held" (list $ "kconmon:agent_starving:bool" $split.window) -}}
    {{- $tim := include "kconmon-ng.rules.timing" $ | fromJson -}}
    {{- $recent := include "kconmon-ng.rules.duration" (max (int64 $tim.resolutionMs) (int64 $tim.evaluationIntervalMs)) -}}
    {{- $now := include "kconmon-ng.sourceStarved" (list $ $recent "latest") -}}
    {{- $fast := include "kconmon-ng.self.starvedWindow" $ -}}
    {{- $fastMs := include "kconmon-ng.rules.ms" (list "window" $fast) | int64 -}}
    {{- $seen := $fast -}}
    {{- if lt (int64 $tim.resolutionMs) (int64 $tim.evaluationIntervalMs) -}}
    {{- $seen = include "kconmon-ng.rules.duration" (add $fastMs $tim.evaluationIntervalMs) -}}
    {{- end -}}
    {{- $healthy := printf "group by (node) (label_join((count_over_time(%s_agent_sched_latency_p99_seconds[%s]) unless on (source_node) %s), \"node\", \"\", \"source_node\"))" $prefix $recent $now -}}
    {{- $eligible := printf "max_over_time((min_over_time(kconmon:agent_starving:bool[%s]) == 1 unless on (node) %s)[%s:%s])" $split.window $healthy $seen $tim.evaluationInterval -}}
    {{- /* Subqueries miss the current phased record. Admit a held node
         with direct evidence from its latest raw reading on this tick. */ -}}
    {{- $eligible = printf "(%s or group by (node) (label_join(%s, \"node\", \"\", \"source_node\")))" $eligible $now -}}
    {{- $interval := mul 2 (max (int64 $tim.resolutionMs) (int64 $tim.evaluationIntervalMs)) -}}
    {{- if and (gt $fastMs $interval) (gt (int64 $split.lagMs) $fastMs) -}}
    {{- $two := include "kconmon-ng.rules.duration" $interval -}}
    {{- $ok := printf "group by (node) (label_join((count_over_time(%s_agent_sched_latency_p99_seconds[%s]) >= 2 unless on (source_node) %s), \"node\", \"\", \"source_node\"))" $prefix $two (include "kconmon-ng.sourceStarved" (list $ $two)) -}}
    {{- $eligible = printf "(%s unless on (node) max_over_time((%s)[%s:%s] offset %s))" $eligible $ok (include "kconmon-ng.rules.duration" (sub $split.lagMs $fastMs)) $tim.evaluationInterval $fast -}}
    {{- end -}}
    {{- include "kconmon-ng.compact" (printf "((%s) and on (node) %s) or 0 * last_over_time(kconmon:agent_starving:bool[%s])" $held $eligible $tim.groupRead) | nindent 4 }}
- record: kconmon:agent_starved_fleet:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group(%s) or vector(0)" (include "kconmon-ng.agent.fleetCond" (list $ "kconmon:agent_starved:bool" .clusterShare $split.for (include "kconmon-ng.agent.starvedHold" $)))) | nindent 4 }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.agent.unresponsiveRecord" -}}
{{- if include "kconmon-ng.agent.unresponsiveOn" . }}
{{/* KconmonAgentUnresponsive's condition per node, 1 or 0 for every node expected to run an agent: the
     condition reads it back to tell a restart during the trouble from a restart that is the trouble. */}}
- record: kconmon:agent_unresponsive:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group by (node) (%s) or 0 * group by (node) (last_over_time(%s_node_agent{external=\"false\",state!=\"not_expected\"}[%s]) == 1)" (include "kconmon-ng.agent.unresponsiveCond" .) .Values.config.metricsPrefix (include "kconmon-ng.rules.timing" . | fromJson).gapBridge) | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.agent.alerts" -}}
{{- $pt := include "kconmon-ng.rules.timing" . | fromJson }}
{{- /* The pair alerts' explanations hold over the slow window or factWindow, whichever is longer: past
       the pair verdict's own hold, so a pair alert does not take over from a node alert that resolves. */}}
{{- $pw := include "kconmon-ng.rules.duration" (max $pt.slowMs $pt.factWindowMs) }}
{{- if include "kconmon-ng.agent.unresponsiveOn" . }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentUnresponsive" . | fromJson }}
{{- /* A hung agent reads as an unresponsive one (readiness timeouts, pings pass, still registered)
       until the controller calls it lost: the eviction sweep (TTL, checked every TTL/2) and the 30s
       lost grace. The scrapes the lost state needs to land fit in the half fast window the TCP verdict
       needs to build (2 x resolution, at most 30s under 15s). Under that for, a hang pages here first
       and as KconmonAgentsMissing after. */}}
{{- /* controllerAgentTtl is a Go duration (1.5m, 45.5s); the floor rounds up to the millisecond. */}}
{{- $floor := ceil (addf (divf (mulf 1.5 (include "kconmon-ng.durationNanos" $.Values.config.controllerAgentTtl | float64)) 1000000.0) 30000.0) | int64 }}
{{- if lt (include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentUnresponsive.for" .for) | int64) $floor }}
{{- fail (printf "prometheusRule.kconmonAgentUnresponsive.for (%v) is under %s, the time the controller takes to call a silent agent lost (1.5 x config.controllerAgentTtl %v for the eviction sweep, and the 30s lost grace): a hung agent reads as unresponsive until then and as KconmonAgentsMissing after, two pages for one hang. Set for to %s or more." .for (include "kconmon-ng.rules.duration" $floor) $.Values.config.controllerAgentTtl (include "kconmon-ng.rules.duration" $floor)) }}
{{- end }}
{{- $cond := include "kconmon-ng.agent.unresponsiveCond" $ }}
- alert: KconmonAgentUnresponsive
  expr: |-
    {{- include "kconmon-ng.compact" $cond | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonAgentUnresponsive" "rule" . "scope" "agent") | nindent 4 }}
  annotations:
    summary: >-
      {{`{{ $labels.node }}: agent fails TCP while pinged, {{ $value | humanizePercentage }} of checkers`}}
    description: >-
      Peers ping the node, but its agent fails their TCP probes. Check the agent's CPU, then the
      node's firewall.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonAgentUnresponsive" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "node") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentsMissing" . | fromJson }}
{{- if .enabled }}
{{- $pw := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.podWindow" .podWindow) | int64 }}
{{- $lf := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.lostFor" .lostFor) | int64 }}
{{- $forMs := include "kconmon-ng.rules.ms" (list "prometheusRule.kconmonAgentsMissing.for" .for) | int64 }}
{{- $forMax := div (min $pw $lf) 2 }}
{{- if gt $forMs $forMax }}
{{- fail (printf "prometheusRule.kconmonAgentsMissing.for (%v) is above %s, half the shorter of podWindow (%v) and lostFor (%v). In 2.5.2 for was the whole wait before KconmonAgentsMissing paged (10m by default, which --reuse-values keeps); since 3.0.0 podWindow and lostFor are that wait and for only smooths after them (1m by default). Set for to 1m, and lostFor or podWindow to the wait you want." .for (include "kconmon-ng.rules.duration" $forMax) .podWindow .lostFor) }}
{{- end }}
{{- $q := include "kconmon-ng.compact" (printf "%s == 1" (include "kconmon-ng.rec" (list $ "kconmon:agent_missing:bool"))) }}
- alert: KconmonAgentsMissing
  expr: |-
    {{- $condition := include "kconmon-ng.agent.fleet" (list $ "kconmon:agent_missing:bool" .clusterShare .for (include "kconmon-ng.agent.missingHold" $)) -}}
    {{- with include "kconmon-ng.agent.missingGrace" (list $ .for) -}}
    {{- $condition = printf "(%s) unless on (node) %s" $condition . -}}
    {{- end -}}
    {{- include "kconmon-ng.compact" $condition | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonAgentsMissing" "rule" . "scope" "agent") | nindent 4 }}
  annotations:
    summary: {{ printf "{{ if $labels.node }}{{ $labels.node }}: agent missing{{ else }}{{ $n := query `%s` | sortByLabel \"node\" }}{{ len $n }} agents missing{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}{{ end }}" $q | quote }}
    nodes: {{ printf "{{ if not $labels.node }}{{ range $i, $s := query `%s` | sortByLabel \"node\" }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}" $q | quote }}
    description: >-
      No working agent: pod pending, crashlooping or not ready, or lost to the controller. Check the
      agent DaemonSet.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonAgentsMissing" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentNotReporting" . | fromJson }}
{{- if .enabled }}
{{- $w := include "kconmon-ng.agent.notReportingWindow" $ }}
{{- $q := include "kconmon-ng.compact" (printf "%s == 1" (include "kconmon-ng.rec" (list $ "kconmon:agent_not_reporting:bool"))) }}
- alert: KconmonAgentNotReporting
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.agent.fleet" (list $ "kconmon:agent_not_reporting:bool" .clusterShare .for (include "kconmon-ng.agent.notReportingHold" $))) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonAgentNotReporting" "rule" . "scope" "agent") | nindent 4 }}
  annotations:
    summary: {{ printf "{{ if $labels.node }}{{ $labels.node }}: agent not scraped %s{{ else }}{{ $n := query `%s` | sortByLabel \"node\" }}{{ len $n }} agents not scraped %s{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}{{ end }}" $w $q $w | quote }}
    nodes: {{ printf "{{ if not $labels.node }}{{ range $i, $s := query `%s` | sortByLabel \"node\" }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}" $q | quote }}
    description: >-
      Agent registered and probing, but Prometheus gets no scrape from it. Check the target, then
      NetworkPolicy.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonAgentNotReporting" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" . | fromJson }}
{{- if .enabled }}
{{- $q := include "kconmon-ng.compact" (printf "%s == 1" (include "kconmon-ng.rec" (list $ "kconmon:agent_starved:bool"))) }}
{{- $split := include "kconmon-ng.agent.split" (list $ "prometheusRule.kconmonAgentStarved.for" .for) | fromJson }}
- alert: KconmonAgentStarved
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.agent.fleet" (list $ "kconmon:agent_starved:bool" .clusterShare $split.for (include "kconmon-ng.agent.starvedHold" $))) | nindent 4 }}
  for: {{ $split.for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "kconmonAgentStarved" "rule" . "scope" "agent") | nindent 4 }}
  annotations:
    summary: {{ printf "{{ if $labels.node }}{{ $labels.node }}: agent starved on CPU, %s{{ else }}{{ $n := query `%s` | sortByLabel \"node\" }}{{ len $n }} agents starved on CPU, %s{{ if le (len $n) 5 }}: {{ range $i, $s := $n }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}{{ end }}" .for $q .for | quote }}
    nodes: {{ printf "{{ if not $labels.node }}{{ range $i, $s := query `%s` | sortByLabel \"node\" }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}" $q | quote }}
    description: >-
      The agent waits for CPU; its own probes are left out of the verdicts. Check its CPU limit and the
      node's load.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "KconmonAgentStarved" }}
{{- end }}
{{- end }}
{{- end -}}
