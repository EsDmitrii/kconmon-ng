# Set up alerting

## Goal

Get paged when the network between nodes degrades, and when the monitor
itself goes quiet, without writing PromQL from scratch. kconmon-ng gives you
two independent layers:

1. **Chart-shipped rules** (`prometheusRule.enabled`): the built-in alerts,
   one per trouble at the level that explains it, rendered as one static
   `PrometheusRule` and versioned in Git with your values.
2. **Console-managed rules** (`console.alerting.enabled`): rules built in the
   UI from typed templates or raw PromQL, stored in PostgreSQL and reconciled
   into a *separate*, console-owned `PrometheusRule` object.

Run both, either, or neither; they never touch each other's objects. In both
cases Prometheus evaluates; kconmon-ng only manages rule objects.

## Enable the chart layer

One flag (it needs the Prometheus Operator's `PrometheusRule` CRD):

```bash
helm upgrade kconmon-ng oci://ghcr.io/esdmitrii/charts/kconmon-ng \
  --reset-then-reuse-values --set prometheusRule.enabled=true
```

`--reset-then-reuse-values` (Helm 3.14+) starts from the new chart's
defaults and applies the values you set on earlier releases on top. Plain
`--reuse-values` renders the new templates over the old release's complete
values, so a default added since then never arrives, and an upgrade from a
2.0.x release stops with a message naming this flag. If you keep your values
in a file, pass it with `-f` instead.

The chart ships four rule groups. `kconmon-verdicts` records per-pair
and per-node verdicts, `kconmon-records` writes the records the alerts read,
`kconmon-alerts` evaluates the alerts, and `kconmon-slow` covers the 24h and
7d windows. The alerts come in levels, each with a
`scope` label: `cluster`, `zones`, `nodes`, `node`, `pair` and `agent` for the
network and the agents, `target` for DNS and external targets, `self` for
kconmon-ng itself. An upper level silences the lower ones it explains, inside
the expressions, so one trouble pages once without inhibit rules. The
[Alert runbooks](../reference/alerts.md#one-trouble-one-page) list every alert
with its condition, what keeps it quiet and its timings;
[How alerting works](../alerting/index.md) has the contract and the
guarantees, and [Upgrading to 3.0](../alerting/upgrading-to-3.0.md) maps the
2.5.2 alerts, routes and silences to the new ones.
`ZonePathMTUBlackHole` reads the zone family only where Prometheus holds no
per-pair path MTU series, as under `agent.metrics.detail: zone-only`.
`KconmonExternalAgentDown` reads the lost state of external agents from the
controller and is on by default since 3.0.0; an upgrade with
`--reuse-values` keeps the 2.5.2 `prometheusRule.externalAgentDown.enabled:
false`. Every expression, and the reasoning
behind the awkward ones, is in the
[default alerting rules](../metrics.md#default-alerting-rules) reference.

## Preserve alert timers across restarts

Set these flags on the rule engine. They affect every rule it evaluates.

**Prometheus.** Keep the TSDB on persistent storage and set
`--rules.alert.for-grace-period=0s`. With the default `10m`, Prometheus
skips timer restoration for rules with a shorter `for`. Even a restart
between evaluations can put a firing NodeNetworkDown back into pending
for its full wait. Zero lets short rules restore their timers and removes
the extra wait for nearly due alerts. An alert can then fire as soon as
evaluation resumes. The condition must still hold and the saved state
must be within [the outage tolerance](https://prometheus.io/docs/prometheus/latest/command-line/prometheus/)
(`--rules.alert.for-outage-tolerance`, default `1h`).

**vmalert.** Set both `-remoteWrite.url` and `-remoteRead.url`. Point the
reader at the query endpoint for the same tenant that receives the writes.
For a single VictoriaMetrics instance, for example, use both flags below.

```text
-remoteWrite.url=http://victoriametrics:8428
-remoteRead.url=http://victoriametrics:8428
```

For a cluster, write to vminsert and read from vmselect.
[vmalert restores state](https://docs.victoriametrics.com/victoriametrics/vmalert/#alerts-state-on-restarts)
once at startup. A hot reload does not retry it. Without matching
`ALERTS_FOR_STATE` samples within `-remoteRead.lookback` (default `1h`),
the timer starts over. Check for `restored` in the vmalert UI after a restart.

## Enable the Console layer

The Console layer needs the console, a database and the same CRD:

```yaml
database:
  existingSecret: kconmon-db-app # Secret holding a postgres:// DSN
console:
  enabled: true
  alerting:
    enabled: true # renders a namespaced Role: list prometheusrules, get/create/patch/delete on bundleName only
```

Then build rules on the [Alerting](../console/alerting.md) page. Creating and
editing them needs the `alerts:manage` permission, which the built-in
`operator`, `alert-editor` and `admin` roles hold (`alert-editor` exists for
exactly this: alerting authority without the operator's fleet-config
authority). The builder offers six typed templates, each taking operator
units like percent and rendering the ratio math for you:

- `pair-loss`: packet loss between nodes
- `zone-latency`: cross-zone latency quantile
- `dns-failures`: DNS failure share
- `http-ttfb`: HTTP time-to-first-byte
- `agent-missing`: agent missing on a node
- `external-target-down`: external target failing

plus `raw` for hand-written PromQL. The preview panel runs the expression
against your Prometheus *right now* and reports how many series it matches,
zero named as an answer rather than a failure.

<figure markdown>
  ![New rule form filled in: Name acc-pair-udp-loss-demo, Kind pair-loss, Protocol udp, Loss threshold 50, Source node kc-accept-worker3, Destination node kc-accept-worker5, Severity warning, For at its 5m placeholder, Add label, Add annotation, Enabled ticked](../img/set-up-alerting-rule-builder.png){ loading=lazy }
  <figcaption>Alerting → New rule, filled in: the pair-loss template on UDP, the threshold in percent, scoped to worker3 → worker5, severity warning, <code>for</code> left at its 5m placeholder.</figcaption>
</figure>

One caveat that looks like a bug and is not: your Prometheus must *select*
the object the console writes. A stack that scopes `ruleSelector` by label
will show the rule as `synced` and never fire it until you widen the
selector.

## Tune thresholds

Every built-in rule takes `enabled` / `for` / `severity` / `labels`, plus
the thresholds its [runbook](../reference/alerts.md) names (ratios in
0.0–1.0):

```yaml
prometheusRule:
  enabled: true
  udpLossHigh:
    threshold: 0.25 # page earlier on UDP loss
    holdThreshold: 0.2 # a firing pair stays up above this; at most threshold
    severity: critical
  externalChecksFailing:
    enabled: false # not running external checks
  additionalRules: [] # your own rules, appended verbatim
```

Disabling one removes that rule, and with it whatever it silences: turn off
`nodesUnreachable` and a group of dead nodes pages once per node. Before
retuning, know what the defaults already protect you from. Planned work
(rollouts, failover, a graceful reboot, drain and shutdown, scrape gaps up
to 5 minutes) is silent. Short breaks can count toward
`NodeNetworkFlapping` even when no down alert fires. Some alerts keep their waiting time in
windows of their own and use `for` only to smooth after them, so a `for`
carried over from 2.5.2 can mean something else now: the render refuses
such a value and says what to set. Keep an upper alert's `for` at or below
the `for` of the alerts it silences, or a short break of the upper condition
can let a lower alert page twice. Console-managed rules are tuned in the UI
instead; each rule's threshold, hold and severity are fields on the rule.

## Route notifications

**Chart rules** are ordinary Prometheus alerts: route them with whatever
already handles your alerting (Alertmanager, Grafana Alerting). Every alert
carries `scope` and `severity`, the labels of its level (`node`, or
`source_node` and `destination_node`, `source_zone` and `destination_zone`
where there are zones) and `namespace`; `pod`, `instance` and `job` are not
part of it, so an agent restart does not start a new alert. Inhibit rules
are not needed: the levels silence each other inside the expressions. Remove
any 2.5.2 inhibit rules that name `NodeUnreachable` or `NodeIsolated`.

### A Slack template for the chart's alerts

Every alert's `summary` names the object and how much (`n4: network down,
ingress, 6/7 peers`), and its `description` is the same for every series of
the alert. So a grouped notification can print what is common once in the
header and one line per alert under it. Save this as a template file for
Alertmanager:

```text
{{ define "kconmon.slack.title" -}}
{{ if eq .Status "firing" }}{{ len .Alerts.Firing }} firing{{ else }}resolved{{ end }}: {{ or .CommonLabels.alertname "kconmon-ng" }}{{ with .CommonLabels.severity }} [{{ . }}]{{ end }}
{{- end }}

{{ define "kconmon.slack.text" -}}
{{ with .CommonAnnotations.description }}{{ . }}{{ end }}
{{- range $i, $a := .Alerts }}{{ if lt $i 10 }}
• {{ $a.StartsAt.UTC.Format "15:04" }}{{ if eq $a.Status "resolved" }} resolved{{ end }} {{ if not $.CommonLabels.alertname }}{{ $a.Labels.alertname }}: {{ end }}{{ $a.Annotations.summary }}{{ end }}{{ end }}
{{- if gt (len .Alerts) 10 }}
… and {{ len (slice .Alerts 10) }} more in Alertmanager{{ end }}
{{- with .CommonAnnotations.runbook_url }}
<{{ . }}|Runbook>{{ end }}
{{- end }}
```

and route the chart's alerts to it:

```yaml
templates:
  - /etc/alertmanager/templates/kconmon.tmpl
route:
  routes:
    - matchers: ['namespace="kconmon"', 'scope=~".+"'] # the release namespace
      receiver: kconmon-slack
      group_by: [alertname, namespace]
      group_wait: 30s
      group_interval: 2m
      repeat_interval: 4h
receivers:
  - name: kconmon-slack
    slack_configs:
      - channel: "#network-alerts"
        send_resolved: true
        title: '{{ template "kconmon.slack.title" . }}'
        text: '{{ template "kconmon.slack.text" . }}'
```

Three dead nodes of twelve then arrive as one message: `1 firing:
NodesUnreachable [critical]`, the description, and `• 10:02 3 nodes
unreachable: n08, n09, n10`. Ten NodeLost alerts at once never happen (that is
NodesUnreachable), but a pair alert on many pairs does, and the list stops at
ten lines. The `nodes` and `zones` annotations hold the full lists past the
five names a summary carries; print them in a thread or read them in
Alertmanager. Grouped by `namespace` alone, one message carries every
kconmon-ng alert of the cluster and each line starts with its alert name.

**A trouble that changes level** reads as a resolve of one alert and a page
of another: a NodeLost that resolves when a second node hangs, and a
NodesUnreachable a minute or two later; the reverse when the group shrinks
to one node. With `send_resolved: true` both messages arrive, and the
start times on the lines show they are one trouble. The
[handovers](../reference/alerts.md#handovers-when-one-trouble-changes-level)
list every case with its timings.

### A shadow week before the alerts page

To run the 3.0 alerts beside an older monitor before they page anyone, label
them and send that label to a channel of its own:

```yaml
prometheusRule:
  enabled: true
  additionalLabels:
    shadow: "true"
```

```yaml
route:
  routes:
    - matchers: ['shadow="true"']
      receiver: kconmon-shadow
      group_by: [alertname, namespace]
      continue: false
```

Put the route first, so nothing else matches the shadow alerts, and point
`kconmon-shadow` at a Slack channel with the template above. After a week
of comparing, drop the label and the alerts take the normal routes.
[Replacing goldpinger](../alerting/replacing-goldpinger.md) has what to
compare during that week.

**The Console delivers webhooks itself**, off Prometheus's alert state, with
no Alertmanager involved. Configure an encryption key first. It seals the
per-endpoint signing secrets at rest (AES-256-GCM), and without it endpoint
creation and testing answer `503`, naming `webhooks.encryptionKeyFile` (console
config) and `console.webhooks.existingSecret` (Helm, base64 of 32 random
bytes):

```yaml
console:
  webhooks:
    existingSecret: kconmon-webhook-key # key: console-webhooks-encryption-key
```

With `networkPolicy.enabled`, a receiver running as a pod in the cluster also
needs a selector peer on its pod port (the Service's `targetPort`) in
`console.networkPolicy.webhookEgress`, on every CNI; the default rule is an
`ipBlock` meant for receivers outside the cluster. On Calico and Antrea that
`ipBlock` also matches every pod on 80 and 443 unless
`networkPolicy.clusterCIDRs` carves the cluster out. See
[NetworkPolicy on Cilium, Calico and Antrea](../configuration.md#networkpolicy-and-cilium).

Then add endpoints under Settings → Webhooks (this needs `webhooks:manage`,
which only the `admin` role holds: an endpoint URL plus a signing secret is
credential material). Each endpoint subscribes to events from a closed
vocabulary: `alert.fired`, `alert.resolved`, `incident.created`,
`incident.resolved`, `incident.reopened`, and has a format: the console's own
JSON, a Slack message, a Telegram bot message or an Alertmanager webhook
payload ([formats](../console/settings.md#formats)). An open maintenance window holds
back `alert.fired` and `alert.resolved` for every alert its scope covers
([how the hold works](../console/alerting.md#webhooks)); it does not touch
what Alertmanager delivers for the chart's rules.

### Will I get paged twice?

Only if you wire it that way. The two delivery paths are independent, and the
console-written `PrometheusRule` is an ordinary rule object to Prometheus: if
your Alertmanager's routes match its alerts, Alertmanager delivers them *and*
the console's webhook watcher delivers them. One alert, two pages. Every
managed rule carries two reserved labels, `severity` and
`kconmon_ng_rule_id`, precisely so you can decide. Route or silence on
`kconmon_ng_rule_id` in Alertmanager when the console webhook should own
delivery, or simply do not subscribe an endpoint to the alert events when
Alertmanager should. The reverse overlap does not exist: the watcher fires
only for alerts carrying `kconmon_ng_rule_id`, so the chart's bundled rules
never arrive through console webhooks; an unmanaged firing alert belongs to
whoever owns that rule.

## The payload on the wire

Alert-family deliveries (`alert.fired` / `alert.resolved`) carry this body:

| Field | Meaning |
| --- | --- |
| `event` | `alert.fired` or `alert.resolved` |
| `sentAt` | when this delivery was built; marshalled once, so stable across retries, but not across replicas |
| `alert.ruleId` | the console rule's id, off the `kconmon_ng_rule_id` label; never empty |
| `alert.ruleName` | the alert's name as *Prometheus* knows it (the sanitized alertname) |
| `alert.severity` | the rule's severity |
| `alert.expr` | the rendered PromQL; `""` if the row could not be resolved |
| `alert.labels` | Prometheus's label set for this alert instance, verbatim; includes `alertname`, `severity`, `kconmon_ng_rule_id`; never null |
| `alert.annotations` | the alert's annotations, verbatim; never null |
| `alert.firedAt` | Prometheus's `activeAt`: when the expression started matching, not when the console noticed; stable across replicas |
| `alert.resolvedAt` | null on `alert.fired`, set on `alert.resolved` |

Shaped like this (values illustrative):

```json
{
  "event": "alert.fired",
  "sentAt": "2026-08-30T10:15:02Z",
  "alert": {
    "ruleId": "3f2a…",
    "ruleName": "M02M03UdpLoss",
    "severity": "warning",
    "expr": "kconmon_ng_udp_packet_loss_ratio{…} > 0.5",
    "labels": { "alertname": "M02M03UdpLoss", "severity": "warning", "kconmon_ng_rule_id": "3f2a…" },
    "annotations": { "summary": "…" },
    "firedAt": "2026-08-30T10:14:31Z",
    "resolvedAt": null
  }
}
```

Incident-family deliveries carry `{event, incident, at}` instead, where
`incident` is `{id, title, scope, status, fromAt, toAt, createdBy}`; notes
and pinned findings are left out of the wire body on purpose. A **Test** ping
uses `event: "test"` with a synthetic incident in the same envelope, so your
receiver needs one parser, not two.

**Dedupe on `(event, ruleId, labels, firedAt)`.** One poller holds
a database lock and resumes from saved state after failover. A failed
state write or a retry can repeat an edge.

## Verify the signature

Every delivery carries `X-Kconmon-Signature: sha256=<hex>`: an HMAC-SHA256
over the **exact raw body bytes**, keyed with the endpoint's signing secret.
Verify against the bytes you received, before parsing:

```bash
echo -n "$RAW_BODY" | openssl dgst -sha256 -hmac "$ENDPOINT_SECRET" -hex
```

The secret is yours: you supply it when creating the endpoint (required,
since every delivery is signed), and it is **write-only** thereafter. No API
response ever returns it; an update that omits the `secret` field keeps the
stored one, so "retrieve the secret" is not an operation that exists. Store
it in your receiver at creation time. At rest it lives encrypted under the
`console-webhooks-encryption-key` from the values above.

## How delivery behaves

- **Retries climb a fixed ladder**: immediately, then ~30s, then ~5m, each
  non-zero rung jittered ±20%. A delivery reaches exactly one terminal
  outcome: succeed on the third attempt and it counts as one `ok`, not two
  failures and a success
  (`kconmon_ng_console_webhook_deliveries_total` counts deliveries, never
  attempts).
- **`resolvedAt` is only as precise as `console.webhooks.alertPollInterval`**
  (30s by default). A resolution is detected by the alert's absence from a
  poll, so the timestamp means "somewhere in the interval ending here".
- **The Test button is one shot, on purpose.** An operator clicking it is
  asking a question and waiting for the answer on the endpoint row; a test
  that silently retried for five minutes would answer a different question.

## Test the path

**Test** on a webhook endpoint answers "can I reach you": it sends the
probe-shaped payload described above and records the outcome verbatim on the
row.

<figure markdown>
  ![Settings scrolled to Webhooks, below the Users card: the acc-hooks-sink endpoint with its URL on webhook-receiver.kconmon.svc.cluster.local cut short in the row, subscribed to incident.created, incident.resolved, incident.reopened, alert.fired and alert.resolved, badged enabled, signed and ok with the timestamp 9/26/2026, 06:02:27, the Test, Edit and Delete actions and the line Test queued; the outcome lands on this row; Configuration export / import below](../img/set-up-alerting-webhook-test.png){ loading=lazy }
  <figcaption>Settings → Webhooks right after <em>Test</em>: one endpoint subscribed to five event types, its row carrying <em>enabled</em>, <em>signed</em> and the last recorded outcome, <em>ok</em>, with the confirmation that the test was queued and its outcome lands on this row.</figcaption>
</figure>

To test the whole path (rule, Prometheus, delivery), break something real on
a disposable stand. [The demo](../demo/breaking-cni.md) blackholes UDP
between two nodes of a kind cluster, watches `UDPLossHigh` go pending within
half a minute, declares a console rule scoped to that pair with `for` left
blank, and points a signed webhook endpoint at it. Better to learn your paging
path works from that than from a real incident.
