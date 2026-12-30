#!/usr/bin/env bash
# The hand-over gate (process-redesign.md 2.5): hack/gate.sh TASK BASE [--tier1] [--keep] [--step L1[,L2]].
# No green gate, no review. Steps and outputs: hack/gate.py --help.
# PYTHON: interpreter with PyYAML. VMALERT_TOOL: vmalert-tool. GATE_PERSIST, GATE_SDD, GATE_JOBS: see gate.py.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
py=${PYTHON:-python3}
export GOMAXPROCS=${GOMAXPROCS:-2}
exec nice -n 10 "$py" "$here/gate.py" "$@"
