{{/* Chart name. */}}
{{- define "kconmon-ng.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Fully qualified app name. */}}
{{- define "kconmon-ng.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/* Chart name and version, for the chart label. */}}
{{- define "kconmon-ng.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Common labels. */}}
{{- define "kconmon-ng.labels" -}}
helm.sh/chart: {{ include "kconmon-ng.chart" . }}
{{ include "kconmon-ng.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* A Go duration in nanoseconds, as a float; the schema has already checked the spelling. */}}
{{- define "kconmon-ng.durationNanos" -}}
{{- $units := dict "ns" 1.0 "us" 1000.0 "µs" 1000.0 "μs" 1000.0 "ms" 1000000.0 "s" 1000000000.0 "m" 60000000000.0 "h" 3600000000000.0 -}}
{{- $total := 0.0 -}}
{{- range regexFindAll "([0-9]+(\\.[0-9]*)?|\\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)" (toString .) -1 -}}
{{- $num := regexFind "^[0-9.]+" . -}}
{{- $total = addf $total (mulf (float64 $num) (get $units (trimPrefix $num .))) -}}
{{- end -}}
{{- $total -}}
{{- end -}}

{{/* config.checkers.uplink as JSON, the agent's defaults standing in for each missing key (a
--reuse-values upgrade over 2.x values has no block). Each anchor carries the /32 or /128 its
NetworkPolicy rule opens. discovery is what the agent gets: off while the agent's NetworkPolicy has no
rule to the gateway (networkPolicy.uplinkEgress), because the chart cannot name an address found at
runtime and a blocked gateway would read as 100% loss; gatewayClosed says that happened. */}}
{{- define "kconmon-ng.uplink" -}}
{{- $u := dig "checkers" "uplink" dict (.Values.config | default dict) | default dict -}}
{{- $anchors := list -}}
{{- range ($u.anchors | default list) -}}
{{- $addr := toString .address -}}
{{- $anchors = append $anchors (dict "name" (toString .name) "address" $addr "cidr" (printf "%s/%d" $addr (ternary 128 32 (contains ":" $addr)))) -}}
{{- end -}}
{{- $enabled := ternary $u.enabled true (hasKey $u "enabled") -}}
{{- $discovery := toString (dig "gateway" "discovery" "auto" $u) -}}
{{- $np := .Values.networkPolicy | default dict -}}
{{- $closed := and $enabled $np.enabled (not (.Values.agent | default dict).hostNetwork) (not $np.uplinkEgress) (ne $discovery "off") -}}
{{- dict "enabled" $enabled "gatewayClosed" $closed "interval" (toString ($u.interval | default "5s")) "packets" (ternary $u.packets 10 (hasKey $u "packets") | int) "packetGap" (toString ($u.packetGap | default "20ms")) "probeTimeout" (toString ($u.probeTimeout | default "1s")) "discovery" (ternary "off" $discovery $closed) "anchors" $anchors | toJson -}}
{{- end -}}

{{/* The NodeUplinkDegraded block over its defaults, as JSON; a --reuse-values upgrade over 2.x values
has no block. */}}
{{- define "kconmon-ng.prometheusRule.nodeUplinkDegraded" -}}
{{- include "kconmon-ng.prometheusRule.block" (dict "block" (.Values.prometheusRule.nodeUplinkDegraded | default dict) "defaults" (dict "enabled" true "for" "3m" "severity" "warning" "labels" (dict) "floor" 0.02 "youngFloor" 0.06 "baselineFactor" 3 "gatewaySilent" 0.9 "pairsShare" 0.5 "clusterShare" 0.5)) -}}
{{- end -}}

{{/* NodeUplinkDegraded and NodeNetworkDegraded read the same onset through 15m medians; the uplink
alert's pending must outlast NodeNetworkDegraded's by a minute, so that alert's record resets it first
when both see the loss. Only while both render. */}}
{{- define "kconmon-ng.nodeUplinkDegraded.check" -}}
{{- $up := include "kconmon-ng.prometheusRule.nodeUplinkDegraded" . | fromJson -}}
{{- if and $up.enabled (include "kconmon-ng.uplink" . | fromJson).enabled (include "kconmon-ng.node.degradedOn" .) -}}
{{- $nn := include "kconmon-ng.prometheusRule.nodeNetworkDegraded" . | fromJson -}}
{{- $upMs := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeUplinkDegraded.for" $up.for) | int64 -}}
{{- $nnMs := include "kconmon-ng.rules.ms" (list "prometheusRule.nodeNetworkDegraded.for" $nn.for) | int64 -}}
{{- if lt $upMs (add $nnMs 60000) -}}
{{- fail (printf "prometheusRule.nodeUplinkDegraded.for (%v) must be at least prometheusRule.nodeNetworkDegraded.for (%v) + 1m: both alerts take a node's loss from 15m medians of the same onset, and when the node's pairs carry it too NodeNetworkDegraded must win. A shorter for lets NodeUplinkDegraded page first and both page for one trouble. Raise nodeUplinkDegraded.for, or disable NodeNetworkDegraded." $up.for $nn.for) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* "true" while the chart renders its CiliumNetworkPolicies (networkPolicy.ciliumKubeAPIEgress). */}}
{{- define "kconmon-ng.cilium.on" -}}
{{- if .Values.networkPolicy.enabled -}}
{{- $mode := .Values.networkPolicy.ciliumKubeAPIEgress -}}
{{- if kindIs "invalid" $mode -}}{{- $mode = "auto" -}}{{- end -}}
{{- if or (eq (toString $mode) "true") (and (eq (toString $mode) "auto") (.Capabilities.APIVersions.Has "cilium.io/v2/CiliumNetworkPolicy")) -}}true{{- end -}}
{{- end -}}
{{- end -}}

{{/* Selector labels. */}}
{{- define "kconmon-ng.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kconmon-ng.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* The agent DaemonSet's selector labels. */}}
{{- define "kconmon-ng.agent.selectorLabels" -}}
{{ include "kconmon-ng.selectorLabels" . }}
app.kubernetes.io/component: agent
{{- end }}

{{/* The same labels as a label selector string, for the controller's agent pod watch. */}}
{{- define "kconmon-ng.agent.podSelector" -}}
{{- $terms := list }}
{{- range $k, $v := include "kconmon-ng.agent.selectorLabels" . | fromYaml }}
{{- $terms = append $terms (printf "%s=%s" $k $v) }}
{{- end }}
{{- join "," $terms }}
{{- end }}

{{/* The agent pod's scheduling constraints for the controller (KCONMON_NG_AGENT_SCHEDULING), from the values the DaemonSet renders; hack/chart-render-check.py holds the two equal. */}}
{{- define "kconmon-ng.agent.scheduling" -}}
{{- dict "nodeSelector" (.Values.agent.nodeSelector | default dict) "affinity" (.Values.agent.affinity | default dict) "tolerations" (.Values.agent.tolerations | default list) "hostNetwork" (.Values.agent.hostNetwork | default false) | toJson }}
{{- end }}

{{/* The controller's state ConfigMap. `default dict` keeps a --reuse-values upgrade over 2.x values rendering. */}}
{{- define "kconmon-ng.controller.stateConfigMap" -}}
{{- (.Values.controller.stateConfigMap | default dict).name | default (printf "%s-controller-state" (include "kconmon-ng.fullname" .)) }}
{{- end }}

{{/* Controller replicas: controller.replicaCount when set, else 2 with leader election (a standby on
     another node) and 1 without, where a second replica would split the mesh. Read the count only
     through this. */}}
{{- define "kconmon-ng.controller.replicas" -}}
{{- $set := .Values.controller.replicaCount -}}
{{- if kindIs "invalid" $set -}}
{{- ternary 2 1 (.Values.controller.leaderElection | default false) -}}
{{- else -}}
{{- $set | int64 -}}
{{- end -}}
{{- end }}

{{/* Controller service host:port, used as the agent controllerAddress. */}}
{{- define "kconmon-ng.controllerService" -}}
{{- printf "%s-controller:%d" (include "kconmon-ng.fullname" .) (int .Values.config.grpcPort) }}
{{- end }}

{{/* Controller ServiceAccount name, the subject of the chart's controller grants. */}}
{{- define "kconmon-ng.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "kconmon-ng.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Agent ServiceAccount name, bound to nothing: the node authorizer lets a kubelet get a token for any
account a pod on its node names, so on the controller's account the DaemonSet would hand every node
the controller's grants. Without the key (--reuse-values over 2.5.x or 3.0 rc values) the default
name applies; with create false and no name the agent stays on the controller's account, as in 2.5.
*/}}
{{- define "kconmon-ng.agent.serviceAccountName" -}}
{{- $sa := (.Values.agent | default dict).serviceAccount | default dict -}}
{{- $name := $sa.name | default "" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "kconmon-ng.agent.fullname" .) $name -}}
{{- else -}}
{{- default (include "kconmon-ng.serviceAccountName" .) $name -}}
{{- end -}}
{{- end }}

{{/*
Component names, truncated so the suffix survives: a Service name is a DNS-1035 label capped at 63,
and truncating the base keeps the component word ("-controller", not "…-controll").
*/}}
{{- define "kconmon-ng.agent.fullname" -}}
{{- printf "%s-agent" (include "kconmon-ng.fullname" . | trunc 57 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "kconmon-ng.controller.fullname" -}}
{{- printf "%s-controller" (include "kconmon-ng.fullname" . | trunc 52 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Console fully qualified name. */}}
{{- define "kconmon-ng.console.fullname" -}}
{{- printf "%s-console" (include "kconmon-ng.fullname" . | trunc 55 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Non-empty when the console has a database: a DSN Secret referenced or chart-created. The chart
     installs no PostgreSQL; it dials the one you configured. */}}
{{- define "kconmon-ng.console.hasDatabase" -}}
{{- $db := .Values.database | default dict -}}
{{- if or $db.existingSecret (dig "secret" "create" false $db) -}}true{{- end -}}
{{- end }}

{{/* Non-empty when the console has a Redis-compatible bus: a DSN Secret referenced or chart-created.
     Empty means the in-process bus, which is single-replica only — the configmap guards enforce it.
     Bring your own server; the chart installs nothing here. */}}
{{- define "kconmon-ng.console.hasRedis" -}}
{{- $r := .Values.redis | default dict -}}
{{- if or $r.existingSecret (dig "secret" "create" false $r) -}}true{{- end -}}
{{- end }}

{{/* Name of the Redis DSN Secret: an existing one or a chart-created one; empty means no bus. */}}
{{- define "kconmon-ng.console.redisSecretName" -}}
{{- $r := .Values.redis -}}
{{- include "kconmon-ng.secretRef" (dict "existing" $r.existingSecret "secret" $r.secret "path" "redis" "default" (include "kconmon-ng.console.secretName" (dict "ctx" . "suffix" "redis-dsn"))) -}}
{{- end }}

{{/* Port the console's Prometheus egress rule opens, read out of console.prometheus.url: an explicit
     :port wins, else 443 for https and 80 for http, and 9090 for a URL with no scheme. This is the
     SERVICE port; a Service mapping it to another targetPort also needs
     console.networkPolicy.prometheusTargetPort. */}}
{{- define "kconmon-ng.console.prometheusEgressPort" -}}
{{- $url := .Values.console.prometheus.url | default "" -}}
{{- $rest := $url | replace "https://" "" | replace "http://" "" -}}
{{- $hostport := first (splitList "/" $rest) -}}
{{- $last := last (splitList ":" $hostport) -}}
{{- if regexMatch "^[0-9]+$" $last -}}
{{- $last -}}
{{- else if hasPrefix "https://" $url -}}
443
{{- else if hasPrefix "http://" $url -}}
80
{{- else -}}
9090
{{- end -}}
{{- end }}

{{/* Resolve a Secret reference: an existing one, a chart-created one, or empty. */}}
{{- define "kconmon-ng.secretRef" -}}
{{- $s := .secret | default dict -}}
{{- if and .existing $s.create -}}
{{- fail (printf "%s: existingSecret/name and secret.create are both set — pick one (existingSecret references a Secret you manage, secret.create makes this chart render it)" .path) -}}
{{- end -}}
{{- if $s.create -}}
{{- $s.name | default .default -}}
{{- else -}}
{{- .existing -}}
{{- end -}}
{{- end }}

{{/* Default name for each chart-created console Secret. */}}
{{- define "kconmon-ng.console.secretName" -}}
{{- printf "%s-%s" (include "kconmon-ng.console.fullname" .ctx | trunc 50 | trimSuffix "-") .suffix | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/* Name of the DSN Secret: an existing one or a chart-created one; empty means no database. */}}
{{- define "kconmon-ng.console.databaseSecretName" -}}
{{- $db := .Values.database -}}
{{- include "kconmon-ng.secretRef" (dict "existing" $db.existingSecret "secret" $db.secret "path" "database" "default" (include "kconmon-ng.console.secretName" (dict "ctx" . "suffix" "dsn"))) -}}
{{- end }}

{{/* Key inside the DSN Secret. */}}
{{- define "kconmon-ng.console.databaseSecretKey" -}}
{{- .Values.database.existingSecretKey -}}
{{- end }}

{{/* Bootstrap-admin password Secret; only required when a bootstrapAdmin is set. */}}
{{- define "kconmon-ng.console.localAdminSecretName" -}}
{{- $local := .Values.console.auth.local -}}
{{- $n := include "kconmon-ng.secretRef" (dict "existing" $local.existingSecret "secret" $local.secret "path" "console.auth.local" "default" (include "kconmon-ng.console.secretName" (dict "ctx" . "suffix" "local-admin"))) -}}
{{- if and $local.bootstrapAdmin (not $n) -}}
{{- fail "console.auth.local.bootstrapAdmin is set but no password Secret is configured (set console.auth.local.existingSecret or console.auth.local.secret.create=true)" -}}
{{- end -}}
{{- $n -}}
{{- end }}

{{/* OIDC client-secret Secret; always required for auth.mode=oidc. */}}
{{- define "kconmon-ng.console.oidcClientSecretName" -}}
{{- $oidc := .Values.console.auth.oidc -}}
{{- $n := include "kconmon-ng.secretRef" (dict "existing" $oidc.existingSecret "secret" $oidc.secret "path" "console.auth.oidc" "default" (include "kconmon-ng.console.secretName" (dict "ctx" . "suffix" "oidc"))) -}}
{{- if not $n -}}
{{- fail "console.auth.mode=oidc requires console.auth.oidc.existingSecret (a Secret holding the OIDC client secret) or console.auth.oidc.secret.create=true" -}}
{{- end -}}
{{- $n -}}
{{- end }}

{{/* Key inside the webhook Secret. */}}
{{- define "kconmon-ng.console.webhooksKeyName" -}}
{{- $w := .Values.console.webhooks -}}
{{- $k := $w.existingSecretKey -}}
{{- if not $k -}}
{{- fail "console.webhooks.existingSecretKey is empty (it names the key holding the base64 AES-256-GCM key)" -}}
{{- end -}}
{{- $k -}}
{{- end }}

{{/* Webhook encryption-key Secret, or empty for the supported keyless state. */}}
{{- define "kconmon-ng.console.webhooksKeySecretName" -}}
{{- $w := .Values.console.webhooks -}}
{{- $existing := $w.existingSecret -}}
{{- $n := include "kconmon-ng.secretRef" (dict "existing" $existing "secret" $w.secret "path" "console.webhooks" "default" (include "kconmon-ng.console.secretName" (dict "ctx" . "suffix" "webhooks-key"))) -}}
{{- if $n -}}
{{- $_ := include "kconmon-ng.console.webhooksKeyName" . -}}
{{- $n -}}
{{- end -}}
{{- end }}

{{/* Whether the console gets the projected secrets volume: a database or a webhook key. */}}
{{- define "kconmon-ng.console.secretsVolumeEnabled" -}}
{{- if or (include "kconmon-ng.console.hasDatabase" .) (include "kconmon-ng.console.webhooksKeySecretName" .) (include "kconmon-ng.console.hasRedis" .) -}}
true
{{- end -}}
{{- end }}

{{/* Whether the console needs a Kubernetes identity: the event reader or the alerting reconciler. */}}
{{- define "kconmon-ng.console.k8sIdentity" -}}
{{- if or .Values.console.kubernetesContext.enabled .Values.console.alerting.enabled -}}
true
{{- end -}}
{{- end }}

{{/*
Console-only ServiceAccount name, never the shared agent/controller one.

That was the CLAIM and not the behaviour: with serviceAccount.create=false the console fell back to
serviceAccount.name — the very account the controller Deployment and the agent DaemonSet mount — so
the console's cluster-wide events ClusterRoleBinding and its PrometheusRule write permissions were
granted to every agent pod in the fleet. An agent is the most exposed component there is: it holds
the token, and the console's RBAC came with it.

console.serviceAccount.name is the way to bring your own without sharing. With create=false, no
console name given, and a console feature that needs a Kubernetes identity, the chart refuses to
render rather than quietly widening the agent's RBAC.
*/}}
{{- define "kconmon-ng.console.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- include "kconmon-ng.console.fullname" . -}}
{{- else if .Values.console.serviceAccount.name -}}
{{- .Values.console.serviceAccount.name -}}
{{- else if include "kconmon-ng.console.k8sIdentity" . -}}
{{- fail "serviceAccount.create is false and a console Kubernetes feature is enabled (console.kubernetesContext.enabled or console.alerting.enabled), but console.serviceAccount.name is empty: the console would fall back to serviceAccount.name, which the agent DaemonSet and the controller also mount — granting the console's cluster-wide events read and its PrometheusRule write to every agent pod. Set console.serviceAccount.name to an account you manage for the console alone." -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{/* Console -> controller gRPC target; controllerService already carries the port. */}}
{{- define "kconmon-ng.console.controllerGRPCAddr" -}}
{{- $c := .Values.console.controller -}}
{{- $addr := $c.grpcAddress -}}
{{- if $addr -}}
{{- $addr -}}
{{- else if .Values.controller.events.enabled -}}
{{- include "kconmon-ng.controllerService" . -}}
{{- end -}}
{{- end }}


{{/* Resolved geoip file paths: explicit overrides win, otherwise they follow the edition IDs. */}}
{{- define "kconmon-ng.console.geoipPath" -}}
{{- $g := .ctx.Values.console.mtr.enrichment.geoip -}}
{{- if eq (include "kconmon-ng.console.geoipMode" .ctx) "disabled" -}}
{{- else if .override -}}
{{- .override -}}
{{- else if has .edition $g.editions -}}
{{- printf "/geoip/%s.mmdb" .edition -}}
{{- end -}}
{{- end }}

{{/* Whether the geoip sources are live at all (enrichment on and a mode that provides files). A
     mode that promises files with no path the chart can derive (editions it cannot map, such as
     GeoIP2-City) fails the render instead of running with enrichment silently off. */}}
{{- define "kconmon-ng.console.geoipEnabled" -}}
{{- $e := .Values.console.mtr.enrichment -}}
{{- if ne (include "kconmon-ng.console.geoipMode" .) "disabled" -}}
{{- $asn := include "kconmon-ng.console.geoipPath" (dict "ctx" . "edition" "GeoLite2-ASN" "override" $e.geoip.asnPath) -}}
{{- $city := include "kconmon-ng.console.geoipPath" (dict "ctx" . "edition" "GeoLite2-City" "override" $e.geoip.cityPath) -}}
{{- if or $asn $city -}}
true
{{- else -}}
{{- /* One refusal for mode=auto and mode=volume; the message names the mode the operator set. */}}
{{- fail (printf "console.mtr.enrichment.geoip.mode=%s but no database path can be derived: the chart maps only GeoLite2-ASN and GeoLite2-City to default paths, and console.mtr.enrichment.geoip.editions names neither. Add one of those editions, or point console.mtr.enrichment.geoip.asnPath / .cityPath at the files you supply" (include "kconmon-ng.console.geoipMode" .)) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* MaxMind credentials Secret for the geoipupdate sidecar. */}}
{{- define "kconmon-ng.console.geoipSecretName" -}}
{{- $g := .Values.console.mtr.enrichment.geoip -}}
{{- $n := include "kconmon-ng.secretRef" (dict "existing" $g.existingSecret "secret" $g.secret "path" "console.mtr.enrichment.geoip" "default" (include "kconmon-ng.console.secretName" (dict "ctx" . "suffix" "maxmind"))) -}}
{{- if not $n -}}
{{- fail "console.mtr.enrichment.geoip.mode=auto needs MaxMind credentials: set console.mtr.enrichment.geoip.existingSecret or .secret.create=true (a free GeoLite2 account issues an account ID and licence key), or switch to mode=volume to supply the files yourself" -}}
{{- end -}}
{{- $n -}}
{{- end }}

{{/* Effective console image tag: an explicit override, else the chart appVersion. */}}
{{- define "kconmon-ng.console.imageTag" -}}
{{- .Values.console.image.tag | default .Chart.AppVersion -}}
{{- end }}

{{/* True when the console image is new enough for a config key added in .since; a non-semver tag (latest, a sha) counts as current. */}}
{{- define "kconmon-ng.console.supports" -}}
{{- $tag := include "kconmon-ng.console.imageTag" .ctx -}}
{{- $v := regexFind "^[0-9]+\\.[0-9]+\\.[0-9]+" (trimPrefix "v" $tag) -}}
{{- if not $v -}}
true
{{- else if semverCompare (printf ">=%s" .since) $v -}}
true
{{- end -}}
{{- end }}

{{/* Resolved geoip mode; "disabled" whenever enrichment is off, so callers need one check. */}}
{{- define "kconmon-ng.console.geoipMode" -}}
{{- $e := .Values.console.mtr.enrichment -}}
{{- if not $e.enabled -}}
disabled
{{- else -}}
{{- $g := $e.geoip -}}
{{- if $g.mode -}}
{{- $g.mode -}}
{{- else if $g.volume -}}
volume
{{- else if or $g.asnPath $g.cityPath -}}
volume
{{- else -}}
disabled
{{- end -}}
{{- end -}}
{{- end }}

{{/* The agent.metrics.detail cardinality valve as a metricRelabelings block, shared by the agent
     ServiceMonitor and the external-agent ScrapeConfig so both scrape paths drop the same series;
     empty for detail=full. Callers nindent it under the endpoint or the spec. */}}
{{- define "kconmon-ng.agent.metricRelabelings" -}}
{{- if eq .Values.agent.metrics.detail "counters-only" -}}
metricRelabelings:
  # Drop only the four per-pair histograms: 66 of the 82 series a healthy directed pair costs.
  # The prefix needs no regex escaping: the schema pins it to [a-z][a-z0-9_]*. The zone
  # histograms do not match, their names carry "zone_" between prefix and protocol.
  - sourceLabels: [__name__]
    regex: {{ printf "%s_(tcp_connect_duration|tcp_total_duration|udp_rtt|icmp_rtt)_seconds_(bucket|sum|count)" .Values.config.metricsPrefix }}
    action: drop
{{- else if eq .Values.agent.metrics.detail "zone-only" -}}
metricRelabelings:
  # A per-pair series is exactly one that names a destination node, so matching the label
  # drops every pair-scoped family at once and survives any metric rename or prefix. The
  # zone, DNS, HTTP and external families carry no destination_node and pass through.
  - sourceLabels: [destination_node]
    regex: .+
    action: drop
{{- end -}}
{{- end }}

{{/* Whether the external-agent ScrapeConfig renders. Nil-safe on purpose: a --reuse-values upgrade
     whose stored values predate the block reads as off instead of failing every render. */}}
{{- define "kconmon-ng.scrapeConfig.externalAgents.enabled" -}}
{{- if dig "externalAgents" "enabled" false (.Values.scrapeConfig | default dict) -}}true{{- end -}}
{{- end }}

{{/* Job label of the external-agent ScrapeConfig: the operator's value, else <agent fullname>-external,
     which keeps "kconmon" wherever the ServiceMonitor's job does (the dashboards filter on it). */}}
{{- define "kconmon-ng.scrapeConfig.externalAgents.jobName" -}}
{{- .Values.scrapeConfig.externalAgents.jobName | default (printf "%s-external" (include "kconmon-ng.agent.fullname" .)) -}}
{{- end }}

{{/* The default peer for off-cluster targets, with networkPolicy.clusterCIDRs carved out: on Calico
     and Antrea an ipBlock also matches pod IPs, so 0.0.0.0/0 alone opens every pod on the port. */}}
{{- define "kconmon-ng.offClusterIPBlock" -}}
{{- /* The schema checks the shape; host bits need arithmetic, and the apiserver refuses such an
       except at apply time, after the upgrade has already started. */ -}}
{{- range $cidr := .Values.networkPolicy.clusterCIDRs }}
{{- $prefix := atoi (last (splitList "/" $cidr)) }}
{{- if eq $prefix 0 }}
{{- fail (printf "networkPolicy.clusterCIDRs: %s is not a strict subset of 0.0.0.0/0, so the apiserver refuses it as an except entry; list the pod and Service CIDRs" $cidr) }}
{{- end }}
{{- range $i, $octet := splitList "." (first (splitList "/" $cidr)) }}
{{- $netBits := min 8 (max 0 (sub $prefix (mul 8 $i))) }}
{{- if mod (atoi $octet) (index (list 256 128 64 32 16 8 4 2 1) $netBits) }}
{{- fail (printf "networkPolicy.clusterCIDRs: %s has bits set beyond its prefix length, which the apiserver refuses in an ipBlock; zero the host part (e.g. 10.244.1.0/16 is 10.244.0.0/16)" $cidr) }}
{{- end }}
{{- end }}
{{- end }}
- ipBlock:
    cidr: 0.0.0.0/0
    {{- with .Values.networkPolicy.clusterCIDRs }}
    except:
      {{- toYaml . | nindent 6 }}
    {{- end }}
{{- end }}

{{/* Cluster DNS egress, shared by the agent, controller and console policies. A namespaceSelector
     selects pods only, so a host-network resolver (NodeLocal DNSCache) needs networkPolicy.dnsEgress. */}}
{{- define "kconmon-ng.dnsEgress" -}}
{{- if .Values.networkPolicy.dnsEgress -}}
{{ toYaml .Values.networkPolicy.dnsEgress }}
{{- else -}}
- to:
    - namespaceSelector: {}
  ports:
    - protocol: UDP
      port: 53
    - protocol: TCP
      port: 53
{{- end -}}
{{- end }}
