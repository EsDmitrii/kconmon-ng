# alert-sim: scenario simulator for the built-in alert rules

`hack/alert-sim` turns a scenario (a cluster, a timeline of failures and the alerts that must fire)
into the series a TSDB would hold, writes a promtool and a vmalert-tool rule test from it and runs
both: `model: 3.0` scenarios against the chart's rendered rules, `model: 2.5.2` scenarios against the
frozen 2.5.2 rules in `baseline/` (the model-calibration suite). It is the harness every alerting
change is tested against.

```bash
hack/alert-sim/run.sh                        # both engines, excluding scenarios tagged slow
hack/alert-sim/run.sh -k timing-hang         # scenarios whose path contains the substring
hack/alert-sim/run.sh --slow -v              # include scenarios tagged slow, print XFAIL details
ENGINES=prometheus hack/alert-sim/run.sh     # promtool only (vmalert-tool is needed in CI)
# CI covers the model, scenario generator, mutation runner and diagnostic replay.
python3 -m unittest discover -s hack/alert-sim -p 'test_*.py'
```

Needs `helm`, `promtool`, `vmalert-tool` (`$VMALERT_TOOL` or `PATH`) and a Python 3 with PyYAML
(`$PYTHON`, default `python3`). Generated files go to `hack/alert-sim/out/` (git-ignored, override
with `$ALERT_SIM_OUT`); each failing row prints the path of its test file, which runs on its own
with `promtool test rules FILE` or `vmalert-tool unittest --disableAlertgroupLabel --files=FILE`.

| File | Role |
|---|---|
| `sim.py` | the model: scenario DSL, timeline compiler, the 1 s world, scrape and engine views |
| `gen.py` | rule rendering, expectations to `alert_rule_test`, running both tools, parsing their output |
| `run.sh` | runs `gen.py run --chart`: each 3.0 scenario and each of its profiles against `templates/observability/prometheusrule.yaml` rendered with every rule on for its resolution (max of `scrape` and `dedup`), `eval`, `checkers` and `hostNetwork` |
| `test_sim.py` | model tests, generator tests, calibration against two real incidents |
| `baseline/rules-2.5.2.yaml` | the rules 2.5.2 shipped, frozen: every `model: 2.5.2` scenario runs against it |
| `backlog.yaml` | the backlog rows a `row:` or `known:` may name |
| `battery.py`, `battery/` | the perturbation battery: operators O1-O14 over a family's base scenarios (see "Battery and matrices") |
| `matrix.py` | runs a battery against a chart, stores the matrix by the chart's tree hash, diffs two matrices |
| `scenarios/audit/` | the 2.5.2 audit set (`audit-timing.md`, `audit-topology.md`): what 2.5.2 does |
| `scenarios/catalogue/` | spec section 4.1 entries, numbered as in the spec |
| `scenarios/history/` | spec section 4.2 replays of real incidents |
| `scenarios/verdicts/` | the `kconmon-verdicts` records (pair and node verdicts, ratios) against modelled incidents |
| `scenarios/node/` | node alert properties the catalogue does not isolate: thresholds, attribution, the flapping hold |
| `scenarios/group/` | the group alerts' properties: their thresholds, which alert takes an event, the collapse of the lower ones, gaps |
| `scenarios/agent/` | the agent alerts' properties: thresholds, suppression under the node and group alerts, the cluster series |
| `scenarios/self/` | the self alerts' timing: the controller down or not scraped, degraded, an external agent lost, the planned controller events |
| `scenarios/pair/` | the pair alerts' properties: hysteresis, thresholds, suppression under the node alerts with either side leading |
| `scenarios/target/` | the DNS and external target alerts' properties: the hold's hysteresis, the cluster series' latch, suppression under the node alerts |

## Reproduce the CI scenario checks

Use the [pinned tools](../../.github/actions/rule-tools/action.yml) and the
[Prometheus server prerequisites](#oversized-prometheus-scenarios-in-ci).
From the repository root, run the following for shard 10 of 18. Set
`shard=1/1` for the full suite. Keep the same shard for all three commands
and leave the scenario list unfiltered.

The runner and both checkers use the same [shard planner](sharding.py).
It assigns the most expensive profiles first to the least loaded shard.
Ties use the profile count, then the shard number. Both engines run on the
same shard. New profiles have weight one and always run. The mutation
runner still uses round-robin assignment.

[Profile costs](profile-costs.json) are scheduling hints. Each CI shard writes
`timings.json` beside its episode report in `$ALERT_SIM_SERVER_TEST/evidence`.
The `profiles` keys match the cost file, including the `.yaml` suffix and
any `@profile`. Each worker measures `seconds` from loading the profile
through both engines and any server replay, excluding queue time. A
`serial` flag marks profiles that ran alone. The parent records wall time
for each phase in `serial_seconds` and `parallel_seconds`, including
worker startup and scheduling but excluding chart rendering. Parallel
profiles overlap, so their durations do not add up to the phase time.

The December 2026 baseline estimated cost from the time between writing
the Prometheus and vmalert tests on a four-worker run. It uses
one unit per 40 seconds and lists only profiles taking at least 120 seconds.
Before rounding, multiply the isolated profiles' estimates by 2.6. This
accounts for occupying all four worker slots and the different share of
time spent in vmalert, measured from complete shard durations. The weights
do not change timeouts, inputs or pass criteria.

```bash
(
  ALERT_SIM_SERVER_TEST="$(mktemp -d)" || exit 1
  export ALERT_SIM_SERVER_TEST
  export GOMAXPROCS=2 GOGC=300 GOMEMLIMIT=2GiB ENGINES=prometheus,vmalert
  shard=10/18
  results="$ALERT_SIM_SERVER_TEST/episodes.jsonl"
  echo "Report: $results"
  failed=0
  hack/alert-sim/run.sh --slow --oracle episodes --shard "$shard" -j 4 --json "$results" || failed=1
  python3 hack/alert-sim/check_p1.py --shard "$shard" "$results" || failed=1
  python3 hack/alert-sim/check_matrix.py --shard "$shard" "$results" || failed=1
  exit "$failed"
)
```

## Oversized Prometheus scenarios in CI

CI sets `ALERT_SIM_SERVER_TEST` to a new temporary directory. To reproduce a single
run on Linux amd64, put the official 3.17.0 `prometheus` and `promtool` from the
same verified release on PATH. Use Go 1.27.5, Python 3.11 or newer and the usual
simulator dependencies.

With the server executor enabled for Prometheus episodes, each shard first
runs the profiles in `LARGE_FIXTURES` and `LOSS_TICKS` and any profile with
at least 24 hours of history including warmup. These profiles run one at a
time so other workers cannot compete for CPU. The remaining profiles run
in parallel. Each stock tool still has 30 minutes and a server replay has
one hour. All validation steps apply to both groups.

```bash
export ALERT_SIM_SERVER_TEST="$(mktemp -d)"
ENGINES=prometheus hack/alert-sim/run.sh --slow --oracle episodes \
  hack/alert-sim/scenarios/group/rv-t43c-healthy-joins-17.yaml@
```

Every scenario runs the original tool first. For non-pending Prometheus episodes
tests, CI keeps the stock ERROR and uses a separate server execution only when
every rule error is the sample limit at the same evaluation. The complete set
of failing rules for the two profiles in `LOSS_TICKS` must be exactly
`NodeNetworkDegraded` at 5m00s for `cluster-partial-3m30s@60s` or 7m30s for
`planned-reboots-13-cordoned@60s`. The full shadow execution must also hit
the limit for `TCPChecksFailing` and `UDPLossHigh` in both profiles.
For other scenarios the complete set must match either `kconmon:pair_loss:median15m` alone or the
exact list for that scenario and profile in `server_gate.py` (`LARGE_FIXTURES`).
For the four large TCP profiles both `TCPChecksFailing` and
`kconmon:pair_tcp_only_down:bool` must hit the limit at 1m00s together.
The shadow execution must independently hit the limit for each of those rules.
Each `alert-server-*` artifact includes its `episodes-*.jsonl` report even
when no fixture needed a second execution. Server logs and the original
promtool errors accompany it when a fixture hits the limit.
A successful second execution is identified in the console and in the optional
JSON report's `server_test` field. Other errors remain blocking.

The driver is built on demand from the pinned upstream test harness. It preserves
the group order, input and alert state. Each rule, template and expression check
queries the official Prometheus HTTP API. A loopback remote-read endpoint gives
the server the test storage as of that evaluation. The original 10000-sample
engine also runs each query against the same snapshot. Its result has to agree
on labels, timestamps and float bits wherever it can evaluate the query.
Sample limits on rule expressions are counted separately. Missing vectors,
a different observation before the cap, unverified binaries, unsupported results,
server errors or a failed episode verdict fail the job.

When upgrading Prometheus, review the upstream source hooks, update their hashes
and the module and release pins, and verify independent reproducible builds of
the driver before updating its SHA-256. Run the negative controls and all known
oversized fixtures before accepting a new driver.

## Diagnosing the promtool sample limit

This standalone diagnostic never changes the verdict. On Linux amd64, use a local Prometheus Git clone
containing v0.317.0, Go 1.27.5, GNU sed and the same simulator checkout that generated
the episodes test. Keep its absolute rule path intact. From the repository root, with
`PROMETHEUS_SRC` set to the clone, run

```bash
work=$(mktemp -d)
bash hack/alert-sim/build-promtool-diagnostic.sh "$PROMETHEUS_SRC" "$work/bin"
name=lv-a4-healthy-joins-beside-three-dead
python3 hack/alert-sim/replay_promtool.py "$work/bin" \
  "hack/alert-sim/out/$name.prometheus.episodes.test.yaml" \
  "hack/alert-sim/scenarios/group/$name.yaml" "$work/result"
```

For a profile, use its generated test and append `@profile` to the scenario path.
The replay checks both binaries against the build's `SHA256SUMS` and compares
the saved input series and evaluation grid with the scenario. Keep the original
scenario and rules alongside the test. The report records their current hashes.
To verify historical thresholds or expectations, compare them with hashes from
the original run.

Only a control run hitting the query sample limit triggers the second run with
MaxSamples raised from 10000 to 20000. Inspect `$work/result/report.json` and the
two logs. The report uses the episodes oracle before pending classification.
A diagnostic PASS does not replace the original result. Keep both binaries off PATH.

## Writing a scenario

```yaml
# One line: what happens.
name: 09-node-hang-1h                 # default: the file name
description: >-                       # what the scenario proves and why the expectation is right
  ...
source: alerting design 3.0, section 4.1, entry 9
model: "3.0"                          # required: 2.5.2 or 3.0 (agent and controller behaviour)
pending: true                         # expectations describe rules that do not exist yet
tags: [slow]                          # skipped unless run.sh --slow
cluster: {nodes: 7}
timeline:
  - {at: 0, event: node_hang, node: n5, for: 1h, restart_after: 60s}
expect:
  - {alert: NodeLost, labels: {node: n5, scope: node, severity: warning}, from: [2m, 4m], to: [1h, 1h3m]}
```

Times are relative to the incident start (`at: 0`), which sits at the end of `cluster.warmup`.
Durations: `45s`, `14m30s`, `1h`, `-2m`; `for: end` or no `for` means until the end of the run.

### Profiles

Spec 4.1 asks for each scenario at 15s and at 60s with dedup. `profiles` names variants of the same
file, each run as its own scenario `NAME@PROFILE` (`run.sh` runs every profile, a `FILE@PROFILE`
argument runs one, and `trace`, `observe` and `render --for` take it too):

```yaml
profiles:
  "60s":
    cluster: {scrape: 60s, dedup: 60s}    # merged over the base cluster
    expect:                               # any other key replaces the base one
      - {alert: NodeLost, labels: {node: n5}, from: [3m, 6m], to: [1h, 1h4m]}
```

A profile that names one of `expect`, `expect_silent` and `expect_records` replaces all three; one
that names none keeps the base expectations.

To document what the current rules do, write the timeline with `expect_silent: true` and let the
harness print the expectations, merged over both engines (engine-tagged where they differ by more
than one evaluation) and with label lists folded:

```bash
python3 hack/alert-sim/gen.py render --out /tmp/as/prometheusrule.yaml
python3 hack/alert-sim/gen.py observe --rules /tmp/as/prometheusrule.yaml --out /tmp/as \
  hack/alert-sim/scenarios/catalogue/x.yaml
# a model 2.5.2 scenario: observe it on the frozen rules it is checked against
python3 hack/alert-sim/gen.py observe --rules hack/alert-sim/baseline/rules-2.5.2.yaml --out /tmp/as \
  hack/alert-sim/scenarios/audit/x.yaml
```

Paste the result, then read it against what the scenario should show: observation is not proof.
`gen.py render --for SCENARIO` renders the rules that scenario runs against, and `gen.py trace`
prints any expression at every evaluation in both engines, for a record's timeline:

```bash
python3 hack/alert-sim/gen.py render --for hack/alert-sim/scenarios/verdicts/x.yaml --out /tmp/as/r.yaml
python3 hack/alert-sim/gen.py trace --rules /tmp/as/r.yaml --out /tmp/as \
  --expr 'kconmon:pair_down:bool{source_node="n3"}' hack/alert-sim/scenarios/verdicts/x.yaml
```

### Expectations

`expect` is the complete list. Every alert in the rule file that no entry names is asserted silent
over the whole assert range, so an extra alert is a failure, not noise.

| Key | Meaning |
|---|---|
| `alert` | alert name |
| `labels` | the alert's labels without `alertname`. Static labels of the rule (`severity`, `namespace`) are added from the rule file unless given. A list value expands to one series per value (the product over all list keys; pairs with `source_node == destination_node` are skipped). `source_zone: auto`, `destination_zone: auto` and `zone: auto` take the zone of the matching `*_node`/`node` label and drop the label in a cluster without zones. |
| `from`, `to` | first and last evaluation the alert is firing. `to: end` (default): still firing at the end of the assert range. A two-element list `[2m, 4m]` is a range: the boundary may land anywhere in it. |
| `annotations` | exact annotation text to assert. Every entry of one alert must assert the same keys. Keys whose template prints `$value` are asserted in promtool only (MetricsQL `rate` does not extrapolate). |
| `summary_steps` | For `NodePathMTUBlackHole` or `ZonePartition`, a nonempty list of `[time, text]` pairs in strictly increasing time order relative to the event. Start with `annotations.summary` and check each new exact text from its time onward. The same engine restrictions apply as for `annotations`. |
| `nodes_steps` | For `ClusterNetworkDown`, update `annotations.nodes` at each `[time, text]` pair. A final empty string requires an empty node list during recovery. |
| `locus_steps` | For `NodeNetworkDegraded`, use the same format to change `annotations.locus`. The episode oracle checks the evaluations on either side of the change as well as the first page and the evaluation before recovery. |
| `engine` | `prometheus` or `vmalert`: the entry applies to that engine only |
| `direction` | model 3.0 pair alerts, episode oracle: how the summary starts, `"n3 → n6"`, or `["n3 → n6", [6m, 8m], "n3 ↔ n6"]` when it changes inside the range. Prometheus only where the summary prints `$value` |

In model 3.0, PairNetworkDown, TCPChecksFailing, UDPLossHigh and PathMTUBlackHole page one series per
unordered pair and ZonePathMTUBlackHole one per unordered zone pair (card pair-identity): the name that sorts
first in byte order is `source_*`. An entry still lists the broken directions as `source_node`,
`destination_node`; gen.py sorts each series (zones with their nodes) and merges the entries of the two
directions of one pair into one episode, the earlier start and the later end. A source in
`cluster.no_pair_order` keeps its direction, as the rules do. `gen.py canon-report` lists the merged series
whose directions were written with different windows.

An alert expectation with `strict_bounds: true` uses its stated start and end bounds
without any extra evaluation on either side. Use this for handovers where moving both
alerts together by one tick would preserve the gap but delay the page. Merged pair
directions must agree on this setting.

The default tolerance is one evaluation on each boundary. For a window `from..to` the alert must fire at every
evaluation from `from + eval` to `to - eval` and must be silent before `from - eval` and after
`to + eval`; in between nothing is asserted for that alert name. A range widens the zone: it starts
one evaluation before its first value and ends one evaluation after its last. promtool compares the
full list of firing series per alert name, so an evaluation where any expected series of an alert
is inside its tolerance zone leaves the whole alert name unasserted there.

### Record expectations

`expect_records` asserts recording rules, as expression tests at every evaluation of the assert
range with the same one-evaluation tolerance on each boundary. A scenario with `expect_records` and
neither `expect` nor `expect_silent` asserts no alert at all.

| Key | Meaning |
|---|---|
| `record` | the recorded name |
| `labels` | the series' labels, expanded like an alert's; `all` for a `*_node` key is every cluster node. A pair record's `source_zone`/`destination_zone` are filled in from the nodes where the cluster has zones |
| `value` | inside `from`..`to`: a number, `[lo, hi]` (a range is two tests: the series exists, nothing of it lies outside the range or is NaN) or `absent` |
| `from`, `to` | as for alerts; without `from` the value holds over the whole assert range. The ranges may overlap: "1 for a while in here, `else` outside" |
| `else` | outside the window: a value, or `any`. Default `0` for a `:bool` record (written as 0, not absent), `any` otherwise. Every entry of one series must give the same `else` |
| `max_over` | `[a, b]` instead of `from`/`to`/`else`: the largest value over the evaluations in it, for "1 at least once" |
| `engine` | as for alerts |

For every `:bool` record a scenario names, each evaluation also asserts the complete set of its series
at 1 (`<record> == 1`), wherever every named series of it has a definite value: an extra 1 anywhere
in the cluster fails like an extra alert.

Other top-level keys: `expect_silent: true` (nothing may fire; exclusive with `expect`), `ignore`
(alert names not asserted at all), `assert: {from: -2m, to: end}` (the asserted range),
`engines: [prometheus, vmalert]`, `vmalert: {evalDelay: 30s, externalLabels: {cluster: x}}` (externalLabels: vmalert's `-external.label`, on every record and alert vmalert writes; not with `expect_records`), `slow_lag: 7m` (kconmon-slow records
read their inputs that late: the test engines evaluate every group at `eval`, so the 5m cadence and the
delay of a real slow group exist only when a scenario asks for them), `values: {prometheusRule.x.y: 20m}`
(chart values the scenario's render sets, after the ones the cluster implies; `<block>.enabled: false`
keeps a rule off, which the render otherwise turns on), `console: {ConsoleAgentMissing: {template:
agent-missing, for: 1m}}` (console rules beside the chart's: one more group, `console`, at the chart's
evaluation interval and after its groups, as the console's own PrometheusRule; the expression is
`testdata/console/<template>.promql`, which `internal/console/alerting`'s Go test holds equal to the
console's render. A `kconmon:` record only these rules read may be one the render does not write: the
templates do without the chart's records by design).

Results: `PASS`, `FAIL`, `ERROR` (the tool did not run the test, or vmalert-tool dropped the input),
`XFAIL`/`XPASS` for pending scenarios, `KNOWN` for a failing `known` one. `run.sh` exits 1 on any
`FAIL` or `ERROR`. For exploratory runs it reports `XPASS` without failing.

CI also runs `check_matrix.py` on each unfiltered shard. For a release, run
`python3 hack/alert-sim/check_matrix.py results/*.jsonl` on all shards from
the same checkout. Each scenario and profile needs one passing episodes result
from each engine. Missing, duplicate, foreign, pending, known and skipped cases
fail the check. Ignoring alerts or checking only recording rules also fails.
Pair recording checks with explicit alert expectations or `expect_silent: true`.
Keep the exact P1 check alongside this completeness check.

### Rows and known scenarios

`pending: true`, `ignore:` and every engine pin (`engine:` on an entry, `engines:` naming one engine)
need a `row:` naming a row of `backlog.yaml` (the file's, a profile's, or the entry's own `row:`);
`known: ROW` marks a scenario whose expectation is the right behaviour the rules do not have yet: it
runs like a pending one and reports `KNOWN`. `gen.py rows` checks every scenario; `hack/gate.sh`
fails on a pin without a row. Harvested reviewer probes are named `rv-<review>-<probe>` and say where
they came from in `source:`.

### P1 continuous loss and repeated outages

`rv-p1-p2r-lossy` keeps the original seven nodes, packet draws and 20-minute
fault. With seed 7, 60% loss stays silent. At 70% and 80% the node pages
once with `NodeNetworkDown`. A changing majority during that incident
does not add completed outages to `NodeNetworkFlapping`. A pair alert or
second node page fails the scenario. These profiles no longer use `known`.
The separate P1 probes for concurrent TCP and UDP failures retain their
own expectations and outstanding findings.

The positive control `flapping-short-outage` requires `NodeNetworkFlapping`
after three separate stalls. The 12-minute cut stays below the extended
hold. The later 25-minute cut must still raise `NodeNetworkDown`.

Run the following from the repository root. The final check reads the
existing episode output and compares every label and firing boundary
exactly, including the last firing evaluation. It also accepts the full
matrix as multiple JSONL files, with each required result present once.

```bash
d=hack/alert-sim/scenarios/node
hack/alert-sim/run.sh --slow --oracle episodes --json /tmp/p1.jsonl \
  "$d/rv-p1-p2r-lossy.yaml" "$d/single-loss-20m.yaml" \
  "$d/flapping-short-outage.yaml@" "$d/flapping-short-outage.yaml@60s"
python3 hack/alert-sim/check_p1.py /tmp/p1.jsonl
```

For one shard of the full `--slow` matrix, pass the same `--shard K/N`
to the checker. It partitions all scenarios by cost before selecting
P1. Missing, duplicate or misplaced P1 results fail the check. Other
scenarios keep their usual episode checks.

### Recovery with one evaluation per scrape

The four `degraded/minute-loss-*.yaml` scenarios keep a 35% loss on n5
for 20 minutes. The base case uses aligned scrapes. Each profile shifts
only n5 in five-second steps through the rest of the minute. Scraping,
deduplication and evaluation all use a one-minute interval.

| Follow-up traffic | Expected NodeNetworkDegraded episodes |
| --- | --- |
| Another 20 minutes of loss after 6 clean minutes | Two |
| A 30-second burst after 6 clean minutes | One, ending by the original recovery deadline |
| Another 20 minutes of loss after 5m30s | One continuous episode |
| Four short pulses spaced 5 minutes apart | One episode through the pulses |

Run all 48 inputs on both engines from the repository root.

```bash
hack/alert-sim/run.sh --slow --oracle episodes hack/alert-sim/scenarios/degraded/minute-loss-*.yaml
```

### Oracles

`run.sh --oracle episodes` (or `ALERT_SIM_ORACLE=episodes`) judges the alerts by episodes instead of
evaluations: each expected series fires in exactly as many episodes as it has entries, each starting
and ending inside its entry's window (widened by one evaluation unless `strict_bounds: true`), and no other series of an asserted alert
name fires at any time, inside a tolerance zone included. A re-page one evaluation after the onset, which
the default oracle lets through, fails here. Records and annotations are asserted as usual.
CI uses the episode oracle for all profiles. For a short event with overlapping start and
end windows, the evaluation oracle may have no mandatory firing tick. Use the episode
result when deciding whether to remove an outstanding `known` or `pending` marker.
`--json FILE` writes one line per scenario and engine (status and finding) for the tools below.

Windows alone let a gap between two levels through, up to a window's width. A scenario bounds it with
`handover:` (episode oracle only):

```yaml
handover:
- {from: NodeLost, to: NodesUnreachable, from_labels: {node: n6}}   # labels: matchers for both sides
- {from: ClusterNetworkDown, to: NodesUnreachable, max_overlap: {prometheus: 1e, vmalert: 3e}}
```

`from` is the alert that pages first, `to` the one that takes over (a downward hand-over names the
upper alert first). Each episode of `from` that ends before the asserted range does must be followed by
`to` at most `max_gap` evaluations after its last firing (default `1e`: the next evaluation, nothing
empty between), or overlap it by at most `max_overlap` evaluations (default `1e`). Values are `N`, `Ne`
or a duration, per engine as a mapping. An entry whose two alerts are both expected must see a
hand-over; where a profile or engine expects only one of them the entry is left alone, and a profile
that renders without one of them sets `handover: []`.

Use `after: 36m` when only the incident starting at 36m hands over. Both alerts
keep their full episode checks, including earlier incidents. The boundary must
fall inside the asserted range and must not split a source episode. When both
alerts are expected, at least one transition must occur at or after the boundary.

### Cluster

| Key | Default | Meaning |
|---|---|---|
| `nodes` | `7` | a count (`n1`.. or zero-padded `n01`..) or a list of names |
| `zones` | `0` | a count (layout `zone_layout: block` or `interleave`), a map `{zone: [nodes]}`, or `0` for no zone labels |
| `topology` | `full` | `full` or `sparse` (2.5.2: meshplan port; 3.0: the spec 3.3 plan) |
| `sparse` | `{ringDegree: 2, zoneChords: 2}` | 2.5.2 sparse knobs |
| `probers_per_node` | `6` | 3.0 sparse plan; the chart default since the 13.12 scale decision (4 before), one hashed ring above 4 |
| `auto_threshold` | `0` | `topology.sparse.autoThreshold`: a sparse fleet smaller than this is full mesh, so a node added or removed across it switches the plan |
| `hostNetwork` | `false` | agents on the node network: their probes run node to node; the render sets `agent.hostNetwork` |
| `detail` | `full` | `agent.metrics.detail`; `zone-only` drops every series with `destination_node` |
| `scrape`, `eval` | `15s`, `30s` | scrape interval (also the test file grid), rule evaluation interval |
| `dedup` | `0` | VictoriaMetrics `-dedup.minScrapeInterval`, vmalert flavour only |
| `warmup`, `duration` | `70m`, `75m` | quiet time before `at: 0` (PairWentSilent reads `[1h] offset 5m`), time after it |
| `loss_seed_warmup` | `warmup` | reference warmup for deterministic packet loss draws when replaying a scenario with less history |
| `controller` | 2.5.2: one replica on the first node; 3.0: two on the first two | `{replicas: N}` places one controller on each of the first N nodes, with N between 1 and the cluster size. An explicit `{nodes: [...]}` must be nonempty and agree with `replicas` when both are given. Use `controller_down` to model an outage. |
| `prometheus` | second node | where Prometheus runs (it scrapes from that node) |
| `coredns` | first two nodes | CoreDNS endpoints |
| `mtu` | `1450` | path MTU of a healthy pair |
| `node_mtu` | none | `{n5: 1400}`: the size these nodes probe their peers at (`pmtu_probe_bytes`), else `mtu` |
| `node_grace`, `lost_grace` | `50s`, `30s` | NodeReady grace (the e2e stand: NotReady 53-67 s after a node stops), one duration or per node (`{default: 62s, n3: 50s}`: each node turns NotReady on its own lease timer, so nodes that stop together can land in different scrapes); 3.0 lost grace from the leader's sync, pod creation and container start |
| `evict_grace` | `0s` | the model's wait after an eviction before lost. The controller counts no grace from an eviction (a running agent that stops is lost when its registration goes, as the e2e stand measured), so `0s` is the controller and the default; `30s` is the model's older calibration |
| `lease_handback`, `handback_damping` | `false`, `30m` | the 3.0 leader that has heard no agent for two agent TTLs (from when it began leading at the earliest) while an agent pod runs hands the Lease back (`peerview.go` agentsUnheard, owner call 3 of cards/presence.md) and rests 30s; the other replica leads 2s after the release, and its sync grace withholds the states, then every agent it does not hear reads `lost`. A replica that handed back is damped (W1-g3, `handBackDamped`) until it hears an agent or `handback_damping` passes, so with no replica hearing anyone the Lease settles after one hand-back each, not every minute. Off by default: scenarios made before the model had it keep their pins. A leader on a node whose pod network is dead never gets there: it loses the Lease first (`pod_net_down`) |
| `dead_endpoint` | `{share: 0.5, dial: 20s, old: 1.0}`, off | Fable Go review B1: after a leader's node dies the dead replica stays a Service endpoint until its node is NotReady + 5s; each register attempt of an agent in that time lands on it with probability `share`, costs `dial` plus the backoff, and the agent tries again. `old` is the fraction of the fleet on the 2.x dial (the rest dial as F10 does: 0.06% of attempts, 6.5s). Without it an agent registers at once with a reachable, synced leader |
| `eval_phase` | `{kconmon-alerts: 21s, kconmon-verdicts: 8s}` | how far into its interval a rule group evaluates, one duration or per group (a group not named is at `default`, else 0s; a kconmon-records not named beside a named kconmon-alerts takes its phase, see below); Prometheus only, see "Scrape and engines". The default is the stand's measured phase (taken modulo a shorter `eval`), kconmon-records, split out of kconmon-alerts later, at the alerts' phase and first (file order), as its records were inside that group: a phase that names kconmon-alerts and not kconmon-records was written for the alert path before the split, and kconmon-records keeps it; `0s` puts every group at the start of its interval, the older calibration |
| `vmalert_phase` | `{kconmon-records: 1s, kconmon-slow: 2s}` | vmalert: how far into its interval each group starts, the same shape. vmalert aligns its query time to the interval, so only the order counts: the rules copy lists the groups by phase and vmalert-tool evaluates them in that order, so a group reads the records of a later group one evaluation late (the stand had kconmon-alerts 15 s before kconmon-verdicts: `{kconmon-verdicts: 15s}`). Default: kconmon-verdicts, kconmon-alerts, kconmon-records, kconmon-slow: the alerts read the records an evaluation late, as they did inside one group and as vmalert's write-back gives in production; a group not named is at `default`, else 0s, and a kconmon-records not named beside a named kconmon-alerts evaluates just after it |
| `scrape_phase` | `0s` | when in its interval each target is scraped: one duration or `{default, agents, controller, external, <node>}` (a node's key is its agent's target). The test files' input step becomes the greatest common divisor of the interval and every phase, so prefer multiples of 5 s |
| `external_targets`, `external_agents` | `[]` | names for the external checker and external agents; a target may be `{name, via: gateway\|local}`, its `external_target_via` (default `gateway`) |
| `segments` | `{s1: [every node]}` | the nodes behind one uplink gateway: `{s1: [n08, n09], s2: [n10]}`, or `{s1: {nodes: [...], gateway: 88.198.126.65}}`; gateways default to `198.51.100.<k>`. Every node in exactly one |
| `anchors` | `[]` | `config.checkers.uplink.anchors`: names (addresses `203.0.113.<k>`) or `{name: address}`; `gateway` is taken |
| `external_interval` | `30s` | the probe interval of every external target (an operator-defined target sets its own) |
| `checkers` | all on | `{tcp: false}` and so on (`tcp`, `udp`, `icmp`, `uplink`): `config.checkers.<name>.enabled`, a disabled checker writes none of its series and the render turns it off too |
| `no_pair_order` | `[]` | agents that export no `pair_order` and `zone_pair_order`, as an agent older than 3.0: a list of nodes, or `{n6: 8m}` for the runs of n6's agent started before 8m (one restarted at or after it has them) |

### Timeline events

Every event has `at` and `event`; `for` defaults to the end of the run unless noted. Every node, zone
and protocol a field names must exist (zone events need a zoned cluster): a typo fails the load
instead of producing a scenario where nothing happens. Scenario names must be unique, they name the
generated files.

| Event | Parameters | What breaks |
|---|---|---|
| `node_hang` | `node`, `for`, `recover: reboot\|resume`, `restart_after: 20s` | the node stops: no probes, heartbeats, scrapes or answers. `reboot`: the agent dies, the node comes back with a new pod IP and the agent starts `restart_after` later. `resume`: a stall, processes continue where they stopped |
| `reboot` | `node`, `for: 3m`, `deregister: true`, `restart_after: 20s` | graceful SIGTERM (Deregister) then power off 2 s later; `deregister: false` is a panic |
| `node_isolate` | `node`, `except: []` | every packet to and from the node dropped, kubelet loses the API server |
| `segment_isolate` | `nodes` | the group is cut from the rest and from the API server, members still reach each other |
| `pod_net_down` | `node` | the node's pod datapath: every flow touching the node with a pod at either end; node-to-node traffic and kubelet keep working. A 3.0 controller replica there cannot renew the Lease: the leader drops it at once and the other replica takes it after the crash expiry, and the replica does not contend while the cut lasts |
| `kubelet_down` | `node` | only the kubelet dies: the node goes NotReady after `node_grace`, its network and the agent keep working |
| `iptables` | `node`, `direction: ingress\|egress\|both`, `scope: all\|probes`, `established: false\|true` | stateful filter: flows initiated in the blocked direction drop, answers and established streams pass; `probes` leaves control traffic (heartbeats, scrape, DNS) alone; `established: true` is a cut of the node's overlay or routes that takes the open streams too (the agents' keepalive fails and they read `lost` on Ready nodes with Running pods; the node stays Ready) |
| `controller_cut` | `nodes` (default all), `for` | the agents of these nodes cannot reach any controller replica (Register, Heartbeat, Deregister, the open stream) while probes and Prometheus's scrapes work: a Service or NetworkPolicy no replica answers through |
| `pair_block` | `a`, `b` (node or list), `mode: drop\|reject` | stateless drop between every a-b pair, both ways; `reject` (iptables `-j REJECT`) answers instead, so TCP fails `refused` at once while pings and UDP are still lost |
| `zone_partition` | `zones: [z1, z2, ...]` | `pair_block` between the listed zones |
| `loss` | `pct`, one of `node` / `pair: [a, b]` / `src`+`dst`, `protocols: [tcp, udp, icmp]`, `seed` | round-trip loss per packet; a lost TCP SYN fails the probe in 2.5.2 (1 s timeout) and needs two losses in 3.0 (3 s timeout) |
| `tcp_block` | `src`, `dst` (optional, node or list), `reason: timeout` | TCP probes fail with the reason, ICMP and UDP pass |
| `pmtu_hole` | `node` (as source), `pair`, or `zones`; `mtu: 1400`, `both_directions` | full-size PMTU probes lost silently |
| `pmtu_reduced` | `mtu`; `node` (as source), `pair`, or `zones`; `both_directions` | the path carries `mtu` and frag-needed comes back: probes succeed, `pmtu_bytes` reads the smaller of `mtu` and the probe size |
| `node_mtu` | `node`, `mtu`, `for` | the node probes its peers at `mtu` meanwhile (`cluster.node_mtu` with a start and an end) |
| `coredns_down` | | every DNS query fails |
| `dns_fail` | `node` (or list), `ratio: 1.0` | that node's queries fail at the ratio |
| `external_down` | `target`, `nodes` | the external target fails (for the listed sources) |
| `controller_down` | `for` | every controller replica crashes, new pods start at the end |
| `controller_crash` | `replica: leader\|<index>`, `restart_after: 10s\|end` | one replica crashes (the lease moves after 15 s + 2 s) |
| `controller_rollout` | `step: 20s` | replicas replaced one by one, the leader last; graceful handover |
| `controller_degraded` | `reason: forbidden\|unsynced\|store` | 3.0 degraded mode: plan from registrations plus the nodes the leader planned with before (one whose registration ran out without a Deregister stays, while its Node exists, until the mode ends, across a leader change too: the Lease), `controller_degraded{reason}`, no `node_agent` or `node_agent_pod`; a Deregister it acknowledges waits (on the Lease, across a leader change) and becomes the departed record when presence returns; when it ends the leader's sync grace starts over |
| `agent_crash` | `node`, `restart_after: 10s` | the agent process dies without Deregister, same pod |
| `agent_crashloop` | `node`, `for`, `registers: true`, `run` | runs of `run` (20 s, or 2 s when it never registers) with kubelet backoff 10, 20, 40, 80, 160, 300 s |
| `agent_pending` | `node`, `for` | the pod is replaced and the new one stays Pending for `for` |
| `agent_removed` | `node` | the agent pod leaves for good (the DaemonSet no longer selects the node), Deregister first; on a cordoned node the state is `not_expected` |
| `agent_overload` | `node` | the agent answers TCP connect but `/readyz` times out; kubelet's readiness probe on it fails too, so the pod is not ready |
| `agent_hang` | `node`, `for` | the agent process is stuck: no heartbeats, probes or scrape answers, connects time out on `/readyz`, pings answer; the pod runs, not ready |
| `agent_starve` | `node`, `psi`, `throttled`, `sched`, `probe_fail` | the source's CPU gauges rise and its own probes fail at `probe_fail` |
| `udp_send_fail` | `src` (node or list), `dst` (optional) | every write of the UDP burst fails (EPERM from a local egress rule, a route gone): neither packet counter moves, the probe fails |
| `cordon` | `node` | `spec.unschedulable` |
| `drain` | `node` | cordon and move controller replicas off the node |
| `node_add` | `node`, `pull: 60s`, `cni_delay` | the node exists from `at`, its agent starts after `pull`; the pod datapath to it (except controller nodes) is missing for `cni_delay` |
| `node_remove` | `node`, `drained: true` | drained: cordon 5 m before, Deregister, power off, Node deleted 60 s later; else dies and is deleted 5 m later |
| `rollout` | `maxUnavailable: 1` (or `10%`), `pull: 2s`, `step: pull+18s` | agent DaemonSet rollout; the slots of one step are staggered as they drift apart in a real rollout |
| `scrape_gap` | `targets: all\|agents\|controller\|[nodes]` | scrapes fail: `up` 0 and staleness markers |
| `prometheus_down` | | no samples and no markers; after the restart vanished series get no marker. Both engines keep evaluating: for a hole in the evaluation use `rule_hole` |
| `rule_hole` | `groups: all\|[names]`, `mode: stall\|restart\|records` | the engines evaluate no rule of those groups for `for`; scraping goes on. The rules copy writes no record of a holed group (a staleness marker at the hole's start, which a real engine does not write, so every instant selector of such a record outside the hole also takes its newest sample over 5m while the hole lasts); `stall` keeps each alert of the group as it was (`for` runs on, nothing resolves before the group evaluates again), `restart` drops them (vmalert's restart, Prometheus past its for grace period); `records`: only the group's records evaluate empty, its alerts evaluate on (a record whose query fails, vmalert without `-remoteWrite.url`) |
| `external_agent_down`, `external_agent_unscraped` | `agent` | the external agent dies (evicted, leaves SD) / stays registered but its scrape fails |
| `uplink_loss` | `node`, `pct`, `anchor_pct: pct`, `pairs: true`, `tcp_only_pairs`, `seed`, `seed_shift` | the node's own port loses `pct` both ways: its echoes to the gateway and (at `anchor_pct`) the anchors, and its pair traffic, which crosses the same port. `pairs: false`: a private network between the nodes, the pairs stay clean. `tcp_only_pairs: R` (0 < R <= 1): the pairs' UDP and ICMP stay clean and R of the TCP probes to and from the node fail (30.11: TCP flows on a lossy member, one ping flow per pair on a clean one). 100% also silences the pod network's gateway walk |
| `upstream_loss` | `pct`, `nodes: all`, `anchors: all`, `seed` | past the gateway: echoes to the anchors lose `pct`; gateways and pairs clean |
| `interseg_loss` | `pct`, `segments: all`, `protocols`, `seed` | pairs between nodes of different segments (of those named) lose `pct` both ways, gateways and anchors clean |
| `anchor_down` | `anchor` | the anchor answers no node |
| `anchor_blocked` | `anchors: all`, `nodes: all` | egress to the anchors dropped for the nodes. From before an agent's first probe that agent never hears the anchor and does not count it (`state="never_answered"`); after an answer it reads as loss |
| `gateway_policed` | `pct`, `node` or `segment`, `seed` | the gateway drops `pct` of the echoes to itself; it forwards everything and the walk still finds it |
| `gateway_silent` | `node` or `segment` | the gateway stops answering echo (100%), still found |
| `gateway_change` | `address`, `node` or `segment` | the route now points at `address` (no `for`): agents take it at their next lookup and confirm it a minute later |

## The model

The world ticks once a second; probes run on fixed per-node phases (no jitter), all scrapes share
one grid. 2.5.2 constants come from the code:

| Behaviour | Value | Source |
|---|---|---|
| TCP, UDP, ICMP, DNS probes | every 5 s; UDP 5 packets; TCP = connect + `GET /readyz` 200 | `values.yaml` checkers, `internal/checker/tcp.go` |
| PMTU probe | every 60 s; an unreachable verdict writes nothing | `agent.go` |
| Heartbeat | every 5 s | `agent.go` StartHeartbeat |
| Eviction | sweep every TTL/2 = 15 s, evict when lastSeen < now - 30 s | `controller.go`, `registry.go` |
| Lost controller stream | keepalive 10 s + 5 s; re-register after 2 s doubling to 30 s, standby refusal 1 s | `grpc_client.go`, `agent.go` |
| First registration | backoff 1 s doubling to 15 s; ready anyway after 30 s | `agent.go` |
| Rejoin grace | 30 s, the list only grows | `agent.go` rejoinPeerGrace |
| Departed peer | gauges and `probe_intended` deleted at once, counters after 10 m | `agent.go` departedPeerGrace |
| Lease | 15 s, retry 2 s: 17 s after a crash, 2 s after a graceful release | `election.go` |
| expected_agents | schedulable nodes plus cordoned nodes with a registered agent | `informer.go` |
| Sparse plan | ring by node name, HRW cross-zone chords, zone-pair repair | port of `internal/controller/meshplan` |

Model 3.0 adds what spec section 3.1-3.3 fixes:
- per-node agent state:
  - `registered`;
  - `departed`: Deregister ACKed and recorded per pod UID, valid while not older than the container's start and younger than `departure_bound` (default `30m`, `controller.presence.departureBound`; no bound on a node in ordered maintenance), cleared by a registration of that UID; past the bound `lost` (`departure_expired`);
  - decided as `internal/controller/presence.go` decides (`sim.decide` and `sim.presence_tick`, a port, pinned to the controller by the presence golden below) on the API objects as the informers hold them (`World.api_pods`, `World.api_node`): the container status the kubelet last reported, Ready cleared once the node is NotReady, the deletion stamped at once, the node silent (Ready Unknown) while down, hung, isolated or its kubelet cut off past `node_grace`;
  - `departed` for a pod terminating on a Ready node (until its deletion plus `lost_grace`); inside the `lost_grace` from the latest of the leader's sync, pod creation and container start: a restart in place keeps the state before it (`departed` with reason `restart` when a departure covered the previous run, else `lost`), a pod's first run is withheld (reason `grace`);
  - `lost`: pod exists and started once, the agent unregistered past the grace, and for `evict_grace` after the eviction (default `0s`); `lost` (`node_silent`) on a silent node with no pod or a pod that never started, with no grace;
  - inside a new leader's own sync grace (its sync is the latest anchor) or a pod's first run, a node whose agent has not registered is not exported at all: the leader has not heard from the agent, and the rules keep the last word;
  - `absent` without a pod on a schedulable node, or past the grace for a pod that never started on a node whose kubelet answers; `not_expected` without a pod on a cordoned node;
  - `node_maintenance`: a cordon's order is stored when the leader first sees it (`before` when the object that showed it was Ready and the agent not lost, `assumed` when first seen cordoned and NotReady, else `after`), never upgraded, kept across failovers; 1 while ordered and NotReady or departed (degraded: cordoned and NotReady);
  - `node_agent_departed_since_seconds` while departed (the fact, or the deletion), `agent_container_started_seconds` from the decision pod's latest start; both leader only;
  - `node_ready` and `node_schedulable` from every controller replica once its informer synced (F2), so one series per replica;
  - `node_agent_pod`: `crashloop` while the kubelet's last word was CrashLoopBackOff (from the first crash, earlier than the kubelet's own back-off), `pending` before the first start, else `ready` or `not_ready`;
- lost nodes with a pod address stay in the plan and FULL_SYNC, so peers keep probing them, and a `node_silent` node at its cached registration (the cache goes with a leader change); a node in its grace (`departed` or withheld) is out of it, as in the controller's peer view;
- DNS lookups every 1 s (`DNS`, `config.checkers.dns.interval` since 3.0; the 2.5.2 model keeps 5 s);
- Deregister is retried until the leader ACKs within the 30 s termination grace;
- one registry entry per node; two controller replicas;
- TCP failure reasons: `timeout` on a dead path, `refused` when the sandbox lives but the agent does not, `unreachable` without a sandbox, `readiness_status` while the agent is not ready, `readiness_timeout` when overloaded;
- the 3.3 sparse plan: two hash permutations, re-salted until edge-disjoint, so every node has exactly `probers_per_node` (6 by default; the re-salting search applies up to 4, above that one hashed ring) checkers and targets, and every ordered zone pair is probed (see "Sparse plan 3.0").

Where the spec leaves a number open it is a named default (`INFORMER_SYNC` 2 s, `KUBELET_READY_AFTER_BOOT` 10 s, `node_grace` 40 s). The controller's own: `INFORMER_SYNC_TIMEOUT` 30 s (a new leader whose informers do not sync refuses departures that long; a refused list degrades it at once), `STEPDOWN_WINDOW` 2 s (a leader whose node reboots gracefully takes departures that long after SIGTERM).

Series. Both models emit every 2.5.2 family the rules read (`tcp/icmp/pmtu_results_total`,
`udp_packet_loss_ratio`, `pmtu_bytes`, `probe_intended`, the zone families, `dns_results_total`,
`external_results_total`, the controller gauges, `up`, `process_start_time_seconds`). Model 3.0
adds the 3.0 contract: `node_ready`, `node_schedulable` (every replica), `node_agent{state,external}` and
`node_agent_pod{state}` one-hot with explicit zeros, `node_maintenance`,
`node_agent_departed_since_seconds`, `agent_container_started_seconds`, `controller_informer_synced`,
`controller_state_store_errors_total`, `controller_degraded` (leader only, after its informer sync),
pair `udp_packets_sent_total`, `udp_packets_received_total`, `udp_results_total`,
`tcp_failures_total{reason}` (a reason's series appears on the pair's first failure with it, as the
agent creates it, so Prometheus never counts that first failure), pair `pmtu_probe_bytes` (written with
`pmtu_bytes`) and the per-agent `agent_pmtu_probe_bytes{source_node}` (their largest, kept by `zone-only`), the agent gauges
`agent_sched_latency_p99_seconds`, `agent_cpu_throttled_ratio`, `agent_cpu_pressure_some_ratio`
(labelled `source_node`, as the agent does), `pair_order` beside each planned pair and
`zone_pair_order` per agent and destination zone (1 when the source's name sorts first in byte order;
`zone-only` drops `pair_order`), `agent_peer_breaks_total` and `agent_peer_breaks_long_total`
(labelled `source_node`; `sim.BreakTracker`, a port of `internal/agent/breaks.go` with
`MIN_BREAK_ROUNDS` 5, `agent.flap.minBreakRounds`, pinned to it by `testdata/breaks-golden.json`, which
the Go test writes; the sim's tcp and icmp rounds share a tick, so it never loses a break's first round
to the icmp lag as the agent may), and the `node` label from the ServiceMonitor relabel on
every agent series. Target labels are `pod`, `instance`, `job`.

The uplink checker (`internal/checker/uplink`, `internal/metrics/uplink.go`, model 3.0, `checkers.uplink`
on by default as in the chart) runs every 5 s at its own per-node phase: the gateway lookup when due (at
the agent's first round, then every 10 m, every minute while there is none or while a new address waits
for the lookup that confirms it; under hostNetwork the route always answers, in the pod network the walk
hears nothing while the node's port drops everything or the node is isolated, egress-filtered or without
its pod datapath, and a walk that hears nothing keeps the old address), then one burst of 10 echoes per
target. Series, per agent and kept in every `detail` mode:
`uplink_packets_sent_total` / `_received_total{source_node, source_zone, target, target_kind}` from
counted bursts only (an anchor counts once it answered this run; a starved agent, `agent_starve`, drops a
burst whole with the probability `probe_fail` instead of losing it), created at the first counted burst;
`peer_packets_sent_total` / `_received_total{source_node, source_zone, peer_scope}`, every delivered UDP
burst and ping to a peer, `near` when the peer's relayed gateway is the agent's own, `far` otherwise
(also while the agent or the peer has none, so the first probes after a start land in `far`), a `lost`
peer in neither; `uplink_target_info{source_node, target, target_kind, address, discovery, state}` 1 per
target (`discovery` route or trace for the gateway, static for anchors; `state` ok, undiscovered,
never_answered); `uplink_bursts_dropped_total{source_node, reason="late"}` from the first round; and
`external_target_via{source_node, target, via}` for every external target the agent probed while its
gateway is known. A peer's gateway reaches the others at once (the controller's relay is not modelled),
and `socket_denied` is not modelled.

Scrape and engines. A failed scrape writes `up` 0 and staleness markers for the target's previous
series; a target that leaves service discovery gets markers on everything including `up`. The
Prometheus view is the samples as scraped. The vmalert view keeps the last sample of every
`(k*D-D, k*D]` interval for `dedup: D` and moves every sample `vmalert.evalDelay` later, because
vmalert evaluates at wall time t over data up to t-evalDelay and vmalert-tool applies no delay
itself. VictoriaMetrics dedups the recorded series too, and vmalert-tool cannot: with `dedup: D` the
vmalert flavour's rules copy writes each record only at the evaluation that is the newest of its
`(k*D-D, k*D]` interval, which is the sample dedup would keep. Rate extrapolation and lookback differ
for real: each engine runs its own tool. With `eval_phase` the Prometheus rules copy puts `offset
<phase>` on every selector inside a subquery: Prometheus aligns subquery points to multiples of the step
since the epoch, so a group evaluating `phase` into its interval reads raw series that much earlier there
and sees a record of its own evaluation (or of any group evaluated after the point) one evaluation late,
while a range selector outside a subquery reads the current one. Groups of one timestamp run in phase
order. vmalert aligns its query time to the interval, so no subquery phase applies there; the order of its groups is `vmalert_phase`. The promtool test names the groups in `group_eval_order` in
the file's order, the order vmalert-tool takes them in: without it promtool evaluates the groups of one
timestamp in map order, and a result one evaluation from a boundary flipped between runs.

Only series whose metric names appear in a rule expression are written (none are dropped when a
rule selects by `__name__` or without a name). That keeps vmalert-tool under its fixed 32 MB
remote-write limit, about 2.2 M samples; a bigger input is dropped with only a log line and the rules
would see an empty TSDB. Every test file therefore carries a sentinel series (`alert_sim_sentinel`)
and an expression test on it at both ends of the assert range; if the engine did not store the
input, the sentinel finds nothing and the run is ERROR whatever the tool prints. A 20-node full mesh
of the 3.0 series at 15 s needs about 5.5 M samples: use the 60 s profile or a smaller cluster there.

Before a scenario runs, `gen.py` compares the metric names the rules select (recorded names and
`ALERTS` excluded) with the families the scenario's model emits (`sim.families`). A rule reading a
family the model never emits would only ever be tested against silence, so that is an ERROR for
every scenario of that model, unless the family is listed below. Model it in `sim.py` instead
whenever the rule's behaviour matters.

### Families not modelled

A rule may read these although no scenario will ever produce them; the list is read by `gen.py`.
Each line needs a reason. It is empty on purpose: nothing the built-in rules read is left unmodelled.

<!-- not-modelled:begin -->
<!-- not-modelled:end -->

Known simplifications: one Prometheus and one scrape interval (phases per target with `scrape_phase`); the API server is always reachable
except under `node_isolate` and `segment_isolate`; iptables rules apply to both pod and host
traffic; DNS succeeds while any CoreDNS endpoint is reachable (`dns_fail` models the partial
failures of a dead endpoint, as in `history/hang-59m-uncordoned.yaml`); external agents register and are scraped but
do not probe; the per-pair histograms are not emitted; a target that leaves service discovery gets its
markers at its next scrape slot, and every node turns
NotReady exactly `node_grace` after it stops unless the scenario sets it per node. Rule-group intervals,
`latencyOffset` on records written back by vmalert and the slow group's 5 m cadence are not modelled
by the test engines (they evaluate every group at `evaluation_interval`); a group's phase within the
interval is, for Prometheus, through `eval_phase`.

## Presence golden

`testdata/presence-golden.json` is one file in two parts, one tick format (the node object, the agent
pods, the registration's pod UID and the departure facts -> the exported `node_agent` or `-` when
withheld, the reason, `node_agent_pod`, planned, `node_agent_departed_since_seconds`,
`node_maintenance` and the stored cordon order):

- `cases`: the lines of `cards/presence.md` section 2, hand-written in `internal/controller`'s
  `TestPresenceGolden` (`-update-golden` rewrites this part). `test_sim.py` replays every tick through
  `sim.presence_tick` and must get the same.
- `sim`: `presence_golden.py` runs a fixed set of event sequences (a crash, a crash under a cut, a
  crash loop, a planned reboot, one that never comes back, a hang, a hang with the pod force-deleted, a
  pod that never starts, cordons before and after the trouble, a removal, a kubelet death, a failover,
  a leader-node hang, a rollout, a node removed and one added) and writes, per change of the subject
  node's inputs or export and one second before it, what the simulated leader decided.
  `TestPresenceGolden` replays every tick through `Presence`, `keepCordons`, `publishNodeState` and the
  plan; `test_sim.py` regenerates the part and compares.

A change to presence on either side fails the other until both move. Each writer keeps the other's part.

## Sparse plan 3.0

`sim.sparse_plan_30`, the spec 3.3 plan, is the function `internal/controller/meshplan` implements.
`plan_golden.py` writes the plans of a fixed set of fleets to `testdata/sparse-plan-30.json`;
`test_sim.py` and the Go test of meshplan both compare against it, so the controller and the
simulator cannot drift apart. Regenerate the file after a deliberate change to the plan.

1. The plan is over node names, sorted. Fleets of at most `probersPerNode` (6 by default) nodes are full mesh.
2. `k = probersPerNode / 2`. With 4 or fewer probers (`k <= 2`) the plan is two independent hashed
   permutations with `k` successors each (step 4); with more than 4 it is one hashed ring with `2k`
   successors (step 5), without a search.
3. Permutation `s` orders the node names by `ring_key(s, name)`, ties by name, where
   `ring_key(s, name) = splitmix64(fnv1a64("ring" + "\0" + decimal(s) + "\0" + name + "\0"))`.
   - FNV-1a 64: offset basis `0xcbf29ce484222325`, prime `0x100000001b3`, applied to the UTF-8 bytes.
   - splitmix64: `z = x + 0x9e3779b97f4a7c15; z = (z ^ z>>30) * 0xbf58476d1ce4e5b9;
     z = (z ^ z>>27) * 0x94d049bb133111eb; z ^ z>>31`, all mod 2^64.
4. `k <= 2`: each node probes the `k` nodes after it, cyclically, in permutation 0 and in the first
   permutation `s = 1, 2, ...` (at most 2000) whose edges are all distinct from permutation 0's.
5. `k > 2`: each node probes the `2k` nodes after it in permutation 0. A salt would be edge-disjoint
   with a probability of about `e^-(k*k)`, so 2000 of them almost never find one, and the search is
   skipped. In- and out-degree are `probersPerNode`; only the independence of two halves is gone.
   The same ring is the fallback when a `k <= 2` search fails, which none of the tested fleets of up
   to 150 nodes came near (at most 534 salts; tests reach it with a smaller budget). A controller
   that cannot plan would probe nothing, so that is never an error; the controller logs one warning
   per fleet for it.
6. Zone repair: for every ordered pair of present zones `(A, B)`, `A != B`, without an edge from A to
   B, one edge from A's node with the lowest `ring_key(0, name)` to B's node with the lowest
   `ring_key(0, name)` (ties by name). A node without a zone label is in the zone `""`.

The finalizer matters: FNV-1a alone barely changes for short sequential names such as `n1..n12`, which
left a few dozen distinct permutations over 2000 salts.

## Calibration

`test_sim.py` pins the model to two real incidents: on the 2.5.2 rules a 7-node worker hanging 59
minutes without cordon gives KconmonAgentsMissing at 11m00s and six PairWentSilent at 14m30s (in
production 12m and 17m, with Alertmanager delay), and a 16-minute planned reboot after cordon and
drain in a 6-node cluster gives five PairWentSilent and nothing else. `scenarios/audit/` reproduces
the audit tables of 2.5.2 alert by alert.

The `model: 2.5.2` scenarios (`scenarios/audit/` and the `-2.5.2` history replays) are the
model-calibration suite: their expectations are what 2.5.2 did, so they run against
`baseline/rules-2.5.2.yaml` and not against the chart. If one fails, the model changed, not the rules.
`run.sh` passes the file with `gen.py run --rules-for 2.5.2=...`; `model: 3.0` scenarios run against
the live render of `charts/kconmon-ng` for their own resolution, evaluation interval and checkers
(`gen.py run --chart`, one render per combination).

## Battery and matrices

`battery.py` turns a family's base scenarios into the perturbation battery of the 3.0.0 process
(operators O1-O14: scrape gap, Prometheus down, rule hole, agent restart, rollouts, a peer's planned
reboot, nodes joining and leaving, evaluation phase, young data, stagger, repeat, hover, render
variants) at the anchors pending, firing, tail and after recovery, at 15s and at the base's 60s
profile. A cell expects the base's own page set, each boundary within one evaluation (one resolution
more at 60s) and later by what the operator holds up.

Some perturbations also change the history that feeds a rule. The manifests specify those
expectations alongside the scenario that needs them.

- **O3** keeps firing and pending cases separate. If the first read after a stall has no
  fresh verdict, OPT1a and REG2 allow two evaluations to rebuild it before the alert's
  `for` timer runs. REG2 checks the owner record on recovery. UT6a tests both a stall
  of all groups and a stall of the verdicts group alone.
- **O10** starts with six minutes of history. OPT1a checks when the median crosses the
  threshold with this shorter history.
- **O12** repeats the fault after six and fourteen minutes. At six minutes an earlier
  loss can still affect the 15-minute median. UT6a checks the same episodes with the
  uplink checker disabled and requires the locus record to be absent in that control.
  In AS2 a pod that was Pending for 30 minutes still has a majority of bad observations
  after six healthy minutes. The test checks that the missing verdict cleared and
  returned before the second page. The 14-minute case uses the original onset window.

For U1 the O10 and O12 cases replay the same packet losses. Changing the
warmup or moving an event would otherwise change the random draws even
with an identical seed. O10 sets `cluster.loss_seed_warmup` to the original
warmup. O12 sets `seed_shift` on the second `uplink_loss` to the time between
the two starts. Both settings affect the loss draws only. Probes, counter
updates, scrapes and rule evaluations use the scenario clock.

In the 15-second loss profiles the second page can start earlier while
the median still includes the first loss. The checks keep both recovery
windows and require two episodes. When individual nodes page first,
the handover to the cluster must occur within one evaluation.

`battery.py caps` reports which events and phase controls the simulator supports.
The generator lists cases it could not produce. Manifests live in `battery/`.
`<family>.yaml` defines a family battery and `<task>.yaml` describes a task's card table,
reader families and mutants. See `battery.py --help` for details.

```bash
python3 hack/alert-sim/battery.py list hack/alert-sim/battery/node.yaml --tier 2
python3 hack/alert-sim/matrix.py run hack/alert-sim/battery/node.yaml --chart charts/kconmon-ng \
  --store /tmp/matrices --tier 1 -j 3                     # prints the stored matrix
python3 hack/alert-sim/matrix.py diff BASE.json HEAD.json  # exit 1 on a cell green on the base, red on the head
```

Tier 1 takes the first variant of O1-O10 at the firing anchor at 15s.
Tier 2 expands the operators selected by the manifest. O14 tests additional
labels on every selected base. A `render` entry adds hold and neighbour
variants. The simulator runs one Prometheus replica per test. It cannot
exercise failover between Prometheus servers or notification deduplication
by Alertmanager. Review the omitted combinations separately.

Controller replicas are part of the simulated cluster. D1 uses two
controllers. C8 places one controller on the surviving node. C9 places
the leader on an isolated node and checks that the standby on the
surviving node takes over. `ControllerFacts` in `test_sim.py` checks the emitted leader series
at both scrape intervals. The console tests in `hack/rules-test/tests-30-console*/`
exercise two console replicas. Use `vmalert.externalLabels` for VM record
labels and `prometheusRule.additionalLabels` for chart labels.

A `permanent:` override uses a scenario's expectations
only after comparing the generated inputs with the named profile. It must
assert the alert set and cannot carry pending, known or ignored alerts.
Run `python3 -m unittest discover -s hack/alert-sim -p 'test_battery*.py'`
to check the generated inventory. A removed agent cannot crash after its
node leaves. The inventory test verifies the departure against the timeline.
The two below-minimum D1 durations run as negative Helm checks in
`hack/chart-render-check.py`. These checks do not replace running the
generated cases on both engines.

Run `python3 hack/alert-sim/mutall.py --manifests PRS D2F FIN1` to check the
sample budgets. Each original case must pass. A `stock_limit:` mutation
requires the exact failing rules and evaluation time in promtool and a
passing vmalert result. Timeouts and other sample limits fail the check.
For a mutation designed to cause an evaluation error, `engine_errors`
must name the affected engines and a diagnostic for each one. An
unrelated failure on either engine invalidates the run.
The D2F control also tests the rendered fleet verdict with a stale source,
a delayed group and two active sources. The mutation must revive the stale
source while both controls keep their expected values.

A matrix is
stored under the hash of the chart directory and of `sim.py` and `gen.py`; cells already stored under
that key are not run again. `hack/gate.sh TASK BASE` runs the whole hand-over check (`hack/gate.py
--help`); `hack/ownership` says which files each task may touch. A lane that hands over step by step
gives its later cells a step (`- {cell: group/x.yaml@60s, step: L3}`) and runs `hack/gate.sh TASK BASE
--step L1`: the cells of L1 and those without a step must pass, the rest must not go green to red
against BASE, and only the mutants of L1 (by their `step:` or their cell's) run. A reader family with no
`battery/<family>.yaml` is checked by its scenario directories from `hack/ownership` instead: every 3.0
scenario whose base runs at 15s, as written (`FILE@` is a file's base without its profiles), on BASE and
on the head; a cell green on BASE and red on the head fails.

The hand-over check expects a separate review directory. In a fresh
clone, point `GATE_SDD` at the directory containing your
`docs-delta/TASK.md` review note and set `GATE_PERSIST` to a writable
directory for the reports and cached matrices. The
[CI scenario checks](#reproduce-the-ci-scenario-checks) need no review notes.
