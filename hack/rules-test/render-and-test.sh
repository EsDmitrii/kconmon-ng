#!/usr/bin/env bash
# Renders the chart's PrometheusRule with every alert enabled and runs its unit tests against
# synthetic series in promtool and in vmalert-tool. Catches expressions that fail only at evaluation
# time ("vector cannot contain metrics with the same labelset"), which helm template and promtool
# check never see, and expressions MetricsQL evaluates differently from PromQL. lint.py checks the
# same render for what neither engine rejects (lint.py --help lists the checks).
# The render is the one the tests' windows are written for: prometheusRule.resolution 15s (a 1m fast
# window), evaluationInterval 30s, slowInterval 5m; the script fails first if it does not hold the
# four 3.0 groups with those intervals.
# tests-30/*.yaml, the 3.0 rule tests, are written once in promtool's format; vmflavour.py derives
# their vmalert-tool flavour. tests-30-nodes/*.yaml are the same against a render with the group alerts
# off. tests.yaml (both engines) and tests-promtool.yaml (promtool only, its
# expectations print $value) cover the 2.5.2 rules 3.0.0 has not replaced yet.
# VMALERT_TOOL: vmalert-tool binary (else PATH).
set -euo pipefail
cd "$(dirname "$0")/../.."
vmalert_tool=${VMALERT_TOOL:-vmalert-tool}
if ! command -v "$vmalert_tool" >/dev/null; then
  echo "vmalert-tool not found: set VMALERT_TOOL or put it on PATH" >&2
  exit 2
fi
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT

# Prints the rule groups the chart at $1 renders with prometheusRule.enabled and any extra flags.
render_rules() {
  local chart=$1; shift
  helm template "$chart" --set prometheusRule.enabled=true "$@" | python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d and d.get("kind") == "PrometheusRule"]
if not docs:
    sys.exit("no PrometheusRule rendered")
print(yaml.safe_dump({"groups": [g for d in docs for g in d["spec"]["groups"]]}))'
}

# The external-agent ScrapeConfig runs under a custom job name that lacks "agent-external", so
# KconmonAgentNotReporting must cover it as well as the default and plain-Prometheus jobs.
render_rules charts/kconmon-ng \
  --set prometheusRule.resolution=15s \
  --set prometheusRule.externalAgentDown.enabled=true \
  --set controller.externalGateway.enabled=true \
  --set controller.externalGateway.tls.secretName=gw-tls \
  --set controller.externalGateway.bootstrapToken.secretName=gw-token \
  --set scrapeConfig.externalAgents.enabled=true \
  --set scrapeConfig.externalAgents.jobName=bare.hosts \
  > "$tmp/rules.yaml"

python3 - "$tmp/rules.yaml" "$tmp/nu-rules.yaml" "$tmp/baseline-rules.yaml" "$tmp/cluster-count-rules.yaml" "$tmp/degraded-rules.yaml" "$tmp/external-window-rules.yaml" "$tmp/tcp-wide-rules.yaml" "$tmp/uplink-rules.yaml" "$tmp/owner-rules.yaml" <<'PY'
import sys, yaml
groups = yaml.safe_load(open(sys.argv[1]))["groups"]
got = [(g.get("name"), g.get("interval")) for g in groups]
want = [("kconmon-verdicts", "30s"), ("kconmon-records", "30s"), ("kconmon-alerts", "30s"), ("kconmon-slow", "5m")]
if got != want:
    sys.exit(f"rule groups (name, interval) are {got}, want {want}")
print(f"rule groups: {', '.join(f'{n} every {i}' for n, i in got)}")
# Feed the alert synthetic verdicts and owners without rewriting them on every evaluation.
nu, = (r for g in groups for r in g["rules"] if r.get("alert") == "NodesUnreachable")
nu["annotations"] = {key: nu["annotations"][key] for key in ("nodes", "summary")}
with open(sys.argv[2], "w") as out:
    yaml.safe_dump({"groups": [{"name": "kconmon-alerts", "rules": [nu, {"record": "test:nu_condition", "expr": nu["expr"]}]}]}, out)
# Observe the expression at each tick, including one-tick reentries hidden by for.
degraded, = (r.copy() for g in groups for r in g["rules"] if r.get("alert") == "NodeNetworkDegraded")
degraded.pop("annotations", None)
degraded["for"] = "0s"
late, = (r["expr"] for g in groups for r in g["rules"] if r.get("alert") == "ClusterNetworkDegraded")
with open(sys.argv[5], "w") as out:
    rules = [degraded, {"record": "test:late", "expr": late}]
    yaml.safe_dump({"groups": [{"name": "kconmon-alerts", "rules": rules}]}, out)
# Supply fast loss directly so the hourly samples have known coverage.
baseline, = (r for g in groups for r in g["rules"] if r.get("record") == "kconmon:pair_loss:baseline7d")
with open(sys.argv[3], "w") as out:
    yaml.safe_dump({"groups": [{"name": "kconmon-slow", "interval": "5m", "rules": [baseline]}]}, out)
# Inspect the rendered ratio before thresholding, and the alert before its for.
healthy, = (r["expr"] for g in groups for r in g["rules"] if r.get("record") == "kconmon:external_healthy:time")
check, = (r["expr"] for g in groups for r in g["rules"] if r.get("alert") == "ExternalChecksFailing")
ratio = healthy.split("*(", 1)[1].rsplit("<=", 1)[0].strip()
external = [{"record": "test:ratio", "expr": ratio}, {"record": "test:carry", "expr": check}]
with open(sys.argv[6], "w") as out:
    yaml.safe_dump({"groups": [{"name": "test", "rules": external}]}, out)
# Keep the raw TCP policy samples when the evaluation interval changes.
kau, = (r for g in groups for r in g["rules"] if r.get("record") == "kconmon:agent_unresponsive:bool")
with open(sys.argv[7], "w") as out:
    yaml.safe_dump({"groups": [{"name": "kconmon-records", "rules": [kau]}]}, out)
# Drive process restarts independently of the measured uplink loss.
uplink, = (r for g in groups for r in g["rules"] if r.get("record") == "kconmon:uplink_degraded:bool")
with open(sys.argv[8], "w") as out:
    yaml.safe_dump({"groups": [{"name": "kconmon-records", "rules": [uplink]}]}, out)
# Read the prior owner as an input so that only this evaluation is under test.
owner, = (r["expr"] for g in groups for r in g["rules"] if r.get("record") == "kconmon:node_owner:state")
with open(sys.argv[9], "w") as out:
    yaml.safe_dump({"groups": [{"name": "test", "rules": [{"record": "test:node_owner", "expr": owner}]}]}, out)
# Feed pair verdicts directly so a missing pair is distinct from a measured zero.
cluster_n, = (r for g in groups for r in g["rules"] if r.get("record") == "kconmon:cluster_nodes:count")
dns, = (r["expr"] for g in groups for r in g["rules"] if r.get("alert") == "DNSFailingClusterWide")
dns_count = {"record": "test:dns_cluster", "expr": dns}
zone = [r for g in groups for r in g["rules"]
        if r.get("record") in ("kconmon:zone_split:bool", "kconmon:zone_split_hold:bool")]
with open(sys.argv[4], "w") as out:
    yaml.safe_dump({"groups": [{"name": "kconmon-records", "rules": [cluster_n, dns_count] + zone}]}, out)
PY

for t in tests tests-promtool; do
  sed "s|RULES_FILE|$tmp/rules.yaml|" "hack/rules-test/$t.yaml" > "$tmp/$t.yaml"
done
shopt -s nullglob
tests30=(hack/rules-test/tests-30/*.yaml)
prom_files=("$tmp/tests.yaml" "$tmp/tests-promtool.yaml")
vm_files=(--files "$tmp/tests.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/nu-rules.yaml" --out "$tmp/nu" hack/rules-test/nu-gap.yaml >/dev/null
prom_files+=("$tmp/nu/nu-gap.promtool.yaml")
vm_files+=(--files "$tmp/nu/nu-gap.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/degraded-rules.yaml" --out "$tmp/degraded" hack/rules-test/degraded-gap.yaml >/dev/null
prom_files+=("$tmp/degraded/degraded-gap.promtool.yaml")
vm_files+=(--files "$tmp/degraded/degraded-gap.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/baseline-rules.yaml" --out "$tmp/baseline" hack/rules-test/first-hour.yaml >/dev/null
prom_files+=("$tmp/baseline/first-hour.promtool.yaml")
vm_files+=(--files "$tmp/baseline/first-hour.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/external-window-rules.yaml" --out "$tmp/external" hack/rules-test/external-window.yaml >/dev/null
prom_files+=("$tmp/external/external-window.promtool.yaml")
vm_files+=(--files "$tmp/external/external-window.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/tcp-wide-rules.yaml" --out "$tmp/tcp-wide" hack/rules-test/tcp-wide-step.yaml >/dev/null
prom_files+=("$tmp/tcp-wide/tcp-wide-step.promtool.yaml")
vm_files+=(--files "$tmp/tcp-wide/tcp-wide-step.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/uplink-rules.yaml" --out "$tmp/uplink" hack/rules-test/uplink-restart.yaml >/dev/null
prom_files+=("$tmp/uplink/uplink-restart.promtool.yaml")
vm_files+=(--files "$tmp/uplink/uplink-restart.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/cluster-count-rules.yaml" --out "$tmp/cluster" hack/rules-test/cluster-count.yaml >/dev/null
prom_files+=("$tmp/cluster/cluster-count.promtool.yaml")
vm_files+=(--files "$tmp/cluster/cluster-count.vmalert.yaml")
if ((${#tests30[@]})); then
  while read -r prom && read -r vm; do
    prom_files+=("$prom")
    vm_files+=(--files "$vm")
  done < <(python3 hack/rules-test/vmflavour.py --rules "$tmp/rules.yaml" --out "$tmp/30" "${tests30[@]}")
fi
# tests-30-nodes/*.yaml test the node alerts alone: with the group alerts off nothing collapses them,
# so a test can show several nodes meeting the node conditions at once.
render_rules charts/kconmon-ng --set prometheusRule.resolution=15s --set prometheusRule.nodesUnreachable.enabled=false \
  --set prometheusRule.clusterNetworkDown.enabled=false --set prometheusRule.zonePartition.enabled=false \
  > "$tmp/rules-nodes.yaml"
tests30nodes=(hack/rules-test/tests-30-nodes/*.yaml)
if ((${#tests30nodes[@]})); then
  while read -r prom && read -r vm; do
    prom_files+=("$prom")
    vm_files+=(--files "$vm")
  done < <(python3 hack/rules-test/vmflavour.py --rules "$tmp/rules-nodes.yaml" --out "$tmp/30-nodes" "${tests30nodes[@]}")
fi
# tests-30-console*/ test the console's own alerts, which render with the console: at the 15s and the
# 60s resolution, with every for at its default and at its minimum (0s; KconmonConsoleStoreErrors refuses
# less than its window + 1m). They run against those
# alerts and their own kconmon:console_* records alone: their inputs hold kconmon:node_down:bool as a series, and the rest of the render would
# only add evaluation time over their hour of samples. The lint below reads the whole render.
console_for0=()
for k in kconmonConsoleDown kconmonConsoleIngesterDisconnected kconmonConsoleWebhookDeliveryFailing; do
  console_for0+=(--set "prometheusRule.$k.for=0s")
done
console_for0+=(--set prometheusRule.kconmonConsoleStoreErrors.for=6m)
for spec in "tests-30-console 15s" "tests-30-console-1m 1m" "tests-30-console-for0 15s for0" "tests-30-console-1m-for0 1m for0"; do
  read -r dir res for0 <<<"$spec"
  files=(hack/rules-test/"$dir"/*.yaml)
  ((${#files[@]})) || continue
  extra=()
  [[ -n ${for0:-} ]] && extra=("${console_for0[@]}")
  render_rules charts/kconmon-ng --set prometheusRule.resolution="$res" --set console.enabled=true --set serviceMonitor.enabled=true "${extra[@]}" > "$tmp/rules-$dir.yaml"
  python3 - "$tmp/rules-$dir.yaml" > "$tmp/rules-$dir-only.yaml" <<'PY'
import sys, yaml
groups = yaml.safe_load(open(sys.argv[1]))["groups"]
print(yaml.safe_dump({"groups": [dict(g, rules=[r for r in g["rules"] if r.get("alert", "").startswith("KconmonConsole")
                                                or r.get("record", "").startswith("kconmon:console_")])
                                 for g in groups if g["name"] in ("kconmon-alerts", "kconmon-records")]}))
PY
  while read -r prom && read -r vm; do
    prom_files+=("$prom")
    vm_files+=(--files "$vm")
  done < <(python3 hack/rules-test/vmflavour.py --rules "$tmp/rules-$dir-only.yaml" --out "$tmp/$dir" "${files[@]}")
done
# tests-30-agent/ tests KconmonAgentStarved and KconmonExternalAgentDown at the 15s and the 60s resolution,
# against their counted and _fleet records and the two alerts alone: the inputs hold the per-node records
# those read, with a hole where rule evaluation stopped, which no engine can produce by itself.
agent_tests=(hack/rules-test/tests-30-agent/*.yaml)
for res in 15s 1m; do
  ((${#agent_tests[@]})) || break
  render_rules charts/kconmon-ng --set prometheusRule.resolution="$res" > "$tmp/rules-agent-$res.yaml"
  python3 - "$tmp/rules-agent-$res.yaml" > "$tmp/rules-agent-$res-only.yaml" <<'PY'
import re, sys, yaml
groups = yaml.safe_load(open(sys.argv[1]))["groups"]
def keep(r):
    return (r.get("alert") in ("KconmonAgentStarved", "KconmonExternalAgentDown")
            or re.fullmatch(r"kconmon:(agent_starved|external_agent_down)(_fleet)?:bool", r.get("record", "")))
# Use a test record to check both the fleet count and per-node labels on
# the exact tick of a transition, without filling holes in either input.
missing, = (r["expr"] for g in groups for r in g["rules"] if r.get("alert") == "KconmonAgentsMissing")
selected = [dict(g, rules=[r for r in g["rules"] if keep(r)])
            for g in groups if g["name"] in ("kconmon-alerts", "kconmon-records")]
selected.append({"name": "missing", "interval": "30s", "rules": [{"record": "test:missing", "expr": missing}]})
print(yaml.safe_dump({"groups": selected}))
PY
  while read -r prom && read -r vm; do
    prom_files+=("$prom")
    vm_files+=(--files "$vm")
  done < <(python3 hack/rules-test/vmflavour.py --rules "$tmp/rules-agent-$res-only.yaml" --out "$tmp/agent-$res" "${agent_tests[@]}")
done
# At 60s dedup only the minute ticks of the 30s render reach storage.
# Also test dense writes when a single prior evaluation suffices.
for duration in 1m 0s; do
  tick=1m
  if [[ $duration == 0s ]]; then tick=30s; fi
  name=degraded-$duration
  render_rules charts/kconmon-ng --set prometheusRule.resolution=1m \
    --set prometheusRule.clusterNetworkDegraded.for="$duration" > "$tmp/$name.yaml"
  python3 - "$tmp/$name.yaml" "$tick" > "$tmp/$name-only.yaml" <<'PY'
import sys, yaml
names = {"kconmon:cluster_degraded:bool", "kconmon:cluster_degraded_hold:bool", "kconmon:node_degraded_owner:state"}
rules = [r for g in yaml.safe_load(open(sys.argv[1]))["groups"] for r in g["rules"] if r.get("record") in names]
assert len(rules) == len(names)
print(yaml.safe_dump({"groups": [{"name": "kconmon-records", "interval": sys.argv[2], "rules": rules}]}))
PY
  python3 hack/rules-test/vmflavour.py --rules "$tmp/$name-only.yaml" --out "$tmp/$name" "hack/rules-test/$name.yaml" >/dev/null
  prom_files+=("$tmp/$name/$name.promtool.yaml")
  vm_files+=(--files "$tmp/$name/$name.vmalert.yaml")
done
# The lint and both engines run even when one fails, so one CI run shows every divergence. The lint
# sizes the slow-record bound with the evaluation delay the render used, the chart default.
eval_delay=$(python3 -c 'import yaml; print(yaml.safe_load(open("charts/kconmon-ng/values.yaml"))["prometheusRule"]["evalDelay"])')
failed=()
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 15s "$tmp/rules.yaml" || failed+=(lint)
# The query-length check also runs on long renders: the user input in an expression is the prefix
# (every raw selector; the schema caps it at 44 characters), the agent fullname (the job regex, when it
# lacks "kconmon": a 63-character fullnameOverride) and the timings, whose windows print longer the
# more units they carry, with the hostNetwork branch of NodeNetworkDown. Two timings at default for
# values: 20s (1m20s, 5m40s) and 4m59s/4m59s, the longest of resolution and evaluationInterval in
# whole seconds up to 5m. Longer timings (hours, milliseconds, long for values) print longer still and
# are not linted; the 512 bytes under vmselect's limit are their margin.
longest_fullname=network-monitor-$(printf 'x%.0s' $(seq 47))
long_render=(--set agent.hostNetwork=true --set config.metricsPrefix=kconmon_ng_long_prefix_of_forty_four_chars_x
  --set fullnameOverride="$longest_fullname")
render_rules charts/kconmon-ng --set prometheusRule.resolution=20s "${long_render[@]}" > "$tmp/rules-long-prefix.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 20s "$tmp/rules-long-prefix.yaml" || failed+=(lint-long-prefix)
render_rules charts/kconmon-ng --set prometheusRule.resolution=4m59s --set prometheusRule.evaluationInterval=4m59s \
  "${long_render[@]}" > "$tmp/rules-long-timing.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 4m59s "$tmp/rules-long-timing.yaml" || failed+=(lint-long-timing)
# At R60 the loss rule also reads raw counters and agent selectors. Exercise both
# record clocks with the longest supported names and the normal lint margin.
render_rules charts/kconmon-ng --set prometheusRule.resolution=1m "${long_render[@]}" > "$tmp/rules-long-minute.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 1m "$tmp/rules-long-minute.yaml" || failed+=(lint-long-minute)
render_rules charts/kconmon-ng --set prometheusRule.resolution=1m "${long_render[@]}" \
  --set prometheusRule.clusterNetworkDown.enabled=false --set prometheusRule.nodesUnreachable.enabled=false \
  > "$tmp/rules-long-minute-fallback.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 1m "$tmp/rules-long-minute-fallback.yaml" || failed+=(lint-long-minute-fallback)
# The raw record of an upper alert and the uplink hold must survive a
# dedup interval longer than their own hold, even on a faster alert clock.
render_rules charts/kconmon-ng --set prometheusRule.resolution=3m --set prometheusRule.evaluationInterval=30s > "$tmp/rules-coarse.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 3m "$tmp/rules-coarse.yaml" || failed+=(lint-coarse)
# Long selectors, host-network reachability and a coarse scrape must fit
# together. Include the faster, non-dividing evaluation clock.
render_rules charts/kconmon-ng --set prometheusRule.resolution=2m59s --set prometheusRule.evaluationInterval=59s \
  "${long_render[@]}" > "$tmp/rules-long-host.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 2m59s "$tmp/rules-long-host.yaml" || failed+=(lint-long-host)
render_rules charts/kconmon-ng --set prometheusRule.resolution=3m --set prometheusRule.evaluationInterval=30s \
  --set agent.hostNetwork=true > "$tmp/rules-host.yaml"
python3 hack/rules-test/host_network.py "$tmp/rules-host.yaml" "$tmp/host"
python3 hack/rules-test/vmflavour.py --rules "$tmp/host/rules.yaml" --out "$tmp/host" "$tmp/host/host.yaml" >/dev/null
prom_files+=("$tmp/host/host.promtool.yaml")
vm_files+=(--files "$tmp/host/host.vmalert.yaml")
# Non-integral buckets alternate between short and long reads. Exercise
# both sides of the half-step and a seam exactly on it, on both engines.
for seconds in 40 45 50 100; do
  grid="$tmp/grid-$seconds"
  render_rules charts/kconmon-ng --set "prometheusRule.resolution=${seconds}s" \
    --set prometheusRule.evaluationInterval=30s > "$grid.yaml"
  python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution "${seconds}s" "$grid.yaml" || failed+=("lint-grid-$seconds")
  python3 hack/rules-test/episode_grid.py "$grid.yaml" "$grid" "$seconds" 30
  prom_files+=("$grid/edges.promtool.yaml")
  vm_files+=(--files "$grid/edges.vmalert.yaml")
done
# Windows, steps and offsets scale with the resolution (the episode edge reads up to two buckets of
# max(resolution, interval) back), so the 60s profile gets its own render and lint.
render_rules charts/kconmon-ng --set prometheusRule.resolution=1m > "$tmp/rules-1m.yaml"
python3 hack/rules-test/solo.py "$tmp/rules-1m.yaml" "$tmp/solo"
python3 hack/rules-test/vmflavour.py --rules "$tmp/solo/rules.yaml" --out "$tmp/solo" "$tmp/solo/solo.yaml" >/dev/null
prom_files+=("$tmp/solo/solo.promtool.yaml")
vm_files+=(--files "$tmp/solo/solo.vmalert.yaml")
# At one evaluation per scrape a hold can end before recovery is confirmed.
render_rules charts/kconmon-ng --set prometheusRule.resolution=1m --set prometheusRule.evaluationInterval=1m > "$tmp/rules-minute.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 1m "$tmp/rules-minute.yaml" || failed+=(lint-minute)
python3 hack/rules-test/solo-minute.py "$tmp/rules-minute.yaml" "$tmp/minute"
python3 hack/rules-test/vmflavour.py --rules "$tmp/minute/rules.yaml" --out "$tmp/minute" "$tmp/minute/minute.yaml" >/dev/null
prom_files+=("$tmp/minute/minute.promtool.yaml")
vm_files+=(--files "$tmp/minute/minute.vmalert.yaml")
python3 hack/rules-test/degraded-direction.py "$tmp/rules-1m.yaml" "$tmp/loss"
python3 hack/rules-test/vmflavour.py --rules "$tmp/loss/rules.yaml" --out "$tmp/loss" "$tmp/loss/loss.yaml" >/dev/null
prom_files+=("$tmp/loss/loss.promtool.yaml")
vm_files+=(--files "$tmp/loss/loss.vmalert.yaml")
python3 hack/rules-test/degraded-repeat.py "$tmp/rules-1m.yaml" "$tmp/repeat"
python3 hack/rules-test/vmflavour.py --rules "$tmp/repeat/rules.yaml" --out "$tmp/repeat" "$tmp/repeat/repeat.yaml" >/dev/null
prom_files+=("$tmp/repeat/repeat.promtool.yaml")
vm_files+=(--files "$tmp/repeat/repeat.vmalert.yaml")
python3 hack/rules-test/degraded-tail.py "$tmp/rules-1m.yaml" "$tmp/tail"
python3 hack/rules-test/vmflavour.py --rules "$tmp/tail/rules.yaml" --out "$tmp/tail" "$tmp/tail/tail.yaml" >/dev/null
prom_files+=("$tmp/tail/tail.promtool.yaml")
vm_files+=(--files "$tmp/tail/tail.vmalert.yaml")
python3 hack/rules-test/degraded-transfer.py "$tmp/rules-1m.yaml" "$tmp/transfer"
python3 hack/rules-test/vmflavour.py --rules "$tmp/transfer/rules.yaml" --out "$tmp/transfer" "$tmp/transfer/transfer.yaml" >/dev/null
prom_files+=("$tmp/transfer/transfer.promtool.yaml")
vm_files+=(--files "$tmp/transfer/transfer.vmalert.yaml")
python3 hack/rules-test/direction.py "$tmp/rules-1m.yaml" "$tmp/direction"
python3 hack/rules-test/vmflavour.py --rules "$tmp/direction/rules.yaml" --out "$tmp/direction" "$tmp/direction/direction.yaml" "$tmp/direction/direction-vm.yaml" >/dev/null
prom_files+=("$tmp/direction/direction.promtool.yaml")
vm_files+=(--files "$tmp/direction/direction-vm.vmalert.yaml")
python3 - "$tmp/rules-1m.yaml" > "$tmp/nu-window.yaml" <<'PY'
import sys, yaml
record, = (r for g in yaml.safe_load(open(sys.argv[1]))["groups"] for r in g["rules"]
           if r.get("record") == "kconmon:nodes_unreachable:bool")
print(yaml.safe_dump({"groups": [{"name": "kconmon-records", "rules": [record]}]}))
PY
python3 hack/rules-test/vmflavour.py --rules "$tmp/nu-window.yaml" --out "$tmp/nu60" hack/rules-test/nu-window.yaml >/dev/null
prom_files+=("$tmp/nu60/nu-window.promtool.yaml")
vm_files+=(--files "$tmp/nu60/nu-window.vmalert.yaml")
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 1m "$tmp/rules-1m.yaml" || failed+=(lint-1m)
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 1m "$tmp/degraded-1m.yaml" "$tmp/degraded-0s.yaml" || failed+=(lint-degraded-1m)
# The render guard: every alert block off alone, and the node alert pairs, at 15s and 1m, must parse in
# promtool and evaluate in both engines (offmatrix.py). An alert that is off must leave no term behind in
# the alerts that read its condition that parses only with it on.
python3 hack/rules-test/offmatrix.py || failed+=(off-matrix)
# The alert texts: the checks every alert meets today (text_lint.py has the standard).
python3 hack/rules-test/text_lint.py --check summary-count-names "$tmp/rules.yaml" "$tmp/rules-1m.yaml" || failed+=(text-lint)
# The console's alerts render only with the console: the test renders and a long one with it on.
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 15s "$tmp/rules-tests-30-console.yaml" || failed+=(lint-console)
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 1m "$tmp/rules-tests-30-console-1m.yaml" || failed+=(lint-console-1m)
render_rules charts/kconmon-ng --set prometheusRule.resolution=4m59s --set prometheusRule.evaluationInterval=4m59s \
  --set console.enabled=true --set serviceMonitor.enabled=true "${long_render[@]}" > "$tmp/rules-console-long.yaml"
python3 hack/rules-test/lint.py --eval-delay "$eval_delay" --resolution 4m59s "$tmp/rules-console-long.yaml" || failed+=(lint-console-long)
python3 - "$tmp/rules-long-prefix.yaml" "$tmp/rules-long-timing.yaml" <<'PY'
import sys, yaml
for path, what in zip(sys.argv[1:], ("20s", "4m59s/4m59s")):
    rules = [r for g in yaml.safe_load(open(path))["groups"] for r in g["rules"]]
    top = sorted(rules, key=lambda r: -len(r["expr"].encode()))[:3]
    print(f"longest expressions of the long render at {what}: " +
          ", ".join(f"{r.get('alert') or r.get('record')} {len(r['expr'].encode())} B" for r in top))
PY
python3 hack/rules-test/agent_gap.py "$tmp/rules.yaml" 15 > "$tmp/missing-15s.yaml"
python3 hack/rules-test/agent_gap.py "$tmp/rules-1m.yaml" 60 > "$tmp/missing-1m.yaml"
prom_files+=("$tmp/missing-15s.yaml" "$tmp/missing-1m.yaml")
# Offset the aligned grid so the new PMTU pair can arrive after the newest tick.
python3 - "$tmp/rules-1m.yaml" "$tmp/pmtu-window-rules.yaml" <<'PY'
import sys, yaml
sys.path.insert(0, "hack/alert-sim")
from gen import phase_shift
groups = yaml.safe_load(open(sys.argv[1]))["groups"]
zone, = (r for g in groups for r in g["rules"] if r.get("record") == "kconmon:pmtu_zone_blackhole:ratio")
zone["expr"] = phase_shift(zone["expr"], 21)
with open(sys.argv[2], "w") as out:
    yaml.safe_dump({"groups": [{"name": "pmtu-window", "rules": [zone]}]}, out)
PY
python3 hack/rules-test/vmflavour.py --rules "$tmp/pmtu-window-rules.yaml" --out "$tmp/pmtu" hack/rules-test/pmtu-window.yaml >/dev/null
prom_files+=("$tmp/pmtu/pmtu-window.promtool.yaml")
vm_files+=(--files "$tmp/pmtu/pmtu-window.vmalert.yaml")
python3 hack/rules-test/pmtu-threshold.py "$tmp/rules-1m.yaml" "$tmp/pmtu"
prom_files+=("$tmp/pmtu/threshold.promtool.yaml")
vm_files+=(--files "$tmp/pmtu/threshold.vmalert.yaml")
# Feed the real source median a pre-gap verdict and individual probe counters.
# A test-only chart avoids having production rules overwrite these inputs.
cp -R charts/kconmon-ng "$tmp/chart-recovery"
cat > "$tmp/chart-recovery/templates/test-recovery.yaml" <<'YAML'
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: test-recovery
spec:
  groups:
    - name: tcp-recovery
      rules:
        - record: test:source_median
          expr: |-
            {{- include "kconmon-ng.group.sourceFail" (list .) | nindent 12 }}
YAML
helm template "$tmp/chart-recovery" --set prometheusRule.enabled=true --set prometheusRule.resolution=1m \
  --show-only templates/test-recovery.yaml > "$tmp/tcp-recovery-rules.yaml"
python3 hack/rules-test/vmflavour.py --rules "$tmp/tcp-recovery-rules.yaml" --out "$tmp/tcp-recovery" hack/rules-test/tcp-recovery.yaml >/dev/null
prom_files+=("$tmp/tcp-recovery/tcp-recovery.promtool.yaml")
vm_files+=(--files "$tmp/tcp-recovery/tcp-recovery.vmalert.yaml")
# A fresh endpoint verdict can arrive after the newest aligned pair tick.
python3 - "$tmp/rules-1m.yaml" > "$tmp/pair-gap-rules.yaml" <<'PY'
import sys, yaml
sys.path.insert(0, "hack/alert-sim")
from gen import phase_shift
groups = yaml.safe_load(open(sys.argv[1]))["groups"]
pair, = (r for g in groups for r in g["rules"] if r.get("alert") == "PairNetworkDown")
rule = {"record": "test:pair_gap", "expr": phase_shift(pair["expr"], 21)}
print(yaml.safe_dump({"groups": [{"name": "pair-gap", "rules": [rule]}]}))
PY
python3 hack/rules-test/vmflavour.py --rules "$tmp/pair-gap-rules.yaml" --out "$tmp/pair-gap" hack/rules-test/pair-gap.yaml >/dev/null
prom_files+=("$tmp/pair-gap/pair-gap.promtool.yaml")
vm_files+=(--files "$tmp/pair-gap/pair-gap.vmalert.yaml")
python3 hack/rules-test/vmflavour.py --rules "$tmp/owner-rules.yaml" --out "$tmp/owner" hack/rules-test/node-owner.yaml >/dev/null
prom_files+=("$tmp/owner/node-owner.promtool.yaml")
vm_files+=(--files "$tmp/owner/node-owner.vmalert.yaml")
# Feed pre-cut reverse verdicts and recovery counters to the 60s zone rules.
dir="$tmp/zone-gap"
python3 hack/rules-test/zone_gap.py "$tmp/rules-1m.yaml" "$dir"
python3 hack/rules-test/vmflavour.py --rules "$dir/rules.yaml" --out "$dir/out" "$dir/zone-gap.yaml" >/dev/null
prom_files+=("$dir/out/zone-gap.promtool.yaml")
vm_files+=(--files "$dir/out/zone-gap.vmalert.yaml")
# Give NodeLost uninterrupted controller facts while its recording group stalls.
for minimum in 2 3 0; do
  dir="$tmp/node-gap-$minimum"
  rules="$tmp/rules-1m.yaml"
  if [[ $minimum != 2 ]]; then
    setting=prometheusRule.nodesUnreachable.minNodes=$minimum
    if [[ $minimum == 0 ]]; then
      setting=prometheusRule.nodesUnreachable.enabled=false
    fi
    rules="$tmp/rules-node-gap-$minimum.yaml"
    render_rules charts/kconmon-ng --set prometheusRule.resolution=1m --set "$setting" > "$rules"
  fi
  python3 hack/rules-test/node_gap.py "$rules" "$dir" "$minimum"
  python3 hack/rules-test/vmflavour.py --rules "$dir/rules.yaml" --out "$dir/out" "$dir/node-gap.yaml" >/dev/null
  prom_files+=("$dir/out/node-gap.promtool.yaml")
  vm_files+=(--files "$dir/out/node-gap.vmalert.yaml")
done
python3 hack/rules-test/verdict-fallback.py "$tmp/rules-1m.yaml" "$tmp/fallback"
prom_files+=("$tmp/fallback/fallback.yaml")
promtool test rules "${prom_files[@]}" || failed+=(promtool)
"$vmalert_tool" unittest --disableAlertgroupLabel "${vm_files[@]}" || failed+=(vmalert-tool)
if ((${#failed[@]})); then
  echo "rule tests failed in: ${failed[*]}" >&2
  exit 1
fi

# `helm upgrade --reuse-values` renders the new templates over the OLD release's values: helm takes
# the old release's coalesced values as the chart's defaults, so a key added since is absent and a
# default changed since keeps its old value. Emulated with the 2.5.2 values.yaml, frozen beside the
# 2.5.2 rules: the render must refuse kconmonAgentsMissing.for 10m with its upgrade text, and once that
# is set as the text says it must differ from a fresh install by exactly reuse-2.5.2.expected (rule,
# field). Both renders take the resolution from the ServiceMonitor, as a release from before
# prometheusRule.resolution does.
cp -R charts/kconmon-ng "$tmp/chart-reuse"
cp hack/alert-sim/baseline/values-2.5.2.yaml "$tmp/chart-reuse/values.yaml"
if refusal=$(render_rules "$tmp/chart-reuse" --set serviceMonitor.enabled=true 2>&1); then
  echo "a render over the 2.5.2 values went through: the kconmonAgentsMissing.for refusal is gone" >&2
  exit 1
fi
if ! grep -q 'prometheusRule.kconmonAgentsMissing.for (10m) is above' <<<"$refusal"; then
  echo "a render over the 2.5.2 values failed for another reason:" >&2
  echo "$refusal" >&2
  exit 1
fi
reuse_fix=(--set prometheusRule.kconmonAgentsMissing.for=1m)
rule_diff() {
  python3 - "$@" <<'PY'
import sys, yaml
def rules(path):
    out = {}
    for g in yaml.safe_load(open(path))["groups"]:
        for r in g["rules"]:
            k = f"alert {r['alert']}" if "alert" in r else f"record {r['record']}"
            n = 1
            while (k if n == 1 else f"{k}#{n}") in out:
                n += 1
            out[k if n == 1 else f"{k}#{n}"] = r
    return out
fresh, reuse = rules(sys.argv[1]), rules(sys.argv[2])
for k in sorted(set(fresh) | set(reuse)):
    if k not in reuse or k not in fresh:
        print(f"{k}: {'missing' if k not in reuse else 'added'}")
        continue
    for f in sorted(set(fresh[k]) | set(reuse[k])):
        a, b = fresh[k].get(f), reuse[k].get(f)
        if isinstance(a, dict) and isinstance(b, dict):
            print("".join(f"{k}: {f}.{x}\n" for x in sorted(set(a) | set(b)) if a.get(x) != b.get(x)), end="")
        elif a != b:
            print(f"{k}: {f}")
PY
}
for console in false true; do
  render_rules charts/kconmon-ng --set serviceMonitor.enabled=true --set console.enabled=$console > "$tmp/rules-fresh.yaml"
  render_rules "$tmp/chart-reuse" --set serviceMonitor.enabled=true --set console.enabled=$console "${reuse_fix[@]}" \
    > "$tmp/rules-reuse.yaml"
  if ! diff -u <(grep -v "^#" hack/rules-test/reuse-2.5.2.expected) <(rule_diff "$tmp/rules-fresh.yaml" "$tmp/rules-reuse.yaml"); then
    echo "rules rendered over the 2.5.2 values (console $console) differ from a fresh install other than" \
      "hack/rules-test/reuse-2.5.2.expected says: a --reuse-values upgrade would change them" >&2
    exit 1
  fi
  # With matching topology the clean-mesh expressions must match exactly.
  # A reused sparse chart lacks probersPerNode and must infer six.
  for plan in full sparse; do
    flags=(--set serviceMonitor.enabled=true --set "console.enabled=$console" --set "topology.mode=$plan")
    render_rules charts/kconmon-ng "${flags[@]}" --set topology.sparse.autoThreshold=0 > "$tmp/matched-fresh.yaml"
    render_rules "$tmp/chart-reuse" "${flags[@]}" "${reuse_fix[@]}" > "$tmp/matched-reuse.yaml"
    rule_diff "$tmp/matched-fresh.yaml" "$tmp/matched-reuse.yaml" > "$tmp/matched.diff"
    diff -u <(grep -vE '^#|^alert NodeNetworkDegraded: expr$' hack/rules-test/reuse-2.5.2.expected) "$tmp/matched.diff"
  done
  echo "reuse-values render over the 2.5.2 values (console $console): only the expected differences"
done
