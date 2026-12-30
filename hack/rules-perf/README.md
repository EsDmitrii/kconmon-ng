# Rule group benchmark

Run from the repository root. Requires Docker with linux/arm64 support, Helm,
promtool, Go, Python 3.10+ with PyYAML, and a dedicated, Docker-mountable
temporary directory. The campaign is a multi-hour load test. Full mesh at
125 nodes imports over 12 billion samples per engine. Native promtool can
write several TB of transient text even though each input is discarded.

```sh
export PERF_DIR=/tmp/perf1
mkdir -p "$PERF_DIR"
go build -o "$PERF_DIR/gen" hack/rules-perf/samples.go
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o "$PERF_DIR/live" hack/rules-perf/samples.go
python3 -B hack/rules-perf/run.py vm 125 sparse
python3 -B hack/rules-perf/run.py prom 125 sparse
python3 -B hack/rules-perf/summary.py
```

For the full campaign use `python3 -B hack/rules-perf/campaign.py --until YYYY-MM-DDTHH:MM:SS+03:00`
with a real date and time. It resumes completed pairs in the same PERF_DIR.
The deadline gates optional runs and waiting for quiet load after the main
matrix. Allow enough time for any started pair to finish. The runner checks
disk space before staging. Use only one campaign per PERF_DIR. A failed run
can leave partial data for diagnosis. Choose a fresh directory for a clean run.

* `workload.py` uses alert-sim's zone assignment and 3.0 sparse planner. Both
  versions see the same graph. It writes series descriptors, not a trace of a
  live cluster. `samples.go` emits steady counters, an aggregate 10% UDP loss
  from the first node, and a single live scrape endpoint with honor_labels.
  Seeding the long windows uses only synthetic input records at 30 s, never
  on the live endpoint. Raw historical series are at 15 s.
* `prepare.py 125 full --workers 3` can stage aligned, disjoint TSDB blocks
  ahead of `run.py prom 125 full`. The campaign handles that step automatically.
  The 30 GB guard excludes the 150-node full Prometheus dataset. The VM
  importer uses timestamp arrays and two disjoint upload streams. The
  backend deduplicates at 60 s. The generated data and mounted database are
  removed after a successful pair. No cluster or Kubernetes credentials are used.
* `run.py` runs one stack at a time with a generated network and loopback-only
  dynamic ports. The standalone `gen vm` importer accepts only
  `http://127.0.0.1:<port>` for VictoriaMetrics and does not follow redirects.
  Every container has a two-CPU quota. Each pair runs the
  frozen 2.5.2 group first, then Helm's 3.0 groups against the same storage.
  Prometheus restarts for the file change. VM stays up while vmalert changes.
  `restart.py` probes a further 3.0 restart at 125 sparse.
* `*.jsonl` contains wall timestamps, 1/5/15 minute loads, group and rule
  timings in seconds, process RSS bytes and final instant query results.
  Use `summary.py` for the Markdown tables. Group duration is the Prometheus
  rules API's evaluationTime, or the difference between consecutive vmalert
  iteration duration sums when count advances by one. Each rule is sampled
  once per distinct lastEvaluation. The table uses nearest-rank p95, the
  ordinary median and the observed maximum. Inspect errors and missed
  iterations before interpreting timings. An engine accepting an expression
  does not prove it will return data or fire in a real cluster.

## Prometheus group overlap

Run this additional 125-node sparse case on an otherwise idle machine. Keep
the ordinary run and the default GC control. A repeat in another directory
can accidentally separate the groups and hide contention. Prometheus derives
a group's phase from the rule file path and group name. The stress case
copies the **same rendered bytes** to `/cfg/overlap-5580.yaml` in the
container. That path schedules `kconmon-records` about 35 ms after
`kconmon-slow` on the tested scheduler. The check verifies the observed
start times and the actual overlap on every slow evaluation.

```sh
python3 -B hack/rules-perf/run.py prom 125 sparse --overlap --label=-default
python3 -B hack/rules-perf/run.py prom 125 sparse --overlap --label=-gc200 --prom-gogc 200
python3 -B hack/rules-perf/summary.py
```

Use a fresh label per run. The second command sets `runtime.gogc` only in
the disposable 3.0 Prometheus process. Compare observed RSS and CPU as well
as timings. A higher GC target trades memory for less collection work. Each
case stands on its own. A passing tuned run leaves a failing control visible.
The Docker CPU quota and image differ from native Linux measurements, so
compare runs on the same host and runtime.

The overlap check requires at least 20 minutes, 750 covered pairs, 19,950 raw series,
maximum packet loss of 0.1 and (for Docker) 80 successful scrapes in the
last 20 minutes. It also checks all four
groups at their original intervals, start times within 50 ms, no evaluation
failures or missed iterations, a group peak at most 1 s and nearest-rank
p95 at most 700 ms for each group. Four slow observations make p95 the
maximum. It retains all samples, including the concurrent ones. A different
scheduler that misses the target phase fails the check. For offline use,
pass the directory containing `3.0.jsonl` and `3.0.metrics` to
`python3 -B hack/rules-perf/overlap.py DIR --gogc 200`. Only use
`--archived` for older traces that lack per-tick start timestamps. It
checks the final Prometheus phase and counters but cannot prove overlap at
every tick. CI runs the checker tests. The load campaign is a separate job.
