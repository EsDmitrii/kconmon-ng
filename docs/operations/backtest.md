# Backtest alert rules

`hack/alerts-backtest/backtest.py` replays a set of alert rules over the
history your Prometheus or VictoriaMetrics already holds and lists the
episodes they would have fired. Run it before you change a threshold or a
`for`, and before an upgrade that replaces the built-in rules: it shows what
would have paged over the last month, on your own clusters, instead of what a
synthetic test says.

With `--compare` it replays two rule sets over the same window and prints only
the episodes one of them fires and the other does not.

The tool only reads. It sends `query_range` requests and writes nothing to
Prometheus or to the cluster.

## What you need

- Python 3 with PyYAML, and a checkout of this repository.
- Read access to the Prometheus HTTP API: a URL you can reach (a
  port-forward, an ingress, a vmselect address), or a kubectl context that
  may `get` the `services/proxy` subresource in the namespace Prometheus runs
  in.
- The rules to replay, rendered.

## Render the rules

Render with the values the cluster runs, so thresholds and `for` are the ones
that would have been evaluated:

```bash
helm template kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  --version 2.5.2 -f values.yaml --set prometheusRule.enabled=true \
  --show-only templates/observability/prometheusrule.yaml > rules-2.5.2.yaml
```

The tool reads the PrometheusRule documents of a `helm template` output and
skips everything else, so the full render works too. A plain rules file
(`groups:` at the top) works as well.

## Run it

Directly, through a port-forward or any other URL of the Prometheus API:

```bash
kubectl -n monitoring port-forward svc/prometheus-operated 9090 &
python3 hack/alerts-backtest/backtest.py --rules rules-2.5.2.yaml \
  --prom-url http://localhost:9090
```

For VictoriaMetrics, point `--prom-url` at the Prometheus API of vmselect
(`http://vmselect:8481/select/0/prometheus`) or of a single-node server
(`http://victoria-metrics:8428`).

Through the API server's service proxy, with nothing port-forwarded:

```bash
python3 hack/alerts-backtest/backtest.py --rules rules-2.5.2.yaml \
  --ctx prod --svc monitoring/prometheus-operated:9090
```

`--ctx` is required with `--svc`, so the cluster is always named on the
command line.

| Option | Default | Meaning |
| --- | --- | --- |
| `--days` | `30` | length of the window, ending at `--end` |
| `--start`, `--end` | now minus `--days`, now | window in UTC, `YYYY-MM-DDTHH:MM` |
| `--step` | `30s` | evaluation step; keep it at the rule evaluation interval |
| `--only` | | regex on the alert name |
| `--max-sample-age` | `90s` | a step whose freshest `up` sample is older is a Prometheus gap |
| `--alive-selector` | `up` | the series the gap test reads; on a store shared by several clusters name this one, e.g. `up{cluster="x"}` |
| `--json` | | episodes as JSON, with start and end as Unix seconds |

Every rule costs one request per 10000 steps, and one more series of requests
finds the gaps: 30 days at 30s is 9 requests per rule. Long expressions over a
month can take minutes; `--only` and a shorter `--days` cut that down.

## Read the report

```text
window 09-24 22:36 .. 10-24 22:36 UTC, step 30s, 13 rules, 4 episodes: DNSChecksFailing=1 TCPChecksFailing=2 KconmonAgentsMissing=1
  09-29 18:38 ~1m DNSChecksFailing source_node=node-2 host=kubernetes.default.svc.cluster.local
  09-29 18:38 ~1m TCPChecksFailing source_node=node-2 destination_node=node-1
  10-02 17:00 ~1m TCPChecksFailing source_node=node-3 destination_node=node-2
  10-11 09:12 ~11m KconmonAgentsMissing
```

Each line is one episode: the time it would have started firing (UTC), its
length rounded up to a minute, the alert, and the labels that name the object
(`node`, `source_node`, `destination_node`, the zones, `host`, `resolver`,
`target`). `pod`, `instance` and `job` are not printed, and neither are the
rule's own `labels`.

On stderr the tool says at how many steps Prometheus had data, and adds a
note for every alert it cannot replay faithfully (see the limits below).

The exit status is 0 on a complete report, 1 when a rule failed to evaluate
(the error is on stderr and the report lacks that rule's episodes) or the
window holds no data at all, and 2 on bad options.

## Compare two rule sets

```bash
python3 hack/alerts-backtest/backtest.py \
  --compare rules-2.5.2.yaml rules-new.yaml --prom-url http://localhost:9090
```

```text
window 09-24 22:36 .. 10-24 22:36 UTC, step 30s
old rules-2.5.2.yaml: 13 rules, 55 episodes
new rules-new.yaml: 13 rules, 12 episodes
only in old (43):
  09-29 18:38 ~1m TCPChecksFailing source_node=node-2 destination_node=node-1
  ...
only in new (0):
```

Two episodes are the same when they have the same alert name and the same
labels from the list above, and their time ranges overlap or touch within one
step. A change of `for` or of a threshold that only moves an episode's start
or end leaves it out of the report. A renamed alert shows its episodes on
both sides.

## How the replay works

Every alert expression is evaluated with `query_range` at `--step`. The alert
is active at each step where the expression returns a sample. `for` is
emulated on unbroken runs of active steps: the episode starts at the first
step that is `for` past the start of the run and ends at the last active
step.

A step at which Prometheus itself was not scraping is a gap. No rule was
evaluated there, so nothing fires inside a gap and `for` starts again after
it. A gap is a step whose freshest `up` sample is older than
`--max-sample-age`. `count(up)` alone is not enough: through a short outage
Prometheus keeps answering from its 5 minute lookback window, as if it had
been scraping all along. Keep `--max-sample-age` above the scrape interval,
or every step reads as a gap.

## Limits

- An episode shorter than `--step` can fall between two steps. Keep `--step`
  at the evaluation interval of the rules.
- Recording rules are not evaluated again: an alert that reads a record sees
  the series the TSDB stored, so a changed record shows only after it is
  deployed. The tool prints a note for such alerts.
- `keep_firing_for` is not emulated: the episode ends at the last active
  step. The tool prints a note.
- Prometheus can restore the `for` state of a pending alert across its own
  restart; the backtest restarts `for` after every gap, so after a gap it may
  show an alert later than Prometheus fired it.
- Under vmalert on VictoriaMetrics the rule evaluator keeps running while the
  scraper is down, so a scrape gap there is not an evaluation gap. An alert on
  missing data (`absent()`, `absent_over_time()`) may have fired during such a
  gap, and the backtest masks those steps out and does not show it. `up == 0`
  did not fire: the scraper that writes `up` was down too.
- Gap edges are fuzzy by `--max-sample-age`: the first 90 seconds of an outage
  (by default) still read as data, so a run can complete its `for` inside
  them.
- `query_range` evaluates with the server's defaults, not with the rule
  engine's settings (vmalert's `-rule.evalDelay`, for one), so the edges of
  an episode can differ by a step from what the rule engine did.
