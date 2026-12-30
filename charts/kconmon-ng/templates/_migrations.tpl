{{/*
Values that MOVED, refused loudly.

`helm upgrade` merges values by path: a key that no longer exists is not an error, it is a key
nobody reads. So an operator who kept `console.database.existingSecret` in their values file would
have upgraded successfully onto an in-memory console — the database silently detached, the history
gone, and nothing anywhere saying why. A rename is only safe when the old name fails.

The database and the Redis-compatible bus are not parts of the Console: they are the stack it runs
on, installed and pointed at independently. `console.database.*` and `console.valkey.*` said
otherwise, and made "bring your own PostgreSQL" read like a Console setting.

Called from every entrypoint template (the include is free when the values are absent).
*/}}
{{- define "kconmon-ng.migrations" -}}
{{- $console := .Values.console | default dict -}}
{{- if hasKey $console "database" -}}
{{- fail "console.database.* moved to the top-level database.*, and the chart no longer installs PostgreSQL: bring your own (CNPG, Percona, RDS, plain postgres) and point database.existingSecret at a Secret holding its postgres:// DSN. database.mode and database.cnpg.* are gone — a DSN is the whole configuration." -}}
{{- end -}}
{{- if hasKey $console "valkey" -}}
{{- fail "console.valkey.* moved to the top-level redis.*, and the chart no longer installs a bus: bring your own Redis-compatible server (Valkey, Redis, sentinel, ElastiCache) and point redis.existingSecret at a Secret holding its redis:// DSN. redis.mode, redis.address and the separate password Secret are gone — one DSN carries the host, the credentials, the database number and TLS (rediss://)." -}}
{{- end -}}
{{- if or (hasKey .Values "valkey") (hasKey .Values "cnpg-operator") -}}
{{- fail "the chart has NO subcharts any more: it consumes PostgreSQL, a Redis-compatible bus and Prometheus, and installs none of them. Install CloudNativePG / Valkey / anything equivalent however you already install infrastructure, then point database.existingSecret and redis.existingSecret at their DSN Secrets. The chart README documents the stack it is tested against." -}}
{{- end -}}
{{- if hasKey (.Values.database | default dict) "mode" -}}
{{- fail "database.mode is gone: a DSN is the whole configuration. Point database.existingSecret at a Secret holding a postgres:// DSN (or use database.secret.create), and leave it empty for the in-memory console." -}}
{{- end -}}
{{- if hasKey (.Values.database | default dict) "cnpg" -}}
{{- fail "database.cnpg.* is gone: the chart installs no PostgreSQL. This is the half-migration the mode guard above misses — moving console.database to the top level and leaving the cnpg block behind rendered a release with no database at all, silently, because nothing read the block and nothing complained. Install your Cluster however you install infrastructure and point database.existingSecret at its DSN Secret (CNPG publishes one as <cluster>-app, key uri); the chart README documents the Cluster it is tested against." -}}
{{- end -}}
{{- if or (hasKey (.Values.redis | default dict) "mode") (hasKey (.Values.redis | default dict) "address") -}}
{{- fail "redis.mode and redis.address are gone: a DSN is the whole configuration. Point redis.existingSecret at a Secret holding a redis:// DSN (or use redis.secret.create), and leave it empty for the single-replica in-process bus." -}}
{{- end -}}
{{- /* Keys that were deprecated and are now REMOVED. Each was a rename that the chart resolved for
       one release; carrying them further meant two names for one setting in every template that
       read them, and a values file that documented both. */ -}}
{{- $consoleNP := dig "networkPolicy" dict $console -}}
{{- if hasKey $consoleNP "valkeyEgress" -}}
{{- fail "console.networkPolicy.valkeyEgress was renamed to console.networkPolicy.redisEgress, following redis.* — a values file that kept the old name would have rendered the DEFAULT rule (TCP 6379 only) instead, so a TLS endpoint, a sentinel quorum or a managed service on any other port would have been blocked with the values file still reading as if it had been configured." -}}
{{- end -}}
{{- if hasKey $consoleNP "valkeyIngressFrom" -}}
{{- fail "console.networkPolicy.valkeyIngressFrom is removed: it admitted extra peers to the Valkey the chart used to install as a subchart, and the chart installs no bus any more. Write that rule wherever your Redis-compatible server is installed." -}}
{{- end -}}
{{- $ctrl := dig "controller" dict $console -}}
{{- if hasKey $ctrl "grpcAddr" -}}
{{- fail "console.controller.grpcAddr was renamed to console.controller.grpcAddress and is now removed." -}}
{{- end -}}
{{- if hasKey (dig "webhooks" dict $console) "encryptionKeySecret" -}}
{{- fail "console.webhooks.encryptionKeySecret.{name,key} were renamed to console.webhooks.existingSecret / existingSecretKey and are now removed." -}}
{{- end -}}
{{- if hasKey (dig "cnpg" "backup" dict (.Values.database | default dict)) "credentialsSecret" -}}
{{- fail "database.cnpg.backup.credentialsSecret was renamed to database.cnpg.backup.existingSecret and is now removed." -}}
{{- end -}}
{{- if or (hasKey (.Values.networkPolicy | default dict) "cnpgOperatorNamespace") (hasKey (.Values.networkPolicy | default dict) "cnpgOperatorPodLabels") -}}
{{- fail "networkPolicy.cnpgOperatorNamespace / cnpgOperatorPodLabels are removed: the chart no longer installs PostgreSQL, so it has no operator to open a path to. Write the policy where your database is installed." -}}
{{- end -}}
{{- if hasKey .Values "pdb" -}}
{{- fail "pdb.* moved to controller.pdb.* — it only ever rendered the CONTROLLER's PodDisruptionBudget, and the console's has always been console.pdb.*." -}}
{{- end -}}
{{- /* config.checkers.udp.timeout changed meaning, not just its name: it was the wait per packet, and
       3.0.0 waits once for the whole burst under probeTimeout. A tuned value carried over would be
       dropped in silence and the agents would run on the 1s default. The 2.5.2 default says nothing
       the operator chose, so it passes and stays out of config.yaml. */ -}}
{{- $udp := dig "checkers" "udp" dict (.Values.config | default dict) -}}
{{- if and (hasKey $udp "timeout") (not (empty $udp.timeout)) (ne (include "kconmon-ng.durationNanos" $udp.timeout | float64) 250000000.0) -}}
{{- fail (printf "config.checkers.udp.timeout (%v) is removed in 3.0.0: it was the wait per packet, and a probe now sends its packets config.checkers.udp.packetGap apart (default 20ms) against one deadline for the whole burst, config.checkers.udp.probeTimeout (default 1s). Set config.checkers.udp.probeTimeout and delete config.checkers.udp.timeout; only the old default, 250ms, is accepted and ignored." $udp.timeout) -}}
{{- end -}}
{{- /* config.checkers.mtr.cooldown changed meaning: it was the gap per pair of the 2.x reactive trace,
       and 3.0.0 spaces episode traces per target under targetCooldown (15m). A tuned value carried
       over would be dropped in silence; the 2.5.2 default, 60s, says nothing the operator chose. */ -}}
{{- $mtr := dig "checkers" "mtr" dict (.Values.config | default dict) | default dict -}}
{{- if and (hasKey $mtr "cooldown") (not (kindIs "invalid" $mtr.cooldown)) (or (not (regexMatch "^(([0-9]+(\\.[0-9]*)?|\\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+$" (toString $mtr.cooldown))) (ne (include "kconmon-ng.durationNanos" $mtr.cooldown | float64) 60000000000.0)) -}}
{{- fail (printf "config.checkers.mtr.cooldown (%v) is removed in 3.0.0: it was the gap between two traces of one pair, and 3.0.0 traces a lossy target (a peer's node address, an anchor) at most once per config.checkers.mtr.targetCooldown (default 15m), under config.checkers.mtr.maxConcurrent and maxPerHour per node. Set config.checkers.mtr.targetCooldown and delete config.checkers.mtr.cooldown; only the old default, 60s, is accepted and ignored." $mtr.cooldown) -}}
{{- end -}}
{{- /* topology.sparse.ringDegree and zoneChords shaped the 2.x plan (a ring by node name plus zone
       chords); 3.0.0 sizes its plan by probersPerNode and reads neither, in any mode. A tuned value
       carried over would be dropped in silence; the 2.5.2 default says nothing the operator chose. */ -}}
{{- $sparse := dig "sparse" dict (.Values.topology | default dict) -}}
{{- range $key := list "ringDegree" "zoneChords" -}}
{{- $v := get $sparse $key -}}
{{- if and (hasKey $sparse $key) (not (kindIs "invalid" $v)) (ne (int $v) 2) -}}
{{- fail (printf "topology.sparse.%s (%v) is removed in 3.0.0: the sparse plan is no longer a ring by node name plus zone chords; every node probes topology.sparse.probersPerNode nodes (default 4) picked by hashing the node names, and is probed by as many. Set topology.sparse.probersPerNode and delete topology.sparse.%s; only the old default, 2, is accepted and ignored." $key $v $key) -}}
{{- end -}}
{{- end -}}
{{- /* The 2.x rules 3.0.0 replaced. A tuned block carried over would be dropped in silence, and the
       alerts that replace each rule have their own blocks; the 2.5.2 defaults say nothing the operator
       chose, so a block equal to them passes, whatever its spelling, and is ignored. */ -}}
{{- $removedRules := list
      (dict "key" "nodeUnreachable" "alert" "NodeUnreachable"
            "defaults" (dict "enabled" true "threshold" 0.5 "minPeers" 2 "for" "5m" "severity" "critical")
            "successors" "NodeLost (the node is dead or cut off whole, warning) and NodeNetworkDown (the node is up and its network is not, critical)"
            "keys" "prometheusRule.nodeLost.* and prometheusRule.nodeNetworkDown.*")
      (dict "key" "nodeIsolated" "alert" "NodeIsolated"
            "defaults" (dict "enabled" true "threshold" 0.5 "minPeers" 2 "for" "5m" "severity" "critical")
            "successors" "NodeNetworkDown (the node is up and its network is not, in either direction, critical)"
            "keys" "prometheusRule.nodeNetworkDown.*")
      (dict "key" "pairWentSilent" "alert" "PairWentSilent"
            "defaults" (dict "enabled" true "for" "10m" "severity" "warning")
            "successors" "PairNetworkDown (a pair whose probes fail on the network) and KconmonAgentsMissing (an agent that stopped while its node lives)"
            "keys" "prometheusRule.pairNetworkDown.* and prometheusRule.kconmonAgentsMissing.*")
      (dict "key" "zoneChecksFailing" "alert" "ZoneChecksFailing"
            "defaults" (dict "enabled" true "threshold" 0.05 "for" "5m" "severity" "warning")
            "successors" "ZonePartition (most pairs between two zones down, critical)"
            "keys" "prometheusRule.zonePartition.*")
      (dict "key" "zoneLossHigh" "alert" "ZoneLossHigh"
            "defaults" (dict "enabled" true "threshold" 0.1 "for" "5m" "severity" "warning")
            "successors" "ZonePartition (most pairs between two zones down, critical) and NodeNetworkDegraded (a node's loss well above its zone pair's baseline)"
            "keys" "prometheusRule.zonePartition.* and prometheusRule.nodeNetworkDegraded.*") -}}
{{- $rulesValues := .Values.prometheusRule | default dict -}}
{{- range $rule := $removedRules -}}
{{- $block := get $rulesValues $rule.key -}}
{{- if kindIs "map" $block -}}
{{- $changed := list -}}
{{- range $k, $v := $block -}}
{{- $d := get $rule.defaults $k -}}
{{- if kindIs "invalid" $v -}}
{{- else if not (hasKey $rule.defaults $k) -}}
{{- $changed = append $changed (printf "%s %v" $k $v) -}}
{{- else if eq $k "for" -}}
{{- if not (and (regexMatch "^([0-9]+(ms|s|m|h|d|w|y))+$" (toString $v)) (eq (include "kconmon-ng.rules.ms" (list "" $v)) (include "kconmon-ng.rules.ms" (list "" $d)))) -}}
{{- $changed = append $changed (printf "%s %v" $k $v) -}}
{{- end -}}
{{- else if eq $k "threshold" -}}
{{- if not (and (regexMatch "^[0-9]+(\\.[0-9]*)?$" (toString $v)) (eq (float64 $v) (float64 $d))) -}}
{{- $changed = append $changed (printf "%s %v" $k $v) -}}
{{- end -}}
{{- else if ne (toString $v) (toString $d) -}}
{{- $changed = append $changed (printf "%s %v" $k $v) -}}
{{- end -}}
{{- end -}}
{{- if $changed -}}
{{- fail (printf "prometheusRule.%s is removed in 3.0.0 with the %s alert, and this block differs from its 2.5.2 defaults (%s), a choice that would be dropped in silence. %s is replaced by %s: tune %s instead and delete prometheusRule.%s; a block equal to the 2.5.2 defaults is accepted and ignored. See https://esdmitrii.github.io/kconmon-ng/reference/alerts/#%s" .key .alert (join ", " $changed) .alert .successors .keys .key (lower .alert)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* `helm upgrade --reuse-values` renders these templates over the OLD release's values, so a block
       every template reads unguarded is simply missing and the render dies on a nil pointer. */}}
{{- if not (hasKey (.Values.controller | default dict) "externalGateway") -}}
{{- fail "controller.externalGateway is missing from the values: they come from a chart older than 2.3.0, typically through `helm upgrade --reuse-values`, which renders the new templates over the old release's values instead of the new defaults. Upgrade with --reset-then-reuse-values (Helm 3.14+), or pass your own values file with -f and no --reuse-values." -}}
{{- end -}}
{{- /* hasKey, not truthiness: a 1.x values file whose override list was EMPTIED rather than deleted
       (`prometheusRule.rules: []`) rendered clean and silently, while every other removed key here
       fails the render. */}}
{{- if hasKey (.Values.prometheusRule | default dict) "rules" -}}
{{- fail "prometheusRule.rules (the pre-1.12 full-override list) is removed: it replaced every built-in rule and silently discarded the per-rule knobs. Tune the built-ins with prometheusRule.<alertName>.{enabled,threshold,for,severity}, and append your own with prometheusRule.additionalRules." -}}
{{- end -}}
{{- /* Not a migration: an invariant. Sessions, the rate-limit counters and the realtime fan-out
       live in the Redis-compatible server; without one they live in each console process, so N
       replicas keep N independent sets and every budget is multiplied by N. */}}
{{- if and .Values.console.enabled (gt (int .Values.console.replicas) 1) (not (include "kconmon-ng.console.hasRedis" .)) -}}
{{- fail "console.replicas is greater than 1 and no Redis-compatible server is configured: sessions, the rate-limit counters and the realtime fan-out are per-process without one, so the replicas would each keep their own — a session created on one is unknown to the other, and every console.rateLimit.* budget is multiplied by the replica count. Set redis.existingSecret (or redis.secret.create) to a redis:// DSN, or set console.replicas to 1." -}}
{{- end -}}
{{- /* Not a migration either: the three ports must differ. They are containerPorts and Service
       ports on one Pod, so two equal ones are rejected at apply time, after `helm upgrade` has
       started changing the release; the binaries only check at startup. */}}
{{- $ports := dict "httpPort" (int .Values.config.httpPort) "grpcPort" (int .Values.config.grpcPort) "metricsPort" (int .Values.config.metricsPort) -}}
{{- if eq $ports.httpPort $ports.grpcPort -}}
{{- fail (printf "config.httpPort and config.grpcPort are both %d: they are two ports on the same Pod and must differ" $ports.httpPort) -}}
{{- end -}}
{{- if eq $ports.httpPort $ports.metricsPort -}}
{{- fail (printf "config.httpPort and config.metricsPort are both %d: /metrics is on a listener of its OWN precisely so a scrape rule need not open the API port, and sharing the number puts them back together" $ports.httpPort) -}}
{{- end -}}
{{- if eq $ports.grpcPort $ports.metricsPort -}}
{{- fail (printf "config.grpcPort and config.metricsPort are both %d: they are two ports on the same Pod and must differ" $ports.grpcPort) -}}
{{- end -}}
{{- /* The console's own pair: console.service.port and config.metricsPort share the console Pod
       and Service, so equal numbers are rejected by the apiserver at apply time. */}}
{{- if and .Values.console.enabled (eq (int .Values.console.service.port) $ports.metricsPort) -}}
{{- fail (printf "console.service.port and config.metricsPort are both %d: they are two ports on the same console Pod and Service, so the Service would carry the number twice and the apiserver would refuse it" $ports.metricsPort) -}}
{{- end -}}
{{- end }}
