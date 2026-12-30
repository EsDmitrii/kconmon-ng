# Contributing to kconmon-ng

Thanks for your interest in contributing. This document covers how to build, test, and submit changes.

## Prerequisites

- Go 1.26 or newer
- Docker (for building images and running E2E tests)
- Helm 3.14+
- Minikube (for local E2E testing)

## Building

```bash
# Build the agent, controller and console binaries into bin/
make build
```

The console embeds the web UI from `internal/console/ui/dist`. A plain
`cd web && npm run build` resets `dist/index.html` to the tracked placeholder
afterwards and prints one line saying so. To embed a working UI in a local
console binary, build with `KCONMON_EMBED_BUILD=1 npm run build` and then
`make build-console`; git then shows `index.html` as modified, so do not
commit it. `npm test`, vitest and `npm run dev` leave `dist` alone.

### Regenerating Console API types

After changing `docs/console-api.yaml`, regenerate and commit
`web/src/lib/api-types.ts`. With Node.js 24 and npm, run from the repository root.

```bash
npm ci --prefix web/tools/openapi
make openapi
```

With the generator dependencies installed, subsequent `make openapi` runs can
work offline. Run the install again when the generator lockfile changes.
CI regenerates the types and checks the committed file for differences.

## Testing

```bash
# Run unit tests
go test ./...

# Run tests with race detector and coverage
go test -race -coverprofile=coverage.txt -covermode=atomic ./...

# Run E2E tests (requires a cluster with kconmon-ng installed; see hack/README.md)
go test -tags=e2e -v ./e2e/...

# Fuzz the UDP packet parser and the external-check allowlist, one after the other, 30s each
make test-fuzz              # FUZZTIME=2m make test-fuzz for longer runs
```

## Local E2E Testing

See [hack/README.md](hack/README.md) for a full guide on running kconmon-ng locally with Minikube, Prometheus, and Grafana, including image builds, dashboard imports, and troubleshooting.

Quick version (the script also needs `openssl`, `python3`, `curl` and `lsof` on `PATH`):

```bash
./hack/local-test.sh up      # everything in one command
./hack/local-test.sh smoke   # re-run smoke tests
./hack/local-test.sh down    # tear down
```

### Rules stand on kind

Run `e2e/stand/stand.sh` in a disposable test environment. It builds the agent
and controller images from your working tree and creates a five-node kind
cluster across two zones. The control plane and `worker` are in zone-a. The
other three workers are in zone-b.

The stand installs one CNI, one or both metrics stacks, and the chart with
the 3.0 rules enabled. For each engine, `TestStand/rules` checks that all four
rule groups match the rendered chart, evaluate without errors, and fit
VictoriaMetrics' default `-search.maxQueryLen`. It also verifies that the
alert group can read the expected series. Look for `stand-eval` in the logs
for evaluation times and `stand-record` for series counts.

The metrics stack, CoreDNS and CNI operators run on the control plane. The
two controller replicas run on the control plane and `worker4`. Fault tests
can take down `worker`, `worker2` and `worker3` while keeping the observers up.

| `<cni>` | `<metrics>` | Engine and resolution |
|---|---|---|
| `cilium`, `calico` (IPIP) | `prometheus` | kube-prometheus-stack; the chart's ServiceMonitors at their 15s default, the PrometheusRule sized from them |
| | `vm` | VictoriaMetrics operator: vmagent at 60s, vmsingle with `-dedup.minScrapeInterval=60s`, vmalert on the VMRule the operator converts from the PrometheusRule; `prometheusRule.resolution: 60s` |
| | `both` | the two side by side: Prometheus as for `prometheus` on the release, vmalert as for `vm` on copies of its ServiceMonitors and PrometheusRule rendered at 60s (`kconmon-ng-*-60s`); each fault is then seen by both engines at once |

It needs docker, kind v0.33, helm, kubectl and Go. One stand runs at a time. A whole run takes 10 to 25 minutes: about 5 for the bring-up once the images are built, the rest waiting for the 5m slow group to evaluate twice and its records to appear.

```bash
e2e/stand/stand.sh run calico vm           # up, smoke, down; down also when a step fails
make e2e-stand CNI=cilium METRICS=prometheus

# Step by step, to look around in between:
e2e/stand/stand.sh up cilium vm
e2e/stand/stand.sh smoke
kubectl --kubeconfig "${TMPDIR:-/tmp}/kconmon-stand/kubeconfig" get pods -A
e2e/stand/stand.sh debug                   # pods, events, rule objects, engine logs
e2e/stand/stand.sh down
```

The stand keeps its kubeconfig, helm caches and logs in `KCONMON_STAND_DIR` (default `${TMPDIR:-/tmp}/kconmon-stand`) and passes that kubeconfig to every kubectl, helm and kind call, so your own kubeconfig is never read or changed. The kubectl cache (`KUBECACHEDIR`) lives there too, so throwaway kind clusters no longer grow `~/.kube/cache`, and `stand.sh down` removes it. `KCONMON_STAND_BUILD=0` skips the image build on a re-run.

The [stand job](.github/workflows/e2e.yaml) runs the four CNI and metrics combinations nightly on `main`, on pull requests with the `e2e` label and on manual runs with `stand` enabled. All four run the rules smoke test. Only the Prometheus leg for each CNI runs the uplink checks. The release workflow runs the main E2E suite and skips the stand matrix.

#### Fault scenarios

`stand.sh chaos <scenario>...` runs `TestStand/chaos` (`e2e/chaos_test.go`) on a stand that is up: each scenario injects one fault, checks that it bites, holds it, restores it and records every alert state change at each engine's own evaluation timestamps together with the raw samples of the inputs (node presence, agent scrapes, pair and node verdicts, group records). It asserts the firing set: the expected alert pages once within its window and resolves after the restore, and nothing else fires but what the scenario ignores Every run is a fast episode of its victims, and from three in 7d a node is flapping and NodeNetworkDown waits longer: a run starts only while every node has at most one, so recreate the stand when one reaches two; `NodeNetworkFlapping` is expected only for a node the run itself takes to three. `NodeNetworkLossChronic` is excused, with the condition in the record, only on a cluster younger than 24h whose faults, each with the 15 minutes after it, cover at least half of its life (its 24h median can then be the faults' own windows); anywhere else it fails the run. Alert states are read between two reads of the rules API and kept only when no rule evaluated in between, so each carries the evaluation that produced it; `e2e/stand/chaos-summary.py` checks every pending and firing evaluation against its `activeAt` and lists any that do not match. One JSON per run lands in `KCONMON_STAND_DIR/artifacts/chaos` (or `KCONMON_CHAOS_OUT`); `e2e/stand/chaos-summary.py <dir>` turns a set of them into per-event page lists and timing tables.

| Scenario | Fault (`e2e/chaos_faults_test.go`) | Expected |
|---|---|---|
| `hang-1`, `isolate-1`, `pause-1` | one worker: nothing answers (IPv4 and IPv6 DROP on eth0, then `docker pause`) / cut off whole, processes running / frozen, the kernel still answering | `NodeLost{node}` |
| `hang-2`, `hang-2-zone` | two workers, one per zone / both in zone-b | `NodesUnreachable` |
| `hang-3` | three workers, the cluster floor at five nodes | `ClusterNetworkDown` |
| `leader-hang` | the leader moved to `worker4`, then `worker4` hangs | `NodeLost{node}` |
| `podnet-1` | the node's encapsulated traffic dropped (Cilium VXLAN UDP 8472, Calico IPIP), node addresses untouched | `NodeNetworkDown{node}` |
| `ingress-1` | a NetworkPolicy lets only the scrape into the node's agent | `NodeNetworkDown{node}`, direction ingress |
| `zone` | every node drops the other zone's node addresses, both families (kind's kubelets reach the API server over IPv6); the leader pinned to the control plane | `ZonePartition`, zones listed |
| `zone-split-staged`, `zone-split-asym` | NetworkPolicies split the agents' probes by zone, one direction first and the other 30 s / 60 s later; nodes and the API stay up | `ZonePartition`, zones listed |
| `two-dead-staggered` | two workers hang 90 s apart, one per zone | `NodesUnreachable` (vmalert: known to page `NodeLost` first) |
| `hang-beside-a-stall` | one worker hangs, another stalls 90 s from +70 s (r1) or +100 s (r2) and resumes | `NodeLost{node}` of the dead one |
| `partial-cut-after-nnd` | NetworkPolicies cut the probes of `worker4` (no hang scenario but `leader-hang` touches it) to three of its four peers for 7 minutes, then to two for the rest of 32 | `NodeNetworkDown{node}`, may resolve while the cut holds |
| `two-ingress-agent-crash` | `ingress-1` on two workers, one per zone, for 20 minutes; one agent killed once at 10 minutes | `NodesUnreachable` |
| `vmalert-restart`, `vmalert-write-cut`, `prometheus-restart` | `ingress-1` on one worker, and 12 minutes in the engine is interrupted: vmalert restarted, its remote write cut, or Prometheus restarted | one `NodeNetworkDown{node}`, still firing after the interruption |
| `controller-rollout-hang` | one worker hangs and the controllers roll out ten minutes later | `NodeLost{node}` |
| `cordon-before-hang`, `cordon-after-hang` | maintenance: a cordon before the hang / ten minutes after it | none / `NodeLost{node}` |
| `zone-short` | a 3 minute two-zone split (the sustained one is `zone`) | `ZonePartition`, zones listed; optional: the split heals inside the alert's onset, so one page or none (resolved 1m30s at 15s or 3m30s at 60s after the repair, plus one evaluation), and nothing else may page |
| `bursty-loss` | five bursts of packet loss on one worker | `NodeNetworkDegraded{node}`; silence is accepted at 15s, at 60s one page 14m30s to 17m30s after the start, resolved 6m (15s) or 10m (60s) after the repair at the latest, plus one evaluation |
| `pair` | a pair cut both ways | `PairNetworkDown`, one series per pair labelled the 3.0 way (`source_node` is the name that sorts first in byte order) |
| `pmtu-1` | UDP above 1400 bytes black-holed from one node | `NodePathMTUBlackHole{node}` |
| `crashloop-1` | agent killed after each start | `KconmonAgentsMissing{node}`; the event waits until the victim has 15 minutes of controller node history (the alert's pod arm needs the node known for `podWindow`), so a fresh stand adds about 10 minutes |
| `overload-1` | agent cgroup throttled, a CPU quota without restarts | `KconmonAgentStarved{node}`, not `KconmonAgentUnresponsive` |
| `coredns` | CoreDNS at zero | `DNSFailingClusterWide`; vmalert and vmagent reach vmsingle by ClusterIP, so the event does not blind vmalert and measures kconmon's DNS alert, not the stand's resolver |
| `reboot-1` | cordon and graceful reboot | nothing |

```bash
e2e/stand/stand.sh up cilium both
e2e/stand/stand.sh chaos podnet-1 ingress-1 'hang-1*3' 'hang-3*3' zone    # hours: about 20 minutes a run
e2e/stand/chaos-summary.py "${TMPDIR:-/tmp}/kconmon-stand/artifacts/chaos"
```

Each run records the fault evidence, duration and first firing and inactive times per engine. An `optional` scenario allows silence at either resolution. `silentAt15` allows silence only at 15s. Both still check any alert that fires. A scenario can also specify how much node history to wait for (`known`).

The simulator's `to` marks the last firing evaluation. The stand checks the first inactive one, so it adds one evaluation interval to `clear15`, `clear60` or the default bound.

For `overload-1`, the stand confirms the quota in the agent's cgroup within two minutes. Two samples from the same process and cgroup must show an increase in throttled time and throttling in more than half of at least four active CPU periods. A successful `/readyz` request can occur between throttled periods.

On Prometheus at 15s, a CPU measurement can span the instant the quota is lifted. If `KconmonAgentStarved` clears late, the stand checks the raw CPU samples and the actual evaluation times of both rule groups. It accepts a continuous CPU recovery only if the alert clears on the first eligible evaluation within the 5s tolerance. Missing evidence leaves the failure in place.

By default, `TestChaosVerdictReplay` runs offline against the pair fixture in `e2e/testdata/replay/chaos`. Both Prometheus and vmalert must reproduce the stored passing verdicts.

To recheck saved runs, point the replay at the directory containing the `chaos` folder. In this mode, compare the stored and replayed verdicts in the output. A successful test command means the replay ran, even if a scenario still fails.

```bash
KCONMON_CHAOS_REJUDGE="${TMPDIR:-/tmp}/kconmon-stand/artifacts" \
  go test -tags=e2e -count=1 -v -run '^TestChaosVerdictReplay$' ./e2e
```

Every profile in `hack/alert-sim/scenarios/stand/` must pass the episode checks in both engines. CI rejects `known:`, `pending:`, ignored alerts and profiles restricted to one engine. If a replay disagrees with a stand run, compare the input timeline and rule evaluations before changing the simulator or rules.

#### On a remote server

`e2e/stand/remote.sh` runs any stand event on a remote Linux server; on a kernel without bpf and nf_tables (a Hetzner rescue system) it runs the stand inside a Debian 13 KVM guest. One command per server:

```bash
e2e/stand/remote.sh -F <ssh_config> <host> all <cni> <metrics> <event>...
```

`all` sets the server up, syncs `HEAD` of your checkout, brings the stand up, runs the events detached and polled (a dropped ssh connection loses nothing), takes it down and fetches the records to `remote-out/<host>/`. One stand runs per server, so fan events out as one server each.

#### Rule tooling

Helm Lint requires Chart checks and a complete alert matrix. Follow the [simulator CI instructions](hack/alert-sim/README.md#reproduce-the-ci-scenario-checks) to run a shard or the whole suite, including Prometheus server replays, exact P1 timings and the coverage check. Shard assignment uses measured costs, so use the same revision, shard count and flags as CI. When changing the pinned releases, check the hashes in `.github/actions/rule-tools/action.yml` and `hack/alert-sim/server_gate.py`.

Manual CI runs always recompute the full matrix. For a pull request or a push
to main, [the verifier](hack/ci/alert_reuse.py) compares the checkout directly
to the commit of a successful full main run. Only ordinary files in the
following set may differ.

- Go sources under `api/`, `cmd/` and `internal/`
- TypeScript, TSX, CSS and SVG under `web/src/` and `web/public/`, plus `web/index.html`
- Top-level `README.md` and `CONTRIBUTING.md`

An unrecognized change, symlink, submodule, incomplete history or API error
triggers a full run. The search follows up to eight first parents from the
checkout. A skipped matrix never counts as proof. The first run after
the seven-day window expires recomputes all profiles. The other jobs, including
Go tests and Chart checks, still run.

The rules have their own tooling under `hack/`: `hack/alert-sim` replays scenarios (it has test-only events and knobs such as `controller_cut`, `iptables.established`, `cluster.lease_handback` and `cluster.dead_endpoint` that no chart value or metric mirrors), `hack/render-matrix` audits the renders, `hack/rules-test/lint.py` also checks that a record a rule or annotation reads is rendered in the same output, and `hack/rules-perf` benchmarks the live rule groups.

Pod traffic does not cross the node's FORWARD chain under Cilium (its BPF datapath redirects between the pod and the tunnel device), so the faults match on eth0, where both CNIs' traffic between nodes passes. Run the `NodeNetworkDown` scenarios on fresh nodes: every node-down event counts as an episode, and from three in 7 days the alert holds a node's short episodes back.

## Linting

```bash
make lint
```

`make lint` runs the golangci-lint version CI pins; `.golangci.yml` turns on the `e2e` and `integration` build tags, so the E2E suite and the store, scheduler and cache integration tests are linted too, and a plain `golangci-lint run ./...` of your own picks them up.

## Go vulnerability checks

The PR and scheduled workflows run the same pinned `govulncheck` command.
To reproduce a finding, use the revision that failed and open the
[scheduled workflow](.github/workflows/govulncheck.yaml) for its scanner version.
Run the following from the module root, then run the workflow's install and scan commands.

```bash
goroot=$(go env GOROOT)
export PATH="$goroot/bin:$PATH"
go version
```

This keeps standard library discovery on the toolchain selected by `go.mod`,
even when the first Go binary on the original PATH was older. Record
`govulncheck -version` with the result to identify the vulnerability database snapshot.

## Pre-commit Hooks

The repository ships with a `.pre-commit-config.yaml` that runs formatting, linting, and hygiene checks before every commit. Install once, run forever.

**Install pre-commit and hook dependencies:**

```bash
# Install pre-commit (requires Python)
pip install pre-commit   # or: brew install pre-commit

# Install golangci-lint at the version CI runs (the one `make lint` reads from ci.yaml)
curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $(go env GOPATH)/bin $(make -s print-golangci-lint-version)

# Register the hooks in your local clone
pre-commit install
```

**Running manually:**

```bash
# Run all hooks against staged files
pre-commit run

# Run all hooks against every file in the repo
pre-commit run --all-files
```

Hooks that run on every commit:

| Hook | What it does |
|---|---|
| `trailing-whitespace` | Strips trailing whitespace |
| `end-of-file-fixer` | Ensures files end with a newline |
| `check-merge-conflict` | Blocks accidental merge conflict markers |
| `check-added-large-files` | Rejects files > 1 MB |
| `detect-private-key` | Blocks accidental secret commits |
| `goimports` | Formats Go code and organises imports |
| `golangci-lint --fix` | Runs all configured linters, auto-fixes where possible |
| `shellcheck` | Lints shell scripts in `hack/` |
| `yamllint` | Lints YAML files (workflows, Helm values, configs) |

CI re-runs lint even if you skip pre-commit locally, so code that reaches a PR will always be checked.

## Helm

```bash
# Lint the chart
helm lint charts/kconmon-ng

# Lint with custom values
helm lint charts/kconmon-ng -f charts/kconmon-ng/ci/minimal-values.yaml
```

## Documentation

The docs site at <https://esdmitrii.github.io/kconmon-ng/> is built with MkDocs Material from `docs/` and `mkdocs.yml`; the toolchain is pinned in `requirements-docs.txt`, and CI installs it from `.github/requirements-docs.lock` with `pip install --require-hashes`, which pins every transitive package by hash.

```bash
# Install the toolchain (a venv is a good idea) and preview at http://127.0.0.1:8000 with live reload
pip install --require-hashes -r .github/requirements-docs.lock && mkdocs serve

# The PR gate: --strict turns warnings (broken nav entries, bad snippet paths, dead links) into failures
mkdocs build --strict
```

`make docs-serve` and `make docs-build` wrap the same two commands; the Makefile build lands outside the repo, in `/tmp/kconmon-ng-site`, so no stray `site/` shows up in the tree. CI runs the strict build on every PR that touches `docs/**`, `mkdocs.yml`, `requirements-docs.txt`, the lock, the docs workflow, or `RELEASE_NOTES.md` and `charts/kconmon-ng/values.yaml`, which the site embeds, and a push to `main` deploys the site to GitHub Pages. Whoever edits `requirements-docs.txt` regenerates the lock with the `uv pip compile` command in its header; the docs job fails when a pin in `requirements-docs.txt` is missing from the lock.

Link to site pages, not to `docs/*.md` paths. `RELEASE_NOTES.md` is included on the site verbatim, so a repo-relative path like `docs/metrics.md` is dead text there; write `https://esdmitrii.github.io/kconmon-ng/metrics/` instead.

## Submitting a Pull Request

1. Fork the repository and create a branch from `main`.
2. Make your changes. Ensure tests pass and lint succeeds.
3. Run the full test suite locally if possible.
4. Open a PR against `main`. Describe your changes clearly.
5. For paths covered by [CI](.github/workflows/ci.yaml), the PR runs lint, tests, build and Helm validation, a GoReleaser snapshot and builds of the root `Dockerfile` and `Dockerfile.console`. Adding the `e2e` label triggers the main E2E suite and the stand matrix. Both run again when a labelled PR gets new commits or reopens.
6. Address any review feedback.

## Release Process

Wait for the CI push on main to succeed, then tag that exact commit. For seven days
from the start of a full main run, the release workflow can reuse its alert matrix.
The verifier requires a successful main push on the exact tagged commit. If
that push reused results, the verifier independently checks the original
full run and compares its inputs with the tag. It requires all 18 scenario jobs,
their test steps and Helm Lint to have passed in the same attempt. An older or
incomplete run, a different commit, a manual run or an API error cannot supply
that proof. If proof is missing, CI runs the full matrix on the tag.
All other CI jobs, including Chart checks, still run. The job summary links
the main run when its results are used.

Releases are created when tags matching `v*` are pushed. The release workflow runs CI, then builds binaries and images, pushes the images by digest and creates a draft GitHub release. E2E then runs on kind against those exact images: every leg, including one with `networkPolicy.enabled=true` that kindnet enforces, which asserts refused flows (a port the ingress rules do not name, an agent egress no rule names) as well as allowed ones and runs the chart's `helm test` under those policies, and any skipped test or a `-run` that matched nothing fails it. Only after E2E passes does the publish job push the Helm chart to GHCR, publish the draft release and, for the newest stable tag only, move `:latest` and the GitHub Latest badge and open the krew-index bump PR. A failed E2E leaves the versioned images with no chart, `:latest` or published release pointing at them. The publish and krew jobs run one at a time per repository, so two stable tags in flight cannot both count as newest. GitHub keeps one pending run per group: a third tag queued behind a pending publish cancels that pending one, and its publish job then needs a re-run.

Before tagging, run [Release dry run](.github/workflows/release-dry-run.yaml) with
`workflow_dispatch`. Leave the version empty to use the chart version, or set a
prerelease version to check the Artifact Hub annotation. The workflow uses a
read-only token and skips publication and signing. It builds a GoReleaser snapshot
with SBOMs, builds the console for both platforms, checks the ELF binaries and
renders the Krew manifest. It also checks the packaged chart's version and
`appVersion`, then renders the archive with defaults and with Prometheus rules
enabled at 15s resolution.

The draft job checks that every binary in the published images is a static ELF
for its platform. It attaches SLSA build provenance to all three images and to
each file in `checksums.txt`. See [Verify a release](https://esdmitrii.github.io/kconmon-ng/operations/verify-a-release/)
for verification commands.
