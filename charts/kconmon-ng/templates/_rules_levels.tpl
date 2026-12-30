{{/* The hand-over and silence terms between levels. */}}

{{/* The nodes a lower alert stays quiet under at any evaluation of a window (list $ "<node set>" "<window>"
     "<own for>"), {node} each: the set at 1 (a node in the condition of a node alert that is on: its page
     explains the node), or, with a node alert off, the nodes whose record reads 0.5 and that
     NodesUnreachable explains by its own firing (kconmon-ng.group.nuHalf). A disabled alert explains
     nothing, so a 0.5 node stays loud until NodesUnreachable's condition has held for D = min(its for,
     the lower alert's for), as the upper alerts' hold does it for the node alerts (kconmon-ng.group.supp). */}}
{{- define "kconmon-ng.group.silencedNodes" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $set := printf "max_over_time(%s[%s:%s])" (index . 1) (index . 2) $t.evaluationInterval -}}
{{- with include "kconmon-ng.group.nuHalf" (list $root (index . 2) (index . 3)) -}}
{{- printf "(%s == 1 or %s)" $set . -}}
{{- else -}}
{{- printf "%s == 1" $set -}}
{{- end -}}
{{- end -}}

{{/* The nodes that entered a group event with a node alert off ($ "<own for>"), {node} each: a node at 0.5 that
     has not held its condition for the lower alert's for plus the fast window (that alert's clock starts at
     the pair verdicts, the node record follows them by about that window), while NodesUnreachable's count is
     at minNodes. PairNetworkDown also checks each directed verdict's own age below. */}}
{{- define "kconmon-ng.group.young" -}}
{{- $root := index . 0 -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $own := include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64 -}}
{{- $w := include "kconmon-ng.rules.duration" (max (add $own $t.fastMs) (int64 $t.evaluationIntervalMs)) -}}
{{- printf "(%s == 0.5 unless on (node) min_over_time(kconmon:node_down:bool[%s:%s]) > 0) and on () %s >= %d" (include "kconmon-ng.rec" (list $root "kconmon:node_down:bool")) $w $t.evaluationInterval (include "kconmon-ng.rec" (list $root "kconmon:nodes_unreachable:count")) (int64 $nu.minNodes) -}}
{{- end -}}

{{/* Direct each new endpoint's silence at the paths which have not
     completed their own timer. A second cut must leave the first node's
     already running pairs in place until NodesUnreachable takes them. */}}
{{- define "kconmon-ng.group.youngPairs" -}}
{{- $root := index . 0 -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- if and $nu.enabled (include "kconmon-ng.node.downHalf" $root) (include "kconmon-ng.group.tailOn" $root) -}}
{{- $y := include "kconmon-ng.group.young" (list $root (index . 1)) -}}
{{- $terms := list -}}
{{- range $side := list "source_node" "destination_node" -}}
{{- $terms = append $terms (printf "%s == 1 and on (%s) label_join(%s, %q, \"\", \"node\")" (index $ 2) $side $y $side) -}}
{{- end -}}
{{- /* A node-down sample may trail its down pairs. A directed pair
       that completed its own for before the group hands over only
       when the group fires. Include the preceding evaluation.
       A positive minimum alone survives gaps. Also require a tick
       with this pair down and fewer than minNodes down. Check nodes
       directly because the count may follow them by an evaluation.
       A brief count dip during a rollout cannot confer independence
       on a pair that the group already explained. */ -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $own := include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64 -}}
{{- $span := add $own (mul 2 $t.evaluationIntervalMs) -}}
{{- $w := include "kconmon-ng.rules.duration" $span -}}
{{- $read := include "kconmon-ng.rules.duration" (max $span $t.groupReadMs) -}}
{{- $solo := printf "last_over_time(kconmon:pair_down:bool[%s]) == 1 and on () count(last_over_time(kconmon:node_down:bool[%s]) > 0) < %d unless on () max_over_time(kconmon:nodes_unreachable:count[%s]) >= %d" $t.recWindow $t.groupRead (int64 $nu.minNodes) $read (int64 $nu.minNodes) -}}
{{- printf "(%s) unless (min_over_time(kconmon:pair_down:bool[%s]) == 1 and max_over_time((%s)[%s:%s]))" (join " or " $terms) $w $solo $w $t.evaluationInterval -}}
{{- end -}}
{{- end -}}

{{/* The 0.5 arms of the silence above ($ "<window>" "<own for>" [no (3)]). A node at 0.5 over the window is quiet
     (1) while NodesUnreachable's condition (kconmon:nodes_unreachable:bool) has held for D = min(its for,
     the lower alert's own for) at every evaluation up to the one before (kconmon-ng.levels.fired, as the
     owner record reads it, a raw range that holds the same samples in both engines): a running page stands
     down at NodesUnreachable's firing, one evaluation of both at most, and a count that ends short of D
     resolves nothing; (2) for a node it holds (kconmon:node_owner:state at 2 or more:
     its alert fired while the node was counted); (3) while NodesUnreachable's count is at minNodes and the
     node has not held its condition for the lower alert's for: it entered with the group and its alert
     cannot have paged yet, the way kconmon-ng.group.youngNodes hands a node over from its pending. A node
     older than that keeps paging until (1) or (2). (3) is left out (a fourth argument) where
     PairNetworkDown reads it pair by pair (kconmon-ng.group.youngPairs).
     "" with no node alert off or without NodesUnreachable.
     Without the node alerts' records (both node alerts off) the count itself, held for D
     (kconmon-ng.group.overNodes). */}}
{{- define "kconmon-ng.group.nuHalf" -}}
{{- $root := index . 0 -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- if and $nu.enabled (include "kconmon-ng.node.downHalf" $root) -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $rec := include "kconmon-ng.rec" (list $root "kconmon:node_down:bool") -}}
{{- $half := printf "max_over_time(%s[%s:%s]) == 0.5" $rec (index . 1) $t.evaluationInterval -}}
{{- if include "kconmon-ng.group.tailOn" $root -}}
{{- $own := include "kconmon-ng.rules.ms" (list "for" (index . 2)) | int64 -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $d := max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "for" $nu.for) | int64) $own) -}}
{{- $young := include "kconmon-ng.group.young" (list $root (index . 2)) -}}
{{- $out := printf "%s and on () %s or %s and on (node) %s >= 2" $half (include "kconmon-ng.levels.fired" (list $root "kconmon:nodes_unreachable:bool" (include "kconmon-ng.rules.duration" $d))) $half (include "kconmon-ng.levels.owner" $root) -}}
{{- if not (and (gt (len .) 3) (index . 3)) -}}
{{- $out = printf "%s or %s" $out $young -}}
{{- end -}}
{{- $out -}}
{{- else -}}
{{- printf "%s and on () (%s)" $half (include "kconmon-ng.group.overNodes" (list $root (index . 2))) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* What an agent alert stays quiet under, (list $ "<window>" "<own for>"), as unless terms to append:
     its node in the NodeLost or NodeNetworkDown condition of a node alert that is on or in NodeNetworkDown's band at any evaluation
     of the window (the nodes NodesUnreachable counts are among them, from the start of its pending), and
     ClusterNetworkDown's and ZonePartition's terms where they are on. The band is the node alert past
     its strict condition: a cut that keeps the agent from the controller or from Prometheus is that
     alert's trouble for as long as it holds. */}}
{{- define "kconmon-ng.agent.over" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $nd := include "kconmon-ng.rec" (list $root "kconmon:node_down:bool") -}}
{{- if include "kconmon-ng.pair.bandOn" $root -}}
{{- $nd = printf "max by (node) (%s == 1 or %s > bool 0)" $nd (include "kconmon-ng.rec" (list $root "kconmon:node_down_band:bool")) -}}
{{- end -}}
{{- $out := printf "unless on (node) %s" (include "kconmon-ng.group.silencedNodes" (list $root $nd (index . 1) (index . 2))) -}}
{{- with include "kconmon-ng.group.clusterSupp" (list $root (index . 2)) -}}
{{- $out = printf "%s unless on () (%s)" $out . -}}
{{- end -}}
{{- with include "kconmon-ng.group.nodeSupp" (list $root (index . 2)) }}{{ $out = printf "%s %s" $out . }}{{ end -}}
{{- $out -}}
{{- end -}}

{{/* The strict records and hold bars of the group alerts (list $ "cluster"|"zone"), as JSON: record
     names, the labels to join on, the alert's for and the hold window. */}}
{{- define "kconmon-ng.group.kind" -}}
{{- $root := index . 0 -}}
{{- if eq (index . 1) "nu" -}}
{{- toJson (dict "rec" "kconmon:nodes_unreachable:bool" "hold" "" "on" "" "block" (include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson)) -}}
{{- else if eq (index . 1) "cluster" -}}
{{- toJson (dict "rec" "kconmon:cluster_down:bool" "hold" "kconmon:cluster_down_hold:bool" "on" "" "block" (include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson)) -}}
{{- else -}}
{{- toJson (dict "rec" "kconmon:zone_split:bool" "hold" "kconmon:zone_split_hold:bool" "on" "source_zone, destination_zone" "block" (include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson)) -}}
{{- end -}}
{{- end -}}

{{/* The strict record held at every evaluation of a window (list $ "cluster"|"zone" "<window>"): the
     window's points span just under it, as NodesUnreachable's count in the node alerts. Each point
     takes the maximum over the group record window, not kconmon-ng.rec's newest sample: a record that
     dips for an evaluation still holds, and after a zone heals the cluster condition can outlast the
     zone record by a minute or more (one direction recovers first), which this keeps explained. */}}
{{- define "kconmon-ng.group.held" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.group.kind" (list (index . 0) (index . 1)) | fromJson -}}
min_over_time(max_over_time({{ $k.rec }}[{{ $t.groupRead }}:{{ $t.evaluationInterval }}])[{{ index . 2 }}:{{ $t.evaluationInterval }}]) == 1
{{- end -}}

{{/* The hysteresis latch (list $ "cluster"|"zone"): the strict record held for the alert's for at some
     evaluation within twice the fast window and an evaluation. It only bridges a dip of an event that has
     already lasted for, like NodeNetworkDown's episodeHeldFor; a break shorter than for arms nothing. */}}
{{- define "kconmon-ng.group.armed" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.group.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- $for := include "kconmon-ng.rules.duration" (max $t.recWindowMs (include "kconmon-ng.rules.ms" (list "for" $k.block.for) | int64)) -}}
{{- $held := include "kconmon-ng.group.held" (list (index . 0) (index . 1) $for) -}}
{{- $proof := $held -}}
{{- $dip := "" -}}
{{- $d := include "kconmon-ng.rules.ms" (list "for" $k.block.for) | int64 -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- if and (eq (index . 1) "cluster") (le (int64 $t.resolutionMs) $e) (ge $d (mul 2 $e)) (eq (mod $d $e) 0) -}}
{{- /* The smoothed read can repeat the last 1 of a short strict run. Reject it
       only for a complete window of 0, for/E-1 ones, 0.
       Allow a single dip after a fresh 1
       without arming a later hold solely from that dip. */ -}}
{{- $n := div $d $e -}}
{{- $r := printf "%s[%s]" $k.rec (include "kconmon-ng.rules.duration" (add $d $e)) -}}
{{- $proof = printf "%s unless on () (sum_over_time(%s[%s]) == %d and on () last_over_time(%s[%s]) == 0 and on () sum_over_time(%s) < %d and on () count_over_time(%s) >= %d)" $held $k.rec $for (sub $n 1) $k.rec $t.groupRead $r $n $r (add $n 1) -}}
{{- /* group.supp may already include this exact held expression as the first
       arm of its union. A or (B and (C or (A and D))) = A or (B and C).
       Keep the dip when the lower alert reads a shorter window. */ -}}
{{- if not (and (eq (len .) 3) (eq (index . 2) $held)) -}}
{{- $dip = printf " or (%s and on () max_over_time(%s[%s]) == 1)" $held $k.rec $t.groupRead -}}
{{- end -}}
{{- end -}}
{{- $w := include "kconmon-ng.rules.duration" (add (mul 2 $t.fastMs) $t.evaluationIntervalMs) -}}
{{ if $dip }}({{ end }}max_over_time(({{ $proof }})[{{ $w }}:{{ $t.evaluationInterval }}]){{ if $dip }}{{ $dip }}){{ end }}
{{- end -}}

{{/* A group alert's condition with hysteresis (list $ "cluster"|"zone" ["winner"]):
     the strict record, or its hold bar while the latch is armed. */}}
{{- define "kconmon-ng.group.cond" -}}
{{- $k := include "kconmon-ng.group.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- /* A zone record has explicit zeroes for measured pairs. Carry its last
       decision through a five-minute hole and the first write-back tick.
       The alert value and annotation need matching keys. The winner record
       uses groupRead for arbitration. */ -}}
{{- $winner := and (eq (len .) 3) (eq (index . 2) "winner") -}}
{{- if and (eq (index . 1) "zone") (not $winner) -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $w := include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $t.evaluationIntervalMs) -}}
(last_over_time({{ $k.rec }}[{{ $w }}]) == 1 or (last_over_time({{ $k.hold }}[{{ $w }}]) == 1 and on ({{ $k.on }}) {{ include "kconmon-ng.group.armed" (list (index . 0) (index . 1)) }}))
{{- else -}}
({{ include "kconmon-ng.rec" (list (index . 0) $k.rec) }} == 1 or ({{ include "kconmon-ng.rec" (list (index . 0) $k.hold) }} == 1 and on ({{ $k.on }}) {{ include "kconmon-ng.group.armed" (list (index . 0) (index . 1)) }}))
{{- end -}}
{{- end -}}

{{/* What a lower alert with for <own> stays quiet under, for one upper alert (list $ "cluster"|"zone"
     "<own for>"): the upper's strict record held for D = min(upper for, own for) (in points: the span is
     one evaluation less), or its hold bar while its latch is armed. A lower alert from the same start
     cannot reach its own for first, and one already firing hands over as the upper fires (one evaluation
     of overlap at most); a break shorter than D resolves nothing. The hold bar is read like the held
     points (group.held). */}}
{{- define "kconmon-ng.group.supp" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.group.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- $d := max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "for" $k.block.for) | int64) (include "kconmon-ng.rules.ms" (list "for" (index . 2)) | int64)) -}}
{{- /* Pair alerts need the zone's last hold through a rule hole. A
       fresh zero ends it immediately. Keep cross-group arbitration on
       the original short read. */ -}}
{{- $hold := printf "max_over_time(%s[%s:%s])" $k.hold $t.groupRead $t.evaluationInterval -}}
{{- if and (eq (len .) 4) (eq (index . 3) "pair") -}}
{{- $hold = printf "last_over_time(%s[%s])" $k.hold $t.gapBridge -}}
{{- end -}}
{{- $held := include "kconmon-ng.group.held" (list (index . 0) (index . 1) (include "kconmon-ng.rules.duration" $d)) -}}
({{ $held }} or ({{ $hold }} == 1 and on ({{ $k.on }}) {{ include "kconmon-ng.group.armed" (list (index . 0) (index . 1) $held) }}))
{{- end -}}

{{/* What one group alert with for <own> stays quiet under from the other (list $ "cluster"|"zone"
     "<own for>"): group.supp, or the other's strict record held over D through a range. The alert's own
     condition reads its record through a range (kconmon-ng.rec), which Prometheus sees at once at any
     group phase, while supp's subquery points see it an evaluation late there: a zone record rising an
     evaluation after the cluster record would otherwise let ClusterNetworkDown page first. supp's
     smoothed read stays for the tail after a zone heals. */}}
{{- define "kconmon-ng.group.suppCross" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $k := include "kconmon-ng.group.kind" (list (index . 0) (index . 1)) | fromJson -}}
{{- $d := max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "for" $k.block.for) | int64) (include "kconmon-ng.rules.ms" (list "for" (index . 2)) | int64)) -}}
{{- $w := add $d (max 0 (sub (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs))) -}}
({{ include "kconmon-ng.group.supp" . }} or min_over_time({{ $k.rec }}[{{ include "kconmon-ng.rules.duration" $w }}]) == 1)
{{- end -}}

{{/* ClusterNetworkDown remains cluster-wide for every reader. */}}
{{- define "kconmon-ng.group.clusterSupp" -}}
{{- $root := index . 0 -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" $root) (include "kconmon-ng.prometheusRule.clusterNetworkDown" $root | fromJson).enabled -}}
{{- include "kconmon-ng.group.supp" (list $root "cluster" (index . 1)) -}}
{{- end -}}
{{- end -}}

{{- define "kconmon-ng.group.zoneNodes" -}}
{{- $root := index . 0 -}}
{{- $zp := include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson -}}
{{- if and $zp.enabled (include "kconmon-ng.node.pairVerdicts" $root) -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $d := max $t.groupReadMs (min (include "kconmon-ng.rules.ms" (list "for" $zp.for) | int64) (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64)) -}}
min_over_time(kconmon:node_zone_cut:state[{{ include "kconmon-ng.rules.duration" $d }}]) > 0 or last_over_time(kconmon:node_zone_cut:state[{{ $t.groupRead }}]) > 1
{{- if gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) }}
{{- /* On restart the first cut is written from empty inputs one tick
       before the confirmed partition. Use a previously owned cut only
       while all strict records are absent. A fresh zero wins. */}}
or (last_over_time(kconmon:node_zone_cut:state[{{ $t.gapBridge }}]) == 2
    unless on () max_over_time(kconmon:zone_split:bool[{{ $t.groupRead }}]))
{{- end }}
{{- end -}}
{{- end -}}

{{- define "kconmon-ng.group.nodeSupp" -}}
{{- with include "kconmon-ng.group.zoneNodes" . -}}
{{- $zone := . -}}
unless on (node) ({{ $zone }})
{{- end -}}
{{- end -}}

{{/* The terms a lower alert with for <own> stays quiet under from ClusterNetworkDown and ZonePartition,
     whichever is on (list $ "<own for>"), joined with or; "" when neither is. */}}
{{- define "kconmon-ng.group.overGroups" -}}
{{- $terms := list -}}
{{- if include "kconmon-ng.node.pairVerdicts" (index . 0) -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDown" (index . 0) | fromJson).enabled -}}
{{- $terms = append $terms (include "kconmon-ng.group.supp" (list (index . 0) "cluster" (index . 1))) -}}
{{- end -}}
{{- if (include "kconmon-ng.prometheusRule.zonePartition" (index . 0) | fromJson).enabled -}}
{{- $terms = append $terms (include "kconmon-ng.group.supp" (list (index . 0) "zone" (index . 1))) -}}
{{- end -}}
{{- end -}}
{{- join "\nor\n" $terms -}}
{{- end -}}

{{/* How long NodesUnreachable waits once an upper alert is plausible ($), in ms: L = half the fast
     window (the share of a failure a pair verdict needs) plus a resolution, in whole evaluations, so the
     upper record has held for D before NodesUnreachable's for runs out; plus what for falls short of the
     group record read, as D never drops below two evaluations. */}}
{{- define "kconmon-ng.group.bandWait" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $l := add (div $t.fastMs 2) $t.resolutionMs -}}
{{- /* Alerts-first dedup can put the split a full group read behind
       the raw cross-zone signal. A shorter wait pages NU first. */ -}}
{{- if gt (int64 $t.resolutionMs) $e -}}
{{- $l = add $l $t.groupReadMs -}}
{{- end -}}
{{- $l = mul (div (add $l (sub $e 1)) $e) $e -}}
{{- $for := include "kconmon-ng.rules.ms" (list "prometheusRule.nodesUnreachable.for" $nu.for) | int64 -}}
{{- add $l (max 0 (sub (int64 $t.groupReadMs) $for)) -}}
{{- end -}}

{{/* NodesUnreachable's band ($): true while no upper alert has been plausible within F = L + its for
     (smoothed, so a count at the floor that comes and goes is one plausible stretch); or once that has
     held for L; or while its own count had already held for its for at an evaluation within L + E where
     nothing was plausible (it pages already, and a growing event hands over by the D rule). So a
     NodesUnreachable that an upper alert may take waits for + L, the upper record has held for D by then,
     and one the upper alert never takes still pages. The held window is L + E: plausibility comes from
     records, whose newest evaluation vmalert has not written yet, and its past evaluations would
     otherwise make up one of the L. "" when no upper alert is on. */}}
{{- define "kconmon-ng.group.band" -}}
{{- with include "kconmon-ng.group.plausible" . -}}
{{- $t := include "kconmon-ng.rules.timing" $ | fromJson -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $ | fromJson -}}
{{- $for := include "kconmon-ng.rules.ms" (list "prometheusRule.nodesUnreachable.for" $nu.for) | int64 -}}
{{- /* The count of nodes that break together reaches minNodes an evaluation or so before the floor or
       the zone: with no for at all, NodesUnreachable pages on that first evaluation. */ -}}
{{- if le $for 0 -}}
{{- fail (printf "prometheusRule.nodesUnreachable.for (%v) is zero while ClusterNetworkDown or ZonePartition is on: nodes that break together reach minNodes an evaluation or so before the cluster floor or the zone shows, and NodesUnreachable would page on its first evaluation, before the upper alert is plausible. Set for to %s or more." $nu.for $t.evaluationInterval) -}}
{{- end -}}
{{- $l := include "kconmon-ng.group.bandWait" $ | int64 -}}
{{- /* The extra read covers the unwritten plausibility sample in vmalert.
       Coarser evaluations must still render the default two-minute hold. */ -}}
{{- $floor := min 120000 (add $t.groupReadMs $t.evaluationIntervalMs) -}}
{{- if lt $for $floor -}}
{{- fail (printf "prometheusRule.nodesUnreachable.for (%v) is below %s with an upper alert enabled. Allow time for its plausibility record." $nu.for (include "kconmon-ng.rules.duration" $floor)) -}}
{{- end -}}
{{- $p := printf "max_over_time(kconmon:nu_plausible:bool[%s]) == 1" (include "kconmon-ng.rules.duration" (add $l $for)) -}}
{{- $held := max $for $t.evaluationIntervalMs -}}
{{- $cnd := include "kconmon-ng.prometheusRule.clusterNetworkDown" $ | fromJson -}}
{{- $pause := "" -}}
{{- $lostPending := "" -}}
{{- if and $cnd.enabled (include "kconmon-ng.node.pairVerdicts" $) -}}
{{- /* At the pending boundary the third lost agent can reach the cluster floor a read
       before nu_plausible is visible. Bridge that read from controller facts.
       Count only existing nodes, and require both endpoints of the hold:
       a range of exactly for omits the first evaluation in Prometheus. */ -}}
{{- $nodes := printf "(group by (node) (%s_node_ready) unless on (node) %s)" $.Values.config.metricsPrefix (include "kconmon-ng.group.newNodes" $) -}}
{{- $lost := printf "(%s and on (node) %s_node_agent{state=\"lost\",external=\"false\"} == 1)" $nodes $.Values.config.metricsPrefix -}}
{{- /* With fewer than two surviving sources, nu_plausible may never rise.
       Expire the raw guard independently after L, even in that case. */ -}}
{{- $floorHit := printf "((count(%s) or vector(0)) >= bool scalar(clamp_min(%v * count(%s), %d)))" $lost (float64 $cnd.nodesShare) $nodes (int64 $cnd.minNodes) -}}
{{- $p = printf "(%s or (%s == 1 unless on () min_over_time(%s[%s:%s]) == 1))" $p $floorHit $floorHit (include "kconmon-ng.rules.duration" (add $l $t.evaluationIntervalMs)) $t.evaluationInterval -}}
{{- $held = add $for $t.evaluationIntervalMs -}}
{{- if le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) -}}
{{- /* A brief fourth ingress can raise plausibility on the tick a pair of
       established cuts reaches its pending boundary. Reserve the extra
       read for lost agents, whose third fact can arrive before the record. */ -}}
{{- $lostPending = printf "count(%s) >= %d" $lost (int64 $nu.minNodes) -}}
{{- else -}}
{{- /* A gap across every agent and controller can exhaust the wait
       before pairs reveal a cluster outage. Delay only a plausible new
       page by the upper record read and one evaluation after the gap.
       A successful agent scrape or any controller verdict ends the gap. */ -}}
{{- $up := include "kconmon-ng.node.agentUpSelector" $ -}}
{{- $lag := include "kconmon-ng.rules.duration" (add $t.groupReadMs $t.evaluationIntervalMs) -}}
{{- /* Repeated gaps must not keep restarting a genuine NU pending timer.
       Once plausibility has spanned the latch and its read, let NU page. */ -}}
{{- $prior := include "kconmon-ng.rules.duration" (add (mul 2 $t.fastMs) $t.evaluationIntervalMs $t.groupReadMs) -}}
{{- $pause = printf " unless on () (max(max_over_time(%s[%s] offset %s)) == 1 unless on () (max(max_over_time(%s[%s] offset %s)) == 1 or group(last_over_time(%s_node_ready[%s] offset %s)) or sum_over_time((max_over_time(kconmon:nu_plausible:bool[%s]) or vector(0))[%s:%s]) >= %d))" $up $t.gapBridge $lag $up $t.groupRead $lag $.Values.config.metricsPrefix $t.groupRead $lag (include "kconmon-ng.rules.duration" (add $l $for)) $prior $t.evaluationInterval (div (add (mul 2 $t.fastMs) $t.evaluationIntervalMs $t.groupReadMs) $t.evaluationIntervalMs) -}}
{{- end -}}
{{- end -}}
{{- $own := printf "(count(%s) or vector(0)) >= bool %d" (include "kconmon-ng.group.nodesCounted" $) (int64 $nu.minNodes) -}}
{{- $growing := "" -}}
{{- if and $cnd.enabled (include "kconmon-ng.node.pairVerdicts" $) (le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs)) (gt $for $floor) (eq (mod $for $t.evaluationIntervalMs) 0) -}}
{{- /* An outage that grew from an older counted member before reaching
       the cluster floor can hand its page to the cluster. Keep one more
       pending evaluation only if that member had stayed eligible throughout
       for and every node_down sample is present and equal to one. */ -}}
{{- /* A member can move between node_down and node_down_band. Collapse
       the metric names before the range read so each node has one history. */ -}}
{{- $members := printf "group by (node) (%s)" (include "kconmon-ng.group.nodesCounted" $) -}}
{{- $short := include "kconmon-ng.rules.duration" (sub $for $t.evaluationIntervalMs) -}}
{{- $long := include "kconmon-ng.rules.duration" (add $for $t.evaluationIntervalMs) -}}
{{- $need := div (add $for $t.evaluationIntervalMs) $t.evaluationIntervalMs -}}
{{- $w := include "kconmon-ng.rules.duration" (add $l $t.evaluationIntervalMs $t.groupReadMs) -}}
{{- /* A quorum of lost agents is visible without the pair pipeline.
       Require its full timer via $eligible. Test the quorum at the
       historical tick so later losses cannot cancel an ingress handover. */ -}}
{{- $stop := printf "(%s or %s)" $p $lostPending -}}
{{- $growing = printf " or (last_over_time(kconmon:cluster_down:bool[%s]) == 1 and on () max_over_time(((min_over_time((%s)[%s:%s]) == 1 and on () max(count_over_time((%s)[%s:%s]) and on (node) sum_over_time(kconmon:node_down:bool[%s]) >= %d) >= %d) unless on () %s)[%s:%s]))" $t.groupRead $own $short $t.evaluationInterval $members $long $t.evaluationInterval $long $need $need $stop $w $t.evaluationInterval -}}
{{- end -}}

{{- $eligible := printf "min_over_time((%s)[%s:%s]) == 1" $own (include "kconmon-ng.rules.duration" $held) $t.evaluationInterval -}}
{{- if $lostPending -}}
{{- $eligible = printf "%s or (min_over_time((%s)[%s:%s]) == 1 unless on () %s)" $eligible $own (include "kconmon-ng.rules.duration" $for) $t.evaluationInterval $lostPending -}}
{{- end -}}
(vector(1) unless on () {{ $p }}) or min_over_time((max_over_time(kconmon:nu_plausible:bool[{{ include "kconmon-ng.rules.duration" (add $l $for) }}]))[{{ include "kconmon-ng.rules.duration" (add $l $t.evaluationIntervalMs) }}:{{ $t.evaluationInterval }}]) == 1{{ $pause }} or max_over_time((({{ $eligible }}) unless on () {{ $p }})[{{ include "kconmon-ng.rules.duration" (add $l $t.evaluationIntervalMs $t.groupReadMs) }}:{{ $t.evaluationInterval }}]){{ $growing }}
{{- end -}}
{{- end -}}

{{/* What NodeLost and NodeNetworkDown stay quiet under (list $ "<own for>"): NodesUnreachable's count
     held for D = min(its for, own for), and ClusterNetworkDown's and ZonePartition's suppression terms,
     of the alerts that are on (a disabled alert suppresses nothing). Empty when none is on. The count must
     hold at every evaluation of the window: a node that breaks for less (a stall) would otherwise
     resolve another node's running alert while NodesUnreachable never reaches its for. The count comes
     from kconmon:node_down:bool, whose newest evaluation vmalert has not written yet: where the record
     has a sample per evaluation the window is D + E, so the written samples still span D - E. At a
     coarser resolution it has one per resolution and lags by up to one, and D + E would let a node alert
     fire before the count of two nodes that broke together holds; the window stays D. */}}
{{- define "kconmon-ng.group.overNodes" -}}
{{- $root := index . 0 -}}
{{- $terms := list -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- if $nu.enabled -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $d := max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "prometheusRule.nodesUnreachable.for" $nu.for) | int64) (include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64)) -}}
{{- $w := include "kconmon-ng.rules.duration" (ternary (add $d $t.evaluationIntervalMs) $d (le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs))) -}}
{{- $terms = append $terms (printf "min_over_time(\n  (\n    count(\n%s\n    ) or vector(0)\n  )[%s:%s]\n) >= %d" (include "kconmon-ng.group.nodesQuiet" $root | indent 6) $w $t.evaluationInterval (int64 $nu.minNodes)) -}}
{{- end -}}
{{- with include "kconmon-ng.group.clusterSupp" (list $root (index . 1)) -}}
{{- /* A multi-pair split can cross the raw cluster floor. Match its
       smoothed read through recovery, or the losing cluster condition
       briefly resolves an independent node when the split heals. */ -}}
{{- $c := . -}}
{{- if (include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson).enabled -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $c = printf "%s unless max_over_time(kconmon:cluster_down_wins:bool[%s:%s]) == 3" $c $t.groupRead $t.evaluationInterval -}}
{{- end -}}
{{- $terms = append $terms $c -}}
{{- end -}}
{{- join "\nor\n" $terms -}}
{{- end -}}

{{/* Both the pending guard and the ownership test must see the
     same set of affected nodes. Only cluster and NU are global. */}}
{{- define "kconmon-ng.levels.affected" -}}
{{- $root := index . 0 -}}
{{- $terms := list -}}
{{- with index . 1 -}}
{{- $terms = append $terms (printf "%s and on () (%s)" (include "kconmon-ng.rec" (list $root "kconmon:node_down:bool")) (join " or " .)) -}}
{{- end -}}
{{- if and (include "kconmon-ng.node.pairVerdicts" $root) (include "kconmon-ng.prometheusRule.zonePartition" $root | fromJson).enabled -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $terms = append $terms (printf "last_over_time(kconmon:node_zone_cut:state[%s]) > 0" $t.groupRead) -}}
{{- end -}}
({{ join " or " $terms }})
{{- end -}}

{{/* The nodes a group event takes from a node alert with for <own> before it pages (list $ "<own for>"),
     {node} each: while NodesUnreachable's count is at minNodes or an upper strict record holds now, every
     node in kconmon:node_down:bool except those that had held their condition for <own for> at an
     evaluation within W where neither did (they page already, and overNodes hands them over). overNodes
     needs the group held for its window from the last node's start, and that lands after <own for> when
     the nodes start a scrape apart (each turns NotReady on its own lease timer) or the record reaches the
     reader an evaluation late (vmalert; a Prometheus group past the start of its interval reads its
     records through epoch-aligned subquery points). W covers that window and the lag, so a node paging
     alone keeps paging until the handover. Only for an <own for> within reach: under the longest
     suppression window plus a resolution and an evaluation. "" otherwise or with NodesUnreachable off
     (the node alerts then do not count each other, and the node record may not render). */}}
{{- define "kconmon-ng.group.youngNodes" -}}
{{- $root := index . 0 -}}
{{- $t := include "kconmon-ng.rules.timing" $root | fromJson -}}
{{- $own := include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64 -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $now := list -}}
{{- $win := 0 -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- if $nu.enabled -}}
{{- $d := max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "prometheusRule.nodesUnreachable.for" $nu.for) | int64) $own) -}}
{{- $win = ternary (add $d $e) $d (le (int64 $t.resolutionMs) $e) -}}
{{- $now = append $now (printf "count(%s) >= %d" (include "kconmon-ng.group.nodesQuiet" $root) (int64 $nu.minNodes)) -}}
{{- end -}}
{{- if include "kconmon-ng.node.pairVerdicts" $root -}}
{{- range $kind := list "cluster" "zone" -}}
{{- $k := include "kconmon-ng.group.kind" (list $root $kind) | fromJson -}}
{{- if $k.block.enabled -}}
{{- $win = max $win (max $t.recWindowMs (min (include "kconmon-ng.rules.ms" (list "for" $k.block.for) | int64) $own)) -}}
{{- if eq $kind "cluster" -}}
{{- $now = append $now (printf "%s == 1" (include "kconmon-ng.rec" (list $root $k.rec))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $nu.enabled (lt $own (add $win $t.resolutionMs $e)) -}}
{{- $any := include "kconmon-ng.levels.affected" (list $root $now) -}}
{{- /* Use the same membership test throughout the subquery. A delayed
       nodes_unreachable:count read can make a pending node look as if it
       had already completed its own hold before the group formed. */ -}}
{{- $held := printf "min_over_time(%s[%s:%s]) %s" (include "kconmon-ng.rec" (list $root "kconmon:node_down:bool")) (include "kconmon-ng.rules.duration" (max $own $e)) $t.evaluationInterval (include "kconmon-ng.node.downAny" $root) -}}
{{- $w := include "kconmon-ng.rules.duration" (add $win (mul 2 $e) (max $e $t.resolutionMs)) -}}
({{ include "kconmon-ng.rec" (list $root "kconmon:node_down:bool") }} {{ include "kconmon-ng.node.downAny" $root }} unless max_over_time(({{ $held }} unless {{ $any }})[{{ $w }}:{{ $t.evaluationInterval }}])) and {{ $any }}
{{- end -}}
{{- end -}}

{{/* A node alert with its collapse terms, on one line: (list $ "<condition>" "<its for>" "<record>"
     "<band>"), the last two "" or left out. The condition must be met through the whole for, read inside
     the expression (the window rounded up to whole evaluations, as a rule's for counts them), and the
     collapse terms apply now: a group event that ends short of its for (a stall over) hands the node
     over at once, where the rule's own `for` would start again and page a whole for later. The rule's
     `for` is one evaluation (kconmon-ng.node.ruleFor), so a collapse term missing for one evaluation
     pages nothing. A node a group alert took before it paged stays quiet while kconmon:node_owner:state
     has it at 2 or more (kconmon-ng.levels.owner), the group alert firing meanwhile.
     Without a record the condition is evaluated at every point of the window and the value is 1; it
     is absent where it fails, so its points are counted against the window's own count rather than
     taken as a minimum. With one (the condition recorded 1 or 0 per node in this group), the condition
     stays inline for its value (NodeNetworkDown's direction) and the record carries the hold: inlining
     the condition twice costs more bytes than vmselect allows. Each point of the window reads the
     record's last word over gapBridge and an evaluation: the record at 1 a window ago and no 0 since.
     A hole in rule evaluation writes no samples, and a point that found none would resolve a firing
     alert until the hole had left the window; read back like every latch, the hole is bridged and the
     zeros still carry the breaks. Deduplication to a coarser resolution keeps one sample per
     resolution, which the same read covers. Prometheus sees the record of this evaluation where
     vmalert reads the one before, which the inline condition covers. The window is never under the
     group record read, so a for below it holds that long. The band is what keeps a node that has
     paged (kconmon-ng.node.networkDownBand): it joins outside the hold, under the same collapse
     terms. */}}
{{- define "kconmon-ng.node.collapsed" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $over := include "kconmon-ng.group.overNodes" (list (index . 0) (index . 2)) -}}
{{- $young := include "kconmon-ng.group.youngNodes" (list (index . 0) (index . 2)) -}}
{{- $out := index . 1 -}}
{{- $rec := "" -}}
{{- $band := "" -}}
{{- if gt (len .) 3 -}}{{- $rec = index . 3 -}}{{- end -}}
{{- if gt (len .) 4 -}}{{- $band = index . 4 -}}{{- end -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $f := include "kconmon-ng.rules.ms" (list "for" (index . 2)) | int64 -}}
{{- if ge $f $e -}}
{{- $f = mul (div (add $f $e -1) $e) $e -}}
{{- if $rec -}}
{{- $w := printf "[%s:%s]" (include "kconmon-ng.rules.duration" (max $f $t.groupReadMs)) $t.evaluationInterval -}}
{{- $out = printf "(%s) and on (node) sum_over_time(last_over_time(%s[%s])%s) >= scalar(count_over_time(vector(1)%s))" $out $rec (include "kconmon-ng.rules.duration" (add $t.gapBridgeMs $e)) $w $w -}}
{{- else -}}
{{- $w := printf "[%s:%s]" (include "kconmon-ng.rules.duration" $f) $t.evaluationInterval -}}
{{- $out = printf "(count_over_time((%s)%s) >= bool scalar(count_over_time(vector(1)%s))) == 1" $out $w $w -}}
{{- end -}}
{{- end -}}
{{- if $band -}}
{{- $out = printf "(%s) or (%s)" $out $band -}}
{{- end -}}
{{- if include "kconmon-ng.group.tailOn" (index . 0) -}}
{{- $owner := include "kconmon-ng.levels.owner" (index . 0) -}}
{{- /* Per node, so that a node that has paged on its own (1) is exempt: it keeps its page while a
       group event is only pending, and hands over when the group alert fires and takes it (2 or more).
       Collapsed at the group's D instead, it resolved, and a group that never reached its for left it
       to page a second time. The owner record names the nodes: it has a sample for every node of the
       node record. */ -}}
{{- $d := list -}}
{{- with include "kconmon-ng.group.zoneNodes" (list (index . 0) (index . 2)) -}}
{{- $d = append $d . -}}
{{- end -}}
{{- if $over -}}
{{- $d = append $d (printf "%s and on () (%s)" $owner $over) -}}
{{- end -}}
{{- if $young -}}
{{- $d = append $d (printf "(%s)" $young) -}}
{{- end -}}
{{- if $d -}}
{{- $self := printf "%s == 1" $owner -}}
{{- if and (eq (len .) 3) (include "kconmon-ng.prometheusRule.nodesUnreachable" (index . 0) | fromJson).enabled -}}
{{- $root := index . 0 -}}
{{- $self = printf "(%s or %s)" $self (include "kconmon-ng.node.lostSolo" $root) -}}
{{- end -}}
{{- $out = printf "(%s) unless on (node) ((%s) unless %s) unless on (node) %s >= 2" $out (join " or " $d) $self $owner -}}
{{- else -}}
{{- $out = printf "(%s) unless on (node) %s >= 2" $out $owner -}}
{{- end -}}
{{- else -}}
{{- with include "kconmon-ng.group.nodeSupp" (list (index . 0) (index . 2)) -}}
{{- $out = printf "(%s) %s" $out . -}}
{{- end -}}
{{- if $over -}}
{{- $out = printf "(%s) unless on () (%s)" $out $over -}}
{{- end -}}
{{- if $young -}}
{{- $out = printf "(%s) unless on (node) (%s)" $out $young -}}
{{- end -}}
{{- end -}}
{{- include "kconmon-ng.compact" $out -}}
{{- end -}}

{{/* "true" while a group alert holds the nodes it took through the tail of its event ($): a node alert
     and a group alert that can take its node both render, and so does kconmon:node_down:bool. */}}
{{- define "kconmon-ng.group.tailOn" -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . -}}
{{- $node := or (include "kconmon-ng.prometheusRule.nodeLost" . | fromJson).enabled (and $pv (include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson).enabled) -}}
{{- $group := or (include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson).enabled (and $pv (or (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled (include "kconmon-ng.prometheusRule.zonePartition" . | fromJson).enabled)) -}}
{{- if and $node $group (include "kconmon-ng.node.downOn" .) }}true{{ end -}}
{{- end -}}

{{/* kconmon:node_owner:state as each of its readers takes it ($): the record itself, the node alerts it
     keeps quiet and the group alerts' tails. Its last word over gapBridge and two evaluations, not over
     the group record read: a hole in rule evaluation leaves its samples up to gapBridge apart, and at the
     first evaluation after the hole the record writes nothing yet, the node record it reads being an
     evaluation behind, so the second evaluation must still find the sample from before the hole. Read
     any shorter, a held node paged beside its group alert after the hole, and the group alert resolved
     and paged again after its for. The record's zeros release every reader at once. */}}
{{- define "kconmon-ng.levels.owner" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
last_over_time(kconmon:node_owner:state[{{ include "kconmon-ng.rules.duration" (add $t.gapBridgeMs (mul 2 (int64 $t.evaluationIntervalMs))) }}])
{{- end -}}

{{/* The tail a group alert keeps firing on (list $ <owner value>): a node it took is still in
     kconmon:node_owner:state with that value. "" without the tail. */}}
{{- define "kconmon-ng.group.tail" -}}
{{- if include "kconmon-ng.group.tailOn" (index . 0) -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- /* A confirmed recovery can precede the owner zero by a full dedup
       bucket. Missing samples cannot release a group tail. */ -}}
{{- $tail := printf "%s == %d" (include "kconmon-ng.levels.owner" (index . 0)) (index . 1) -}}
{{- if gt (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs) -}}
{{- $clear := printf "last_over_time(kconmon:node_down:bool[%s]) == 0" $t.groupRead -}}
{{- $band := printf "last_over_time(kconmon:node_down_band:bool[%s])" $t.groupRead -}}
{{- if ge (index . 1) 3 -}}
{{- if include "kconmon-ng.pair.bandOn" (index . 0) -}}
{{- $clear = printf "%s unless on (node) %s == 2" $clear $band -}}
{{- end -}}
{{- $tail = printf "%s unless on (node) (%s)" $tail $clear -}}
{{- else if include "kconmon-ng.pair.bandOn" (index . 0) -}}
{{- /* A band now owned by the node has already left the group count. */ -}}
{{- $tail = printf "%s unless on (node) (%s and on (node) %s == 1)" $tail $clear $band -}}
{{- end -}}
{{- else if and (eq (index . 1) 3) (include "kconmon-ng.pair.bandOn" (index . 0)) (include "kconmon-ng.prometheusRule.nodesUnreachable" (index . 0) | fromJson).enabled -}}
{{- /* A mixed group can include several network cuts. A cut that
       reached the group band may clear one tick before its owner.
       Require fresh zeroes and an overlapping history of a down
       member outside the network band over the same hold window. */ -}}
{{- $prior := printf "max_over_time(kconmon:node_down_band:bool[%s])" $t.gapBridge -}}
{{- $other := printf "(max_over_time(kconmon:node_down:bool[%s]) > 0 and on (node) %s == 0)" $t.gapBridge $prior -}}
{{- $tail = printf "%s unless on (node) (last_over_time(kconmon:node_down:bool[%s]) == 0 and on (node) last_over_time(kconmon:node_down_band:bool[%s]) == 0 and on (node) %s == 2 and on () %s)" $tail $t.groupRead $t.groupRead $prior $other -}}
{{- end -}}
{{- /* A firing count can fall below minNodes on the very next tick.
       At fine resolution the owner written on that tick may not be
       visible to vmalert until one evaluation later. Bridge just that
       handover for a node that is still down and previously paged on
       its own. Read one extra slot for the latest write. Require all
       ticks of the NU timer, with the only zero allowed at the end:
       an earlier zero breaks the run even if a new count just arrived. */ -}}
{{- $out := printf "count(%s) >= 1" $tail -}}
{{- if and (eq (index . 1) 2) (le (int64 $t.resolutionMs) (int64 $t.evaluationIntervalMs)) -}}
{{- $root := index . 0 -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" $root | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $ticks := add 1 (div (add (include "kconmon-ng.rules.ms" (list "for" $nu.for) | int64) $e -1) $e) -}}
{{- $w := include "kconmon-ng.rules.duration" (add (mul $e $ticks) (div $e 2)) -}}
{{- $out = printf "(%s or group(%s == 1 and on (node) last_over_time(kconmon:node_down:bool[%s]) > 0) and on () (sum_over_time(kconmon:nodes_unreachable:bool[%s]) >= %d and (min_over_time(kconmon:nodes_unreachable:bool[%s]) == 1 or last_over_time(kconmon:nodes_unreachable:bool[%s]) == 0)))" $out (include "kconmon-ng.levels.owner" $root) $t.groupRead $w $ticks $w $t.groupRead -}}
{{- end -}}
{{- $out -}}
{{- end -}}
{{- end -}}

{{/* Keep the pre-ownership count independent of the owner latch. */}}
{{- define "kconmon-ng.group.nuMembers" -}}
{{- $counted := include "kconmon-ng.group.nodesCounted" . -}}
{{- with include "kconmon-ng.group.zoneNodes" (list . (include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson).for) -}}
{{- $counted = printf "%s unless (%s)" $counted . -}}
{{- end -}}
{{- $counted -}}
{{- end -}}

{{/* The nodes a group event counts ($), {node} each: those NodesUnreachable counts less the nodes
     ClusterNetworkDown or ZonePartition holds inside the cap, which are that alert's. NodesUnreachable's own
     count reads it. */}}
{{- define "kconmon-ng.group.nodesFree" -}}
{{- $counted := include "kconmon-ng.group.nuMembers" . -}}
{{- with include "kconmon-ng.levels.heldUpper" . -}}
{{- $counted = printf "%s unless %s" $counted . -}}
{{- end -}}
{{- $counted -}}
{{- end -}}

{{/* The count the node alerts stay quiet under ($): the same set, so a node that dies alone beside nodes an
     upper alert holds is its own trouble and pages, as NodesUnreachable does not count it with them. */}}
{{- define "kconmon-ng.group.nodesQuiet" -}}
{{- include "kconmon-ng.group.nodesFree" . -}}
{{- end -}}

{{/* A node a group alert took that a cordon then took out of the count ($), {node} each: its agent lost on a
     NotReady node, not departed and not scraped, as NodeLost's controller branch reads it without the cordon.
     A cordon is maintenance only when it comes before the trouble (spec section 11), and a node a group alert
     took was in trouble first: a drain keeps it held until the agent departs or the node is removed (the
     controller speaks and no longer names it; while the controller is silent its last word holds). */}}
{{- define "kconmon-ng.levels.cordonedHeld" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $ready := printf "%s_node_ready" .Values.config.metricsPrefix -}}
({{ include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"lost\",external=\"false\"}" "last" "") }} == 1 and on (node) {{ include "kconmon-ng.node.ctrl" (list . "node_ready" "last" "") }} == 0 unless on (node) {{ include "kconmon-ng.node.agentUp" . }} == 1 unless on (node) {{ include "kconmon-ng.node.ctrl" (list . "node_agent{state=\"departed\",external=\"false\"}" "max" $t.factWindow) }} == 1 and on (node) (group by (node) (last_over_time({{ $ready }}[{{ $t.factBridge }}])) or group by (node) (last_over_time({{ $ready }}[{{ $t.gapBridge }}])) unless on () group(last_over_time({{ $ready }}[{{ $t.factBridge }}]))))
{{- end -}}

{{/* Refuses an upper alert's for above the for of a lower alert it silences, both on ($): the lower alert goes
     quiet once the upper condition has held for the shorter of the two, so one that already pages would
     resolve there and page again if the upper condition broke before the upper alert's own for. ClusterNetworkDown
     and ZonePartition silence each other the same way, and the one that takes an event keeps it only from its
     firing: their for must be equal. */}}
{{- define "kconmon-ng.group.forOrder" -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . -}}
{{- $names := dict "clusterNetworkDown" "ClusterNetworkDown" "zonePartition" "ZonePartition" "nodesUnreachable" "NodesUnreachable" "nodeLost" "NodeLost" "nodeNetworkDown" "NodeNetworkDown" -}}
{{- $on := dict -}}
{{- range $k, $_ := $names -}}
{{- $b := include (printf "kconmon-ng.prometheusRule.%s" $k) $ | fromJson -}}
{{- if and $b.enabled (or $pv (has $k (list "nodesUnreachable" "nodeLost"))) -}}
{{- $_ := set $on $k (include "kconmon-ng.rules.ms" (list (printf "prometheusRule.%s.for" $k) $b.for) | int64) -}}
{{- end -}}
{{- end -}}
{{- if and (hasKey $on "clusterNetworkDown") (hasKey $on "zonePartition") (ne (int64 (get $on "clusterNetworkDown")) (int64 (get $on "zonePartition"))) -}}
{{- $c := include "kconmon-ng.rules.duration" (get $on "clusterNetworkDown") -}}
{{- $z := include "kconmon-ng.rules.duration" (get $on "zonePartition") -}}
{{- fail (printf "prometheusRule.clusterNetworkDown.for (%s) and prometheusRule.zonePartition.for (%s) differ: each silences the other once its condition has held for the shorter of the two, and the one that takes an event both explain keeps it only from its own firing, so in a split both conditions hold the shorter one would page and resolve when the other fires. Set both to the same value." $c $z) -}}
{{- end -}}
{{- range $pair := list (list "clusterNetworkDown" "nodesUnreachable") (list "zonePartition" "nodesUnreachable") (list "clusterNetworkDown" "nodeLost") (list "zonePartition" "nodeLost") (list "nodesUnreachable" "nodeLost") (list "clusterNetworkDown" "nodeNetworkDown") (list "zonePartition" "nodeNetworkDown") (list "nodesUnreachable" "nodeNetworkDown") -}}
{{- $up := index $pair 0 -}}
{{- $lo := index $pair 1 -}}
{{- if and (hasKey $on $up) (hasKey $on $lo) (gt (int64 (get $on $up)) (int64 (get $on $lo))) -}}
{{- $upFor := include "kconmon-ng.rules.duration" (get $on $up) -}}
{{- $loFor := include "kconmon-ng.rules.duration" (get $on $lo) -}}
{{- fail (printf "prometheusRule.%s.for (%s) is above prometheusRule.%s.for (%s): %s silences %s once its condition has held for the shorter of the two, so a %s that already pages would resolve there and page again if that condition broke before %s fired. Set prometheusRule.%s.for to %s or less, or prometheusRule.%s.for to %s or more." $up $upFor $lo $loFor (get $names $up) (get $names $lo) (get $names $lo) (get $names $up) $up $loFor $lo $upFor) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* How long a group alert holds a node after its condition last held: the spec's ceiling (section 11). */}}
{{- define "kconmon-ng.levels.cap" -}}
30m
{{- end -}}

{{/* A group alert's condition held at some evaluation of the cap (list $ "<its condition record>"), one
     series {} while it has: a raw range of a 0/1 record, so a hole in rule evaluation inside it changes
     nothing. */}}
{{- define "kconmon-ng.levels.within" -}}
max_over_time({{ index . 1 }}[{{ include "kconmon-ng.levels.cap" (index . 0) }}]) == 1
{{- end -}}

{{/* The nodes ClusterNetworkDown or ZonePartition holds inside the cap ($), {node} each, "" when neither
     renders: NodesUnreachable does not count them, and its take leaves them where they are. */}}
{{- define "kconmon-ng.levels.heldUpper" -}}
{{- $terms := list -}}
{{- if and (include "kconmon-ng.group.tailOn" .) (include "kconmon-ng.node.pairVerdicts" .) -}}
{{- range $g := list (list 3 "kconmon:cluster_network_down:bool" (include "kconmon-ng.prometheusRule.clusterNetworkDown" $ | fromJson).enabled) (list 4 "kconmon:zone_partition:bool" (include "kconmon-ng.prometheusRule.zonePartition" $ | fromJson).enabled) -}}
{{- if index $g 2 -}}
{{- $terms = append $terms (printf "%s == %d and on () %s" (include "kconmon-ng.levels.owner" $) (index $g 0) (include "kconmon-ng.levels.within" (list $ (index $g 1)))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $terms -}}
({{ join " or " $terms }})
{{- end -}}
{{- end -}}

{{/* A group event holds now, one series per affected node ($): NodesUnreachable's count at minNodes
     (before its band and for: the node alerts collapse from there), or ClusterNetworkDown's or
     ZonePartition's affected zones. From records only, so it can be read at
     every point of a window. One of the two inputs of kconmon:node_owner:state that say what the group
     alerts do (the other is kconmon-ng.levels.fired): kept apart so their source can change in one
     place. */}}
{{- define "kconmon-ng.levels.active" -}}
{{- $terms := list -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson -}}
{{- if $nu.enabled -}}
{{- $terms = append $terms (printf "%s >= %d" (include "kconmon-ng.rec" (list . "kconmon:nodes_unreachable:count")) (int64 $nu.minNodes)) -}}
{{- end -}}
{{- if include "kconmon-ng.node.pairVerdicts" . -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled -}}
{{- $terms = append $terms (printf "%s == 1" (include "kconmon-ng.rec" (list . "kconmon:cluster_network_down:bool"))) -}}
{{- end -}}
{{- end -}}
{{- include "kconmon-ng.levels.affected" (list . $terms) -}}
{{- end -}}

{{/* A group event holds at this evaluation, one or more series while it does ($), "" with no group alert:
     NodesUnreachable's count at minNodes, computed here, or an upper strict record at 1. The terms
     kconmon-ng.group.youngNodes puts a node alert under. */}}
{{- define "kconmon-ng.levels.now" -}}
{{- $terms := list -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson -}}
{{- if $nu.enabled -}}
{{- $terms = append $terms (printf "count(%s) >= %d" (include "kconmon-ng.group.nodesQuiet" .) (int64 $nu.minNodes)) -}}
{{- end -}}
{{- if include "kconmon-ng.node.pairVerdicts" . -}}
{{- if (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled -}}
{{- $terms = append $terms (printf "%s == 1" (include "kconmon-ng.rec" (list . "kconmon:cluster_down:bool"))) -}}
{{- end -}}
{{- end -}}
{{- include "kconmon-ng.levels.affected" (list . $terms) -}}
{{- end -}}

{{/* A group alert fired at the evaluation before, one series {} while it has (list $ "<its condition
     record>" "<its for>"): every sample of the record at 1 over its for and an evaluation, as the rule's
     for counts them; a stall shorter than that arms nothing. A raw range, with the owner record evaluated
     ahead of the condition records, holds the same samples in both engines; a subquery reads one short in
     vmalert (its newest point repeats the sample before). The extra half evaluation keeps the oldest
     sample off the range's edge. */}}
{{- define "kconmon-ng.levels.fired" -}}
{{- $t := include "kconmon-ng.rules.timing" (index . 0) | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $f := include "kconmon-ng.rules.ms" (list "for" (index . 2)) | int64 -}}
{{- $f = add (mul (div (add $f $e -1) $e) $e) $e (div $e 2) -}}
{{- /* A deduplicated record may have no sample in the hold alone. */ -}}
{{- $f = max $f $t.groupReadMs -}}
min_over_time({{ index . 1 }}[{{ include "kconmon-ng.rules.duration" $f }}]) == 1
{{- end -}}

{{/* kconmon:node_owner:state ($): the alert a node's trouble belongs to, per node of
     kconmon:node_down:bool. 1, its own: its NodeLost or NodeNetworkDown condition has held for that
     alert's for with no group event at any point of it; kept while the node stays in the condition, so
     a node that paged before a group took it goes back to its own alert as soon as the group lets go.
     2, 3, 4: NodesUnreachable, ClusterNetworkDown, ZonePartition, the last group alert to have fired
     (kconmon-ng.levels.fired) while the node was counted; kept while it stays counted, until it is its
     own. A stall shorter than the group's for arms nothing, and a node that breaks after the event is
     no group's. The group alert fires on while a node is its (kconmon-ng.group.tail) and the node
     alerts stay quiet: the nodes of a staggered recovery stay one page, and one left down pages its own
     alert once its for has passed without the group. 5: taken, then out of the count while still in
     its condition (a node coming back); quiet, and no group's tail. 0 for every other node of the node
     record: the zeros release the latch. It reads its own last value across a hole in rule
     evaluation (kconmon-ng.levels.owner). */}}
{{- define "kconmon-ng.node.ownerRecord" -}}
{{- $t := include "kconmon-ng.rules.timing" . | fromJson -}}
{{- $e := int64 $t.evaluationIntervalMs -}}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . -}}
{{- $nu := include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson -}}
{{- $cnd := include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson -}}
{{- $zp := include "kconmon-ng.prometheusRule.zonePartition" . | fromJson -}}
{{- $lost := include "kconmon-ng.prometheusRule.nodeLost" . | fromJson -}}
{{- $nnd := include "kconmon-ng.prometheusRule.nodeNetworkDown" . | fromJson -}}
{{- $nd := printf "%s %s" (include "kconmon-ng.rec" (list . "kconmon:node_down:bool")) (include "kconmon-ng.node.downAny" .) -}}
{{- $act := include "kconmon-ng.levels.active" . -}}
{{- $self := include "kconmon-ng.levels.owner" . -}}
{{- /* (condition, its alert's for, the shortest window): NodeNetworkDown holds on its record over the
       group record read at least, NodeLost on the rest of kconmon:node_down:bool. */ -}}
{{- $kinds := list -}}
{{- $nnHeld := "" -}}
{{- if include "kconmon-ng.node.networkDownRecordOn" . -}}
{{- $nn := printf "last_over_time(kconmon:node_network_down:bool[%s]) == 1" $t.groupRead -}}
{{- $fn := include "kconmon-ng.rules.ms" (list "for" $nnd.for) | int64 -}}
{{- $fn = max $e (mul (div (add $fn $e -1) $e) $e) $t.groupReadMs -}}
{{- $wn := printf "[%s:%s]" (include "kconmon-ng.rules.duration" $fn) $t.evaluationInterval -}}
{{- $nnHeld = printf "(count_over_time((%s)%s) >= bool scalar(count_over_time(vector(1)%s))) == 1" $nn $wn $wn -}}
{{- $kinds = append $kinds (list (printf "%s unless on (node) %s" $nd $nn) (include "kconmon-ng.node.lostFor" .) 0) -}}
{{- $kinds = append $kinds (list $nn $nnd.for $t.groupReadMs) -}}
{{- else -}}
{{- $kinds = append $kinds (list $nd (ternary (include "kconmon-ng.node.lostFor" .) $nnd.for $lost.enabled) 0) -}}
{{- end -}}
{{- $own := list -}}
{{- range $kinds -}}
{{- $f := include "kconmon-ng.rules.ms" (list "for" (index . 1)) | int64 -}}
{{- $f = max $e (mul (div (add $f $e -1) $e) $e) (index . 2) -}}
{{- $w := printf "[%s:%s]" (include "kconmon-ng.rules.duration" $f) $t.evaluationInterval -}}
{{- $own = append $own (printf "(count_over_time((%s unless on (node) %s)%s) >= bool scalar(count_over_time(vector(1)%s))) == 1 unless on (node) max_over_time(kconmon:node_owner:state[%s]) == 5" (index . 0) $act $w $w (include "kconmon-ng.rules.duration" $f)) -}}
{{- end -}}
{{- $in := $nd -}}
{{- if or $nu.enabled (and $pv $cnd.enabled) -}}
{{- $in = include "kconmon-ng.group.nodesCounted" . -}}
{{- end -}}
{{- $groups := list -}}
{{- if and $pv $cnd.enabled -}}
{{- $groups = append $groups (list 3 "kconmon:cluster_network_down:bool" $cnd.for) -}}
{{- end -}}
{{- if and $pv $zp.enabled -}}
{{- $groups = append $groups (list 4 "kconmon:zone_partition:bool" $zp.for) -}}
{{- end -}}
{{- if $nu.enabled -}}
{{- $groups = append $groups (list 2 "kconmon:nodes_unreachable:bool" $nu.for) -}}
{{- end -}}
{{- $took := list -}}
{{- $hold := list -}}
{{- $upFired := list -}}
{{- $upper := include "kconmon-ng.levels.heldUpper" . -}}
{{- /* A node NotReady within factWindow and Ready again has rebooted. Coming back into a dead pod network
       while an upper alert fires, it is a fault of its own: taken, the upper alert's hold would keep it
       quiet to the cap, long after the event. So the upper takes (here and the 5 below) leave it out. */ -}}
{{- $rebooted := printf "(%s == 0 and on (node) %s == 1)" (include "kconmon-ng.node.ctrl" (list . "node_ready" "min" $t.factWindow)) (include "kconmon-ng.node.ctrl" (list . "node_ready" "last" "")) -}}
{{- range $groups -}}
{{- $take := printf "%d * group by (node) (%s) and on () %s" (index . 0) $nd (include "kconmon-ng.levels.fired" (list $ (index . 1) (index . 2))) -}}
{{- if eq (index . 0) 4 -}}
{{- $zoneHeld := printf "last_over_time(kconmon:node_zone_cut:state[%s]) == 2" $t.groupRead -}}
{{- $take = printf "%s and on (node) %s" $take $zoneHeld -}}
{{- end -}}
{{- if ne (index . 0) 2 -}}
{{- $upFired = append $upFired (include "kconmon-ng.levels.fired" (list $ (index . 1) (index . 2))) -}}
{{- $take = printf "%s unless on (node) %s" $take $rebooted -}}
{{- end -}}
{{- if and (eq (index . 0) 2) $upper -}}
{{- $take = printf "%s unless on (node) %s" $take $upper -}}
{{- end -}}
{{- $took = append $took $take -}}
{{- $hold = append $hold (printf "%d * group by (node) (%s == %d) and on () %s" (index . 0) $self (index . 0) (include "kconmon-ng.levels.within" (list $ (index . 1)))) -}}
{{- end -}}
{{- $mine := join " or " $own -}}
{{- /* Nor a group event at this evaluation, as the node alert itself reads it (kconmon-ng.group.youngNodes):
       the records of kconmon-ng.levels.active come a sample late, and a node whose for ran out at the
       evaluation a second node arrived would be its own, where its alert stays quiet under the group.
       Being its own lifts that quiet, so the two must agree. */ -}}
{{- with include "kconmon-ng.levels.now" . -}}
{{- $mine = printf "(%s) unless on (node) %s" $mine . -}}
{{- end -}}
{{- $quiet := "" -}}
{{- $past := printf "%s >= 2" $self -}}
{{- if eq $in $nd -}}
{{- else -}}
{{- /* A taken node that leaves the count while still in its condition is a node coming back: its agent
       is scraped again (kconmon-ng.group.resumed) and its inbound verdicts age out. 5 keeps it quiet
       without holding a group tail open, and it does not turn its own meanwhile; counted again, it is
       a fresh trouble and 5 lets go. A node of its own that comes back is 5 as well, and a node is not
       its own (again) while a 5 lies inside its for: the node record carries a node across a return
       of half a minute, its alert does not, and its for starts again. Without that the node is still
       its own when it breaks again with a group, and pages ahead of the group alert. */ -}}
{{- $past = printf "%s >= 2 <= 4" $self -}}
{{- $mine = printf "(%s) and on (node) %s unless on (node) %s == 5" $mine $in $self -}}
{{- /* A node already out of the count when ClusterNetworkDown or ZonePartition fires is coming back from
       that event too (a minority zone is scraped again as the split heals, before the zone alert fires):
       the take, which needs the node counted, misses it, and its verdicts outlast the zone records. */ -}}
{{- $back := printf "%s >= 1" $self -}}
{{- if $upFired -}}
{{- $back = printf "%s or %s and on () (%s) unless on (node) %s" $back $nd (join " or " $upFired) $rebooted -}}
{{- end -}}
{{- $quiet = printf " or 5 * group by (node) ((%s) and on (node) %s unless on (node) %s)" $back $nd $in -}}
{{- end -}}
{{- /* A node stays its own while it is counted, not while it is anywhere in the node record: one that is
       coming back (scraped again, its verdicts ageing) has resolved its alert, and kept as its own it
       would page as such when it breaks again with a group half a minute later, the group's quiet
       lifted from it. */ -}}
{{- /* A node that paged on its own stands down when NodesUnreachable fires with it in the count, and not
       before: this take alone comes ahead of the node's own latch. Under ClusterNetworkDown and
       ZonePartition such a node is left alone, its own latch first as before. */ -}}
{{- /* A node of its own whose NodeNetworkDown condition has held its for stays its own out of the count
       too: an agent restarted behind an egress cut is scraped again and held lost (kconmon-ng.group.resumed),
       which takes the node out of NodesUnreachable's count, not its pod network back; as 5 it went quiet and
       paged again a for later. A node that only turns network-down as it comes back has not held it. */ -}}
{{- $keep := $in -}}
{{- if include "kconmon-ng.pair.bandOn" . -}}
{{- /* Its own page remains active through a partial recovery, even when
       an unrelated group incident starts during that band. */ -}}
{{- $keep = printf "(%s or last_over_time(kconmon:node_down_band:bool[%s]) == 1)" $keep $t.groupRead -}}
{{- end -}}
{{- if and $nnHeld (ne $in $nd) -}}
{{- $keep = printf "(%s or %s)" $keep $nnHeld -}}
{{- end -}}
{{- $terms := list -}}
{{- if $nu.enabled -}}
{{- $terms = append $terms (printf "2 * group by (node) (%s == 1) and on () %s and on (node) %s" $self (include "kconmon-ng.levels.fired" (list . "kconmon:nodes_unreachable:bool" $nu.for)) $in) -}}
{{- end -}}
{{- $terms = append $terms (printf "group by (node) (%s == 1 and on (node) %s)" $self $keep) -}}
{{- $terms = append $terms (printf "(%s) and on (node) %s" (join " or " $took) $in) -}}
{{- /* The hold: a node a group alert took keeps its value while it is counted and that alert's condition
       held within the cap, ahead of its own latch: a node left down after the group shrinks stays the
       group alert's to its own end, not its own a for later. Past the cap one node left turns its own
       (no group event holds), two or more stay until NodesUnreachable counts them again and takes them. */ -}}
{{- $holdIn := $in -}}
{{- if ne $in $nd -}}
{{- $holdIn = printf "(%s or %s and on (node) %s)" $in (include "kconmon-ng.levels.cordonedHeld" .) (include "kconmon-ng.rec" (list . "kconmon:node_down:bool")) -}}
{{- end -}}
{{- $terms = append $terms (printf "(%s) and on (node) %s" (join " or " $hold) $holdIn) -}}
{{- $terms = append $terms (printf "group by (node) (%s)" $mine) -}}
{{- $terms = append $terms (printf "(%s) and on (node) %s%s" $past $in $quiet) -}}
{{- include "kconmon-ng.compact" (printf "%s or 0 * group by (node) (%s)" (join " or " $terms) (include "kconmon-ng.rec" (list . "kconmon:node_down:bool"))) -}}
{{- end -}}

{{/* This family's run of builtinRules (in core): the group alerts' conditions without their tail, 1 or
     0 (NodesUnreachable's count as is), which say when each has fired and whether a group event holds,
     and kconmon:node_owner:state, which reads them. After every record they read and before the
     alerts; the owner ahead of the three condition records, which it reads as of the evaluation before
     in both engines (kconmon-ng.levels.fired). */}}
{{- define "kconmon-ng.alerts.levels.records" -}}
{{- if (include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson).enabled }}
{{- with include "kconmon-ng.group.plausible" $ }}
- record: kconmon:nu_plausible:bool
  expr: |-
    {{- include "kconmon-ng.compact" (printf "group%s or vector(0)" .) | nindent 4 }}
{{- end }}
{{- end }}
{{- if include "kconmon-ng.group.tailOn" . }}
{{- $pv := include "kconmon-ng.node.pairVerdicts" . }}
{{- with include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson }}
{{- if .enabled }}
- record: kconmon:nodes_unreachable:count
  expr: |-
    {{- include "kconmon-ng.compact" (printf "count(%s) or vector(0)" (include "kconmon-ng.group.nuMembers" $)) | nindent 4 }}
{{- end }}
{{- end }}
- record: kconmon:node_owner:state
  expr: |-
    {{- include "kconmon-ng.node.ownerRecord" . | nindent 4 }}
{{- with include "kconmon-ng.prometheusRule.nodesUnreachable" . | fromJson }}
{{- if .enabled }}
- record: kconmon:nodes_unreachable:bool
  expr: |-
    {{- printf "group(%s) or vector(0)" (include "kconmon-ng.group.nuExpr" (list $ "")) | nindent 4 }}
{{- end }}
{{- end }}
{{- if and (include "kconmon-ng.prometheusRule.clusterNetworkDown" . | fromJson).enabled $pv }}
- record: kconmon:cluster_network_down:bool
  expr: |-
    {{- printf "group(%s) or vector(0)" (include "kconmon-ng.group.cndExpr" (list $ "")) | nindent 4 }}
{{- end }}
{{- if and (include "kconmon-ng.prometheusRule.zonePartition" . | fromJson).enabled $pv }}
- record: kconmon:zone_partition:bool
  expr: |-
    {{- printf "group(%s) or vector(0)" (include "kconmon-ng.group.zpExpr" (list $ "")) | nindent 4 }}
{{- end }}
{{- end }}
{{- end -}}
