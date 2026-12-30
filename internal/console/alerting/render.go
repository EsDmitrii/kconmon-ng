// Package alerting turns console-managed alert-rule rows into deterministic PromQL expressions and
// into ONE PrometheusRule bundle object; ALERTING.md restates these.
package alerting

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Metric-name and expression constants. See the package doc block.
const (
	// MetricPrefix is the DEFAULT config.metricsPrefix (internal/config/defaults.go:8,
	// internal/console/config/config.go:484).
	MetricPrefix = "kconmon_ng"

	// RateWindow is the range-vector window every rate() template uses.
	RateWindow = "5m"

	// TTFBQuantile is the fixed quantile of the http-ttfb template.
	TTFBQuantile = 0.95

	// The metric-family SUFFIXES. Everything after the configurable prefix is
	// fixed by the exporter, so these are constants and the prefix is not.
	suffixUDPLoss        = "_udp_packet_loss_ratio"
	suffixICMPLoss       = "_icmp_packet_loss_ratio"
	suffixTCPResults     = "_tcp_results_total"
	suffixUDPRTT         = "_udp_rtt_seconds"
	suffixICMPRTT        = "_icmp_rtt_seconds"
	suffixTCPDuration    = "_tcp_total_duration_seconds"
	suffixDNSResults     = "_dns_results_total"
	suffixHTTPTTFB       = "_http_ttfb_seconds"
	suffixExternalResult = "_external_results_total"
	suffixNodeAgent      = "_node_agent"
	suffixNodeAgentPod   = "_node_agent_pod"
	suffixNodeReady      = "_node_ready"
	suffixNodeSched      = "_node_schedulable"

	// NodeDownRecord is the chart's per-node NodeLost/NodeNetworkDown condition. Its name carries no
	// metric prefix, like every recording rule the chart writes.
	NodeDownRecord = "kconmon:node_down:bool"

	// PairDownRecord is the chart's per-pair down verdict.
	PairDownRecord = "kconmon:pair_down:bool"

	// AgentMissingRecord is the chart's KconmonAgentsMissing condition per node, 1 or 0 for every node
	// expected to run an agent, written while that rule is on.
	AgentMissingRecord = "kconmon:agent_missing:bool"

	// ClusterDownRecord and ZoneSplitRecord are ClusterNetworkDown's and ZonePartition's strict
	// records, written while those rules are on.
	ClusterDownRecord = "kconmon:cluster_down:bool"
	ZoneSplitRecord   = "kconmon:zone_split:bool"

	// chartRecordBridge is how long the agent-missing template keeps the chart record's last value and
	// stays off its own computation once the record is gone: the chart's gapBridge at a 60s resolution,
	// so a rule-evaluation gap of five minutes neither ends a page nor lets the template's own verdict,
	// which knows nothing of the chart's group alerts, page a node the chart keeps quiet.
	chartRecordBridge = "7m"

	// nodeDownHold is how long a node or cluster verdict keeps the agent-missing template quiet after
	// it ends: a node back from a network fault reports a lost agent until the agent registers again.
	nodeDownHold = "10m"

	// Without the chart's record the agent-missing template computes the chart's per-node condition
	// at its default windows: a pod or absent state for most of agentMostOf, or lost for all of
	// agentLostFor; it ends once agentRecent shows the agent back. agentLookback bridges two missed
	// 60s scrapes; the subquery step suits any scrape interval up to 60s. A CrashLoopBackOff within
	// agentCrashHold counts as out of service, since the kubelet's back-off caps at 5m and an agent
	// that works minutes between crashes is out only about half of each cycle; only a back-off seen
	// in at least agentLoopSamples scrapes and a minute in all counts so (agentLoopShare of
	// agentMostOf), the chart's max(1m, 3 x resolution) without knowing the resolution, and once it
	// has, for agentCrashHold after.
	agentMostOf      = "15m"
	agentLostFor     = "10m"
	agentRecent      = "2m"
	agentLookback    = "2m30s"
	agentStep        = "1m"
	agentCrashHold   = "6m"
	agentLoopSamples = "3"
	agentLoopShare   = "0.06"

	// pairOnsetHold is how long a pair's loss must stay above the threshold, and its series exist,
	// before the rule's own `for` starts. At a 60s scrape the chart's pair verdict needs more than half
	// of its 4m window failing plus a scrape and an evaluation, about 3m30s after the loss gauge moves:
	// a shorter hold pages the pair before the verdict that hides it exists.
	pairOnsetHold = "4m"
	pairOnsetStep = "30s"
)

// Renderer renders alert rules against ONE metric prefix; a renderer built from the wrong prefix
// produces syntactically perfect PromQL over series that do not exist.
type Renderer struct {
	// prefix is the resolved metric prefix, never empty (NewRenderer folds ""
	// into MetricPrefix).
	prefix string
}

// NewRenderer builds a Renderer for prefix; an empty or whitespace-only prefix means MetricPrefix.
func NewRenderer(prefix string) Renderer {
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = MetricPrefix
	}
	return Renderer{prefix: p}
}

// Prefix reports the metric prefix this renderer emits, so cmd/console can log
// what it actually settled on.
func (r Renderer) Prefix() string { return r.prefix }

// metric joins the renderer's prefix to a family suffix.
func (r Renderer) metric(suffix string) string { return r.prefix + suffix }

const (
	BundleAPIVersion = "monitoring.coreos.com/v1"
	BundleKind       = "PrometheusRule"

	// GroupName is the ONE group every managed rule lands in.
	GroupName = "kconmon-ng-console"

	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "kconmon-ng-console"

	// RuleIDsAnnotation carries the comma-joined sorted uuids of the rules the
	// bundle was rendered from; the sync layer diffs on it without parsing the
	// spec.
	RuleIDsAnnotation = "kconmon-ng.io/rule-ids"

	// RuleIDLabel and SeverityLabel are added to every rule entry and are
	// therefore RESERVED: a user label of either name is an error, never a
	// silent override.
	RuleIDLabel   = "kconmon_ng_rule_id"
	SeverityLabel = "severity"
)

// Closed sets.
const (
	KindPairLoss           = "pair-loss"
	KindZoneLatency        = "zone-latency"
	KindDNSFailures        = "dns-failures"
	KindHTTPTTFB           = "http-ttfb"
	KindAgentMissing       = "agent-missing"
	KindExternalTargetDown = "external-target-down"
	KindRaw                = "raw"
)

var (
	validProtocols  = []string{"tcp", "udp", "icmp"}
	validQuantiles  = []float64{0.5, 0.95, 0.99}
	validSeverities = []string{"info", "warning", "critical"}

	// peerGroupBy / dnsGroupBy / externalGroupBy are the by clauses of the aggregating templates.
	peerGroupBy     = []string{"source_node", "destination_node", "source_zone", "destination_zone"}
	zoneGroupBy     = []string{"le", "source_zone", "destination_zone"}
	dnsGroupBy      = []string{"host", "resolver", "source_node", "source_zone"}
	httpGroupBy     = []string{"le", "url", "source_node", "source_zone"}
	externalGroupBy = []string{"target", "target_kind", "source_node", "source_zone"}
)

// Rule is the render engine's input.
type Rule struct {
	ID          string
	Name        string
	Kind        string
	Params      map[string]any
	Severity    string
	ForNS       int64
	Labels      map[string]string
	Annotations map[string]string
	Enabled     bool
}

// ---------------------------------------------------------------------------
// Param schemas — closed. An unknown key is an error, never a default.
// ---------------------------------------------------------------------------

type paramType int

const (
	typeNumber paramType = iota
	typeString
	typeObject
)

func (t paramType) String() string {
	switch t {
	case typeNumber:
		return "a number"
	case typeString:
		return "a string"
	case typeObject:
		return "an object"
	default:
		return "a value"
	}
}

type paramSpec struct {
	Type     paramType
	Required bool
}

var scopeSchema = map[string]paramSpec{
	"sourceNode": {Type: typeString},
	"destNode":   {Type: typeString},
}

var kindSchemas = map[string]map[string]paramSpec{
	KindPairLoss: {
		"protocol":         {Type: typeString, Required: true},
		"thresholdPercent": {Type: typeNumber, Required: true},
		"scope":            {Type: typeObject},
	},
	KindZoneLatency: {
		"protocol":    {Type: typeString, Required: true},
		"quantile":    {Type: typeNumber, Required: true},
		"thresholdMs": {Type: typeNumber, Required: true},
		"sourceZone":  {Type: typeString},
		"destZone":    {Type: typeString},
	},
	KindDNSFailures: {
		"thresholdPercent": {Type: typeNumber, Required: true},
	},
	KindHTTPTTFB: {
		"thresholdMs": {Type: typeNumber, Required: true},
		"url":         {Type: typeString},
	},
	// agent-missing takes NO params. forMinutes lives in Rule.ForNS, which the
	// builder owns, so accepting it here would create two places that mean
	// "how long before this fires".
	KindAgentMissing:       {},
	KindExternalTargetDown: {"targetName": {Type: typeString}},
	KindRaw:                {"expr": {Type: typeString, Required: true}},
}

// KnownKinds returns the closed set of template kinds, sorted.
func KnownKinds() []string {
	return slices.Sorted(maps.Keys(kindSchemas))
}

// ValidKind reports whether kind is in the closed set.
func ValidKind(kind string) bool {
	_, ok := kindSchemas[kind]
	return ok
}

// ---------------------------------------------------------------------------
// Render
// ---------------------------------------------------------------------------

// Render turns one rule into a PromQL expression.
//
//nolint:gocritic // hugeParam: the value receiver is the signature pinned
func (r Renderer) Render(rule Rule) (expr string, err error) {
	schema, ok := kindSchemas[rule.Kind]
	if !ok {
		return "", fmt.Errorf("unknown kind %q (known: %s)", rule.Kind, strings.Join(KnownKinds(), ", "))
	}
	if err := checkSchema(rule.Kind, rule.Params, schema); err != nil {
		return "", err
	}

	switch rule.Kind {
	case KindPairLoss:
		return r.renderPairLoss(rule.Params)
	case KindZoneLatency:
		return r.renderZoneLatency(rule.Params)
	case KindDNSFailures:
		return r.renderDNSFailures(rule.Params)
	case KindHTTPTTFB:
		return r.renderHTTPTTFB(rule.Params)
	case KindAgentMissing:
		return r.renderAgentMissing(), nil
	case KindExternalTargetDown:
		return r.renderExternalTargetDown(rule.Params)
	case KindRaw:
		return renderRaw(rule.Params)
	default:
		// Unreachable: kindSchemas is the closed set and it was checked above.
		return "", fmt.Errorf("unknown kind %q", rule.Kind)
	}
}

// renderAgentMissing yields one series per node whose cluster agent is missing: the chart's own
// KconmonAgentsMissing condition per node, without its fleet collapse. Where the chart writes that
// condition the template reads it, so the two agree whatever the chart's windows and resolution;
// where it does not, the template computes it from the controller's gauges.
func (r Renderer) renderAgentMissing() string {
	chart := "last_over_time(" + AgentMissingRecord + "[" + chartRecordBridge + "])"
	return "group by (node) (" + chart + " == 1) or (" + r.agentMissingOwn() + " unless on () group(" + chart + "))"
}

// agentMissingOwn is the chart's per-node condition at its default windows, from the gauges: the pod
// pending or crashlooping, not ready while the agent is not registered (a registered agent whose pod
// is not ready is KconmonAgentStarved's), or the agent absent, for most of 15 minutes, a lasting
// crashloop's runs included; or lost to the controller for 10 minutes. The node must have been Ready
// over the whole window. Cordon and the chart's node, cluster and zone verdicts enter only through
// unless; the chart's agent alert is quiet under all of them.
func (r Renderer) agentMissingOwn() string {
	last := func(suffix, sel string) string {
		return "max by (node) (last_over_time(" + r.metric(suffix) + sel + "[" + agentLookback + "]))"
	}
	podTrouble := last(suffixNodeAgentPod, `{state=~"pending|crashloop"}`)
	missing := "clamp_max(" + podTrouble +
		" + (" + last(suffixNodeAgentPod, `{state="not_ready"}`) +
		" unless on (node) " + last(suffixNodeAgent, `{external="false",state="registered"}`) + " == 1" +
		" or 0 * " + podTrouble + ")" +
		" + " + last(suffixNodeAgent, `{external="false",state="absent"}`) + ", 1)"
	crashSel := r.metric(suffixNodeAgentPod) + `{state="crashloop"}`
	crash := "max by (node) (max_over_time(" + crashSel + "[" + agentCrashHold + "])) == 1"
	// Held like the chart's: the first early back-off leaving the window before the next is seen
	// would otherwise break a lasting crashloop's page in two.
	loop := "group by (node) (max_over_time((max by (node) (sum_over_time(" + crashSel + "[" + agentMostOf + "])) >= " +
		agentLoopSamples + " and on (node) max by (node) (avg_over_time(" + crashSel + "[" + agentMostOf + "])) > " +
		agentLoopShare + ")[" + agentCrashHold + ":" + agentStep + "]))"
	readyOver := func(window string) string {
		return " and on (node) min by (node) (min_over_time(" + r.metric(suffixNodeReady) + "[" + window + "])) == 1" +
			" and on (node) group by (node) (last_over_time(" + r.metric(suffixNodeReady) +
			"[" + agentLookback + "] offset " + window + "))"
	}
	most := func(e string) string {
		return "avg_over_time((" + e + ")[" + agentMostOf + ":" + agentStep + "]) > 0.5"
	}
	return "group by (node) ((" + most(crash+" or "+missing) + " and on (node) " + loop + " or " + most(missing) + ")" +
		" and on (node) (max_over_time((" + missing + ")[" + agentRecent + ":" + agentStep + "]) == 1 or " +
		crash + " and on (node) " + loop + ")" + readyOver(agentMostOf) +
		" or min_over_time((" + last(suffixNodeAgent, `{external="false",state="lost"}`) + ")[" +
		agentLostFor + ":" + agentStep + "]) == 1" + readyOver(agentLostFor) + ")" +
		" unless on (node) " + r.metric(suffixNodeSched) + " == 0" +
		" unless on (node) max_over_time(" + NodeDownRecord + "[" + nodeDownHold + "]) == 1" +
		" unless on () max_over_time(" + ClusterDownRecord + "[" + nodeDownHold + "]) == 1" +
		" unless on () max_over_time(" + ZoneSplitRecord + "[" + nodeDownHold + "]) == 1"
}

func (r Renderer) renderPairLoss(params map[string]any) (expr string, err error) {
	protocol, err := enumParam(KindPairLoss, params, "protocol", validProtocols)
	if err != nil {
		return "", err
	}
	threshold, err := percentParam(KindPairLoss, params, "thresholdPercent")
	if err != nil {
		return "", err
	}
	scope, err := scopeMatchers(params)
	if err != nil {
		return "", err
	}

	// TCP has no packet-loss gauge (it is a connect probe, not a packet
	// stream): its loss is the failure share of the results counter. UDP and
	// ICMP publish a ratio gauge and are read directly.
	var series, loss string
	switch protocol {
	case "tcp":
		series = r.metric(suffixTCPResults) + selector(scope)
		loss = failureRatio(r.metric(suffixTCPResults), peerGroupBy, scope)
	case "udp":
		series = r.metric(suffixUDPLoss) + selector(scope)
		loss = series + " * 100"
	default:
		series = r.metric(suffixICMPLoss) + selector(scope)
		loss = series + " * 100"
	}
	// The offset term makes a series that just appeared, or came back from an unscraped stretch,
	// wait out the hold too: min_over_time alone would judge it on its few new samples.
	return "min_over_time((" + loss + ")[" + pairOnsetHold + ":" + pairOnsetStep + "]) > " + formatNumber(threshold) +
		" and on (source_node, destination_node) " + series + " offset " + pairOnsetHold +
		pairDownUnless + r.agentGoneUnless(), nil
}

// agentGoneUnless keeps out a pair whose destination agent was not registered within the rate
// window: a restarting or crashlooping agent refuses connects and drops probes, and that is the
// agent-missing trouble (or a planned rollout), not the pair's.
func (r Renderer) agentGoneUnless() string {
	return " unless on (destination_node) label_replace(max by (node) (max_over_time(" + r.metric(suffixNodeAgent) +
		`{state!="registered"}[` + RateWindow + `])) == 1, "destination_node", "$1", "node", "(.*)")`
}

// pairDownUnless keeps a pair the chart's verdict calls down out of the loss rule: the chart already
// pages that pair (or the node or cluster above it), and one trouble gives one page. Held over the
// rate window, so the failure share's tail after the pair recovers is not a second page. Without the
// chart's rules the record is absent and the term changes nothing.
const pairDownUnless = " unless on (source_node, destination_node) max_over_time(" + PairDownRecord + "[" + RateWindow + "]) == 1"

func (r Renderer) renderZoneLatency(params map[string]any) (expr string, err error) {
	protocol, err := enumParam(KindZoneLatency, params, "protocol", validProtocols)
	if err != nil {
		return "", err
	}
	quantile, err := numberParam(KindZoneLatency, params, "quantile")
	if err != nil {
		return "", err
	}
	if !slices.Contains(validQuantiles, quantile) {
		return "", fmt.Errorf("%s: param %q must be one of %s, got %s",
			KindZoneLatency, "quantile", formatNumberList(validQuantiles), formatNumber(quantile))
	}
	thresholdMs, err := positiveParam(KindZoneLatency, params, "thresholdMs")
	if err != nil {
		return "", err
	}

	var histogram string
	switch protocol {
	case "tcp":
		histogram = r.metric(suffixTCPDuration)
	case "udp":
		histogram = r.metric(suffixUDPRTT)
	default:
		histogram = r.metric(suffixICMPRTT)
	}

	matchers := make([]matcher, 0, 2)
	for _, p := range []struct{ param, label string }{
		{"sourceZone", "source_zone"},
		{"destZone", "destination_zone"},
	} {
		v, ok, err := optionalStringParam(KindZoneLatency, params, p.param)
		if err != nil {
			return "", err
		}
		if ok {
			matchers = append(matchers, matcher{p.label, v})
		}
	}

	return quantileExpr(quantile, histogram, zoneGroupBy, matchers, thresholdMs), nil
}

func (r Renderer) renderDNSFailures(params map[string]any) (expr string, err error) {
	threshold, err := percentParam(KindDNSFailures, params, "thresholdPercent")
	if err != nil {
		return "", err
	}
	return failureRatioExpr(r.metric(suffixDNSResults), dnsGroupBy, nil, threshold), nil
}

func (r Renderer) renderHTTPTTFB(params map[string]any) (expr string, err error) {
	thresholdMs, err := positiveParam(KindHTTPTTFB, params, "thresholdMs")
	if err != nil {
		return "", err
	}
	var matchers []matcher
	url, ok, err := optionalStringParam(KindHTTPTTFB, params, "url")
	if err != nil {
		return "", err
	}
	if ok {
		matchers = append(matchers, matcher{"url", url})
	}
	return quantileExpr(TTFBQuantile, r.metric(suffixHTTPTTFB), httpGroupBy, matchers, thresholdMs), nil
}

func (r Renderer) renderExternalTargetDown(params map[string]any) (expr string, err error) {
	var matchers []matcher
	target, ok, err := optionalStringParam(KindExternalTargetDown, params, "targetName")
	if err != nil {
		return "", err
	}
	if ok {
		matchers = append(matchers, matcher{"target", target})
	}
	// A refused probe increments external_denied_total and NOT external_results_total
	// (docs/metrics.md:88-93).
	failing := append(slices.Clone(matchers), matcher{"result", "fail"})
	return "sum by (" + strings.Join(externalGroupBy, ", ") + ") (rate(" +
		r.metric(suffixExternalResult) + selector(failing) + "[" + RateWindow + "])) > 0", nil
}

func renderRaw(params map[string]any) (expr string, err error) {
	raw, _ := params["expr"].(string)
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s: param %q must not be empty", KindRaw, "expr")
	}
	// Verbatim, including the operator's whitespace: there is no Prometheus parser in this module.
	return raw, nil
}

// failureRatioExpr builds "failed share of a results counter, in percent".
func failureRatioExpr(metric string, groupBy []string, scope []matcher, thresholdPercent float64) string {
	return failureRatio(metric, groupBy, scope) + " > " + formatNumber(thresholdPercent)
}

// failureRatio is the failing share of a results counter, in percent.
func failureRatio(metric string, groupBy []string, scope []matcher) string {
	by := "sum by (" + strings.Join(groupBy, ", ") + ") "
	failing := append(slices.Clone(scope), matcher{"result", "fail"})
	return "100 * " + by + "(rate(" + metric + selector(failing) + "[" + RateWindow + "])) / " +
		by + "(rate(" + metric + selector(scope) + "[" + RateWindow + "]))"
}

// quantileExpr builds a histogram_quantile over a *_bucket series, converted
// from seconds to milliseconds so the threshold stays in operator units.
func quantileExpr(quantile float64, histogram string, groupBy []string, scope []matcher, thresholdMs float64) string {
	return "histogram_quantile(" + formatNumber(quantile) + ", sum by (" +
		strings.Join(groupBy, ", ") + ") (rate(" + histogram + "_bucket" + selector(scope) +
		"[" + RateWindow + "]))) * 1000 > " + formatNumber(thresholdMs)
}

// ---------------------------------------------------------------------------
// Param plumbing
// ---------------------------------------------------------------------------

type matcher struct {
	name  string
	value string
}

func selector(matchers []matcher) string {
	if len(matchers) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, m := range matchers {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(m.name)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(m.value))
		b.WriteString(`"`)
	}
	b.WriteByte('}')
	return b.String()
}

var labelValueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeLabelValue(v string) string { return labelValueEscaper.Replace(v) }

// formatNumber pins %g formatting: 5 renders "5", 0.95 renders "0.95".
func formatNumber(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

func formatNumberList(vs []float64) string {
	parts := make([]string, 0, len(vs))
	for _, v := range vs {
		parts = append(parts, formatNumber(v))
	}
	return strings.Join(parts, ", ")
}

// checkSchema enforces the closed schema: unknown keys rejected, required keys
// present, declared types honoured. Every message names the param, and keys are
// walked in sorted order so the same bad input always produces the same error.
func checkSchema(context string, params map[string]any, schema map[string]paramSpec) error {
	for _, key := range slices.Sorted(maps.Keys(params)) {
		spec, known := schema[key]
		if !known {
			return fmt.Errorf("%s: unknown param %q (known: %s)",
				context, key, strings.Join(slices.Sorted(maps.Keys(schema)), ", "))
		}
		if !matchesType(params[key], spec.Type) {
			return fmt.Errorf("%s: param %q must be %s", context, key, spec.Type)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(schema)) {
		if !schema[key].Required {
			continue
		}
		if _, present := params[key]; !present {
			return fmt.Errorf("%s: param %q is required", context, key)
		}
	}
	return nil
}

func matchesType(v any, want paramType) bool {
	switch want {
	case typeString:
		_, ok := v.(string)
		return ok
	case typeObject:
		_, ok := v.(map[string]any)
		return ok
	case typeNumber:
		_, ok := asFloat(v)
		return ok
	default:
		return false
	}
}

// asFloat accepts every numeric shape a JSONB round-trip can produce.
func asFloat(v any) (f float64, ok bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func numberParam(context string, params map[string]any, name string) (value float64, err error) {
	v, ok := asFloat(params[name])
	if !ok {
		return 0, fmt.Errorf("%s: param %q must be a number", context, name)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%s: param %q must be a finite number", context, name)
	}
	return v, nil
}

func percentParam(context string, params map[string]any, name string) (value float64, err error) {
	v, err := numberParam(context, params, name)
	if err != nil {
		return 0, err
	}
	if v < 0 || v > 100 {
		return 0, fmt.Errorf("%s: param %q must be between 0 and 100, got %s", context, name, formatNumber(v))
	}
	return v, nil
}

func positiveParam(context string, params map[string]any, name string) (value float64, err error) {
	v, err := numberParam(context, params, name)
	if err != nil {
		return 0, err
	}
	if v <= 0 {
		return 0, fmt.Errorf("%s: param %q must be greater than 0, got %s", context, name, formatNumber(v))
	}
	return v, nil
}

func enumParam(context string, params map[string]any, name string, allowed []string) (value string, err error) {
	v, _ := params[name].(string)
	if !slices.Contains(allowed, v) {
		return "", fmt.Errorf("%s: param %q must be one of %s, got %q",
			context, name, strings.Join(allowed, ", "), v)
	}
	return v, nil
}

// optionalStringParam returns ok=false when the key is absent, and an error
// when it is present but blank — an operator who typed a scope and then cleared
// it must not silently get an unscoped rule.
func optionalStringParam(context string, params map[string]any, name string) (value string, present bool, err error) {
	raw, ok := params[name]
	if !ok {
		return "", false, nil
	}
	v, _ := raw.(string)
	if strings.TrimSpace(v) == "" {
		return "", false, fmt.Errorf("%s: param %q must not be empty", context, name)
	}
	return v, true, nil
}

func scopeMatchers(params map[string]any) (matchers []matcher, err error) {
	raw, ok := params["scope"]
	if !ok {
		return nil, nil
	}
	scope, _ := raw.(map[string]any)
	const context = KindPairLoss + ": scope"
	if err := checkSchema(context, scope, scopeSchema); err != nil {
		return nil, err
	}
	// Fixed order, never map order: source first, then destination.
	out := make([]matcher, 0, 2)
	for _, p := range []struct{ param, label string }{
		{"sourceNode", "source_node"},
		{"destNode", "destination_node"},
	} {
		v, present, err := optionalStringParam(context, scope, p.param)
		if err != nil {
			return nil, err
		}
		if present {
			out = append(out, matcher{p.label, v})
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// FormatPromDuration
// ---------------------------------------------------------------------------

// FormatPromDuration renders a nanosecond duration as a Prometheus duration string; the rule is
// "largest unit that divides evenly, otherwise the next one down".
func FormatPromDuration(ns int64) (duration string, err error) {
	const (
		millisecond = int64(1_000_000)
		second      = 1000 * millisecond
		minute      = 60 * second
		hour        = 60 * minute
		day         = 24 * hour
	)
	switch {
	case ns < 0:
		return "", fmt.Errorf("duration must not be negative, got %dns", ns)
	case ns == 0:
		return "0s", nil
	}
	for _, u := range []struct {
		size int64
		unit string
	}{
		{day, "d"}, {hour, "h"}, {minute, "m"}, {second, "s"}, {millisecond, "ms"},
	} {
		if ns%u.size == 0 {
			return strconv.FormatInt(ns/u.size, 10) + u.unit, nil
		}
	}
	return "", fmt.Errorf("duration %dns is not a whole number of milliseconds", ns)
}

// ---------------------------------------------------------------------------
// ParsePromDuration
// ---------------------------------------------------------------------------

// promDurationUnit is one entry of the Prometheus duration grammar; the order is load-bearing
// twice: it is the legality check for a composite string (a unit may only be followed by a smaller
// one).
var promDurationUnits = []struct {
	name string
	size int64
}{
	{"y", 365 * 24 * int64(time.Hour)},
	{"w", 7 * 24 * int64(time.Hour)},
	{"d", 24 * int64(time.Hour)},
	{"h", int64(time.Hour)},
	{"m", int64(time.Minute)},
	{"s", int64(time.Second)},
	{"ms", int64(time.Millisecond)},
}

// ParsePromDuration reads a Prometheus duration string and returns nanoseconds; the formatter never
// emits one, but a hand-written rule routinely.
func ParsePromDuration(s string) (ns int64, err error) {
	if s == "" {
		return 0, errors.New("duration must not be empty")
	}
	if s == "0" {
		return 0, nil
	}

	var (
		total int64
		next  int // the first promDurationUnits index the next component may use
	)
	for i := 0; i < len(s); {
		digits, unit, rest, err := scanPromDurationComponent(s, i)
		if err != nil {
			return 0, err
		}
		i = rest

		idx := slices.IndexFunc(promDurationUnits, func(u struct {
			name string
			size int64
		},
		) bool {
			return u.name == unit
		})
		if idx < 0 {
			return 0, fmt.Errorf("duration %q: unknown unit %q, want one of ms, s, m, h, d, w, y", s, unit)
		}
		if idx < next {
			return 0, fmt.Errorf("duration %q: unit %q is repeated or out of order; "+
				"units must descend through y, w, d, h, m, s, ms and appear at most once", s, unit)
		}
		next = idx + 1

		value, convErr := strconv.ParseInt(digits, 10, 64)
		if convErr != nil {
			return 0, fmt.Errorf("duration %q: %s%s does not fit in an int64", s, digits, unit)
		}
		size := promDurationUnits[idx].size
		part := value * size
		if value != 0 && part/size != value {
			return 0, fmt.Errorf("duration %q overflows int64 nanoseconds", s)
		}
		if total > math.MaxInt64-part {
			return 0, fmt.Errorf("duration %q overflows int64 nanoseconds", s)
		}
		total += part
	}
	return total, nil
}

// scanPromDurationComponent reads ONE number+unit pair starting at from, returning the digits.
func scanPromDurationComponent(s string, from int) (digits, unit string, rest int, err error) {
	i := from
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == from {
		return "", "", 0, fmt.Errorf("duration %q: expected a number at offset %d, got %q", s, from, s[from:])
	}
	digits = s[from:i]

	unitStart := i
	for i < len(s) && s[i] >= 'a' && s[i] <= 'z' {
		i++
	}
	if i == unitStart {
		return "", "", 0, fmt.Errorf("duration %q: %q has no unit, want one of ms, s, m, h, d, w, y "+
			`(only the bare string "0" may omit one)`, s, digits)
	}
	return digits, s[unitStart:i], i, nil
}

// ---------------------------------------------------------------------------
// SanitizeAlertName
// ---------------------------------------------------------------------------

// ChartAlertNames are the alerts the chart ships: the 3.0 alert table and the console's own
// self-monitoring rules. A console rule must not take one of these names: two different alerts under
// one name read as one in every route, silence and inhibit rule.
var ChartAlertNames = []string{
	"ClusterNetworkDown", "ClusterNetworkDegraded", "ZonePartition", "NodesUnreachable",
	"NodeNetworkDown", "NodeLost", "NodeNetworkDegraded", "NodeNetworkLossChronic", "NodeNetworkFlapping",
	"NodePathMTUBlackHole", "NodeUplinkDegraded",
	"KconmonAgentUnresponsive", "KconmonAgentsMissing", "KconmonAgentStarved", "KconmonAgentNotReporting",
	"PairNetworkDown", "TCPChecksFailing", "UDPLossHigh", "PathMTUBlackHole", "ZonePathMTUBlackHole",
	"TCPProbesFailingClusterWide", "DNSFailingClusterWide", "DNSChecksFailing", "ExternalTargetDown",
	"ExternalChecksFailing",
	"KconmonControllerDown", "KconmonControllerNotScraped", "KconmonControllerDegraded", "KconmonExternalAgentDown",
	"KconmonRecordsMissing",
	"KconmonConsoleDown", "KconmonConsoleIngesterDisconnected", "KconmonConsoleStoreErrors", "KconmonConsoleWebhookDeliveryFailing",
}

// RemovedChartAlertNames are alerts the chart shipped before 3.0.0 and no longer does. They stay
// reserved: routes, silences and inhibit rules written for the chart's alert would still match a
// console rule of the same name.
var RemovedChartAlertNames = []string{
	"NodeUnreachable", "NodeIsolated", "PairWentSilent", "ZoneChecksFailing", "ZoneLossHigh",
}

// ChartNameConflict reports the Prometheus alert name a console rule name becomes and, when the chart
// reserves that name, why; msg is empty for a free name or one with no alert name at all.
func ChartNameConflict(name string) (alert, msg string) {
	alert, err := SanitizeAlertName(name)
	switch {
	case err != nil:
		return "", ""
	case slices.Contains(ChartAlertNames, alert):
		return alert, fmt.Sprintf("becomes the Prometheus alert name %q, which one of the chart's built-in "+
			"alert rules already has", alert)
	case slices.Contains(RemovedChartAlertNames, alert):
		return alert, fmt.Sprintf("becomes the Prometheus alert name %q, which the chart reserves for a "+
			"built-in alert it shipped before 3.0.0", alert)
	}
	return alert, ""
}

// SanitizeAlertName turns an operator-typed rule name into a Prometheus alert name; the rules,
// pinned by TestSanitizeAlertName: - Only [a-zA-Z0-9_] survives.
func SanitizeAlertName(name string) (alert string, err error) {
	var b strings.Builder
	b.Grow(len(name))
	upperNext := true
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
			if upperNext {
				r -= 'a' - 'A'
			}
			b.WriteRune(r)
			upperNext = false
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			upperNext = false
		default:
			upperNext = true
		}
	}
	out := b.String()
	if out == "" {
		return "", fmt.Errorf("alert name %q sanitizes to an empty string: it has no [a-zA-Z0-9_] characters", name)
	}
	if c := out[0]; (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
		return "", fmt.Errorf("alert name %q sanitizes to %q, which does not start with a letter", name, out)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// RenderBundle
// ---------------------------------------------------------------------------

// RenderBundle renders every ENABLED rule into ONE PrometheusRule object; disabled rules are
// dropped entirely rather than rendered and commented.
func (r Renderer) RenderBundle(rules []Rule, namespace, bundleName string) (*unstructured.Unstructured, error) {
	if strings.TrimSpace(namespace) == "" {
		return nil, errors.New("RenderBundle: namespace must not be empty")
	}
	if strings.TrimSpace(bundleName) == "" {
		return nil, errors.New("RenderBundle: bundleName must not be empty")
	}

	enabled := make([]Rule, 0, len(rules))
	for _, r := range rules {
		if r.Enabled {
			enabled = append(enabled, r)
		}
	}
	slices.SortStableFunc(enabled, func(a, b Rule) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})

	entries := make([]any, 0, len(enabled))
	ids := make([]string, 0, len(enabled))
	seen := make(map[string]string, len(enabled))
	for i := range enabled {
		rule := &enabled[i]
		entry, alert, err := r.ruleEntry(rule)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[alert]; dup {
			return nil, fmt.Errorf("alert name collision: %q and %q both sanitize to %q", prev, rule.Name, alert)
		}
		seen[alert] = rule.Name
		entries = append(entries, entry)
		ids = append(ids, rule.ID)
	}
	slices.Sort(ids)

	// No enabled rules means no group at all. A group with an empty rules list
	// is rejected by the operator's schema, and asserting one would turn "the
	// operator disabled everything" into a sync error.
	groups := []any{}
	if len(entries) > 0 {
		groups = append(groups, map[string]any{
			"name":  GroupName,
			"rules": entries,
		})
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": BundleAPIVersion,
		"kind":       BundleKind,
		"metadata": map[string]any{
			"name":      bundleName,
			"namespace": namespace,
			"labels": map[string]any{
				ManagedByLabel: ManagedByValue,
			},
			"annotations": map[string]any{
				RuleIDsAnnotation: strings.Join(ids, ","),
			},
		},
		"spec": map[string]any{
			"groups": groups,
		},
	}}, nil
}

func (rr Renderer) ruleEntry(r *Rule) (entry map[string]any, alert string, err error) {
	if strings.TrimSpace(r.ID) == "" {
		return nil, "", fmt.Errorf("alert rule %q: ID must not be empty", r.Name)
	}
	if strings.TrimSpace(r.Name) == "" {
		return nil, "", fmt.Errorf("alert rule %q: Name must not be empty", r.Name)
	}
	if !slices.Contains(validSeverities, r.Severity) {
		return nil, "", fmt.Errorf("alert rule %q: severity must be one of %s, got %q",
			r.Name, strings.Join(validSeverities, ", "), r.Severity)
	}

	alert, err = SanitizeAlertName(r.Name)
	if err != nil {
		return nil, "", fmt.Errorf("alert rule %q: %w", r.Name, err)
	}

	expr, err := rr.Render(*r)
	if err != nil {
		return nil, "", fmt.Errorf("alert rule %q: %w", r.Name, err)
	}

	labels := make(map[string]any, len(r.Labels)+2)
	for _, key := range slices.Sorted(maps.Keys(r.Labels)) {
		if key == SeverityLabel || key == RuleIDLabel {
			return nil, "", fmt.Errorf("alert rule %q: label %q is reserved by the console", r.Name, key)
		}
		if !validLabelName(key) {
			return nil, "", fmt.Errorf("alert rule %q: invalid label name %q", r.Name, key)
		}
		labels[key] = r.Labels[key]
	}
	labels[SeverityLabel] = r.Severity
	labels[RuleIDLabel] = r.ID

	entry = map[string]any{
		"alert":  alert,
		"expr":   expr,
		"labels": labels,
	}

	// for is omitted at zero rather than written as "0s": a live object will
	// not carry the key either, so drift stays quiet.
	if r.ForNS != 0 {
		forStr, err := FormatPromDuration(r.ForNS)
		if err != nil {
			return nil, "", fmt.Errorf("alert rule %q: for: %w", r.Name, err)
		}
		entry["for"] = forStr
	}

	if len(r.Annotations) > 0 {
		annotations := make(map[string]any, len(r.Annotations))
		for _, key := range slices.Sorted(maps.Keys(r.Annotations)) {
			if !validLabelName(key) {
				return nil, "", fmt.Errorf("alert rule %q: invalid annotation name %q", r.Name, key)
			}
			annotations[key] = r.Annotations[key]
		}
		entry["annotations"] = annotations
	}

	return entry, alert, nil
}

// validLabelName implements the Prometheus label-name grammar
// [a-zA-Z_][a-zA-Z0-9_]*. Annotation names obey the same grammar.
func validLabelName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}
