#!/usr/bin/env bash
# The rules stand: a kind cluster with one CNI and one or both metrics stacks, the chart from this
# tree with the 3.0 rules on, and TestStand (e2e/stand_test.go, e2e/chaos_test.go) checking those
# rules in each engine.
#
#   up <cni> <metrics>   build the images, create the cluster, install the CNI, the stack and the chart
#   smoke                run TestStand/rules against the stand that is up, in each of its engines
#   chaos <scenario>...  run TestStand/chaos: the fault scenarios, each as name or name*repeats
#                        (hang-1*3 hang-2 zone; the list is in e2e/chaos_test.go), one JSON per run
#                        under $KCONMON_STAND_DIR/artifacts/chaos
#   uplink               run TestStand/uplink (e2e/uplink_test.go): a router and an anchor behind it
#                        on their own docker network, the chart with that anchor in the pod network,
#                        then under agent.hostNetwork, and 10% netem loss on one worker; one JSON per
#                        mode under $KCONMON_STAND_DIR/artifacts/uplink. The chart goes back to the
#                        stand's values and the containers away afterwards, pass or fail
#   debug                print what a failed run needs: pods, events, rule objects, logs
#   down                 delete the cluster
#   run <cni> <metrics>  up, smoke and down; on a failure debug, then down
#
#   cni      cilium | calico
#   metrics  prometheus  kube-prometheus-stack; the chart's ServiceMonitors at their 15s default and
#                        its PrometheusRule at the resolution that follows from them
#            vm          VictoriaMetrics operator: vmagent at 60s, vmsingle with
#                        -dedup.minScrapeInterval=60s, vmalert; prometheusRule.resolution 60s
#            both        the two side by side on one cluster, each with its own scrapes and render:
#                        the release as for prometheus, and copies of its ServiceMonitors and
#                        PrometheusRule rendered as for vm (named *-60s) that only the VM side reads;
#                        a chaos run then observes one event in both engines
#
# KCONMON_STAND_DIR holds the stand's kubeconfig, Kubernetes and Helm caches and logs (default
# ${TMPDIR:-/tmp}/kconmon-stand). Every kubectl, helm and kind call gets that kubeconfig, so the
# default one is never read or written. One stand at a time: up refuses while the cluster exists.
# KCONMON_STAND_HOST_NETWORK=true on up runs the agent DaemonSet on the host network.
# KCONMON_STAND_BUILD=0 skips the image build and loads kconmon-ng-{agent,controller}:test as they are.
set -euo pipefail

cd "$(dirname "$0")/../.."

readonly CLUSTER=kconmon-stand
# The kind CLI must understand the node image's containerd config; move both together (e2e.yaml pins
# the same pair).
readonly KIND_NODE_IMAGE=kindest/node:v1.37.0
readonly CILIUM_VERSION=1.20.4
readonly CALICO_VERSION=v3.33.0
# Prometheus Operator v0.94.2 for both stacks: v0.95.1 (kube-prometheus-stack 93.x) publishes an image
# index with amd64 entries only, so the stand cannot start on arm64.
readonly KPS_VERSION=92.16.2
readonly PROMETHEUS_CRDS_VERSION=32.0.2
readonly VM_OPERATOR_VERSION=0.68.2

STATE=${KCONMON_STAND_DIR:-${TMPDIR:-/tmp}/kconmon-stand}
STATE=${STATE%/}
KC=$STATE/kubeconfig
export KUBECONFIG=$KC
export KUBECACHEDIR=${STATE:?}/kconmon-kube-cache
export HELM_CACHE_HOME=$STATE/helm/cache HELM_CONFIG_HOME=$STATE/helm/config HELM_DATA_HOME=$STATE/helm/data

k() { kubectl --kubeconfig "$KC" "$@"; }
h() { helm --kubeconfig "$KC" "$@"; }
log() { printf '==> %s\n' "$*" >&2; }
die() { printf 'stand: %s\n' "$*" >&2; exit 1; }

check_combo() {
  case "${1:-}" in cilium | calico) ;; *) die "cni must be cilium or calico, got '${1:-}'" ;; esac
  case "${2:-}" in prometheus | vm | both) ;; *) die "metrics must be prometheus, vm or both, got '${2:-}'" ;; esac
}

cluster_exists() { kind get clusters 2>/dev/null | grep -x "$CLUSTER" >/dev/null; }

# Waits until an object a controller creates exists, then for its rollout: helm --wait sees only the
# objects of its own release.
await_rollout() {
  local ns=$1 obj=$2
  for _ in $(seq 120); do
    k -n "$ns" get "$obj" >/dev/null 2>&1 && break
    sleep 2
  done
  k -n "$ns" rollout status "$obj" --timeout=5m
}

platform() { printf 'linux/%s' "$(docker version --format '{{.Server.Arch}}')"; }

build_images() {
  local platform
  platform=$(platform)
  if [ "${KCONMON_STAND_BUILD:-1}" = 0 ]; then
    log "skipping the image build (KCONMON_STAND_BUILD=0)"
    return
  fi
  # --load: with a docker-container builder as the default, the image would stay in its cache.
  for target in agent controller; do
    log "building kconmon-ng-${target}:test for ${platform}"
    docker build --load --platform "$platform" --target "$target" -t "kconmon-ng-${target}:test" .
  done
}

install_cilium() {
  h upgrade --install cilium cilium --repo https://helm.cilium.io --version "$CILIUM_VERSION" \
    -n kube-system -f e2e/stand/cilium.yaml --wait --timeout 10m
}

install_calico() {
  # The operator chart no longer carries the CRDs, and its Installation needs them. Server-side: some
  # are past the client-side apply annotation limit.
  h template calico-crds crd.projectcalico.org.v1 --repo https://docs.tigera.io/calico/charts \
    --version "$CALICO_VERSION" | k apply --server-side -f -
  e2e/kind-wait.sh crd installations.operator.tigera.io
  h upgrade --install calico tigera-operator --repo https://docs.tigera.io/calico/charts \
    --version "$CALICO_VERSION" -n tigera-operator --create-namespace -f e2e/stand/calico.yaml \
    --wait --timeout 10m
  # The operator creates TigeraStatus only once it has started reconciling.
  for _ in $(seq 120); do
    k get tigerastatus calico >/dev/null 2>&1 && break
    sleep 2
  done
  k wait --for=condition=Available tigerastatus/calico --timeout=10m
}

install_prometheus() {
  h upgrade --install kps kube-prometheus-stack \
    --repo https://prometheus-community.github.io/helm-charts --version "$KPS_VERSION" \
    -n monitoring --create-namespace -f e2e/stand/kube-prometheus-stack.yaml --wait --timeout 10m
  await_rollout monitoring statefulset/prometheus-kps-prometheus
}

install_vm() {
  # Before the operator: its converter watches only the prometheus-operator CRDs present at start.
  # With both stacks kube-prometheus-stack has installed them already.
  if [ "${1:-}" != both ]; then
    h upgrade --install prometheus-operator-crds prometheus-operator-crds \
      --repo https://prometheus-community.github.io/helm-charts --version "$PROMETHEUS_CRDS_VERSION" \
      -n monitoring --create-namespace --wait --timeout 5m
  fi
  h upgrade --install vmo victoria-metrics-operator --repo https://victoriametrics.github.io/helm-charts \
    --version "$VM_OPERATOR_VERSION" -n monitoring -f e2e/stand/victoria-metrics-operator.yaml \
    --wait --timeout 10m
  k apply -f e2e/stand/victoria-metrics.yaml
  if [ "${1:-}" = both ]; then
    # Only the 60s copies install_chart labels for it; the converter turns every ServiceMonitor and
    # PrometheusRule into a VM object, the release's 15s ones included. An object selector without a
    # namespace selector would look in monitoring only.
    local sel='{"matchLabels":{"kconmon-stand/engine":"vmalert"}}'
    k -n monitoring patch vmagent stand --type merge \
      -p "{\"spec\":{\"serviceScrapeSelector\":$sel,\"serviceScrapeNamespaceSelector\":{}}}"
    k -n monitoring patch vmalert stand --type merge -p "{\"spec\":{\"ruleSelector\":$sel,\"ruleNamespaceSelector\":{}}}"
  fi
  # vmalert and vmagent reach vmsingle by ClusterIP: the coredns event removes cluster DNS, and a
  # vmalert that cannot resolve vmsingle is blind for as long (it pages after the repair), which
  # measures the stand and not kconmon. A Service's ClusterIP is stable for the life of the stand.
  local single writes
  for _ in $(seq 120); do
    single=$(k -n monitoring get svc vmsingle-stand -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)
    writes=$(k -n monitoring get svc stand-alert-writes -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)
    [ -n "$single" ] && [ -n "$writes" ] && break
    sleep 2
  done
  [ -n "$single" ] && [ -n "$writes" ] || { log "vmsingle-stand or stand-alert-writes has no ClusterIP"; return 1; }
  k -n monitoring patch vmalert stand --type merge -p \
    "{\"spec\":{\"datasource\":{\"url\":\"http://$single:8429\"},\"remoteRead\":{\"url\":\"http://$single:8429\"},\"remoteWrite\":{\"url\":\"http://$writes:18429\"}}}"
  k -n monitoring patch vmagent stand --type merge -p \
    "{\"spec\":{\"remoteWrite\":[{\"url\":\"http://$single:8429/api/v1/write\"}]}}"
  # The operator rewrites the Deployments after the patch: wait for the address in their arguments, or
  # the rollout below could pass on the old pods.
  for d in vmalert-stand vmagent-stand; do
    for _ in $(seq 90); do
      k -n monitoring get deployment "$d" -o jsonpath='{.spec.template.spec.containers[*].args}' 2>/dev/null | grep "$single" >/dev/null && break
      sleep 2
    done
  done
  await_rollout monitoring deployment/vmsingle-stand
  await_rollout monitoring deployment/vmagent-stand
  await_rollout monitoring deployment/vmalert-stand
}

install_both() {
  install_prometheus
  install_vm both
}

# Values the uplink case layers over the stand's for one install; empty otherwise.
extra_values=()

install_chart() {
  local values=(-f e2e/testdata/values.yaml -f e2e/testdata/stand-values.yaml)
  if [ "${KCONMON_STAND_HOST_NETWORK:-false}" = true ]; then values+=(--set agent.hostNetwork=true); fi
  if [ "$1" = vm ]; then values+=(-f e2e/testdata/stand-vm-values.yaml); fi
  values+=(${extra_values[@]+"${extra_values[@]}"})
  h upgrade --install kconmon-ng ./charts/kconmon-ng -n default "${values[@]}" --wait --timeout 5m
  k -n default get prometheusrule kconmon-ng -o json >"$STATE/prometheusrule.json"
  if [ "$1" = both ]; then
    # The VM side's own scrapes and render, outside the release; kube-prometheus-stack.yaml keeps
    # Prometheus off anything labelled for vmalert.
    h template kconmon-ng ./charts/kconmon-ng -n default "${values[@]}" -f e2e/testdata/stand-vm-values.yaml \
      --show-only templates/agent/servicemonitor.yaml --show-only templates/controller/servicemonitor.yaml \
      --show-only templates/observability/prometheusrule.yaml |
      yq '.metadata.name += "-60s" | .metadata.labels["kconmon-stand/engine"] = "vmalert"' | k -n default apply --server-side -f -
    k -n default get prometheusrule kconmon-ng-60s -o json >"$STATE/prometheusrule-60s.json"
  fi
}

up() {
  check_combo "$@"
  local cni=$1 metrics=$2
  cluster_exists && die "kind cluster $CLUSTER exists; run '$0 down' first"
  mkdir -p "$STATE"
  rm -f "$STATE/combo" "$STATE/prometheusrule.json" "$STATE"/*.log
  build_images
  docker pull --platform "$(platform)" "$KIND_NODE_IMAGE"
  log "creating kind cluster $CLUSTER ($cni, $metrics)"
  kind create cluster --name "$CLUSTER" --image "$KIND_NODE_IMAGE" --config e2e/stand/kind.yaml \
    --kubeconfig "$KC"
  echo "$cni $metrics" >"$STATE/combo"
  log "installing $cni"
  "install_$cni"
  k wait --for=condition=Ready node --all --timeout=5m
  # On the control plane with the metrics stack: a chaos scenario that takes workers down should not
  # take name resolution with them (kubeadm's CoreDNS already tolerates the control-plane taint).
  k -n kube-system patch deployment coredns --type merge \
    -p '{"spec":{"template":{"spec":{"nodeSelector":{"node-role.kubernetes.io/control-plane":""}}}}}'
  k -n kube-system rollout status deployment/coredns --timeout=5m
  for target in agent controller; do
    kind load docker-image "kconmon-ng-${target}:test" --name "$CLUSTER"
  done
  log "installing the $metrics stack"
  "install_$metrics"
  log "installing the chart from the working tree"
  install_chart "$metrics"
  k get nodes -L topology.kubernetes.io/zone
  k -n default get pods -o wide
  log "stand up: $cni, $metrics; kubeconfig $KC"
}

pf_pids=()
teardown=0
uplink_restore=0
cleanup() {
  local rc=$?
  if [ "${#pf_pids[@]}" -gt 0 ]; then kill "${pf_pids[@]}" 2>/dev/null || true; fi
  if [ "$uplink_restore" = 1 ]; then uplink_down || true; fi
  if [ "$teardown" = 1 ]; then
    if [ "$rc" != 0 ] && cluster_exists; then debug || true; fi
    down
  fi
}
trap cleanup EXIT

# Forwards a random local port to <svc>:<port> in <ns> and sets fwd_port to it. Not through $(...):
# a forward started in a subshell would outlive the trap that stops it.
forward() {
  local ns=$1 svc=$2 port=$3 out="$STATE/forward-$2.log"
  k -n "$ns" port-forward "service/$svc" ":$port" >"$out" 2>&1 &
  pf_pids+=($!)
  fwd_port=
  for _ in $(seq 60); do
    fwd_port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$out" | head -n 1)
    if [ -n "$fwd_port" ]; then return; fi
    sleep 1
  done
  cat "$out" >&2
  die "port-forward to $ns/$svc:$port did not come up"
}

stand_combo() {
  cluster_exists || die "no kind cluster $CLUSTER; run '$0 up <cni> <metrics>' first"
  [ -s "$STATE/combo" ] || die "$STATE/combo is missing: the stand was not brought up by this script"
  read -r cni metrics <"$STATE/combo"
}

# smoke_engine <engine> <rules url> <query url> <PrometheusRule the engine reads>
smoke_engine() {
  log "smoke: $cni, $metrics, $1 (rules $2, queries $3)"
  KCONMON_STAND_ENGINE=$1 KCONMON_STAND_RULES_URL=$2 KCONMON_STAND_QUERY_URL=$3 KCONMON_STAND_RULE_OBJECT=$4 \
    KCONMON_STAND_KUBECONFIG=$KC \
    go test -tags=e2e -count=1 -v -run '^TestStand$/^rules$' ./e2e/ -timeout 40m | tee "$STATE/smoke-$1.log"
  e2e/leg-log-check.sh "$STATE/smoke-$1.log" "rules stand ($cni, $metrics, $1)" TestStand
}

smoke() {
  local cni metrics prom vmalert vmsingle
  stand_combo
  if [ "$metrics" != vm ]; then
    forward monitoring kps-prometheus 9090
    prom=http://127.0.0.1:$fwd_port
    smoke_engine prometheus "$prom" "$prom" kconmon-ng
  fi
  if [ "$metrics" != prometheus ]; then
    forward monitoring vmalert-stand 8080
    vmalert=http://127.0.0.1:$fwd_port
    forward monitoring vmsingle-stand 8429
    vmsingle=http://127.0.0.1:$fwd_port
    smoke_engine vmalert "$vmalert" "$vmsingle" "$([ "$metrics" = both ] && echo kconmon-ng-60s || echo kconmon-ng)"
  fi
}

# The test keeps its own port-forwards alive over a run of hours and undoes what a killed run left.
chaos() {
  local cni metrics
  stand_combo
  [ "$#" -gt 0 ] || die "chaos needs scenarios, e.g. '$0 chaos hang-1*3 hang-3 zone'"
  local out=${KCONMON_CHAOS_OUT:-$STATE/artifacts/chaos}
  mkdir -p "$out"
  log "chaos: $cni, $metrics: $*; records in $out"
  KCONMON_STAND_KUBECONFIG=$KC KCONMON_STAND_CNI=$cni KCONMON_STAND_METRICS=$metrics KCONMON_CHAOS_OUT=$out \
    KCONMON_CHAOS_SCENARIOS="$(IFS=,; echo "$*")" \
    go test -tags=e2e -count=1 -v -run '^TestStand$/^chaos$' ./e2e/ -timeout "${KCONMON_CHAOS_TIMEOUT:-12h}" |
    tee "$STATE/chaos.log"
  e2e/leg-log-check.sh "$STATE/chaos.log" "chaos ($cni, $metrics)" TestStand
}

readonly UPLINK_NET=kconmon-stand-uplink UPLINK_ROUTER=kconmon-stand-router UPLINK_ANCHOR=kconmon-stand-anchor

# A router container with a leg on kind's network and one on its own, and an anchor on the latter
# routed back through it: the first hop past the node is then a router that answers Time Exceeded,
# and whether it answers a pod depends on the CNI's SNAT toward the anchor alone.
uplink_net_up() {
  local p
  p=$(platform)
  docker network create "$UPLINK_NET" >/dev/null
  docker run -d --name "$UPLINK_ROUTER" --platform "$p" --network kind --sysctl net.ipv4.ip_forward=1 \
    --entrypoint sleep "$KIND_NODE_IMAGE" infinity >/dev/null
  docker network connect "$UPLINK_NET" "$UPLINK_ROUTER"
  docker run -d --name "$UPLINK_ANCHOR" --platform "$p" --network "$UPLINK_NET" --cap-add NET_ADMIN \
    --entrypoint sleep "$KIND_NODE_IMAGE" infinity >/dev/null
  uplink_subnet=$(docker network inspect -f '{{range .IPAM.Config}}{{println .Subnet}}{{end}}' "$UPLINK_NET" | grep -v : | head -n 1)
  uplink_router=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$UPLINK_ROUTER")
  local router_far
  router_far=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$UPLINK_NET\").IPAddress}}" "$UPLINK_ROUTER")
  uplink_anchor=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$UPLINK_NET\").IPAddress}}" "$UPLINK_ANCHOR")
  docker exec "$UPLINK_ANCHOR" ip route replace default via "$router_far"
  for node in $(kind get nodes --name "$CLUSTER"); do
    docker exec "$node" ip route replace "$uplink_subnet" via "$uplink_router"
  done
}

uplink_down() {
  if cluster_exists; then
    extra_values=()
    install_chart "$metrics"
    if [ -n "${uplink_subnet:-}" ]; then
      for node in $(kind get nodes --name "$CLUSTER"); do
        docker exec "$node" ip route del "$uplink_subnet" 2>/dev/null || true
        docker exec "$node" tc qdisc del dev eth0 root 2>/dev/null || true
      done
    fi
  fi
  docker rm -f "$UPLINK_ROUTER" "$UPLINK_ANCHOR" >/dev/null 2>&1 || true
  docker network rm "$UPLINK_NET" >/dev/null 2>&1 || true
}

uplink() {
  local out mode anchors
  stand_combo
  out=${KCONMON_UPLINK_OUT:-$STATE/artifacts/uplink}
  mkdir -p "$out"
  go build -o "$STATE/kubectl-kconmon" ./cmd/kubectl-kconmon
  uplink_restore=1
  uplink_net_up
  anchors="[{\"name\":\"stand-anchor\",\"address\":\"$uplink_anchor\"}]"
  for mode in pod host; do
    extra_values=(-f e2e/testdata/stand-uplink-values.yaml --set-json "config.checkers.uplink.anchors=$anchors")
    if [ "$mode" = host ]; then extra_values+=(--set agent.hostNetwork=true); fi
    log "uplink: $cni, $mode network, anchor $uplink_anchor behind router $uplink_router"
    install_chart "$metrics"
    KCONMON_STAND_KUBECONFIG=$KC KCONMON_STAND_CNI=$cni KCONMON_UPLINK_MODE=$mode KCONMON_UPLINK_OUT=$out \
      KCONMON_UPLINK_ANCHOR=$uplink_anchor KCONMON_UPLINK_ROUTER=$uplink_router KCONMON_KUBECTL_KCONMON=$STATE/kubectl-kconmon \
      go test -tags=e2e -count=1 -v -run '^TestStand$/^uplink$' ./e2e/ -timeout 20m | tee "$STATE/uplink-$mode.log"
    e2e/leg-log-check.sh "$STATE/uplink-$mode.log" "uplink ($cni, $mode network)" TestStand
  done
}

debug() {
  cluster_exists || die "no kind cluster $CLUSTER"
  local metrics=
  [ -s "$STATE/combo" ] && read -r _ metrics <"$STATE/combo"
  set +e
  echo "=== Nodes"; k get nodes -o wide -L topology.kubernetes.io/zone
  echo "=== Pods"; k get pods -A -o wide
  echo "=== Rule and scrape objects"
  k get prometheusrules,servicemonitors -A
  if [ "$metrics" != prometheus ]; then
    k get vmrules,vmservicescrapes,vmsingles,vmagents,vmalerts -A -o wide
    k -n default get vmrule kconmon-ng -o jsonpath='{.status}'; echo
  fi
  echo "=== kconmon-ng"
  k -n default logs -l app.kubernetes.io/component=controller --tail=50 --prefix
  k -n default logs -l app.kubernetes.io/component=agent --tail=20 --prefix
  echo "=== Metrics stack"
  if [ "$metrics" != vm ]; then
    k -n monitoring logs statefulset/prometheus-kps-prometheus -c prometheus --tail=80
    k -n monitoring logs deployment/kps-operator --tail=50
  fi
  if [ "$metrics" != prometheus ]; then
    for d in vmalert-stand vmsingle-stand vmagent-stand vmo-victoria-metrics-operator; do
      echo "--- $d"; k -n monitoring logs "deployment/$d" --all-containers --tail=50
    done
  fi
  echo "=== Events"; k get events -A --sort-by=.lastTimestamp | tail -40
}

down() {
  if cluster_exists; then
    kind delete cluster --name "$CLUSTER" --kubeconfig "$KC"
  else
    log "no kind cluster $CLUSTER"
  fi
  # Each kind API port gets a separate discovery cache. Keep logs and artifacts.
  rm -rf -- "$KUBECACHEDIR"
}

run() {
  check_combo "$@"
  cluster_exists && die "kind cluster $CLUSTER exists; run '$0 down' first"
  teardown=1
  up "$@"
  smoke
}

cmd=${1:-}
shift || true
case "$cmd" in
  up | run | chaos) "$cmd" "$@" ;;
  smoke | uplink | debug | down) "$cmd" ;;
  *) sed -n '2,33p' "$0" >&2; exit 2 ;;
esac
