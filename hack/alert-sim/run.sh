#!/usr/bin/env bash
# Runs every alert-sim scenario in promtool and vmalert-tool (3.0 scenarios against the chart's rules,
# rendered per resolution, 2.5.2 scenarios against baseline/rules-2.5.2.yaml),
# prints one row per scenario and exits non-zero on any mismatch (pending scenarios report XFAIL).
#   hack/alert-sim/run.sh [-k SUBSTR] [-j N] [--slow] [--shard K/N] [-v] [--oracle episodes] [--json FILE] [SCENARIO|DIR ...]
# PYTHON: interpreter with PyYAML (python3). VMALERT_TOOL: vmalert-tool binary (else PATH).
# PROMTOOL: promtool (else PATH). ENGINES: prometheus,vmalert. ALERT_SIM_OUT: hack/alert-sim/out.
# ALERT_SIM_ORACLE: tolerance (default) or episodes, as --oracle.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
py=${PYTHON:-python3}
out=${ALERT_SIM_OUT:-$here/out}

if ! "$py" -c 'import yaml' 2>/dev/null; then
  echo "$py cannot import yaml: set PYTHON to an interpreter with PyYAML" >&2
  exit 2
fi
mkdir -p "$out"
# model 3.0 scenarios run against the chart rendered for each one's resolution, evaluation interval
# and checkers; model 2.5.2 scenarios calibrate the model: they keep the rules 2.5.2 shipped, frozen
# in baseline/.
exec "$py" "$here/gen.py" run --chart "$root/charts/kconmon-ng" --out "$out" \
  --rules-for "2.5.2=$here/baseline/rules-2.5.2.yaml" --engines "${ENGINES:-prometheus,vmalert}" "$@"
