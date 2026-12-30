{{/* ClusterNetworkDegraded, NodeNetworkDegraded, NodeNetworkLossChronic. */}}

{{- define "kconmon-ng.prometheusRule.clusterNetworkDegraded" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.clusterNetworkDegraded "defaults" (dict "enabled" true "for" "2m" "severity" "warning" "labels" (dict) "failShare" 0.1 "baselineFactor" 20 "sourcesShare" 0.5)) -}}
{{- end -}}

{{/* The failure share of each source's typical pair over the fast window (the median, so a node whose
     pairs all fail for a moment, as in a CNI rollout, moves no other source), {source_node} (list $): pairs that
     are down on their own (kconmon:pair_down:bool) or fail TCP alone (pair_tcp_only_down: an agent or a
     TCP filter) left out, they are a node's, a pair's or an agent's alert, and so are the pairs of a node
     in a fast episode or with a failed scrape of its agent within the fast window (a node break too short
     for the pair verdict at a 60s resolution, or the tail of one in the window after it ends).
     What is left are probes failing on pairs that still work: a degraded network. */}}
{{- define "kconmon-ng.group.sourceFail" -}}
{{- $root := index . 0 -}}
{{- $c := $root.Values.config.checkers -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $out := list -}}
{{- if or $c.tcp.enabled $c.icmp.enabled -}}
{{- $out = append $out (printf "%s == 1" (include "kconmon-ng.rec" (list $root "kconmon:pair_down:bool"))) -}}
{{- end -}}
{{- if and $c.tcp.enabled $c.icmp.enabled -}}
{{- $out = append $out (printf "%s == 1" (include "kconmon-ng.rec" (list $root "kconmon:pair_tcp_only_down:bool"))) -}}
{{- /* A TCP-only verdict can end several evaluations before the failing
       probes age out of the combined ratio. Keep excluding a recovered
       pair only with no new TCP failures and no independent loss.
       Retain fully recovered zeroes in the source median. */ -}}
{{- if and (eq (int64 $t.resolutionMs) 60000) (include "kconmon-ng.pair.on" $root | fromJson).wide -}}
{{- $k := include "kconmon-ng.rules.duration" (add $t.fastMs $t.recWindowMs) -}}
{{- $p := $root.Values.config.metricsPrefix -}}
{{- /* A five-minute interruption can age out the original TCP verdict
       while a combined failure ratio still spans the interruption. Use
       only the final verdict before the gap, never an older positive
       followed by a zero. The first minute back must not be mistaken for
       a recovery: require two recent samples of each counter and no
       increase or reset of the failure counter. Read the last pair and
       wide decisions during the scrape hole, before fresh zeroes replace
       them. Two absent minute scrapes three minutes back place the
       interruption inside the fast ratio's recovery period. */ -}}
{{- $fail := printf "%s_tcp_results_total{result=\"fail\"}[%s]" $p $k -}}
{{- $samples := printf "count without(result)(count_over_time(%s_tcp_results_total{result=~\"fail|success\"}[2m]) >= 2) == 2" $p -}}
{{- $flat := printf "(max_over_time(%[1]s) == min_over_time(%[1]s) and ignoring(result) (%[2]s))" $fail $samples -}}
{{- $up := include "kconmon-ng.node.agentUpSelector" $root -}}
{{- $pre := printf "last_over_time((last_over_time(%%s[%s]) unless on () max_over_time(%s[2m]) == 1)[%s:1m]) == 1" $t.gapBridge $up $k -}}
{{- $prior := printf "(%s and on () %s and on(source_node,destination_node) %s unless on () max_over_time(%s[2m] offset 3m) == 1)" (printf $pre "kconmon:pair_tcp_only_down:bool") (printf $pre "kconmon:tcp_wide:bool") $flat $up -}}
{{- $recent := printf "(max_over_time(kconmon:pair_tcp_only_down:bool[%s]) == 1 and on () max_over_time(kconmon:tcp_wide:bool[%s]) == 1)" $k $k -}}
{{- $checks := list (printf "(%s or %s)" $recent $prior) (printf "group by(source_node,destination_node)(idelta(%[1]s_tcp_results_total{result=\"fail\"}[2m]) == 0 and ignoring(result) idelta(%[1]s_tcp_results_total{result=\"success\"}[2m]) > 0)" $p) -}}
{{- $checks = append $checks (printf "%s > 0" (include "kconmon-ng.rec" (list $root "kconmon:pair_fail:ratio_fast"))) -}}
{{- range $proto := list "icmp" "udp" -}}
{{- if (index $c $proto).enabled -}}
{{- $checks = append $checks (printf "sum by(source_node,destination_node)(increase(%s_%s_results_total{result=\"fail\"}[%s])) == 0" $p $proto $k) -}}
{{- end -}}
{{- end -}}
{{- $out = append $out (printf "(%s)" (join " and on(source_node,destination_node) " $checks)) -}}
{{- end -}}
{{- end -}}
quantile by (source_node) (0.5,
  {{ include "kconmon-ng.rec" (list $root "kconmon:pair_fail:ratio_fast") }}
{{- if $out }}
  unless on (source_node, destination_node)
  ({{ join " or " $out }})
{{- /* Over fast + recWindow, what the pair_fail read reaches back (spec 3.4's K' for a raw fact); the
       episode record is read directly over that window, at least recWindow, like recentEpisode. */}}
{{- $k := include "kconmon-ng.rules.duration" (add $t.fastMs $t.recWindowMs) }}
{{- $ep := printf "(max_over_time(kconmon:node_episode:bool[%s:%s]) == 1 or group by (node) (min_over_time(%s[%s]) == 0))" $k $t.evaluationInterval (include "kconmon-ng.node.agentUpSelector" $root) $k }}
  unless on (destination_node)
  label_replace({{ $ep }}, "destination_node", "$1", "node", "(.*)")
  unless on (source_node)
  label_replace({{ $ep }}, "source_node", "$1", "node", "(.*)")
{{- end }}
)
{{- end -}}

{{/* ClusterNetworkDegraded's sources (list $): the sources with a pair failure share, less those whose
     agent missed a scrape within fast + recWindow while its node had no fast episode. sourceFail leaves
     their pairs out, so they count neither for nor against the share; a source in an episode stays in,
     its trouble is a node's or a group's. */}}
{{- define "kconmon-ng.group.sources" -}}
{{- $root := index . 0 -}}
{{- $c := $root.Values.config.checkers -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $k := include "kconmon-ng.rules.duration" (add $t.fastMs $t.recWindowMs) -}}
{{- if or $c.tcp.enabled $c.icmp.enabled -}}
count(count by (source_node) ({{ include "kconmon-ng.rec" (list $root "kconmon:pair_fail:ratio_fast") }}) unless on (source_node) label_replace(group by (node) (min_over_time({{ include "kconmon-ng.node.agentUpSelector" $root }}[{{ $k }}]) == 0) unless on (node) max_over_time(kconmon:node_episode:bool[{{ $k }}:{{ $t.evaluationInterval }}]) == 1, "source_node", "$1", "node", "(.*)"))
{{- else -}}
count(count by (source_node) ({{ include "kconmon-ng.rec" (list $root "kconmon:pair_fail:ratio_fast") }}))
{{- end -}}
{{- end -}}

{{/* The same over 24h for kconmon:cluster_fail:baseline24h (list $ "<each pair's median>"): each pair's
     median failure share over the day, sampled every 30m (48 samples, not the 2880 the record holds), so
     the incidents of the day do not raise it, and pairs into a node that failed more than half of the day
     left out. */}}
{{- define "kconmon-ng.group.sourceFail24h" -}}
{{- $m := index . 1 -}}
quantile by (source_node) (0.5,
  {{ $m }}
  unless on (destination_node)
  avg by (destination_node) ({{ $m }}) > 0.5
)
{{- end -}}

{{/* The NodeNetworkDegraded block over its defaults, as JSON. */}}
{{- define "kconmon-ng.prometheusRule.nodeNetworkDegraded" -}}
{{- /* for defaults to 1m at a resolution of 1m or more: there the 15m median and its record turn a minute
       at a time, and 2m would put the first page past the end of a 12-minute loss. */ -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodeNetworkDegraded "defaults" (dict "enabled" true "for" (ternary "1m" "2m" (ge (int64 $t.resolutionMs) 60000)) "severity" "warning" "labels" (dict) "lossFloor" 0.02 "baselineFactor" 5 "threshold" 0.5 "minPeers" 3 "ownBaselineFactor" 2)) -}}
{{- end -}}

{{/* "true" while NodeNetworkDegraded renders ($): it reads the UDP loss record and the node
     attribution records, so UDP, TCP or ICMP and the per-pair series. */}}
{{- define "kconmon-ng.node.degradedOn" -}}
{{- if and (include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson).enabled .Values.config.checkers.udp.enabled (include "kconmon-ng.node.pairVerdicts" .) }}true{{ end -}}
{{- end -}}

{{/* kconmon:pair_loss:median15m ($): each pair's median fast-window loss over 15m, counted over the
     steps it was measured and not broken. A source that starved has no fast sample for that step, and a
     step losing half or more is an outage (the pair, node and agent alerts' business), so neither
     raises nor hides the loss of the rest; a pair needs half the steps measured. A median and not a
     mean: a break of up to half the window, a 60s stall at a 60s resolution included, moves nothing. */}}
{{- define "kconmon-ng.node.lossMedian" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $f := printf "(%s < 0.5)[15m:%s]" (include "kconmon-ng.recRead" (list . "last" "kconmon:pair_udp_loss:ratio_fast")) $t.evaluationInterval -}}
quantile_over_time(0.5, {{ $f }}) and count_over_time({{ $f }}) >= {{ max 1 (div (div 900000 (int64 $t.evaluationIntervalMs)) 2) }}
{{- end -}}

{{/* kconmon:node_degraded:ratio ($): per node with measured pairs, the median 15m loss of its degraded
     pairs where more than threshold of its pairs in one direction are degraded, out of at least
     min(minPeers, N-1) and never fewer than two (so two nodes have no verdict), else 0. A pair is
     degraded when its median is past baselineFactor times its zone pair's 7d baseline and past lossFloor,
     and it still lost more than half the floor within the fast record read, so a recovery resolves at
     the speed of the fast window and not of the median; a scrape gap keeps that last loss (recHeld)
     rather than reading as a recovery that ends the page and raises it again. Pairs whose other end explains them (lost,
     maintenance, starving, down) are left out, as for the node verdicts. */}}
{{- define "kconmon-ng.node.degradedRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson -}}
{{- $floor := float64 $b.lossFloor -}}
{{- $med := printf "last_over_time(kconmon:pair_loss:median15m[%s:%s])" $t.groupRead $t.evaluationInterval -}}
{{- $n := include "kconmon-ng.rec" (list . "kconmon:node_explained:bool") -}}
{{- /* A compound record read has outer parentheses. avg and count
       supply their own. Avoid repeating both on the R60 fallback. */ -}}
{{- $arg := ternary (trimSuffix ")" (trimPrefix "(" $n)) $n (hasPrefix "(" $n) -}}
{{- $explained := include "kconmon-ng.node.explained" . | trimPrefix "(" | trimSuffix ")" -}}
{{- $excluded := printf "%s or %s %s" (replace (printf "avg(%s)" $n) (printf "avg(%s)" $arg) $explained) (include "kconmon-ng.rec" (list . "kconmon:node_down:bool")) (include "kconmon-ng.node.downAny" .) -}}
{{- $excl := printf "(%s)" $excluded -}}
{{- $thr := printf "(clamp_min(%v * %s, %v) or %v * group(%s) by (source_zone, destination_zone))" (float64 $b.baselineFactor) (include "kconmon-ng.slowRec" (list . "kconmon:pair_loss:baseline7d")) $floor $floor $med -}}
{{- /* A pair counts only when its median is past k x the zone bar, k at least 0.8 and the bar at least the
       floor, so every term that only filters the counted pairs reads the medians above 0.75 x the floor:
       the same verdicts over far fewer series. The zone fallback, member keep and denominators read all pairs. */ -}}
{{- $medHi := printf "%s > %v" $med (mulf $floor 0.75) -}}
{{- $now := printf "%s > %v" (include "kconmon-ng.recHeld" (list . "kconmon:pair_udp_loss:ratio_fast")) (divf $floor 2) -}}
{{- /* A pair with a covered 24h loss of its own counts only above ownBaselineFactor times it: a NIC that
       always loses a little is NodeNetworkLossChronic's, and its 15m median crossing the floor is no new
       trouble. A pair without one (young, or Chronic off) is judged on the zone baseline alone. */ -}}
{{- $own := "" -}}
{{- $keepOwn := "" -}}
{{- $pl := "" -}}
{{- if and (include "kconmon-ng.chronic.on" .) (gt (float64 $b.ownBaselineFactor) 0.0) -}}
{{- $pl = include "kconmon-ng.slowRec" (list . "kconmon:pair_loss:ratio_24h") -}}
{{- $own = printf " unless on (source_node, destination_node) %s <= on (source_node, destination_node) %v * %s" $medHi (float64 $b.ownBaselineFactor) $pl -}}
{{- $keepOwn = printf " unless on (source_node, destination_node) %%s <= on (source_node, destination_node) %v * %s" (float64 $b.ownBaselineFactor) $pl -}}
{{- end -}}
{{- /* The entry band, per node: k is 1.2 for a node out of the record and 0.8 for one in it (its own last
       value over gapBridge + 2E: after a hole the record writes nothing at its first evaluation, whose
       median read is empty, so at the second gapBridge + E has just lost the last sample before the hole
       and a member would restart on the entry terms), and 0.8 for every node while the cluster's
       typical pair is past the floor, so a loss on most pairs at the floor fills the record at once and
       ClusterNetworkDegraded takes it instead of the first nodes in. A pair counts past k x its bar, and at
       k 0.8 the node needs 0.8 x threshold of its pairs: with the stay bar alone a member fails the share
       on a probe-quiet fast window, leaves, and pages again on entry. A member under the band needs
       threshold, as on entry: its pairs into the other members count, and a node beside a minority of
       lossy nodes has at most half of its pairs into them, so at 0.4 a node that came in on a short loss of
       its own would stay on theirs. The median is divided by k and the value multiplied back. A node with
       no last value has no k: the 0 arm writes it. */ -}}
{{- $ms := printf "last_over_time(kconmon:node_degraded:ratio[%s]) > 0" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs $t.evaluationIntervalMs)) -}}
{{- $member := $ms | replace "> 0" "> bool 0" -}}
{{- $in := printf "(%s)" $member -}}
{{- /* The cluster band needs the typical pair past the floor over a record read and an evaluation (the
       record's own read is an evaluation late in vmalert), and a node outside the record does not count
       its pairs into nodes the record holds: those nodes explain them. So three lossy nodes of seven enter
       on the entry terms before the band, and a
       healthy node, whose lossy pairs all go to them, stays out: three node pages, not the cluster alert.
       Only the entry bar below engages earlier, on 0.8 x the floor (the k of a member): the share and the
       exclusion stay on the floor, since a typical pair between the two is one lossy node's own pairs in a
       small cluster or a loss still ramping on a minority, and there they flip a member's share or shut the
       next nodes out for a step. */ -}}
{{- $wideOf := "scalar(min_over_time((quantile(0.5, %s) > bool %v)[%s:%s]))" -}}
{{- $wide := printf $wideOf $med $floor (include "kconmon-ng.rules.duration" (add $t.groupReadMs $t.evaluationIntervalMs)) $t.evaluationInterval -}}
{{- $wideK := printf $wideOf $med (printf "%.6g" (mulf $floor 0.8)) (include "kconmon-ng.rules.duration" (add $t.groupReadMs $t.evaluationIntervalMs)) $t.evaluationInterval -}}
{{- $wv := printf "%s == 1" ($wide | trimPrefix "scalar(" | trimSuffix ")") -}}
{{- $k := printf "clamp_min(1.2 - 0.4 * %s - 0.4 * %s, 0.8)" $in $wideK -}}
{{- /* A new wide loss can keep a recovered member on exactly half its pairs
       before the cluster median catches up. Reserve the relaxed share for isolated loss. */ -}}
{{- $fastWide := printf "scalar(quantile(0.5,last_over_time(kconmon:pair_udp_loss:ratio_fast[%s])) > bool %v or vector(0))" $t.groupRead $floor -}}
{{- $relax := printf "abs(%s - %s) * (1 - %s * %s)" $in $wide $in $fastWide -}}
{{- if ge (int64 $t.resolutionMs) 60000 -}}
{{- /* A fleet-wide scrape gap can leave exactly half a node's pairs above
       their bar. When the median is wide the node could enter on that share
       and leave on the next evaluation. Keep the same share for a member
       until at least three scrapes are back. Only change the stay threshold,
       and only while a minority of nodes is affected. */ -}}
{{- $up := include "kconmon-ng.node.agentUpSelector" . -}}
{{- /* A cold target has few scrapes too. Require a fully observed majority
       of the fast window one bridge ago and a wide preceding median. This
       keeps a fresh wide failure from prolonging a recovering member. */ -}}
{{- $gap := printf "scalar(((max(sum_over_time(%s[%s])) or vector(0)) <= bool 2) and max(sum_over_time(%s[%s] offset %s)) >= 3 or vector(0))" $up $t.fast $up $t.fast $t.gapBridge -}}
{{- $lag := include "kconmon-ng.rules.duration" (mul $t.evaluationIntervalMs (div (mul 2 (max $t.resolutionMs $t.evaluationIntervalMs)) $t.evaluationIntervalMs)) -}}
{{- $priorWide := printf "scalar(quantile(0.5,quantile_over_time(0.5,kconmon:pair_udp_loss:ratio_fast[%s] offset %s)) > bool %v or vector(0))" $t.gapBridge $lag $floor -}}
{{- /* A previous majority may be shrinking: its recovering members can
       still see half the pairs into the remaining minority. */ -}}
{{- $minority := printf "scalar(avg(%s) < bool 0.5 or vector(0))" $member -}}
{{- /* Read the wide median once. The sign of this score is positive for
       a new node only under wide loss. A member can stay under narrow loss
       unless the fast median is wide. Under wide loss a member needs both
       the established gap and minority tests, regardless of the current fast median. */ -}}
{{- $relax = printf "(%s * (1 - %s) + %s * (1 - 2 * %s * (1 - %s * %s * %s)))" $in $fastWide $wide $in $gap $minority $priorWide -}}
{{- end -}}
{{- $share := printf "on (node) group_left () (%v - %v * (%s < bool 1))" (float64 $b.threshold) (mulf 0.2 (float64 $b.threshold)) (printf "1.2 - 0.4 * %s" $relax) -}}
{{- $peers := list -}}
{{- $sets := list -}}
{{- $counts := list -}}
{{- $nodes := list -}}
{{- /* The recovery test assumes the default peer and baseline thresholds.
       Other profiles retain their original entry and hold expressions. */ -}}
{{- $c := include "kconmon-ng.prometheusRule.clusterNetworkDegraded" . | fromJson -}}
{{- $split := and (eq (int64 $t.resolutionMs) 60000) (has (int64 $t.evaluationIntervalMs) (list (int64 15000) (int64 30000) (int64 60000))) $c.enabled (eq (float64 $b.threshold) 0.5) (eq (float64 $b.lossFloor) 0.02) (eq (float64 $b.baselineFactor) (float64 5)) (eq (float64 $b.ownBaselineFactor) (float64 2)) (eq (int $b.minPeers) 3) (eq (float64 $c.sourcesShare) 0.5) -}}
{{- /* The member keep: a node NodeNetworkDegraded pages or ClusterNetworkDegraded holds keeps its last
       value while more than threshold of its pairs in one direction lost past their bar on average over
       gapBridge + E (the record's bar and own-baseline term, so an everyday loss the record does not count
       does not keep a node that once got in). "Pages or holds": its owner state past 0, or, before the owner state catches up and
       while the cluster band is off, in the record for its `for` (a record read at least) and the E
       vmalert's read of its own record lags by. A loss in bursts lets the 15m median and "now" fall in
       every pause, and the node would page once per burst (spec 2.4). The mean and not the peak, so a
       step under the floor is not held on its probe noise; only a paging or held node, so a node in the
       record that pages nothing (a fourth lossy node beside three, a wide loss before the cluster alert
       arms) is not stretched into a page or into half the nodes. A node down within 15m is not kept, even
       with its page disabled. This affects only the keep, never a fresh loss. Its
       15m median is the outage's tail and a stray probe failure, not a loss. Price: a recovery ends the page
       later. */ -}}
{{- $keeps := list -}}
{{- $paged := printf "min_over_time(kconmon:node_degraded:ratio[%s]) > 0" (include "kconmon-ng.rules.duration" (add (max (include "kconmon-ng.rules.ms" (list "for" $b.for) | int64) $t.groupReadMs) $t.evaluationIntervalMs)) -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" . | fromJson).enabled -}}
{{- $paged = printf "last_over_time(kconmon:node_degraded_owner:state[%s]) > 0 or %s unless on () %s" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) $paged $wv -}}
{{- end -}}
{{- /* Stop carrying a high mean after the fast verdict has stayed clean. */ -}}
{{- $recent := max $t.groupReadMs (ternary 330000 300000 (ge (int64 $t.resolutionMs) 60000)) -}}
{{- /* A four-sample clean run only shortens an individually owned page.
       Keep the normal hold if another node was recently degraded or any
       owner belonged to the cluster within the cluster ownership cap. */ -}}
{{- $solo := "" -}}
{{- if and (eq (int64 $t.resolutionMs) 60000) (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" . | fromJson).enabled -}}
{{- $solo = printf "last_over_time(kconmon:node_degraded_owner:state[%s]) == 1 and last_over_time(kconmon:node_degraded:ratio[%s]) > 0 and on () count(max_over_time(kconmon:node_degraded:ratio[%s]) > 0) == 1 unless on () max_over_time(kconmon:node_degraded_owner:state[30m]) == 2" $t.groupRead $t.groupRead $t.gapBridge -}}
{{- /* At R60 the verdict can run before the newest fast records land. In that case
       the four-sample test below cannot see a complete window. Only an isolated
       page may also release its hold on direct evidence from every recent UDP path.
       Keep the normal entry and cluster terms. */ -}}
{{- $sent := printf "%s_udp_packets_sent_total" .Values.config.metricsPrefix -}}
{{- $recv := printf "%s_udp_packets_received_total" .Values.config.metricsPrefix -}}
{{- /* Six clean increments can split a burst with a six-minute pause. Require seven.
       The minute grid is independent of evaluation phase. One point per bucket
       prevents an extra scrape from masking a missing point and reusing a delta. */ -}}
{{- /* Comparisons associate left to right. A match keeps the sent
       increment, which must be positive in both clean and loss tests. */ -}}
{{- $delta := printf "idelta(%s[2m]) == idelta(%s[2m]) > 0" $sent $recv -}}
{{- $bucket := printf "(%s and count_over_time(%s[1m]) == 1 and count_over_time(%s[1m]) == 1)" $delta $sent $recv -}}
{{- /* Recheck the latest increment between grid points. Both selectors must be
       present and fresh: timestamp alone can see past a stale marker on VM. */ -}}
{{- $current := printf "%[1]s and %[2]s and timestamp(%[1]s) > time() - 60 and timestamp(%[2]s) > time() - 60" $sent $recv -}}
{{- $clear := printf "count_over_time(%s[7m:1m]) == 7 and %s and count_over_time(%s[8m]) == 8 and count_over_time(%s[8m]) == 8 and %s" $bucket $delta $sent $recv $current -}}
{{- /* Clear is a subset of sent history with the full series labels. Equal counts
       therefore cover old and new pods separately. Also check intended and fast
       pairs with no sender history, without assuming a full mesh. */ -}}
{{- $coverage := printf "count(max_over_time(%s[15m])) == count(%s)" $sent $clear -}}
{{- $both := printf "count(max_over_time(kconmon:node_fast_loss:ratio[%s]) == 0) by (node) == 2" $t.groupRead -}}
{{- $ready := printf "%s and %s and on () %s" $solo $both $coverage -}}
{{- $seen := "max_over_time(kconmon:pair_udp_loss:ratio_fast[15m])" -}}
{{- $missing := printf "((%s or max_over_time(%s_probe_intended[15m])) unless on (source_node,destination_node) max_over_time(%s[15m]))" $seen .Values.config.metricsPrefix $sent -}}
{{- $paged = printf "(%s) unless (%s unless on () %s unless on () count_over_time(kconmon:node_degraded:ratio[3m]) > 3)" $paged $ready $missing -}}
{{- end -}}
{{- range $dir := list (list "source_node" "destination_node") (list "destination_node" "source_node") }}
{{- $node := index $dir 0 -}}
{{- $peer := index $dir 1 -}}
{{- /* Keep the query under VM's 16 KiB limit. Copy single labels with label_join
       and mark inbound traffic with the reserved temporary label __d, including the inbound stall mask. */ -}}
{{- $direction := substr 0 1 $node -}}
{{- $mot := printf "max_over_time(kconmon:pair_udp_loss:ratio_fast[%s]) > 0" (include "kconmon-ng.rules.duration" $recent) -}}
{{- if $solo -}}
{{- /* Only the endpoint being counted may release its own hold. */ -}}
{{- $mot = printf `(%s unless (max_over_time(kconmon:pair_udp_loss:ratio_fast[4m]) == 0 and count_over_time(kconmon:pair_udp_loss:ratio_fast[4m]) == 4 and on (%s) label_join(%s, "%s", "", "node") unless on () count_over_time(kconmon:node_degraded:ratio[4m]) > 4))` $mot $node $solo $node -}}
{{- end -}}
{{- $ignore := "" -}}
{{- if and (eq $node "destination_node") (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $ | fromJson).enabled -}}
{{- /* An agent that restarted after a failed scrape could not answer.
       When the cluster held the receiver and its sustained inbound loss
       was already clear, exclude the fast windows covering that restart
       from the inbound keep only. Never change entry or outgoing loss. */ -}}
{{- $up := include "kconmon-ng.node.agentUpSelector" $ -}}
{{- $start := $up | replace "up{" "process_start_time_seconds{" -}}
{{- $lag := include "kconmon-ng.rules.duration" (add $t.fastMs $t.groupReadMs) -}}
{{- $restart := printf "group(last_over_time(%s[%s]) > min_over_time(%s[%s]) and min_over_time(%s[%s]) == 0) by (node)" $start $lag $start $lag $up $lag -}}
{{- $clearWindow := $lag -}}
{{- if and $split (eq (int64 $t.evaluationIntervalMs) 30000) -}}
{{- /* A ten-second restart can fall between minute scrapes. Require a
       positive process start advancing on the same target. The two
       minutes before the restart loss reached the fast record must
       show no inbound loss at the held destination. */ -}}
{{- $restart = printf "group(last_over_time(%s[%s]) > (min_over_time(%s[%s]) > 0)) by (node)" $start $lag $start $lag -}}
{{- $clearWindow = "2m" -}}
{{- end -}}
{{- $held := printf "last_over_time(kconmon:node_degraded_owner:state[%s]) == 2 and on (node) max_over_time(kconmon:node_fast_loss:ratio{destination_node!=\"\"}[%s]) == 0" $t.groupRead $clearWindow -}}
{{- $ignore = printf " unless on (destination_node) label_join(%s and on (node) %s, \"destination_node\", \"\", \"node\")" $restart $held -}}
{{- end -}}
{{- $km := printf "avg_over_time((%s < 0.5%s)[%s:%s])" (include "kconmon-ng.recRead" (list $ "last" "kconmon:pair_udp_loss:ratio_fast")) $ignore (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) $t.evaluationInterval -}}
{{- if and $split (eq (int64 $t.evaluationIntervalMs) 30000) -}}
{{- /* A new burst can be visible in the counters one evaluation before
       the fast verdict. Use eight whole minutes for those pairs, keeping
       the usual recovery time for quiet pairs and the cluster hold. */ -}}
{{- $live := printf "idelta(%s_udp_packets_sent_total[2m]) > idelta(%s_udp_packets_received_total[2m]) > 0" $.Values.config.metricsPrefix $.Values.config.metricsPrefix -}}
{{- $read := include "kconmon-ng.recRead" (list $ "last" "kconmon:pair_udp_loss:ratio_fast") -}}
{{- $long := printf "avg_over_time((%s < 0.5)[8m:30s])" $read -}}
{{- $km = printf "(%s and on (source_node, destination_node) %s unless on () max_over_time(kconmon:node_degraded_owner:state[15m]) == 2 or %s)" $long $live $km -}}
{{- end -}}
{{- $kr := printf "%s > on (source_zone, destination_zone) group_left () %s and %s" $km $thr $mot -}}
{{- if ne $keepOwn "" -}}
{{- /* Own-baseline term as one threshold per pair, so the mean is read once: a pair with a 24h loss must
       pass ownBaselineFactor times it, one without needs nothing (-1). Every pair left by the loss read
       has a threshold, and no loss is NaN, so this is the same set as the unless. */ -}}
{{- /* Every pair on the left has passed $mot and therefore has a recent
       fast sample. The fallback needs just those labels. Reapplying the
       solo-release test here would only remove pairs already excluded.
       Negating group gives exactly -1 per pair even across a zone change. */ -}}
{{- $fallback := printf "group(max_over_time(kconmon:pair_udp_loss:ratio_fast[%s])) by (source_node, destination_node)" (include "kconmon-ng.rules.duration" $recent) -}}
{{- $kr = printf "(%s > on (source_zone, destination_zone) group_left () %s and %s) > on (source_node, destination_node) (%v * %s or on (source_node, destination_node) -%s)" $km $thr $mot (float64 $b.ownBaselineFactor) $pl $fallback -}}
{{- end -}}
{{- if $split -}}
{{- /* Copy the opposite endpoint into p so both directions share one exclusion
       filter. Keep __d until the share and median have both been evaluated. */ -}}
{{- $side := printf `label_join(label_join(%%s,"node","","%s"),"p","","%s")` $node $peer -}}
{{- /* The pair aggregation drops scrape labels. External labels may
       reappear on recorded series. Reserve __d for the inbound copy so
       an external d or dir cannot mark outgoing pairs as inbound. */ -}}
{{- if eq $direction "d" -}}
{{- $side = printf `label_replace(%s,"__d","d","","")` $side -}}
{{- end -}}
{{- $sets = append $sets (printf $side $medHi) -}}
{{- $peers = append $peers (printf `label_join(label_join(%s,"node","","%s"),"p","","%s")` $med $node $peer) -}}
{{- $counts = append $counts (printf $side $med) -}}
{{- else -}}
{{- $eligible := printf "%s unless on (%s) label_join(%s, \"%s\", \"\", \"node\")" $med $peer $excl $peer -}}
{{- $eligibleHi := printf "%s unless on (%s) label_join(%s, \"%s\", \"\", \"node\")" $medHi $peer $excl $peer -}}
{{- $sets = append $sets (printf "label_replace(label_join(%s, \"node\", \"\", \"%s\"), \"__d\", \"%s\", \"\", \"\")" $eligibleHi $node $direction) -}}
{{- /* The denominator and the node list count the eligible pairs per node: counted or grouped first, so only
       one series a node needs its labels. */ -}}
{{- $counts = append $counts (printf "label_replace(label_join(count by (%s) (%s), \"node\", \"\", \"%s\"), \"__d\", \"%s\", \"\", \"\")" $node $eligible $node $direction) -}}
{{- $nodes = append $nodes (printf "label_join(group by (%s) (%s), \"node\", \"\", \"%s\")" $node $eligible $node) -}}
{{- $peers = append $peers (printf "label_join(%s and on (%s) label_join(%s, \"%s\", \"\", \"node\"), \"node\", \"\", \"%s\")" $medHi $peer $ms $peer $node) -}}
{{- end -}}
{{- /* Count first so only the qualifying nodes need a label copy. */ -}}
{{- $keeps = append $keeps (printf "label_join(count(%s) by (%s) > %v * count(%s) by (%s), \"node\", \"\", \"%s\")" $kr $node (float64 $b.threshold) $med $node $node) -}}
{{- end -}}
{{- /* Keep the two directions distinct through both the share test and median.
       The wide band and per-pair thresholds can now be evaluated once for both. */ -}}
{{- $p := printf "(%s)" (join " or " $sets) -}}
{{- $counted := printf "(%s)" (join " or " $counts) -}}
{{- if $split -}}
{{- $eligible := `(%s) unless on (p) label_join(%s, "p", "", "node")` -}}
{{- $p = printf "(%s)" (printf $eligible (join " or " $sets) $excluded) -}}
{{- $pairs := printf $eligible (join " or " $counts) $excluded -}}
{{- $counted = printf "count(%s) by (node,__d)" $pairs -}}
{{- /* Grouping by node discards __d. A pair still has its peer label. */ -}}
{{- $pairs = printf $eligible (join " or " $peers) $excluded -}}
{{- $nodes = list $pairs -}}
{{- end -}}
{{- $x := printf " unless on (source_node, destination_node, node) ((%s) unless on (node) %s and on () %s)" (join " or " $peers) $ms $wv -}}
{{- if $split -}}
{{- $x = printf ` unless on (node,p) ((%s) and on (p) label_join(%s,"p","","node") unless on (node) %s and on () %s)` (join " or " $peers) $ms $ms $wv -}}
{{- end -}}
{{- $deg := printf "%s / on (node) group_left %s > on (source_zone, destination_zone) group_left () %s and on (source_node, destination_node) %s%s%s" $p $k $thr $now $own $x -}}
{{- /* The comparison keeps the count itself, so it also supplies the denominator. */ -}}
{{- $den := printf "(%s >= scalar(clamp(count(%s) - 1, 2, %d)))" $counted $arg (int64 $b.minPeers) -}}
{{- $required := printf "%s * %s" $den $share -}}
{{- if and (gt (int64 $t.groupReadMs) (int64 $t.recWindowMs)) (ge (float64 $b.threshold) 0.5) -}}
{{- /* With writes coarser than evaluation, the first wide sample after
       a records gap can span the whole entry band. If the last records
       were healthy, a single peer must not establish a new majority.
       Preserve the stay threshold when any member was already active. */ -}}
{{- $first := printf "scalar(max(%s) == bool 0 unless on () last_over_time(kconmon:node_degraded:ratio[%s]) or vector(0))" $member $t.groupRead -}}
{{- $required = printf "clamp_min(%s, %s)" $required $first -}}
{{- end -}}
{{- if $split -}}
{{- /* On a cold install the first qualified median has just half its
       history. A single short burst can fill that half. Before the
       first five minutes of verdicts, exclude verified clean pairs. */ -}}
{{- $clear := printf "idelta(%s_udp_packets_sent_total[2m]) == idelta(%s_udp_packets_received_total[2m]) > 0" .Values.config.metricsPrefix .Values.config.metricsPrefix -}}
{{- $deg = printf "%s unless on (source_node,destination_node) (%s unless on () max_over_time(kconmon:node_degraded:ratio[15m] offset 5m))" $deg $clear -}}
{{- end -}}
{{- /* Both aggregations leave just node and __d. Only the per-direction
       denominator still carries its original endpoint label. */ -}}
{{- $held := printf "count(%s) by (node, __d) > %s %s" $deg (ternary "" "on (node,__d)" $split) $required -}}
{{- $vals := printf "quantile(0.5, %s) by (node, __d) and %s" $deg $held -}}
{{- /* A short freeze can fill most of the first half-window of inbound loss
       while the controller misses the NotReady interval. A failed agent scrape
       only disqualifies new inbound loss. A frozen agent cannot keep sending
       probes, so independent outbound loss still counts. */ -}}
{{- $up := include "kconmon-ng.node.agentUpSelector" . -}}
{{- $stall := printf "min by (node) (min_over_time(%s[%s])) == 0 unless on (node) last_over_time(%s[%s] offset 15m) unless on (node) %s" $up $t.factWindow $up $t.factBridge $ms -}}
{{- $vals = printf "%s unless label_replace(%s, \"__d\", \"d\", \"\", \"\")" $vals $stall -}}
{{- $val := printf "max(%s) by (node) * on (node) %s or max(%s) by (node) and on (node) (%s) and on (node) (%s) unless on (node) max_over_time(kconmon:node_down:bool[15m:%s]) %s" $vals $k $ms $paged (join " or " $keeps) $t.evaluationInterval (include "kconmon-ng.node.downAny" .) -}}
{{- if $split -}}
{{- /* At a minute resolution the slow median can bridge two incidents.
       After sustained wide loss and verified recovery, suppress its tail
       until fresh sustained evidence or expiry of the ten-minute window.
       This applies to the slow entry as well as the burst hold. */ -}}
{{- $fast := "kconmon:node_fast_loss:ratio" -}}
{{- /* Compare the older half of 16m against its own sample count. Missing
       scrapes do not count as zero loss. */ -}}
{{- $settled := printf "sum_over_time(%s[16m]) - sum_over_time(%s[8m]) > .5 * (count_over_time(%s[16m]) - count_over_time(%s[8m]))" $fast $fast $fast $fast -}}
{{- /* Only a complete 16m history at either the evaluation or the deduplicated
       minute cadence is eligible. Require both directions and all observed
       pairs at the same cadence. Allow one minute for the latest writes. */ -}}
{{- $coverage := printf "count(count_over_time(%s[16m]) == scalar(max(count_over_time(%s[16m])))) by (node) == 2 and on () abs(max(count_over_time(%s[16m])) - %d) == %d" $fast $fast $fast (add 8 (div 480000 (int64 $t.evaluationIntervalMs))) (sub (div 480000 (int64 $t.evaluationIntervalMs)) 8) -}}
{{- $unstable := list -}}
{{- range $dir := list "source_node" "destination_node" -}}
{{- $unstable = append $unstable (printf `label_join(count_over_time(kconmon:pair_udp_loss:ratio_fast[16m]) != scalar(max(count_over_time(kconmon:node_fast_loss:ratio[16m]))), "node", "", "%s")` $dir) -}}
{{- end -}}
{{- /* A minute evaluation first observes the clean interval one tick later.
       Dense records also have to clear the preceding minute. */ -}}
{{- $n := ternary 5 6 (eq (int64 $t.evaluationIntervalMs) 60000) -}}
{{- /* A warm restart after a natural break is a new incident. Only split
       an individual hold that survived the quiet interval. Check through
       the preceding minute, excluding the decision itself. Cluster holds
       belong to the fleet even when one member has already dropped out. */ -}}
{{- $cleared := printf "min_over_time(kconmon:node_degraded:ratio[%dm] offset 1m) == 0" $n -}}
{{- $edge := "" -}}
{{- $clean := list -}}
{{- if ne (int64 $t.evaluationIntervalMs) (int64 $t.resolutionMs) -}}
{{- $clear := printf "count_over_time(%s[%dm]) >= %d unless (count_over_time(%s[%dm]) > 6 and max_over_time(%s[7m]) > .25)" $fast $n $n $fast $n $fast -}}
{{- $edge = printf "group(%s and on (node) %s) by (node) unless on (node) max_over_time(%s[%dm]) > .25" $settled $clear $fast $n -}}
{{- /* A zero fast verdict alone can hide a burst. Require a strict
       majority of clean peers in EACH direction in the same interval.
       Lost or changing records must not count as evidence of recovery. */ -}}
{{- range $dir := list "source_node" "destination_node" -}}
{{- $clean = append $clean (printf `avg(sum_over_time(kconmon:pair_udp_loss:ratio_fast[6m]) == bool sum_over_time(kconmon:pair_udp_loss:ratio_fast[4m])) by (%s)` $dir) -}}
{{- end -}}
{{- $edge = printf "%s and max_over_time((count(label_join(%s, \"node\", \"\", \"source_node\", \"destination_node\") > .5) by (node) == 2)[2m:1m])" $edge (join " or " $clean) -}}
{{- else -}}
{{- /* One evaluation per scrape. A pair's fast ratio starts to rise before
       its sustained-loss verdict does. Compare the sum of the two directional
       peer means with the loss floor, averaging over the first three
       quiet ticks. The sum bounds the risk of losing either leg of a
       round trip and catches a partial return of loss before it is
       visible in the sustained verdict.
       Require two loss-free samples for a majority of peers each way.
       The two directions can be sampled one tick apart. */ -}}
{{- $pairs := "kconmon:pair_udp_loss:ratio_fast" -}}
{{- $confirm := list -}}
{{- $full := list -}}
{{- $early := list -}}
{{- range $dir := list "source_node" "destination_node" -}}
{{- $clean = append $clean (printf "max_over_time((avg by (%s) (sum_over_time(%s[5m]) == bool sum_over_time(%s[3m])))[2m:1m])" $dir $pairs $pairs) -}}
{{- $early = append $early (printf "avg by (%s) (sum_over_time(%s[5m]) - sum_over_time(%s[2m]))" $dir $pairs $pairs) -}}
{{- $confirm = append $confirm (printf "avg by (%s) (sum_over_time(%s[6m]) - sum_over_time(%s[3m]))" $dir $pairs $pairs) -}}
{{- $full = append $full (printf "avg by (%s) (sum_over_time(%s[7m]) == bool sum_over_time(%s[3m]))" $dir $pairs $pairs) -}}
{{- end -}}
{{- /* Require six quiet verdicts in the previously degraded direction.
       When the page has already ended, five suffice only with independent
       confirmation of the low-loss interval in BOTH directions. */ -}}
{{- $quiet := printf "max_over_time(%s[6m]) <= .25 and on (node) sum by (node) (label_join(%s, \"node\", \"\", \"source_node\", \"destination_node\")) <= %v" $fast (join " or " $confirm) (mulf 3 $floor) -}}
{{- $quiet = printf "(%s) or (max_over_time(%s[5m]) <= .25 and on (node) (%s) and on (node) count by (node) (label_join(%s, \"node\", \"\", \"source_node\", \"destination_node\") <= %v) == 2)" $quiet $fast $cleared (join " or " $early) $floor -}}
{{- $quiet = printf "(%s) and on (node) count by (node) (label_join(%s, \"node\", \"\", \"source_node\", \"destination_node\") > .5) == 2" $quiet (join " or " $clean) -}}
{{- /* A longer clean stretch may precede the fast verdict. Accept it
       only with four simultaneous clean samples and six quiet verdicts
       in each direction. */ -}}
{{- $quiet = printf "(%s) or (max_over_time(%s[6m]) <= .25 and on (node) max_over_time((count by (node) (label_join(%s, \"node\", \"\", \"source_node\", \"destination_node\") > .5) == 2)[3m:1m]) unless on (node) max_over_time(%s[6m]) > .25)" $quiet $fast (join " or " $full) $fast -}}
{{- /* Require all six samples each way. At least five contiguous quiet
       ticks must overlap regardless of which direction shifted. */ -}}
{{- $edge = printf "group by (node) (%s and (%s)) and on (node) min_over_time((max by (node) (max_over_time(%s[5m])))[2m:1m]) <= .25" $settled $quiet $fast -}}
{{- $edge = printf "%s and on (node) count by (node) (count_over_time(%s[6m]) == 6) == 2" $edge $fast -}}
{{- /* After a natural break only a high-loss median needs protection
       against a stray probe reopening the old incident. */ -}}
{{- $cleared = printf "%s unless on (node) max_over_time(kconmon:node_degraded:ratio[16m]) > %v" $cleared (float64 $c.failShare) -}}
{{- end -}}
{{- $edge = printf "%s unless on (node) (%s unless on () max_over_time(kconmon:cluster_degraded_hold:bool[16m]) == 2)" $edge $cleared -}}
{{- /* A new sustained loss clears the recovery marker. A single delayed
       probe must not allow the old median to trigger another page. */ -}}
{{- $new := printf "min_over_time(%s[5m]) > 0 and avg_over_time(%s[5m]) > .5 and count_over_time(%s[5m]) >= 5" $fast $fast $fast -}}
{{- $seen := printf "last_over_time((%s or 0 * group(%s) by (node))[10m:1m]) > 0" $edge $new -}}
{{- $val = printf "(%s) unless ((%s) and max_over_time((%s unless on (node) (%s))[2m:1m]))" $val $seen $coverage (join " or " $unstable) -}}
{{- end -}}
{{- $expr := include "kconmon-ng.compact" (printf "%s or 0 * group(%s) by (node)" $val (join " or " $nodes)) -}}
{{- if $split -}}
{{- /* Arithmetic and comparison operators delimit their own tokens. */ -}}
{{- $expr = regexReplaceAll " *([+*/<>=!-]+) *" $expr "$1" -}}
{{- $expr = regexReplaceAll "([,(<>=*/+-]|bool )0[.]" $expr "${1}." -}}
{{- /* Express mixed minute/second windows in seconds for the VM query limit. */ -}}
{{- range $m := list 1 2 5 7 10 -}}
{{- $expr = replace (printf "[%dm30s" $m) (printf "[%ds" (add (mul 60 $m) 30)) $expr -}}
{{- end -}}
{{- end -}}
{{- $expr -}}
{{- end -}}

{{/* "true" while NodeNetworkDegraded has its TCP arm ($): it renders and kconmon:pair_tcp_only_down:bool
     does (TCP and ICMP on). */}}
{{- define "kconmon-ng.node.tcpDegradedOn" -}}
{{- $c := .Values.config.checkers -}}
{{- if and (include "kconmon-ng.node.degradedOn" .) $c.tcp.enabled $c.icmp.enabled }}true{{ end -}}
{{- end -}}

{{/* kconmon:node_tcp_degraded:ratio ($): per node, the share of its outbound pairs whose TCP fails while
     pings answer (kconmon:pair_tcp_only_down:bool) for more than half of the last 15m and at the fast read,
     where that share is over threshold out of at least min(minPeers, N-1) pairs, never fewer than two;
     else 0. Outbound only: TCP failing towards a node is KconmonAgentUnresponsive's, and the outbound side
     is what that alert cannot see (a full conntrack table, an egress filter on the node). Pairs whose
     destination explains them are left out. */}}
{{- define "kconmon-ng.node.tcpDegradedRecord" -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson -}}
{{- $excl := printf "(%s or %s == 1)" (include "kconmon-ng.node.explained" .) (include "kconmon-ng.rec" (list . "kconmon:node_down:bool")) -}}
{{- $p := printf "label_replace(%s unless on (destination_node) label_replace(%s, \"destination_node\", \"$1\", \"node\", \"(.*)\"), \"node\", \"$1\", \"source_node\", \"(.*)\")" (include "kconmon-ng.rec" (list . "kconmon:pair_tcp_only_down:bool")) $excl -}}
{{- $n := include "kconmon-ng.rec" (list . "kconmon:node_explained:bool") -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $v := include "kconmon-ng.prometheusRule.verdicts" . | fromJson -}}
{{- $pre := .Values.config.metricsPrefix -}}
{{- /* "Still failing" is the fast window's TCP failure share past half of tcpOnlyShare, not the pair
       verdict: a share near the bar drops the verdict on one fast window in three, and with it the node
       out of the record and back, one page each time (T4). */ -}}
{{- $now := printf "%s > %v" (include "kconmon-ng.pairShare" (list (printf "%s_tcp_results_total{result=\"fail\"}" $pre) (printf "%s_tcp_results_total" $pre) $t.fast)) (divf (float64 $v.tcpOnlyShare) 2) -}}
{{- include "kconmon-ng.compact" (printf "count by (node) (%s and on (source_node, destination_node) avg_over_time(kconmon:pair_tcp_only_down:bool[15m]) > 0.5 and on (source_node, destination_node) %s) / count by (node) (%s) > %v and on (node) count by (node) (%s) >= scalar(clamp(count(%s) - 1, 2, %d)) or 0 * group by (node) (%s)" $p $now $p (float64 $b.threshold) $p $n (int64 $b.minPeers) $p) -}}
{{- end -}}

{{/* Change the hourly observation count by one to assess a young zone.
     If a clean hour is followed by a recent burst, defer the two-point
     baseline until the next hourly boundary, even if that next sample is
     missing. Otherwise a majority can qualify a lone sample. */}}
{{- define "kconmon-ng.node.lossBaselineAdjustment" -}}
{{- $zone := . -}}
{{- $coverage := "(quantile by (source_zone, destination_zone) (0.5, kconmon:pair_udp_loss:ratio_fast > bool 0))" -}}
{{- /* The two directions of one intra-zone link are not independent.
       A burst on either endpoint can contaminate the only hourly sample.
       Keep the normal per-direction policy for inter-zone traffic. */ -}}
{{- $nodes := "group by (source_zone, destination_zone, %s_node) (kconmon:pair_udp_loss:ratio_fast)" -}}
{{- $endpoints := printf "(count by (source_zone, destination_zone) (%s or on (source_zone, destination_zone, source_node) label_replace(%s, \"source_node\", \"$1\", \"destination_node\", \"(.+)\")))" (printf $nodes "source") (printf $nodes "destination") -}}
{{- $same := printf "label_replace(%s, \"destination_zone\", \"$1\", \"source_zone\", \"(.*)\")" "group by (source_zone) (kconmon:pair_udp_loss:ratio_fast)" -}}
-1 * group by (source_zone, destination_zone) (
  last_over_time({{ $zone }}[1h:1h] offset 1h) == 0
  and last_over_time({{ $zone }}[1h:1h]) > 0
  and last_over_time((min_over_time({{ $zone }}[30m:5m]))[1h:1h]) == 0
)
or (last_over_time({{ $coverage }}[1h:1h]) == 1 unless on (source_zone, destination_zone) last_over_time(({{ $endpoints }} and on (source_zone, destination_zone) {{ $same }})[1h:1h]) <= 2)
{{- end -}}

{{/* kconmon:pair_loss:baseline7d ($), per zone pair: the median over 7d, sampled hourly, of the zone
     pair's median fast-window loss. NodeNetworkDegraded pages at baselineFactor times it, so a link
     between sites that always loses a little does not page by itself. */}}
{{- define "kconmon-ng.node.lossBaseline" -}}
{{- $zone := "(quantile by (source_zone, destination_zone) (0.5, kconmon:pair_udp_loss:ratio_fast))" -}}
{{- /* Each nonempty zone pair contributes one hourly median. Count those
       hours without sorting the same seven days of pair samples twice. */ -}}
{{- $observed := "(group by (source_zone, destination_zone) (kconmon:pair_udp_loss:ratio_fast))" -}}
{{- /* Temporarily label the adjustment so or retains both summands.
       A zone without a current adjustment keeps its historical count. */ -}}
quantile_over_time(0.5, {{ $zone }}[7d:1h])
and on (source_zone, destination_zone)
sum by (source_zone, destination_zone) (
  count_over_time({{ $observed }}[7d:1h])
  or label_replace(
    (
      {{- include "kconmon-ng.node.lossBaselineAdjustment" $zone | nindent 6 }}
    ), "adjustment", "1", "source_zone", ".*"
  )
) >= 2
{{- end -}}

{{/* NodeNetworkDegraded{node} (list $ "<own for>"): the node record past 0, its value the loss, unless
     the cluster has the loss (node.underCluster). A starving node is left out through
     kconmon:agent_starved:bool (its steps are out of its own pairs only where its gauges were scraped). */}}
{{- define "kconmon-ng.node.degraded" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $r := printf "last_over_time(kconmon:node_degraded:ratio[%s:%s])" $t.groupRead $t.evaluationInterval -}}
{{- /* A node whose agent pod was not running within the window (a crashloop, a pending pod) or that
       KconmonAgentsMissing holds loses its probes for the agent's reason, not the network's. */ -}}
{{- $am := printf " unless on (node) max by (node) (max_over_time(%s_node_agent_pod{state=~\"pending|crashloop|none\"}[15m])) == 1" (index . 0).Values.config.metricsPrefix -}}
{{- /* A scrape can miss the back-off while the same unready pod replaces its process. */ -}}
{{- $restarting := include "kconmon-ng.agent.restarting" (index . 0) -}}
{{- /* Back-offs can fall entirely between scrapes. Require repeated changes
       on one target, including a recent one, for this extra network exclusion. */ -}}
{{- $starts := include "kconmon-ng.node.agentUpSelector" (index . 0) | replace "up{" "process_start_time_seconds{" -}}
{{- /* Compare adjacent held starts as in agent.missingCond. MetricsQL's
       changes() also counts a sample preceding the range. */ -}}
{{- $step := include "kconmon-ng.rules.duration" (max $t.evaluationIntervalMs $t.resolutionMs) -}}
{{- $samples := printf "%s[%s]" $starts $t.gapBridge -}}
{{- $edge := printf "(last_over_time(%s) > last_over_time(%s offset %s))" $samples $samples $step -}}
{{- $repeated := printf "(count_over_time(%s[15m:%s]) >= 3 and max_over_time(%s[6m]) > min_over_time(%s[6m]))" $edge $step $starts $starts -}}
{{- $restarting = printf "(%s or %s)" $restarting $repeated -}}
{{- $am = printf "%s unless on (node) %s" $am $restarting -}}
{{- if (include "kconmon-ng.prometheusRule.kconmonAgentsMissing" (index . 0) | fromJson).enabled -}}
{{- $am = printf "%s unless on (node) max_over_time(kconmon:agent_missing:bool[15m:%s]) == 1" $am $t.evaluationInterval -}}
{{- end -}}
{{- /* After NodeLost or NodeNetworkDown the node stays quiet as long as the pair alerts' explanation
       holds (the slow window or factWindow): the verdict's "still losing now" already keeps the outage's
       own tail out, so a loss that outlives the outage pages again. */ -}}
{{- /* The flapping hold delays the outage page, but its fast episode
       already explains a dead pod network's accumulated loss. */ -}}
{{- if include "kconmon-ng.node.networkDownRecordOn" (index . 0) -}}
{{- $am = printf "%s unless on (node) (%s == 1 and on (node) %s == 1)" $am (include "kconmon-ng.rec" (list (index . 0) "kconmon:node_episode:bool")) (include "kconmon-ng.node.ctrl" (list (index . 0) "node_agent{state=\"lost\",external=\"false\"}" "last" $t.factBridge)) -}}
{{- end -}}
{{- $quiet := include "kconmon-ng.rules.duration" (max $t.slowMs $t.factWindowMs) -}}
{{- $v := printf "%s > 0" $r -}}
{{- /* Remember an owned page only at ticks with no node record at all.
       Rebuilding the verdict and the node record takes two evaluations.
       The live record alone still determines cluster membership. */ -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" (index . 0) | fromJson).enabled -}}
{{- $prev := printf "last_over_time(kconmon:node_degraded:ratio[%s]) > 0" $t.gapBridge -}}
{{- $own := printf "last_over_time(kconmon:node_degraded_owner:state[%s]) == 1" $t.gapBridge -}}
{{- /* A lagging node record can remain positive after measured loss has
       stopped. Require a recent nonzero fast reading at the affected end. */ -}}
{{- $loss := printf "last_over_time(kconmon:node_fast_loss:ratio[%s]) > 0" $t.gapBridge -}}
{{- $hole := printf "(%s and on (node) %s and on (node) %s unless on () last_over_time(kconmon:node_degraded:ratio[%s]))" $prev $own $loss $t.groupRead -}}
{{- /* A handoff to the cluster cancels the bridge, even for a one-tick
       ownership change followed by a zero with an immediate alert. */ -}}
{{- $v = printf "(%s or (last_over_time(%s[%s:%s]) unless on (node) max_over_time(kconmon:node_degraded_owner:state[%s]) == 2))" $v $hole (include "kconmon-ng.rules.duration" (mul 3 $t.evaluationIntervalMs)) $t.evaluationInterval $t.groupRead -}}
{{- end -}}
{{- $pending := "" -}}
{{- $root := index . 0 -}}
{{- $young := "" -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" $root | fromJson -}}
{{- $c := include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $root | fromJson -}}
{{- if and (eq (int64 $t.resolutionMs) 60000) (eq (int64 $t.evaluationIntervalMs) 30000) $c.enabled (eq (float64 $b.threshold) 0.5) (eq (float64 $b.lossFloor) 0.02) (eq (float64 $b.baselineFactor) (float64 5)) (eq (float64 $b.ownBaselineFactor) (float64 2)) (eq (int $b.minPeers) 3) (eq (float64 $c.sourcesShare) 0.5) -}}
{{- /* With minute-deduplicated verdicts the slow median can bridge a
       six-minute pause across several separately owned nodes. A late
       clean edge then clears the verdict during the second incident.
       Split only on renewed loss above the floor on the same series
       after six consecutive clean increments. Require a live receiver
       and count distinct peers separately in each direction. */ -}}
{{- $sent := printf "%s_udp_packets_sent_total" $root.Values.config.metricsPrefix -}}
{{- $recv := printf "%s_udp_packets_received_total" $root.Values.config.metricsPrefix -}}
{{- $clean := printf "count_over_time(((idelta(%s[2m]) == idelta(%s[2m])) > 0 and count_over_time(%s[1m]) == 1 and count_over_time(%s[1m]) == 1)[6m:1m] offset 1m) == 6" $sent $recv $sent $recv -}}
{{- $loss := printf ".98 * idelta(%[1]s[2m]) > idelta(%[2]s[2m]) and idelta(%[2]s[2m]) > 0 and count_over_time(%[1]s[1m]) == 1 and count_over_time(%[2]s[1m]) == 1" $sent $recv -}}
{{- $wide := `max by (node) (label_join(count by (source_node) (group by(source_node,destination_node)(%[1]s)) or count by (destination_node) (group by(source_node,destination_node)(%[1]s)), "node", "", "source_node", "destination_node")) >= scalar(clamp_min(.5 * (count(last_over_time(kconmon:node_degraded:ratio[90s])) - 1), 3))` -}}
{{- $event := printf "(%s and on (node) last_over_time(kconmon:node_degraded_owner:state[90s]) == 1 and on () count(last_over_time(kconmon:node_degraded_owner:state[90s]) == 1) >= 2 unless on () max_over_time(kconmon:node_degraded_owner:state[30m]) == 2 and on (node) count_over_time(kconmon:node_degraded:ratio[4m]) == 4)" (printf $wide (printf "%s and %s" $loss $clean)) -}}
{{- /* Reuse the old median for at most the tail suppression window.
       Two renewed loss samples or a fast majority must still support
       it. A cluster handoff takes precedence over this continuation. */ -}}
{{- $back := printf "max_over_time((%s)[10m:30s]) and on (node) (sum_over_time((group by (node) (%s))[2m:1m]) == 2 or max by (node) (last_over_time(kconmon:node_fast_loss:ratio[90s])) > .5)" $event (printf $wide $loss) -}}
{{- $reentered := printf "(%s unless on () max_over_time(kconmon:cluster_degraded_hold:bool[2m]) > 0 unless on () max_over_time(kconmon:node_degraded_owner:state[10m]) == 2)" $back -}}
{{- /* Keep the normal cluster wait on new UDP and TCP admissions.
       Only the independently established relapse has already waited. */ -}}
{{- $young = include "kconmon-ng.node.degradedYoung" (list $root (index . 1) $r) -}}
{{- $v = printf "((%s%s or (max_over_time(kconmon:node_degraded:ratio[10m]) > 0 and on (node) %s)) unless on (node) %s)" $v $young $reentered $event -}}
{{- /* A fresh majority after a cluster incident must not inherit its
       median. Require clean fast windows on the same pairs before the
       renewed loss. Require at least one reading each minute. */ -}}
{{- $pairs := "kconmon:pair_udp_loss:ratio_fast" -}}
{{- $renewed := printf "last_over_time(%[1]s[1m]) > .02 < 1 and sum_over_time(%[1]s[4m]) == sum_over_time(%[1]s[1m]) and count_over_time((last_over_time(%[1]s[1m]))[4m:1m]) == 4" $pairs -}}
{{- $fresh := printf "(%s and on (node) last_over_time(kconmon:node_degraded_owner:state[90s]) == 0 and on () max_over_time(kconmon:cluster_degraded_hold:bool[10m]) == 2)" (printf $wide $renewed) -}}
{{- $v = printf "(%s unless on (node) max_over_time(%s[5m:1m]))" $v $fresh -}}
{{- end -}}
{{- /* A records gap before the first verdict can consume the whole pending
       window. Let one previously quiet node resume pending on uplink and
       peer evidence. The two adjacent ranges make this possible for at most
       90s, shorter than the hold. A live verdict must finish the hold. */ -}}
{{- if and (include "kconmon-ng.uplink.on" $root) (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $root | fromJson).enabled (le (int64 $t.resolutionMs) 15000) (eq (int64 $t.evaluationIntervalMs) 30000) (ge (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64) 120000) -}}
{{- $floor := float64 (include "kconmon-ng.prometheusRule.nodeNetworkDegraded" $root | fromJson).lossFloor -}}
{{- $links := `kconmon:uplink_loss:ratio{kind=~"gateway|anchors"}[12m]` -}}
{{- $support := printf "(count by (node) (max by (node, kind) (avg_over_time(%[1]s) > %[2]v and count_over_time(%[1]s) >= 8)) == 2 and on (node) count by (node) (max by (node, source_node, destination_node) (max_over_time(kconmon:node_fast_loss:ratio[12m]) > 0)) == 2)" $links $floor -}}
{{- /* Comparing the nested windows isolates the 90s before the gap.
       Counts must differ (at least one observation) and nonnegative
       sums must match (all those observations were zero). If the short
       window is empty, the longer window must itself sum to zero.
       Ignore the latest minute when testing the stall so that pending
       can continue while the first fresh records reach the alert. */ -}}
{{- $prior := "kconmon:node_degraded:ratio[7m]" -}}
{{- $tail := "kconmon:node_degraded:ratio[5m30s]" -}}
{{- $quietBefore := printf "((sum_over_time(%[1]s) == 0 or sum_over_time(%[1]s) == sum_over_time(%[2]s)) unless (count_over_time(%[1]s) == count_over_time(%[2]s)))" $prior $tail -}}
{{- $stalled := printf "(absent_over_time(%s) or sum(count_over_time(%s)) == sum(count_over_time(kconmon:node_degraded:ratio[1m])))" $tail $tail -}}
{{- $pending = printf "(%s and on (node) %s and on () %s unless on () max_over_time(kconmon:cluster_degraded_hold:bool[7m]) == 2 unless on () count(%s) > 1)" $support $quietBefore $stalled $support -}}
{{- if include "kconmon-ng.node.tcpDegradedOn" $root -}}
{{- $pending = printf "(%s unless on (node) max_over_time(kconmon:node_tcp_degraded:ratio[7m]) > 0)" $pending -}}
{{- end -}}
{{- $v = printf "(%s or on (node) %s)" $v $pending -}}
{{- end -}}
{{- /* A starving agent fails its own probes and the ones sent to it, in runs its scrapes miss, so the
       gauges the verdicts read are not there to leave them out: the node record is the agent's own
       trouble for as long as the starvation KconmonAgentStarved counts (held over its lag) holds it. The
       instantaneous record would let a burst too short for that alert silence a real loss for a window. */ -}}
{{- if (include "kconmon-ng.prometheusRule.kconmonAgentStarvedAlert" (index . 0) | fromJson).enabled -}}
{{- /* On a fresh install the first median can page before the fleet count.
       Require sustained starvation here. Brief CPU spikes must leave an
       independent network loss visible, even if they recur. */ -}}
{{- $starving := "min_over_time(kconmon:agent_starving:bool[%s]) == 1" -}}
{{- $am = printf "%s unless on (node) %s" $am (printf $starving $t.gapBridge) -}}
{{- /* With minute scrapes the first loss median can page before the seven-minute
       bridge fills. After five minutes plus one evaluation, also accept a CPU
       gauge above its threshold throughout the fast window. Two short spikes
       can keep the rolling starvation record high while the gauge recovers.
       This early check covers UDP only. It cannot explain independent TCP failures. */ -}}
{{- $early := add 300000 $t.evaluationIntervalMs -}}
{{- if and (gt (int64 $t.gapBridgeMs) $early) (lt (int64 $t.fastMs) $early) -}}
{{- $cpu := include "kconmon-ng.sourceStarved" (list (index . 0) $t.fast "sustained") -}}
{{- $v = printf "%s unless on (node) (%s and on (node) label_replace(%s, \"node\", \"$1\", \"source_node\", \"(.*)\"))" $v (printf $starving (include "kconmon-ng.rules.duration" $early)) $cpu -}}
{{- end -}}
{{- /* A gap can hide the end of confirmed starvation. Explain the UDP
       tail only if every evaluation in the last fast window was already
       explained or the observed full directed pair matrix was clean. Require
       the original explanation inside the same window, so a single
       renewed loss cancels this extension even between bursts. */ -}}
{{- $miss := printf "(last_over_time(kconmon:agent_starved:bool[%s]) == 1 unless on () last_over_time(kconmon:agent_starved:bool[%s]))" $t.gapBridge $t.groupRead -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" (index . 0) | fromJson).enabled -}}
{{- $held := printf "max_over_time((last_over_time(kconmon:agent_starved:bool[%s:%s]))[%s:%s])" $t.groupRead $t.evaluationInterval $quiet $t.evaluationInterval -}}
{{- $nodes := printf "count(last_over_time(kconmon:node_degraded:ratio[%s]))" $t.groupRead -}}
{{- $degree := printf "(%s - 1)" $nodes -}}
{{- $topology := (index . 0).Values.topology | default dict -}}
{{- if eq (toString $topology.mode) "sparse" -}}
{{- /* Reused 2.5.2 values omit probersPerNode. Match the controller's
       six peers and preserve an explicit zero threshold. */ -}}
{{- $sparse := $topology.sparse | default dict -}}
{{- $peers := ternary $sparse.probersPerNode 6 (hasKey $sparse "probersPerNode") | int -}}
{{- $switch := max (int $sparse.autoThreshold) (add $peers 2) -}}
{{- $degree = printf "((%s < %d) - 1 or vector(%d))" $nodes $switch $peers -}}
{{- end -}}
{{- $pairs := printf "max_over_time(kconmon:pair_udp_loss:ratio_fast[%s])" $t.groupRead -}}
{{- $clean := printf "((count(%s) == bool (%s * %s) and (max(%s) == 0)) or vector(0))" $pairs $nodes $degree $pairs -}}
{{- $both := printf "count by (node) (max_over_time(kconmon:node_fast_loss:ratio[%s]) == 0) == 2" $t.groupRead -}}
{{- $v = printf "%s unless on (node) (%s and on (node) max_over_time(%s[%s:%s]) and on (node) max_over_time((%s)[%s:%s]) == 1 and on (node) min_over_time((%s + on () group_left () %s)[%s:%s]) > 0)" $v $both $miss $quiet $t.evaluationInterval $held $t.fast $t.evaluationInterval $held $clean $t.fast $t.evaluationInterval -}}
{{- end -}}
{{- $am = printf "%s unless on (node) max_over_time((last_over_time(kconmon:agent_starved:bool[%s:%s]) == 1)[%s:%s])" $am $t.groupRead $t.evaluationInterval $quiet $t.evaluationInterval -}}
{{- end -}}
{{- /* A planned departure stops UDP probes. The old median can outlive
       the reboot, so keep the same quiet window as for a node outage.
       A cordon on its own does not put a live peer in maintenance. */ -}}
{{- $v = printf "%s unless on (node) %s" $v (include "kconmon-ng.node.maintenance" (list (index . 0) $quiet)) -}}
{{- /* A drained node can disappear from discovery while its last UDP
       verdict is still bridged. Extend only the last maintenance sample
       through that bridge, while the controller reports other nodes but
       neither it nor discovery still reports this node. */ -}}
{{- $drain := include "kconmon-ng.node.ctrl" (list $root "node_maintenance" "last" (include "kconmon-ng.rules.duration" (add (max $t.slowMs $t.factWindowMs) $t.gapBridgeMs))) -}}
{{- $ready := printf "last_over_time(%s_node_ready[%s])" $root.Values.config.metricsPrefix $t.factBridge -}}
{{- $v = printf "%s unless on (node) (%s == 1 and on () %s unless on (node) %s unless on (node) last_over_time(%s[%s]))" $v $drain $ready $ready (include "kconmon-ng.node.agentUpSelector" $root) $t.factBridge -}}
{{- /* The TCP arm: a node whose outbound TCP fails while pings answer, unless KconmonAgentUnresponsive's
       verdict holds it within the explanation window (TCP failing both ways is the agent's), or
       TCPProbesFailingClusterWide holds the cluster (every node's outbound TCP fails with the rest). */ -}}
{{- if include "kconmon-ng.node.tcpDegradedOn" (index . 0) -}}
{{- $tcp := printf "last_over_time(kconmon:node_tcp_degraded:ratio[%s:%s]) > 0" $t.groupRead $t.evaluationInterval -}}
{{- with include "kconmon-ng.pair.unresponsive" (list (index . 0) $quiet) -}}
{{- $tcp = printf "%s unless on (node) %s" $tcp . -}}
{{- end -}}
{{- with include "kconmon-ng.tcpWide.supp" (list (index . 0) (index . 1)) -}}
{{- $tcp = printf "%s unless on () (%s)" $tcp . -}}
{{- end -}}
{{- $v = printf "(%s or %s%s)" $v $tcp $young -}}
{{- end -}}
{{- include "kconmon-ng.compact" (printf "%s %s %s%s" $v (include "kconmon-ng.node.underCluster" (list (index . 0) (index . 1) $r $pending $young)) (include "kconmon-ng.agent.over" (list (index . 0) $quiet (index . 1))) $am) -}}
{{- end -}}

{{/* Half the nodes or more in the node record (list $ "<node record read>"), one series {} while they
     are: a loss that wide is no node's, so ClusterNetworkDegraded takes it. */}}
{{- define "kconmon-ng.node.degradedHalf" -}}
avg({{ index . 1 }} > bool 0) >= 0.5
{{- end -}}

{{/* The cluster is active for a node that does not page yet (list $ "<own for>" "<node record read>"),
     one series {}. Use the shorter for, allowing for the hold record's lag, with at least one group read.
     Half the nodes in the record now also suffices because the first nodes can enter ahead of the rest.
     The alert also passes its pending and wait terms. Before suppressing it on a shortened hold, require evidence
     over the full window from the hold or the strict cluster condition. The owner still needs the
     shorter read when the records group runs before verdicts. */}}
{{- define "kconmon-ng.node.degradedActive" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $c := include "kconmon-ng.prometheusRule.clusterNetworkDegraded" (index . 0) | fromJson -}}
{{- $dMs := min (include "kconmon-ng.rules.ms" (list "for" $c.for) | int64) (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64) -}}
{{- $full := include "kconmon-ng.rules.duration" (max $t.groupReadMs $dMs) -}}
{{- /* The hold follows the owner in the records group. When verdicts run
       between records and alerts, the inline cluster alert can start one
       evaluation before the hold. Account for that read before granting
       ownership, keeping the full group read at coarse dedup. */ -}}
{{- if le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) -}}
{{- $dMs = sub $dMs $t.evaluationIntervalMs -}}
{{- end -}}
{{- $d := include "kconmon-ng.rules.duration" (max $t.groupReadMs $dMs) -}}
(min_over_time(kconmon:cluster_degraded_hold:bool[{{ $d }}]) > 0{{ if and (ge (len .) 4) (ne $full $d) }} and (min_over_time(kconmon:cluster_degraded_hold:bool[{{ $full }}]) > 0 or min_over_time((group({{ include "kconmon-ng.group.degradedStrict" (index . 0) }}) or vector(0))[{{ $full }}:{{ $t.evaluationInterval }}]) > 0){{ end }} or {{ include "kconmon-ng.node.degradedHalf" (list (index . 0) (index . 2)) }})
{{- end -}}

{{/* Wide-loss patience (list $ "<own for>" "<node record read>"), an unless term where the node's for is
     shorter than ClusterNetworkDegraded's: while the cluster's typical pair loses over half the floor, a
     node not yet in the node record at every evaluation of ClusterNetworkDegraded's for waits. A loss on
     most pairs fills the record node by node, and with the shorter for the first nodes would page before
     half of them are in; a lone node's pairs do not move the typical pair, so it pages on its own for. */}}
{{- define "kconmon-ng.node.degradedYoung" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $cMs := include "kconmon-ng.rules.ms" (list "for" (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $root | fromJson).for) | int64 -}}
{{- if gt $cMs (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64) -}}
{{- $floor := float64 (include "kconmon-ng.prometheusRule.nodeNetworkDegraded" $root | fromJson).lossFloor -}}
 unless on (node) (group by (node) ({{ index . 2 }} > 0) unless on (node) min_over_time(kconmon:node_degraded:ratio[{{ include "kconmon-ng.rules.duration" (max $t.groupReadMs $cMs) }}:{{ $t.evaluationInterval }}]) > 0 and on () quantile(0.5, last_over_time(kconmon:pair_loss:median15m[{{ $t.groupRead }}:{{ $t.evaluationInterval }}])) > {{ divf $floor 2 }})
{{- end -}}
{{- end -}}

{{/* What NodeNetworkDegraded stays quiet under from the cluster, as unless terms (list $ "<own for>"
     "<node record read>" "<pending>" "<wait already applied>"). A node ClusterNetworkDegraded holds (owner 2) is quiet; its own expression
     comes back one `for` before the cap, so past the cap it pages with no evaluation between the two
     alerts. A node that does not page on its own (owner 1) is quiet while the cluster is active. With
     ClusterNetworkDegraded off, half the nodes at any evaluation of 15m, as nothing takes the loss up. */}}
{{- define "kconmon-ng.node.underCluster" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $r := index . 2 -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $root | fromJson).enabled -}}
{{- $own := printf "last_over_time(kconmon:node_degraded_owner:state[%s])" $t.groupRead -}}
{{- $early := include "kconmon-ng.rules.duration" (max $t.evaluationIntervalMs (sub 1800000 (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64))) -}}
unless on (node) (({{ $r }} > 0 and on () {{ include "kconmon-ng.node.degradedActive" . }}) unless on (node) ({{ $own }} == 1{{ with index . 3 }} or {{ . }}{{ end }})) unless on (node) ({{ $own }} == 2 and on () max_over_time(kconmon:cluster_degraded:bool[{{ $early }}]) == 1){{ if not (index . 4) }}{{ include "kconmon-ng.node.degradedYoung" . }}{{ end }}
{{- else -}}
unless on () max_over_time(({{ include "kconmon-ng.node.degradedHalf" (list $root $r) | replace ">= 0.5" ">= bool 0.5" }})[15m:{{ $t.evaluationInterval }}]) == 1
{{- end -}}
{{- end -}}

{{/* kconmon:node_degraded_owner:state (list $ "<own for>"), per node of the node record: 2 held by
     ClusterNetworkDegraded, 1 own (NodeNetworkDegraded pages it), 0 quiet. First match wins: in the record
     while the cluster alert is armed (the hold record at 2 at the evaluation before or the one before it:
     it evaluates ahead of the hold record, and a node record read late by a phase still sees the arming),
     2, which beats 1, so a node page hands over at the evaluation the cluster alert fires; held and still
     in the record, 2 inside the cap (30m after the cluster condition last held), 1 past it; own and still
     in the record, 1; in the record and in its own expression at every evaluation of its for with the
     cluster never active and the node not waiting (node.degradedYoung), 1 (active is read once more outside the subquery, which sees it an evaluation
     late, so a node does not turn own at the arming evaluation, where it is not taken yet); else 0. The
     arming lives only while the condition holds, so a node entering the record while the cluster alert
     only holds its nodes is not taken. It reads itself over gapBridge + E, and where the node record has
     no fresh sample of any node (a hole in rule evaluation, not a node that left) it repeats that state,
     so a hole keeps what it had; the repeat needs the 15m median within gapBridge + E, so it does not
     outlive the data. min_over_time skips missing evaluations. Require a current positive
     record before claiming a node for itself, or a stale run can defeat the repeat. */}}
{{- define "kconmon-ng.node.degradedOwner" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $r := printf "last_over_time(kconmon:node_degraded:ratio[%s:%s])" $t.groupRead $t.evaluationInterval -}}
{{- $prev := printf "last_over_time(kconmon:node_degraded_owner:state[%s])" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) -}}
{{- $f := include "kconmon-ng.rules.duration" (add (max $t.evaluationIntervalMs (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64)) $t.evaluationIntervalMs) -}}
{{- $v := printf "group by (node) (%s > 0 unless on () %s%s) or 0 * group by (node) (%s)" $r (include "kconmon-ng.node.degradedActive" (list $root (index . 1) $r)) (include "kconmon-ng.node.degradedYoung" (list $root (index . 1) $r)) $r -}}
2 * group by (node) ({{ $r }} > 0 and on () max_over_time(kconmon:cluster_degraded_hold:bool[{{ $t.groupRead }}]) == 2)
{{- with include "kconmon-ng.node.degradedTransfer" $root }}
or 2 * group by (node) ({{ $r }} > 0 and on (node) {{ . }})
{{- end }}
{{- with include "kconmon-ng.node.degradedLate" (list $root true) }}
or 2 * group by (node) ({{ $r }} > 0 and on (node) {{ . }})
{{- end }}
or 2 * group by (node) ({{ $r }} > 0 and on (node) {{ $prev }} == 2 and on () max_over_time(kconmon:cluster_degraded:bool[30m]) == 1)
or group by (node) ({{ $r }} > 0 and on (node) {{ $prev }} > 0)
or group by (node) (min_over_time(({{ $v }})[{{ $f }}:{{ $t.evaluationInterval }}]) == 1 and on (node) {{ $r }} > 0) unless on () {{ include "kconmon-ng.node.degradedActive" (list $root (index . 1) $r) }}
{{- $timer := include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64 }}
{{- $ticks := add 1 (ceil (divf $timer $t.evaluationIntervalMs)) }}
{{- $ms := mul $ticks $t.evaluationIntervalMs }}
{{- if and (gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs)) (ge $ms (int64 $t.groupReadMs)) }}
{{- /* A second short cluster pulse may land one tick before the owner
       catches up with a firing node page. Preserve that page only with
       every eligible tick through the node timer, dense verdicts and
       evidence of a failed earlier pulse. Never take a majority or
       an armed cluster away from the cluster alert. */}}
{{- $window := include "kconmon-ng.rules.duration" $ms }}
{{- $lookback := include "kconmon-ng.rules.duration" (add $ms $t.groupReadMs) }}
{{- $pause := include "kconmon-ng.rules.duration" (add $ms $t.evaluationIntervalMs) }}
or group by (node) (
  sum_over_time(({{ $v }})[{{ $window }}:{{ $t.evaluationInterval }}]) == {{ $ticks }}
  and on (node) count_over_time(kconmon:node_degraded:ratio[{{ $window }}]) == {{ $ticks }}
  and on (node) {{ $r }} > 0
  and on () max_over_time(kconmon:cluster_degraded_hold:bool[{{ $t.groupRead }}]) == 1
  and on () max_over_time(kconmon:cluster_degraded_hold:bool[{{ $lookback }}]) == 1
  and on () (sum_over_time(kconmon:cluster_degraded_hold:bool[{{ $lookback }}]) > sum_over_time(kconmon:cluster_degraded_hold:bool[{{ $window }}]))
  and on () min_over_time(kconmon:cluster_degraded_hold:bool[{{ $pause }}]) == 0
  unless on () {{ include "kconmon-ng.node.degradedHalf" (list $root $r) }}
)
{{- end }}
or 0 * group by (node) ({{ $r }})
or ({{ $prev }} and on () group(last_over_time(kconmon:pair_loss:median15m[{{ include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs) }}])) unless on () group({{ $r }}))
{{- end -}}

{{/* kconmon:cluster_degraded:bool ($): ClusterNetworkDegraded's condition, 1 or 0 at every evaluation
     (the alert's own expression, without its for, its hold and its group terms). */}}
{{- define "kconmon-ng.node.clusterDegradedRecord" -}}
group({{ include "kconmon-ng.group.degradedCond" (list .) }}) or vector(0)
{{- end -}}

{{/* ClusterNetworkDegraded's condition (list $): at sourcesShare of the sources or more, two at least,
     the source's typical pair fails past failShare and baselineFactor times the 24h baseline; or, where
     NodeNetworkDegraded renders, half the nodes or more in its record, the signal that silences the node
     alert, so a loss wide and moderate enough to stay under the bar moves up instead of vanishing. */}}
{{- define "kconmon-ng.group.degradedCond" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{ include "kconmon-ng.group.degradedStrict" $root }}
{{- if include "kconmon-ng.node.degradedOn" $root }}
or
{{ include "kconmon-ng.node.degradedHalf" (list $root (printf "last_over_time(kconmon:node_degraded:ratio[%s:%s])" $t.groupRead $t.evaluationInterval)) }}
{{- end -}}
{{- end -}}

{{/* The first arm of the condition ($): the probes failing now on pairs that still work. */}}
{{- define "kconmon-ng.group.degradedStrict" -}}
{{- $root := . -}}
{{- $c := include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $root | fromJson -}}
count(
{{ include "kconmon-ng.group.sourceFail" (list $root) | indent 2 }}
  >= scalar(clamp_min({{ float64 $c.baselineFactor }} * (max({{ include "kconmon-ng.slowRec" (list $root "kconmon:cluster_fail:baseline24h") }}) or vector(0)), {{ float64 $c.failShare }}))
)
>= scalar(clamp_min({{ float64 $c.sourcesShare }} * {{ include "kconmon-ng.group.sources" (list $root) }}, 2))
{{- end -}}

{{/* A sources alert can fire before the pair medians have enough data.
     Accept late members for at most three group reads after two fully
     armed evaluations with no degraded node. Each eligible node must
     have lost to every peer in both directions throughout the gap and
     the original arming. Require at least two such nodes. The window
     covers four reads of two ticks each plus one write-back tick.
     Limit this extension to dense reads and at most three minutes. */}}
{{- define "kconmon-ng.node.degradedLate" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- if and (le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs)) (le (mul 3 $t.groupReadMs) 180000) -}}
{{- $gap := include "kconmon-ng.rules.duration" (mul 3 $t.groupReadMs) -}}
{{- $proof := include "kconmon-ng.rules.duration" (add (mul 4 $t.groupReadMs) $t.evaluationIntervalMs) -}}
{{- $loss := printf "kconmon:node_fast_loss:ratio[%s]" $proof -}}
{{- $hold := printf "kconmon:cluster_degraded_hold:bool[%s]" (include "kconmon-ng.rules.duration" (add $t.groupReadMs $t.evaluationIntervalMs)) -}}
{{- $nodes := printf "(count by (node) (min_over_time(%s) == 1 and count_over_time(%s) >= 8) == 2)" $loss $loss -}}
{{- /* The owner needs a per-node result guarded by the minimum count.
       The cluster alert counts the selected nodes itself. */ -}}
{{ if index . 1 }}({{ end }}{{ $nodes }}{{ if index . 1 }} and on () count({{ $nodes }}) >= 2{{ end }} and on ()
  max_over_time((min_over_time({{ $hold }}) == 2 and count_over_time({{ $hold }}) >= 2
    and on () max(last_over_time(kconmon:node_degraded:ratio[{{ $t.groupRead }}])) == 0)[{{ $gap }}:{{ $t.evaluationInterval }}]) == 2{{ if index . 1 }}){{ end }}
{{- end -}}
{{- end -}}

{{/* Minute writes can hide a simultaneous transition for one evaluation:
     the alert sees a newly positive node with an expired cluster hold,
     while the owner still reads the previous node sample. Admit it at
     both reads only with the armed tick still in the last 2m + E.
     In the eight minutes before the two write buckets, require eight
     armed samples (each 2) and eight zero node verdicts. Require ten
     complete fast samples each way with loss to every peer, including
     the two minutes before that overlap. The original owner cap applies. */}}
{{- define "kconmon-ng.node.degradedTransfer" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- if and (eq (int64 $t.resolutionMs) 60000) (eq (int64 $t.evaluationIntervalMs) 30000) -}}
(count by (node) (min_over_time(kconmon:node_fast_loss:ratio[12m]) == 1 and count_over_time(kconmon:node_fast_loss:ratio[12m]) - count_over_time(kconmon:node_fast_loss:ratio[2m]) == 10) == 2
 and on (node) count_over_time(kconmon:node_degraded:ratio[10m]) - count_over_time(kconmon:node_degraded:ratio[2m]) == 8
 and on (node) sum_over_time(kconmon:node_degraded:ratio[10m]) == sum_over_time(kconmon:node_degraded:ratio[2m])
 and on () sum_over_time(kconmon:cluster_degraded_hold:bool[10m]) - sum_over_time(kconmon:cluster_degraded_hold:bool[2m]) == 16
 and on () count_over_time(kconmon:cluster_degraded_hold:bool[10m]) - count_over_time(kconmon:cluster_degraded_hold:bool[2m]) == 8
 and on () max_over_time(kconmon:cluster_degraded_hold:bool[150s]) == 2
 and on () last_over_time(kconmon:cluster_degraded_hold:bool[90s]) == 0)
{{- end -}}
{{- end -}}

{{/* ClusterNetworkDegraded's hold ($), an `or` arm of its expression: armed at the evaluation before (the
     hold record at 2) while a node is in the node record, which covers the evaluation between the arming
     and the owner's first 2 that vmalert writes one evaluation late and ends with the record, or a node it holds (kconmon:node_degraded_owner:state at 2) while that
     node is still in the node record, read as the owner reads it, so the page ends with the record and
     not a record later. The owner is read over gapBridge + E and, where the node record has no fresh
     sample of any node (a hole), its held nodes count without the record, so a hole in rule evaluation
     does not end the page. */}}
{{- define "kconmon-ng.group.degradedLatch" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $n := printf "last_over_time(kconmon:node_degraded:ratio[%s:%s])" $t.groupRead $t.evaluationInterval -}}
{{- $o := printf "last_over_time(kconmon:node_degraded_owner:state[%s])" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs)) -}}
(max(last_over_time(kconmon:cluster_degraded_hold:bool[{{ $t.groupRead }}])) == 2 and on () count({{ $n }} > 0) >= 1) or count({{ $o }} == 2 and on (node) ({{ $n }} > 0 or {{ $o }} unless on () group({{ $n }}))) >= 1
{{- with include "kconmon-ng.node.degradedTransfer" . }}
or count({{ $n }} > 0 and on (node) {{ . }}) >= 1
{{- end }}
{{- with include "kconmon-ng.node.degradedLate" (list . false) }}
or count({{ . }}) >= 2
{{- end }}
{{- if eq (int64 $t.resolutionMs) 60000 -}}
{{- /* A five-minute scrape outage can put all the loss between two
       samples. The four-minute fast window sees only clean deltas on
       return. Keep an existing wide page for at most gapBridge from
       the first returning counters, never admit a new member this way.
       No agent was scraped successfully in the previous five minutes,
       and a successful scrape brackets the gap at each end. Check both
       ends explicitly as idelta may read before its range on VM. A majority of all recent pairs
       must confirm moderate loss. Sample once per scrape and retain the
       result through the following half-minute evaluation. */ -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson -}}
{{- /* During a rolling TCP recovery the source median can clear before
       the independent UDP medians qualify. Bridge up to three minutes
       from a fully armed read (3m + one evaluation for the left edge).
       Each node must have exactly three distinct series: one scrape
       target after grouping replicas, a source and a destination. The
       joins retain the original direction labels so equal-sized but
       different sets cannot substitute for one another.
       Every directed pair seen in ten minutes must show four consecutive
       fast samples of moderate loss and confirm it in the latest counter
       delta. The 150s range covers two scrapes plus the half-minute phase.
       This holds the cluster page only and never creates a node owner. */ -}}
{{- if and (eq (int64 $t.evaluationIntervalMs) 30000) (include "kconmon-ng.pair.on" . | fromJson).wide -}}
{{- $pairs := "kconmon:pair_udp_loss:ratio_fast[4m]" -}}
{{- $agents := include "kconmon-ng.node.agentUpSelector" . -}}
{{- $mesh := "last_over_time(kconmon:pair_udp_loss:ratio_fast[90s])" -}}
{{- $p := .Values.config.metricsPrefix }}
or (max_over_time((min_over_time(kconmon:cluster_degraded_hold:bool[2m]) == 2 and count_over_time(kconmon:cluster_degraded_hold:bool[2m]) >= 2)[210s:30s]) == 2
  and on () max_over_time(kconmon:tcp_wide:bool[4m]) == 1
  and on () min(count by (node) (
    group by (node) (last_over_time({{ $agents }}[10m]))
    or label_join(group by (source_node) ({{ $mesh }}), "node", "", "source_node")
    or label_join(group by (destination_node) ({{ $mesh }}), "node", "", "destination_node")
  )) == 3
  and on () count(
    count_over_time({{ $pairs }}) >= 4
    and min_over_time({{ $pairs }}) > {{ float64 $b.lossFloor }}
    and max_over_time({{ $pairs }}) < .5
    and on (source_node, destination_node)
      (idelta({{ $p }}_udp_packets_received_total[150s]) / (idelta({{ $p }}_udp_packets_sent_total[150s]) > 0) > .5 < {{ subf 1 $b.lossFloor }})
  ) == (count(last_over_time(kconmon:pair_udp_loss:ratio_fast[10m])) >= {{ mul (int64 $b.minPeers) (add1 (int64 $b.minPeers)) }}))
{{- end }}
{{- $s := printf "%s_udp_packets_sent_total" .Values.config.metricsPrefix -}}
{{- $r := printf "%s_udp_packets_received_total" .Values.config.metricsPrefix -}}
{{- $up := include "kconmon-ng.node.agentUpSelector" . -}}
{{- $owner := printf "last_over_time(kconmon:node_degraded_owner:state[%s])" $t.groupRead }}
or max_over_time((
  count({{ $owner }} == 2) >= clamp_min(.5 * count({{ $owner }}), 2)
  and on () count(
    idelta({{ $r }}[7m]) / (idelta({{ $s }}[7m]) > 0) > .5 < {{ subf 1 $b.lossFloor }}
  ) > .5 * count(max_over_time({{ $s }}[7m]))
  and on () max_over_time({{ $up }}[1m]) == 1
  and on () max_over_time({{ $up }}[1m] offset 6m) == 1
  unless on () max_over_time({{ $up }}[5m] offset 1m) == 1
)[{{ $t.gapBridge }}:1m] offset 30s)
{{- end }}

{{- end -}}

{{/* The strict records of ClusterNetworkDown and ZonePartition (whichever is on) held at any point of the
     last <window> (list $ "<window>"), joined with or, one series; "" when neither is on. The tail of an
     outage that overGroups no longer covers. */}}
{{- define "kconmon-ng.group.overTail" -}}
{{- $terms := list -}}
{{- if include "kconmon-ng.node.pairVerdicts" (index . 0) -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDown" (index . 0) | fromJson).enabled -}}
{{- $terms = append $terms (printf "max_over_time(%s[%s]) == 1" (include "kconmon-ng.group.kind" (list (index . 0) "cluster") | fromJson).rec (index . 1)) -}}
{{- end -}}
{{- if (include "kconmon-ng.prometheusRule.zonePartition" (index . 0) | fromJson).enabled -}}
{{- $terms = append $terms (printf "max_over_time(%s[%s]) == 1" (include "kconmon-ng.group.kind" (list (index . 0) "zone") | fromJson).rec (index . 1)) -}}
{{- end -}}
{{- end -}}
{{- join " or " $terms -}}
{{- end -}}

{{/* ClusterNetworkDegraded's expression without its group terms ($): its condition, or its hold where
     NodeNetworkDegraded renders. There the node arms (half the nodes in the record, the hold) stay quiet
     for fast + gapBridge after ClusterNetworkDown or ZonePartition was last strict: the record outlives
     the outage's loss by its recovery allowance (the fast read, then the member keep), and that tail is
     the outage's, not a new degradation. The failing-probe arm is not held back, and a loss that is new
     enters the record over minutes, past the tail. */}}
{{- define "kconmon-ng.group.degradedHeld" -}}
{{- $deg := include "kconmon-ng.group.degradedCond" (list .) -}}
{{- if and (include "kconmon-ng.node.degradedOn" .) (include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson).enabled -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $latch := include "kconmon-ng.group.degradedLatch" . -}}
{{- with include "kconmon-ng.group.overTail" (list . (include "kconmon-ng.rules.duration" (add $t.fastMs $t.gapBridgeMs))) -}}
{{- $half := include "kconmon-ng.node.degradedHalf" (list $ (printf "last_over_time(kconmon:node_degraded:ratio[%s:%s])" $t.groupRead $t.evaluationInterval)) -}}
(
{{ include "kconmon-ng.group.degradedStrict" $ | indent 2 }}
{{- if gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) }}
{{- /* A post-outage increase can include failures before the first
       measurement in the fast window. Require observed recovery of all
       protocols before ignoring that stale tail of a group outage.
       Check the preceding maximum too: a reset followed by one failure
       must not pass as a steady counter. Missing pairs count as suspect. */ -}}
{{- $keys := "source_node, destination_node, source_zone, destination_zone" -}}
{{- $terms := list -}}
{{- $two := include "kconmon-ng.rules.duration" (mul 2 $t.resolutionMs) -}}
{{- range $proto := list "tcp" "udp" "icmp" -}}
{{- if (get $.Values.config.checkers $proto).enabled -}}
{{- $metric := printf "%s_%s_results_total" $.Values.config.metricsPrefix $proto -}}
{{- $bad := printf "%s{result=\"fail\"}[%s]" $metric $t.fast -}}
{{- $prior := printf "%s{result=\"fail\"}[%s]" $metric (include "kconmon-ng.rules.duration" (add $t.fastMs $t.gapBridgeMs)) -}}
{{- $latest := printf "%s{result=\"fail\"}[%s]" $metric $two -}}
{{- $ok := printf "%s{result=\"success\"}[%s]" $metric $two -}}
{{- $terms = append $terms (printf "(max by (%s) (max_over_time(%s) - min_over_time(%s) + (irate(%s) != bool 0)) + (min by (%s) (irate(%s)) <= bool 0))" $keys $prior $bad $latest $keys $ok) -}}
{{- end -}}
{{- end }}
  unless on () (
    ({{ . }}) and on ()
    min_over_time((group(last_over_time({{ include "kconmon-ng.node.agentUpSelector" $ }}[{{ $two }}])) or vector(0))[{{ include "kconmon-ng.rules.duration" (add $t.fastMs $t.groupReadMs) }}:{{ $t.evaluationInterval }}]) == 0
    and on () max(
      {{ join " +\n      " $terms }}
      or group by ({{ $keys }}) (last_over_time(kconmon:pair_fail:ratio_fast[{{ $t.groupRead }}]))
    ) == 0
  )
{{- end }}
  or
  (
    (
{{ $half | indent 6 }}
      or
{{ $latch | indent 6 }}
    )
    unless on ()
    ({{ . }})
  )
)
{{- else -}}
{{ $deg }}
or
{{ $latch }}
{{- end -}}
{{- else -}}
{{ $deg }}
{{- end -}}
{{- end -}}

{{- define "kconmon-ng.prometheusRule.nodeNetworkLossChronic" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" .Values.prometheusRule.nodeNetworkLossChronic "defaults" (dict "enabled" true "for" "1h" "severity" "warning" "labels" (dict) "floor" 0.0025 "baselineFactor" 3 "minPairs" 3 "minCoverage" "12h")) -}}
{{- end -}}

{{/* "true" while NodeNetworkLossChronic renders: it reads the UDP packet counters of every pair. */}}
{{- define "kconmon-ng.chronic.on" -}}
{{- if and (include "kconmon-ng.prometheusRule.nodeNetworkLossChronic" . | fromJson).enabled (ne (toString .Values.agent.metrics.detail) "zone-only") .Values.config.checkers.udp.enabled -}}
true
{{- end -}}
{{- end -}}

{{/* A pair has a 24h loss only with minCoverage of its 15m windows in: the median of the few windows of a
     young pair (a fresh install, a node that joined) would call a loss of its first hours chronic. */}}
{{- define "kconmon-ng.chronic.pairLoss24h" -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkLossChronic" . | fromJson -}}
{{- $ms := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkLossChronic.minCoverage" $b.minCoverage) | atoi -}}
{{- if lt $ms 3600000 -}}
{{- fail (printf "prometheusRule.nodeNetworkLossChronic.minCoverage (%v) is under 1h: a pair's 24h loss would be the median of a handful of 15m windows, and a loss in the first hour of a pair would page as chronic" $b.minCoverage) -}}
{{- end -}}
quantile_over_time(0.5, (kconmon:pair_loss:ratio_15m < 0.5)[24h:15m])
and
count_over_time(kconmon:pair_loss:ratio_15m[24h:15m]) >= {{ div (add $ms 899999) 900000 }}
{{- end -}}

{{/* NodeNetworkLossChronic's verdict per node, valued at the median 24h loss of its pairs that count
     (list $ <block> [loose]): a pair counts above floor and above baselineFactor times its zone pair's
     baseline; the node needs more than half of its pairs, both directions together, and at least
     minPairs. A lossy peer makes two of a node's 2(N-1) pairs count, never a majority. The loose bar
     (0.8 x floor, more than 0.4 of the pairs) keeps a chronic node chronic while its medians tick
     across the floor as the 15m windows roll (spec 2.4). */}}
{{- define "kconmon-ng.chronic.verdict" -}}
{{- $root := index . 0 -}}
{{- $b := index . 1 -}}
{{- $loose := gt (len .) 2 -}}
{{- $floor := ternary (mulf 0.8 (float64 $b.floor)) (float64 $b.floor) $loose -}}
{{- $share := ternary 0.4 0.5 $loose -}}
{{- $pl := include "kconmon-ng.slowRec" (list $root "kconmon:pair_loss:ratio_24h") -}}
{{- $over := printf "(%s > %v)\n> on (source_zone, destination_zone) group_left ()\n(%v * %s)" $pl $floor (float64 $b.baselineFactor) (include "kconmon-ng.slowRec" (list $root "kconmon:zone_pair_loss:baseline24h")) -}}
{{- $byNode := dict -}}
{{- range $name, $v := dict "over" $over "all" $pl -}}
{{- $_ := set $byNode $name (printf "(\n  label_replace(\n%s,\n    \"node\", \"$1\", \"source_node\", \"(.*)\"\n  )\n  or\n  label_replace(\n%s,\n    \"node\", \"$1\", \"destination_node\", \"(.*)\"\n  )\n)" ($v | indent 4) ($v | indent 4)) -}}
{{- end -}}
{{- printf "quantile by (node) (0.5,\n%s\n)\nand on (node)\ncount by (node) (\n%s\n)\n/\ncount by (node) (\n%s\n)\n> %v\nand on (node)\ncount by (node) (\n%s\n)\n>= %d" ($byNode.over | indent 2) ($byNode.over | indent 2) ($byNode.all | indent 2) $share ($byNode.all | indent 2) (int64 $b.minPairs) -}}
{{- end -}}

{{/* This family's runs of the rule lists (verdictRules, builtinRules, slowRules in core). */}}
{{- define "kconmon-ng.slow.degraded.chronic" -}}
{{- if include "kconmon-ng.chronic.on" . }}
{{/* Each pair's UDP loss over the day: the median of its 15m windows (96 lookups, not the 2880 the
     record holds), leaving out the windows that lost half or more. An outage is the node alerts' and
     a burst is NodeNetworkDegraded's; neither moves the median of the windows that still carried
     traffic. */}}
- record: kconmon:pair_loss:ratio_24h
  expr: |-
    {{- include "kconmon-ng.chronic.pairLoss24h" . | nindent 4 }}
{{/* The usual loss between two zones (or of the whole cluster without zones): the median pair, so one
     lossy node does not raise its own baseline while its zone pair has other pairs. */}}
- record: kconmon:zone_pair_loss:baseline24h
  expr: |-
    {{- printf "quantile by (source_zone, destination_zone) (0.5,\n%s\n)" (include "kconmon-ng.chronic.pairLoss24h" . | indent 2) | nindent 4 }}
{{- $b := include "kconmon-ng.prometheusRule.nodeNetworkLossChronic" . | fromJson }}
{{/* NodeNetworkLossChronic's verdict, the median loss of the node's counting pairs: the strict bar, or
     the loose one while the node was chronic at the last evaluations. */}}
- record: kconmon:node_loss:chronic24h
  expr: |-
    {{- printf "%s\nor\n(\n%s\n  and on (node)\n  %s\n)" (include "kconmon-ng.chronic.verdict" (list $ $b)) (include "kconmon-ng.chronic.verdict" (list $ $b true) | indent 2) (include "kconmon-ng.slowRec" (list $ "kconmon:node_loss:chronic24h")) | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.slow.degraded.baselines" -}}
{{- if and (ne (toString .Values.agent.metrics.detail) "zone-only") (or .Values.config.checkers.tcp.enabled .Values.config.checkers.udp.enabled .Values.config.checkers.icmp.enabled) (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" . | fromJson).enabled }}
{{/* The typical source's failure share over 24h: ClusterNetworkDegraded pages at baselineFactor times
     it. The 30m steps sit on the clock, so a fresh install has none for up to 35 minutes; until then the
     last hour at the slow interval stands in, or a cluster that always fails a little would be held to
     failShare alone. While a pair has under 12h of steps, both leave out the steps under the alert's
     condition: a median of few steps would learn a fault that outlasts the clean ones and resolve the
     page mid-fault. With half a day of steps a level that changed for good is learned, as before. */}}
- record: kconmon:cluster_fail:baseline24h
  expr: |-
    {{- $t := include "kconmon-ng.rules.timing" . | fromJson }}
    {{- $pf := "kconmon:pair_fail:ratio_fast" }}
    {{- $clean := printf "(%s unless on () kconmon:cluster_degraded:bool == 1)" $pf }}
    {{- $young := printf "count_over_time(%s[24h:30m]) < 24" $pf }}
    {{- /* A clean series is a subset of the full history. Prefer the full median
           on mature pairs, leaving only young pairs for the guarded fallback. */}}
    {{- $day := printf "(quantile_over_time(0.5, %s[24h:30m]) unless on (source_node, destination_node) %s or quantile_over_time(0.5, %s[24h:30m]))" $pf $young $clean }}
    {{- $hour := printf "quantile_over_time(0.5, %s[1h:%s])" $clean $t.slowInterval }}
    {{- printf "quantile(0.5,\n%s\n)\nor\nquantile(0.5,\n%s\n)" (include "kconmon-ng.group.sourceFail24h" (list . $day) | indent 2) (include "kconmon-ng.group.sourceFail24h" (list . $hour) | indent 2) | nindent 4 }}
{{- end }}
{{- if include "kconmon-ng.node.degradedOn" . }}
- record: kconmon:pair_loss:baseline7d
  expr: |-
    {{- include "kconmon-ng.node.lossBaseline" . | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.degraded.clusterAlert" -}}
{{- if include "kconmon-ng.node.degradedOn" . }}
{{/* Before ClusterNetworkDegraded and NodeNetworkDegraded, which both read them from this evaluation in
     Prometheus. */}}
- record: kconmon:pair_loss:median15m
  expr: |-
    {{- include "kconmon-ng.node.lossMedian" . | nindent 4 }}
- record: kconmon:node_degraded:ratio
  expr: |-
    {{- include "kconmon-ng.node.degradedRecord" . | nindent 4 }}
{{- if include "kconmon-ng.node.tcpDegradedOn" . }}
- record: kconmon:node_tcp_degraded:ratio
  expr: |-
    {{- include "kconmon-ng.node.tcpDegradedRecord" . | nindent 4 }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.clusterNetworkDegraded" . | fromJson }}
{{- $c := $.Values.config.checkers }}
{{- if and .enabled (ne (toString $.Values.agent.metrics.detail) "zone-only") (or $c.tcp.enabled $c.udp.enabled $c.icmp.enabled) }}
{{- $src := include "kconmon-ng.group.sourceFail" (list $) }}
{{- $t := include "kconmon-ng.rules.timing" $ | fromJson }}
- record: kconmon:cluster_degraded:bool
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.node.clusterDegradedRecord" $) | nindent 4 }}
- alert: ClusterNetworkDegraded
  expr: |-
    {{- $deg := include "kconmon-ng.group.degradedHeld" $ }}
    {{- $over := include "kconmon-ng.group.overGroups" (list $ .for) }}
    {{- if $over }}
    {{- $deg = printf "(%s) unless on () (%s)" $deg $over }}
    {{- end }}
    {{- $expr := include "kconmon-ng.compact" $deg }}
    {{- $expr = regexReplaceAll " *([+*/<>=!-]+) *" $expr "$1" }}
    {{- $expr = regexReplaceAll "([,(<>=*/+-]|bool )0[.]" $expr "${1}." }}
    {{- $expr | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "clusterNetworkDegraded" "rule" . "scope" "cluster") | nindent 4 }}
  annotations:
    {{- $sum := printf "Cluster network degraded: {{ range query `quantile(0.5, %s)` }}{{ .Value | humanizePercentage }}{{ end }} of probes failing, {{ $value }} of {{ range query `%s` }}{{ .Value }}{{ end }} sources" (include "kconmon-ng.compact" $src) (include "kconmon-ng.compact" (include "kconmon-ng.group.sources" (list $))) }}
    {{- if include "kconmon-ng.node.degradedOn" $ }}
    {{- $sum = printf "{{ with query `last_over_time(kconmon:node_degraded_owner:state[%s]) == 2 unless on () kconmon:cluster_degraded:bool == 1` }}Cluster network degraded: held by {{ len . }} node{{ if gt (len .) 1 }}s{{ end }}: {{ range $i, $s := . }}{{ if lt $i 5 }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}{{ if gt (len .) 5 }}, ...{{ end }}{{ else }}%s{{ end }}" $t.groupRead $sum }}
    {{- end }}
    summary: {{ $sum | quote }}
    description: >-
      Probes fail across the cluster far above their 24h baseline. Check the CNI, MTU and the links
      the nodes share.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "ClusterNetworkDegraded" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "cluster") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.alerts.degraded.nodeAlerts" -}}
{{- if include "kconmon-ng.chronic.on" . }}
{{- with include "kconmon-ng.prometheusRule.nodeNetworkLossChronic" . | fromJson }}
{{- /* No upper alert holds it back: the windows of an outage are not in the 24h loss, so an incident of
       any length leaves the verdict as it found it. */}}
{{- $_ := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkLossChronic.for" .for) }}
- alert: NodeNetworkLossChronic
  expr: {{ include "kconmon-ng.slowRec" (list $ "kconmon:node_loss:chronic24h") }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodeNetworkLossChronic" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    summary: >-
      {{`{{ $labels.node }}`}}: chronic UDP loss {{`{{ $value | humanizePercentage }}`}} over 24h
    description: >-
      Most of its pairs lose packets all day, above their zone pair's usual loss. Check NIC errors,
      cable, port.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodeNetworkLossChronic" }}
{{- end }}
{{- end }}
{{- with include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson }}
{{- if include "kconmon-ng.node.degradedOn" $ }}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $ | fromJson).enabled }}
- record: kconmon:node_degraded_owner:state
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.node.degradedOwner" (list $ .for)) | nindent 4 }}
{{- $t := include "kconmon-ng.rules.timing" $ | fromJson }}
{{- $cd := include "kconmon-ng.prometheusRule.clusterNetworkDegraded" $ | fromJson }}
{{/* ClusterNetworkDegraded's arming at this evaluation: 2 armed (the condition holds now and its record
     held over the for before, or it was 2 at the evaluation before and the condition still holds), 1 on
     by the condition alone, 0 off. The record of the for before plus the condition computed here: vmalert
     does not see this evaluation's record sample yet, so both engines arm on the same points. After the
     owner state, so in Prometheus too the owner reads the arming of the evaluation before and a node page
     does not resolve one evaluation before ClusterNetworkDegraded fires. */}}
- record: kconmon:cluster_degraded_hold:bool
  expr: |-
    {{- $for := include "kconmon-ng.rules.ms" (list "prometheusRule.clusterNetworkDegraded.for" $cd.for) | int64 }}
    {{- /* At a dedup boundary the previous sample can be a full resolution old. */}}
    {{- $hd := include "kconmon-ng.rules.duration" (max $t.groupReadMs $for) }}
    {{- $armed := printf "(max(min_over_time(kconmon:cluster_degraded:bool[%s]) == bool 1) or vector(0)) + on () (max(last_over_time(kconmon:cluster_degraded_hold:bool[%s]) == bool 2) or vector(0))" $hd $t.gapBridge }}
    {{- if and (le $for (int64 $t.evaluationIntervalMs)) (gt (int64 $t.groupReadMs) (int64 $t.recWindowMs)) }}
    {{- /* A single previous tick suffices. Read our own last state so that
           Prometheus cannot count the condition written at this very tick. */}}
    {{- $armed = printf "(max(last_over_time(kconmon:cluster_degraded_hold:bool[%s]) > bool 0) or vector(0)) + on () (max(last_over_time(kconmon:cluster_degraded_hold:bool[%s]) == bool 2) or vector(0))" $t.groupRead $t.gapBridge }}
    {{- end }}
    {{- include "kconmon-ng.compact" (printf "group(%s) * on () (1 + clamp_max(%s, 1)) or vector(0)" (include "kconmon-ng.group.degradedCond" (list $)) $armed) | nindent 4 }}
{{- end }}
- alert: NodeNetworkDegraded
  expr: |-
    {{- include "kconmon-ng.node.degraded" (list $ .for) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodeNetworkDegraded" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    {{- if include "kconmon-ng.node.tcpDegradedOn" $ }}
    summary: >-
      {{`{{ $labels.node }}: network degraded, {{ with query (printf "kconmon:node_degraded:ratio{node=%q} > 0" $labels.node) }}{{ $value | humanizePercentage }} loss{{ else }}TCP fails to {{ range query (printf "count(kconmon:pair_tcp_only_down:bool{source_node=%q} == 1)" $labels.node) }}{{ .Value }}{{ end }} of {{ range query (printf "count(kconmon:pair_tcp_only_down:bool{source_node=%q})" $labels.node) }}{{ .Value }}{{ end }} peers, pings answer{{ end }}`}}
    {{- else }}
    summary: >-
      {{`{{ $labels.node }}: network degraded, {{ $value | humanizePercentage }} loss`}}
    {{- end }}
    description: >-
      Most pairs of the node lose packets over 15m, past the floor and the zone baseline, or its outbound TCP
      fails while pings answer. Check NIC, link, queues, conntrack.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodeNetworkDegraded" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "node") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- include "kconmon-ng.alerts.degraded.uplinkAlert" . }}
{{- end -}}

{{/* Uplink locus (uplink-trace card 4.5): where a node's loss sits, from the uplink checker's gateway and
     anchor bursts and its near/far peer buckets. Records only; no alert expression reads them here, the
     annotations of eight alerts do. */}}
{{- define "kconmon-ng.uplink.on" -}}
{{- if (include "kconmon-ng.uplink" . | fromJson).enabled -}}
true
{{- end -}}
{{- end -}}

{{/* A loss over the fast window per node from a sent and a received counter: (list $ "<sent>" "<received>"
     "<extra by label>"). A target that sent nothing in the window has no ratio. */}}
{{- define "kconmon-ng.uplink.ratio" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $by := "node" -}}
{{- if gt (len .) 3 }}{{ $by = printf "node, %s" (index . 3) }}{{ end -}}
{{- $inc := "sum by (%s) (label_replace(increase(%s[%s]), \"node\", \"$1\", \"source_node\", \"(.*)\"))" -}}
clamp_min(1 - {{ printf $inc $by (index . 2) $t.fast }} / ({{ printf $inc $by (index . 1) $t.fast }} > 0), 0)
{{- end -}}

{{- define "kconmon-ng.verdicts.degraded.uplink" -}}
{{- if include "kconmon-ng.uplink.on" . }}
{{- $p := .Values.config.metricsPrefix }}
{{- $up := printf "%s_uplink_packets_%%s_total{target_kind=\"%%s\"}" $p }}
{{- $gw := include "kconmon-ng.uplink.ratio" (list . (printf $up "sent" "gateway") (printf $up "received" "gateway")) }}
{{- $a := printf "label_replace(%s, \"kind\", \"anchors\", \"\", \"\")" (include "kconmon-ng.uplink.ratio" (list . (printf $up "sent" "anchor") (printf $up "received" "anchor") "target")) }}
{{- $peer := include "kconmon-ng.uplink.ratio" (list . (printf "%s_peer_packets_sent_total" $p) (printf "%s_peer_packets_received_total" $p) "peer_scope") }}
{{/* The fast loss per node and kind: gateway; anchors, the second-highest anchor (two anchors must lose,
     so one dead anchor localizes nothing), the only one with one; near and far, the peer buckets. */}}
- record: kconmon:uplink_loss:ratio
  expr: |-
    {{- $anc := printf "max by (node, kind) (%s unless topk by (node, kind) (1, %s)) or max by (node, kind) (%s)" $a $a $a }}
    {{- include "kconmon-ng.compact" (printf "label_replace(%s, \"kind\", \"gateway\", \"\", \"\") or %s or max by (node, kind) (label_replace(%s, \"kind\", \"$1\", \"peer_scope\", \"(.*)\"))" $gw $anc $peer) | nindent 4 }}
{{- end }}
{{- end -}}

{{- define "kconmon-ng.slow.degraded.uplink" -}}
{{- if include "kconmon-ng.uplink.on" . }}
{{/* The usual fast loss per node and kind: the median of the day's 30m steps, written once the node has
     24 of them (12h). A median of 24 steps learns no episode shorter than 6h, and a young node has no
     base, so its floor alone decides. */}}
- record: kconmon:uplink_base:ratio
  expr: |-
    quantile_over_time(0.5, kconmon:uplink_loss:ratio[24h:30m]) and count_over_time(kconmon:uplink_loss:ratio[24h:30m]) >= 24
{{- end }}
{{- end -}}

{{/* The locus code per node, written only while a loss is localizable (card 4.5): 1 uplink of the node,
     2 past its gateway, 3 between its segment and the others, 4 inside the cluster at the node, 5 past its
     uplink with no peer in its segment, 6 upstream of most nodes. A kind is lossy over max(2%, 3 x its
     base), or over 2% without a base; wide when at least half of the nodes with that kind are lossy. Each
     loss is read as its largest over two fast windows: at 15s a 4% loss over 120 echoes a minute dips under
     the floor in about one window of seven, and a lossy uplink would flicker to code 2. */}}
{{- define "kconmon-ng.alerts.degraded.uplinkLocus" -}}
{{- if include "kconmon-ng.uplink.on" . }}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson }}
{{- $baseSel := "kconmon:uplink_base:ratio" }}
{{- $wideOn := true }}
{{- $near := "near" }}{{ $far := "far" }}
{{- $L := dict }}
{{- $lossy := dict }}
{{- $wide := dict }}
{{- range $k := list "gateway" "anchors" "near" "far" }}
{{- $l := printf "max_over_time(kconmon:uplink_loss:ratio{kind=\"%s\"}[%s:%s])" $k $t.slow $t.evaluationInterval }}
{{- $b := include "kconmon-ng.slowRec" (list $ (printf "%s{kind=\"%s\"}" $baseSel $k)) }}
{{- $_ := set $L $k $l }}
{{- $_ = set $lossy $k (printf "(%s > on (node, kind) clamp_min(3 * %s, 0.02) or %s > 0.02 unless on (node, kind) %s)" $l $b $l $b) }}
{{- $_ = set $wide $k (printf "(count(%s) >= 0.5 * count(%s))" (get $lossy $k) $l) }}
{{- end }}
{{- $clean := printf "(%s or %s)" $lossy.gateway $lossy.anchors }}
{{- $codes := list }}
{{- $codes = append $codes (printf "group by (node) (%s)%s" $lossy.gateway (ternary (printf " unless on () %s" $wide.gateway) "" $wideOn)) }}
{{- $codes = append $codes (printf "2 * group by (node) (%s) unless on (node) %s%s" $lossy.anchors $lossy.gateway (ternary (printf " unless on () %s" $wide.anchors) "" $wideOn)) }}
{{- if $wideOn }}
{{- $codes = append $codes (printf "6 * group by (node) (%s) unless on (node) %s and on () %s unless on () %s" $lossy.anchors $lossy.gateway $wide.anchors $wide.gateway) }}
{{- end }}
{{- $codes = append $codes (printf "3 * group by (node) (%s) unless on (node) %s and on (node) %s unless on (node) %s" (get $lossy $far) (get $lossy $near) (get $L $near) $clean) }}
{{- $codes = append $codes (printf "4 * group by (node) (%s) unless on (node) %s" (get $lossy $near) $clean) }}
{{- $codes = append $codes (printf "5 * group by (node) (%s) unless on (node) %s unless on (node) %s" (get $lossy $far) (get $L $near) $clean) }}
- record: kconmon:uplink_locus:code
  expr: |-
    {{- include "kconmon-ng.compact" (printf "(%s)" (join ") or (" $codes)) | nindent 4 }}
{{- end }}
{{- end -}}

{{/* The locus annotations of an alert, as YAML lines, or nothing without the uplink checker:
     (dict "root" $ "scope" "node|pair|cluster"). locus is the phrase of the node's code over the last 15m;
     on a pair the side whose code is 1 or 2 wins (its uplink is the cause), else the source's; on the cluster
     the count of nodes with code 6. locus_detail and trace are empty without a code. */}}
{{- define "kconmon-ng.uplink.annotations" -}}
{{- $root := .root }}
{{- if include "kconmon-ng.uplink.on" $root }}
{{- $codeRead := "15m" }}
{{- $code := printf "last_over_time(kconmon:uplink_locus:code{node=\"%%s\"}[%s])" $codeRead }}
{{- $url := trimSuffix "/" (toString ($root.Values.prometheusRule.consoleURL | default (dig "webhooks" "externalURL" "" ($root.Values.console | default dict)))) }}
{{- $pre := "" }}
{{- if eq .scope "pair" }}
{{- $pre = printf "{{ $sc := 0.0 }}{{ $dc := 0.0 }}{{ range query (printf `%s` $labels.source_node) }}{{ $sc = value . }}{{ end }}{{ range query (printf `%s` $labels.destination_node) }}{{ $dc = value . }}{{ end }}{{ $n := $labels.source_node }}{{ $c := $sc }}{{ if and (not (or (eq $sc 1.0) (eq $sc 2.0))) (or (eq $dc 1.0) (eq $dc 2.0)) }}{{ $n = $labels.destination_node }}{{ $c = $dc }}{{ end }}" $code $code }}
{{- else if eq .scope "node" }}
{{- $pre = printf "{{ $n := $labels.node }}{{ $c := 0.0 }}{{ range query (printf `%s` $n) }}{{ $c = value . }}{{ end }}" $code }}
{{- end }}
{{- $locus := "" }}
{{- $detail := "" }}
{{- $trace := "" }}
{{- if eq .scope "cluster" }}
{{- $n6 := printf "count(last_over_time(kconmon:uplink_locus:code[%s]) == 6)" $codeRead }}
{{- $locus = printf "{{ range query `%s` }}upstream, wide: {{ value . }} nodes{{ end }}" $n6 }}
{{- $detail = printf "{{ range query `%s` }}{{ range query `quantile(0.5, max_over_time(kconmon:uplink_loss:ratio{kind=\"anchors\"}[%s])) * 100` }}anchors {{ printf \"%%.1f%%%%\" .Value }} on the median node{{ end }}{{ end }}" $n6 $codeRead }}
{{- $trace = printf "{{ range query `%s` }}%s{{ end }}" $n6 (ternary (printf "%s/investigate?kind=cluster" $url) "kubectl kconmon traces --since 1h" (ne $url "")) }}
{{- else }}
{{- $gwSel := printf `%s_uplink_target_info{source_node="%%s",target_kind="gateway",address!=""}` $root.Values.config.metricsPrefix }}
{{- /* Prefer the live gateway. Retain a unique historical address while the locus code can still be read. */}}
{{- $gwHist := printf "max by (source_node, address) (last_over_time(%s[%s]))" $gwSel $codeRead }}
{{- $gwRead := printf "(%s or on (source_node) (%s and on (source_node) count by (source_node) (%s) == 1))" $gwSel $gwHist $gwHist }}
{{- $gwAddr := printf "{{ $gw := \"\" }}{{ range $i, $s := query (printf `%s` $n $n $n) }}{{ if not $i }}{{ $gw = $s.Labels.address }}{{ end }}{{ end }}" $gwRead }}
{{- $locus = printf "%s{{ if eq $c 1.0 }}uplink of {{ $n }}{{ else if eq $c 2.0 }}past {{ $n }}'s gateway{{ else if eq $c 3.0 }}%s{{ if $gw }}between segment {{ $gw }} and the others{{ else }}between segments{{ end }}{{ else if eq $c 4.0 }}inside the cluster at {{ $n }}{{ else if eq $c 5.0 }}past {{ $n }}'s uplink, no peer in its segment{{ else if eq $c 6.0 }}upstream, wide{{ end }}" $pre $gwAddr }}
{{- $parts := "{{ $g := \"\" }}{{ $a := \"\" }}{{ $ne := \"\" }}{{ $f := \"\" }}" }}
{{- $parts = printf "%s{{ range query (printf `max_over_time(kconmon:uplink_loss:ratio{node=\"%%s\"}[%s]) * 100` $n) }}{{ if eq .Labels.kind \"gateway\" }}{{ $g = printf \"gateway up to %%.1f%%%%\" .Value }}{{ else if eq .Labels.kind \"anchors\" }}{{ $a = printf \"anchors %%.1f%%%%\" .Value }}{{ else if eq .Labels.kind \"near\" }}{{ $ne = printf \"its segment %%.1f%%%%\" .Value }}{{ else if eq .Labels.kind \"far\" }}{{ $f = printf \"other segments %%.1f%%%%\" .Value }}{{ end }}{{ end }}{{ $s := $g }}" $parts $codeRead }}
{{- range $v := list "$a" "$ne" "$f" }}
{{- $parts = printf "%s{{ if %s }}{{ if $s }}{{ $s = printf \"%%s, %%s\" $s %s }}{{ else }}{{ $s = %s }}{{ end }}{{ end }}" $parts $v $v $v }}
{{- end }}
{{- $detail = printf "%s{{ if $c }}%s{{ $s }}{{ end }}" $pre $parts }}
{{- $trace = printf "%s{{ if $c }}%s{{ end }}" $pre (ternary (printf "%s/investigate?kind=node&scope={{ $n }}" $url) "kubectl kconmon traces --node {{ $n }}" (ne $url "")) }}
{{- end }}
locus: {{ $locus | quote }}
locus_detail: {{ $detail | quote }}
trace: {{ $trace | quote }}
{{- end }}
{{- end -}}

{{/* NodeUplinkDegraded (uplink-trace card, Amendment 1): "true" while it, its verdict record and the
     terms of its readers render ($). */}}
{{- define "kconmon-ng.uplinkDegraded.on" -}}
{{- if and (include "kconmon-ng.uplink.on" .) (include "kconmon-ng.prometheusRule.nodeUplinkDegraded" . | fromJson).enabled -}}
true
{{- end -}}
{{- end -}}

{{/* The nodes whose uplink explains their checks, {node} ($): the verdict record past 0 within
     factWindow; "" while the record does not render. Past 0 and not at 1: the fast form (0.5) comes
     minutes before the 15m median, and the TCP, DNS and external failures an uplink causes start with
     the loss, so a reader that waited for the median would page first and hand over. */}}
{{- define "kconmon-ng.uplinkDegraded.explains" -}}
{{- if include "kconmon-ng.uplinkDegraded.on" . -}}
max_over_time(kconmon:uplink_degraded:bool[{{ (include "kconmon-ng.rules.timing" . | fromJson).factWindow }}]) > 0
{{- end -}}
{{- end -}}

{{/* kconmon:uplink_degraded:bool ($), per node with uplink data: 1 while the verdict holds, 0.5 while only
     its fast form does, else 0. An arm (gateway, anchors) holds while its 15m median, over half the steps
     measured, passes max(floor, baselineFactor x its base), youngFloor while the node has no base, inside
     the entry band below, and its loss now is past half the floor; the gateway arm stays below gatewaySilent (a gateway that stops
     answering echo is policy, not loss). The fast form reads each loss over 2m at least (one 1m window
     holds about 120 echoes a target) against 1.2 times the bar: a reader it silences waits for it, so
     a loss under the bar must not reach it on noise (a 4% loss beside a TCP block of its own). Either form is out while the node's pair packets (both buckets
     together) lose pairsShare of the arm's loss or more and half the floor at least, read the same way:
     NodeNetworkDegraded and NodeNetworkDown take that loss. Out too under NodeNetworkDegraded's record,
     the node and group alerts (agent.over) and a missing agent. */}}
{{- define "kconmon-ng.uplinkDegraded.record" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeUplinkDegraded" . | fromJson -}}
{{- $p := .Values.config.metricsPrefix -}}
{{- $e := $t.evaluationInterval -}}
{{- $floor := float64 $b.floor -}}
{{- $baseRec := "kconmon:uplink_base:ratio" -}}
{{- $pairs := include "kconmon-ng.uplink.ratio" (list . (printf "%s_peer_packets_sent_total" $p) (printf "%s_peer_packets_received_total" $p)) -}}
{{- /* The entry band (degraded card, Amendment 2): an arm enters past 1.2 x its bar and a node at 1 stays
       down to 0.8 x it, so a steady loss near the bar, whose median crosses it back and forth on the
       noise of about 120 echoes a minute, pages nothing or once. In: the record's own last value over
       gapBridge + 2E, so a hole in rule evaluation does not put a member back on the entry bar. A node
       with no last value has no band yet: the 0 arm writes it. */ -}}
{{- $band := printf "(1.2 - 0.4 * (last_over_time(kconmon:uplink_degraded:bool[%s]) == bool 1))" (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs (mul 2 $t.evaluationIntervalMs))) -}}
{{- $med := list -}}
{{- $fast := list -}}
{{- range $k := list "gateway" "anchors" -}}
{{- $l := printf "kconmon:uplink_loss:ratio{kind=\"%s\"}" $k -}}
{{- $base := include "kconmon-ng.slowRec" (list $ (printf "%s{kind=\"%s\"}" $baseRec $k)) -}}
{{- $cap := ternary (printf " < %v" (float64 $b.gatewaySilent)) "" (eq $k "gateway") -}}
{{- /* Half the steps measured, counted on the agent's own scrapes of this target: one sample per
       resolution in both engines. Counted on the record, a [15m:E] read fills a missing step from the
       lookback in Prometheus and not in vmalert, and a raw read sees vmalert's records deduplicated to
       the resolution and Prometheus's at every evaluation, so a reboot's gap counted differently in each.
       The median keeps the [15m:E] read; read any other way vmalert crossed a staggered onset minutes
       after Prometheus. */ -}}
{{- $seen := printf "max by (node) (label_replace(count_over_time(%s_uplink_packets_sent_total{target_kind=\"%s\"}[15m]), \"node\", \"$1\", \"source_node\", \"(.*)\"))" $p (ternary "gateway" "anchor" (eq $k "gateway")) -}}
{{- $m := printf "(quantile_over_time(0.5, %s[15m:%s]) and on (node) %s >= %d)" $l $e $seen (max 1 (div (div 900000 (int64 $t.resolutionMs)) 2)) -}}
{{- $f := include "kconmon-ng.recRead" (list $ "max" $l) -}}
{{- if lt (int64 $t.fastMs) 120000 }}{{ $f = printf "avg_over_time(%s[2m:%s])" $l $e }}{{ end -}}
{{- $young := float64 $b.youngFloor -}}
{{- $bar := "(clamp_min(%v * %s, %v) or %v + 0 * %s)" -}}
{{- $med = append $med (printf "%s > %s * on (node) group_left () %s%s and %s > %v" $m (printf $bar (float64 $b.baselineFactor) $base $floor $young $m) $band $cap (include "kconmon-ng.recHeld" (list $ $l)) (divf $floor 2)) -}}
{{- $fast = append $fast (printf "%s > %s%s" $f (printf $bar (mulf 1.2 (float64 $b.baselineFactor)) $base (mulf 1.2 $floor) (mulf 1.2 $young) $f) $cap) -}}
{{- end -}}
{{- $um := printf "max by (node) (%s)" (join " or " $med) -}}
{{- $uf := printf "max by (node) (%s)" (join " or " $fast) -}}
{{- $carry := "(%s >= %v * %s and %s >= %v)" -}}
{{- $pm := printf "quantile_over_time(0.5, (%s)[15m:%s])" $pairs $e -}}
{{- $pf := printf "max_over_time((%s)[%s:%s])" $pairs $t.recWindow $e -}}
{{- if lt (int64 $t.fastMs) 120000 }}{{ $pf = printf "avg_over_time((%s)[2m:%s])" $pairs $e }}{{ end -}}
{{- $cm := printf $carry $pm (float64 $b.pairsShare) $um $pm (divf $floor 2) -}}
{{- $cf := printf $carry $pf (float64 $b.pairsShare) $uf $pf (divf $floor 2) -}}
{{- $why := "" -}}
{{- if include "kconmon-ng.node.degradedOn" . -}}
{{- /* NodeNetworkDegraded's record, and its pending form as DNSChecksFailing reads it (more than threshold
       of the node's pairs past lossFloor for 2m or a fast window): that record now rises on its own entry
       band, minutes after the 15m medians cross, and a 10% uplink beside 4% pairs (A14) would page first. */ -}}
{{- $nd := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson -}}
{{- $why = printf " unless on (node) max_over_time(kconmon:node_degraded:ratio[%s:%s]) > 0 unless on (node) label_replace(max_over_time((avg by (source_node) (min_over_time(kconmon:pair_udp_loss:ratio_fast[%s:%s]) > bool %v) > %v)[%s:%s]), \"node\", \"$1\", \"source_node\", \"(.*)\")" $t.groupRead $e (include "kconmon-ng.rules.duration" (max 120000 $t.fastMs)) $e (float64 $nd.lossFloor) (float64 $nd.threshold) (include "kconmon-ng.rules.duration" (max $t.factWindowMs (add 300000 $t.groupReadMs))) $e -}}
{{- end -}}
{{- $process := include "kconmon-ng.node.agentUpSelector" . | replace "up{" "process_start_time_seconds{" -}}
{{- $fastSec := div (int64 $t.fastMs) 1000 -}}
{{- $for := include "kconmon-ng.rules.ms" (list "for" $b.for) | int64 -}}
{{- $step := max (int64 $t.evaluationIntervalMs) (int64 $t.resolutionMs) -}}
{{- $history := include "kconmon-ng.rules.duration" (add $for $t.evaluationIntervalMs) -}}
{{- $prior := printf "(min_over_time(kconmon:uplink_degraded:bool[%s]) == 1 and count_over_time(kconmon:uplink_degraded:bool[%s]) >= %d)" $history $history (max 1 (div $for $step)) -}}
{{- /* A new incident needs a full fast window after start. During a rolling
       replacement a mature process can still speak for an existing incident.
       As soon as one can speak, its measurements decide recovery. */ -}}
{{- $mature := printf "(time() - min by (node) (%s) >= %d)" $process $fastSec -}}
{{- $alive := printf " and on (node) (time() - max by (node) (%s) >= %d or (%s and on (node) %s))" $process $fastSec $mature $prior -}}
{{- /* Bridge a single missed scrape and the new agent's first fast window.
       Require a process that was already mature before that window, so a
       crash loop cannot renew the bridge from the verdict alone. */ -}}
{{- $recent := include "kconmon-ng.rules.duration" (max $t.groupReadMs (mul 2 $t.resolutionMs)) -}}
{{- $span := add $t.fastMs (mul 2 $t.resolutionMs) $t.evaluationIntervalMs -}}
{{- $before := printf "time() - min by (node) (min_over_time(%s[%s])) >= %d" $process (include "kconmon-ng.rules.duration" $span) (div (add $span $t.fastMs) 1000) -}}
{{- $bridge := printf "(%s and on (node) max by (node) (count_over_time(%s[%s])) > 0 and on (node) %s unless on (node) %s)" $prior $process $recent $before $mature -}}
{{- $why = printf "%s %s" $why (include "kconmon-ng.agent.over" (list . "15m" $b.for)) -}}
{{- /* Write no recovery zeros during a fleet-wide scrape gap. */ -}}
((((group by (node) ({{ $um }} unless on (node) {{ $cm }}) or 0.5 * group by (node) ({{ $uf }} unless on (node) {{ $cf }})){{ $alive }} or {{ $bridge }}){{ $why }}) or 0 * group by (node) ({{ include "kconmon-ng.rec" (list . "kconmon:uplink_loss:ratio") }}))
and on () group({{ $process }})
{{- end -}}

{{/* NodeUplinkDegraded's expression ($): the record at 1 per node, turning into one series without node
     (the count as its value) once it holds for clusterShare of the nodes with uplink data, two at least:
     the cluster's egress. Once that share has held for the alert's for, the cluster series holds while any
     node is at 1, for up to 15m and for after the share last held, so nodes that recover one by one stay
     one page. A node series stays quiet while the share of nodes past 0 (the fast form counts) reaches
     the bar, so a staggered onset does not page its first nodes before the cluster series. A rule hole up
     to 5m keeps the page: where the record has no fresh sample of any node, its last sample within
     gapBridge + 2 x E stands in. One node's agent gone (a reboot) is no hole: its series ends. */}}
{{- define "kconmon-ng.uplinkDegraded.fleet" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $b := include "kconmon-ng.prometheusRule.nodeUplinkDegraded" . | fromJson -}}
{{- $e := $t.evaluationInterval -}}
{{- $r := "kconmon:uplink_degraded:bool" -}}
{{- $x := printf "(%s or last_over_time(%s[%s]) unless on () group(%s))" (include "kconmon-ng.rec" (list . $r)) $r (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs (mul 2 $t.evaluationIntervalMs))) (include "kconmon-ng.rec" (list . $r)) -}}
{{- $bar := printf "scalar(clamp_min(%v * count(%s), 2))" (float64 $b.clusterShare) $x -}}
{{- $forMs := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeUplinkDegraded.for" $b.for) | int64 -}}
{{- $held := include "kconmon-ng.rules.duration" (max $t.recWindowMs $forMs) -}}
{{- $hold := include "kconmon-ng.rules.duration" (add 900000 $forMs) -}}
{{- $armed := printf "max_over_time((min_over_time(((count(%s == 1) or vector(0)) >= bool %s)[%s:%s]))[%s:%s]) == 1" $x $bar $held $e $hold $e -}}
{{- $fleet := printf "(count(%s == 1) >= %s or (count(%s == 1) and on () %s))" $x $bar $x $armed -}}
{{- /* The fast majority holds back a new node page only. A node whose verdict held through its for while
       the fast majority was absent, within 15m, has its page already: only the cluster series itself
       takes it, or a brief majority of other nodes would end it with nothing in its place. */ -}}
{{- $fastWide := printf "count(%s > 0) >= %s" $x $bar -}}
{{- /* The raw record needs a full dedup interval plus one evaluation.
       Keep the fleet arming subquery on the alert's original clock. */ -}}
{{- $history := include "kconmon-ng.rules.duration" (max $t.groupReadMs $forMs) -}}
{{- $prior := printf "max_over_time((min_over_time(%s[%s]) == 1 unless on () %s)[15m:%s])" $r $history $fastWide $e -}}
({{ $x }} == 1 unless on () {{ $fleet }} unless on (node) ({{ $x }} and on () {{ $fastWide }} unless on (node) {{ $prior }})) or {{ $fleet }}
{{- end -}}

{{- define "kconmon-ng.alerts.degraded.uplinkAlert" -}}
{{- if include "kconmon-ng.uplinkDegraded.on" . }}
{{- with include "kconmon-ng.prometheusRule.nodeUplinkDegraded" . | fromJson }}
{{- $_ := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeUplinkDegraded.for" .for) }}
{{/* After NodeNetworkDegraded's record, which it reads. */}}
- record: kconmon:uplink_degraded:bool
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.uplinkDegraded.record" $) | nindent 4 }}
- alert: NodeUplinkDegraded
  expr: |-
    {{- include "kconmon-ng.compact" (include "kconmon-ng.uplinkDegraded.fleet" $) | nindent 4 }}
  for: {{ .for }}
  labels:
    {{- include "kconmon-ng.rules.labels" (dict "root" $ "key" "nodeUplinkDegraded" "rule" . "scope" "node") | nindent 4 }}
  annotations:
    {{- $q := include "kconmon-ng.compact" (printf "%s == 1" (include "kconmon-ng.rec" (list $ "kconmon:uplink_degraded:bool"))) }}
    summary: {{ printf "{{ if $labels.node }}{{ $labels.node }}: uplink loses {{ range query (printf `max(quantile_over_time(0.5, kconmon:uplink_loss:ratio{node=\"%%s\",kind=~\"gateway|anchors\"}[15m]))` $labels.node) }}{{ .Value | humanizePercentage }}{{ end }}, its pairs do not{{ else }}egress: {{ $value }} of {{ range query `count(last_over_time(kconmon:uplink_degraded:bool[15m]))` }}{{ .Value }}{{ end }} nodes lose {{ range query `quantile(0.5, quantile_over_time(0.5, kconmon:uplink_loss:ratio{kind=\"anchors\"}[15m]))` }}{{ .Value | humanizePercentage }}{{ end }} to the anchors{{ end }}" | quote }}
    nodes: {{ printf "{{ if not $labels.node }}{{ range $i, $s := query `%s` | sortByLabel \"node\" }}{{ if $i }}, {{ end }}{{ $s.Labels.node }}{{ end }}{{ end }}" $q | quote }}
    description: >-
      The node loses packets to its gateway or past it while its traffic to other nodes does not: the
      provider side of this node (port, cable, switch, router). Without node: the cluster's egress.
    runbook_url: {{ include "kconmon-ng.prometheusRule.runbook" "NodeUplinkDegraded" }}
    {{- with include "kconmon-ng.uplink.annotations" (dict "root" $ "scope" "node") }}{{ . | nindent 4 }}{{ end }}
{{- end }}
{{- end }}
{{- end -}}
