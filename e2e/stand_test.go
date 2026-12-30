//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The rules stand (e2e/stand/stand.sh) installs the chart as release kconmon-ng in default, next to
// a Prometheus (the operator's PrometheusRule), a vmalert (the operator's VMRule converted from it), or
// both (vmalert then reads a second render at 60s, kconmon-ng-60s). TestStand holds its checks:
// "rules", the smoke check below, and "chaos", the fault scenarios in chaos_test.go.

const (
	standRelease   = "kconmon-ng"
	standNamespace = "default"
	// VictoriaMetrics' -search.maxQueryLen default, which the stand leaves in place: vmselect refuses
	// a longer query and the rule never evaluates.
	vmMaxQueryLen = 16384
	standPoll     = 5 * time.Second
	// The rule files reach the engine through the operator, a ConfigMap and the config reloader.
	standLoadBudget = 5 * time.Minute
)

// standGroups are the 3.0 rule groups, in render order; standSlowGroup evaluates every slowInterval.
var standGroups = []string{"kconmon-verdicts", "kconmon-records", "kconmon-alerts", "kconmon-slow"}

const (
	standSlowGroup   = "kconmon-slow"
	standAlertsGroup = "kconmon-alerts"
)

// Distinct evaluations of each group the smoke check waits for: a few per fast group, and two of the
// slow one, whose first may run before the records it reads have any history.
const (
	standFastEvaluations = 4
	standSlowEvaluations = 2
)

func standEvaluationsNeeded(group string) int {
	if group == standSlowGroup {
		return standSlowEvaluations
	}
	return standFastEvaluations
}

var standRecordRef = regexp.MustCompile(`kconmon:[A-Za-z0-9_:]+`)

type standEnv struct {
	engine     string // prometheus or vmalert
	rulesURL   string // the engine's /api/v1/rules
	queryURL   string // where records are queried: Prometheus, or vmsingle under vmalert
	kubeconfig string
	ruleObject string // the PrometheusRule the engine's rules come from
}

func standFromEnv(t *testing.T) standEnv {
	t.Helper()
	env := standEnv{
		engine:     os.Getenv("KCONMON_STAND_ENGINE"),
		rulesURL:   strings.TrimSuffix(os.Getenv("KCONMON_STAND_RULES_URL"), "/"),
		queryURL:   strings.TrimSuffix(os.Getenv("KCONMON_STAND_QUERY_URL"), "/"),
		kubeconfig: os.Getenv("KCONMON_STAND_KUBECONFIG"),
		ruleObject: os.Getenv("KCONMON_STAND_RULE_OBJECT"),
	}
	if env.ruleObject == "" {
		env.ruleObject = standRelease
	}
	if env.engine == "" {
		t.Skip("KCONMON_STAND_ENGINE not set; e2e/stand/stand.sh smoke runs this test")
	}
	if env.engine != "prometheus" && env.engine != "vmalert" {
		t.Fatalf("KCONMON_STAND_ENGINE=%q, want prometheus or vmalert", env.engine)
	}
	// The stand's own kubeconfig only: a test that fell back to the default one would read whatever
	// cluster the caller's kubectl points at.
	if env.rulesURL == "" || env.queryURL == "" || env.kubeconfig == "" {
		t.Fatal("KCONMON_STAND_RULES_URL, KCONMON_STAND_QUERY_URL and KCONMON_STAND_KUBECONFIG must be set with KCONMON_STAND_ENGINE")
	}
	return env
}

func (e standEnv) kubectl(t *testing.T, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	full := append([]string{"--kubeconfig", e.kubeconfig}, args...)
	out, err := exec.CommandContext(ctx, "kubectl", full...).Output()
	if err != nil {
		var stderr string
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, stderr)
	}
	return out
}

// standRule is one rule as the chart rendered it.
type standRule struct {
	name, expr string
	record     bool
}

type standGroup struct {
	name     string
	interval time.Duration
	rules    []standRule
}

// renderedGroups reads the chart's PrometheusRule from the stand: what the engine must have loaded.
func (e standEnv) renderedGroups(t *testing.T) map[string]standGroup {
	t.Helper()
	var obj struct {
		Spec struct {
			Groups []struct {
				Name     string `json:"name"`
				Interval string `json:"interval"`
				Rules    []struct {
					Record string `json:"record"`
					Alert  string `json:"alert"`
					Expr   string `json:"expr"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	data := e.kubectl(t, "-n", standNamespace, "get", "prometheusrule", e.ruleObject, "-o", "json")
	decodeJSON(t, "PrometheusRule "+e.ruleObject, data, &obj)
	groups := map[string]standGroup{}
	names := make([]string, 0, len(obj.Spec.Groups))
	for _, g := range obj.Spec.Groups {
		names = append(names, g.Name)
		iv, err := time.ParseDuration(g.Interval)
		if err != nil {
			t.Fatalf("group %s: interval %q: %v", g.Name, g.Interval, err)
		}
		sg := standGroup{name: g.Name, interval: iv}
		for _, r := range g.Rules {
			sr := standRule{name: r.Alert, expr: r.Expr}
			if r.Record != "" {
				sr = standRule{name: r.Record, expr: r.Expr, record: true}
			}
			sg.rules = append(sg.rules, sr)
		}
		groups[g.Name] = sg
	}
	if !slices.Equal(names, standGroups) {
		t.Fatalf("the PrometheusRule has groups %v, want %v: the stand did not install the 3.0 rules", names, standGroups)
	}
	return groups
}

// engineGroup and engineRule are the fields of /api/v1/rules this file reads; Prometheus and vmalert
// share them. A group's lastEvaluation is when its last evaluation started in both. vmalert has no
// group evaluationTime, so there a group's duration is the sum of its rules' (it evaluates a group's
// rules one after another by default).
type engineRule struct {
	Name           string    `json:"name"`
	Query          string    `json:"query"`
	Type           string    `json:"type"`
	State          string    `json:"state"`
	Health         string    `json:"health"`
	LastError      string    `json:"lastError"`
	EvaluationTime float64   `json:"evaluationTime"`
	LastEvaluation time.Time `json:"lastEvaluation"`
}

type engineGroup struct {
	Name           string       `json:"name"`
	File           string       `json:"file"`
	Interval       float64      `json:"interval"`
	EvaluationTime float64      `json:"evaluationTime"`
	LastEvaluation time.Time    `json:"lastEvaluation"`
	Rules          []engineRule `json:"rules"`
}

// duration is the group's last evaluation time; complete is false when the read caught vmalert in
// the middle of an evaluation, with some rules not yet past the group's start.
func (g engineGroup) duration() (seconds float64, complete bool) {
	if g.EvaluationTime > 0 {
		return g.EvaluationTime, true
	}
	for _, r := range g.Rules {
		if r.LastEvaluation.Before(g.LastEvaluation) {
			return 0, false
		}
		seconds += r.EvaluationTime
	}
	return seconds, true
}

// engineGroups returns the kconmon groups the engine has loaded, by name; ok is false on a transport
// or decode failure, which a poll retries.
func (e standEnv) engineGroups(t *testing.T) (map[string][]engineGroup, bool) {
	t.Helper()
	status, _, data, err := request(t, http.MethodGet, e.rulesURL+"/api/v1/rules", nil)
	if err != nil || status != http.StatusOK {
		t.Logf("%s rules API: status %d, err %v (will retry)", e.engine, status, err)
		return nil, false
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Groups []engineGroup `json:"groups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil || body.Status != "success" {
		t.Logf("%s rules API: status %q, decode error %v (will retry)", e.engine, body.Status, err)
		return nil, false
	}
	out := map[string][]engineGroup{}
	for _, g := range body.Data.Groups {
		if slices.Contains(standGroups, g.Name) {
			out[g.Name] = append(out[g.Name], g)
		}
	}
	return out, true
}

// loadedMismatch says how the engine's groups differ from the render, or "" once they match: each
// group present once, at the rendered interval, with the rendered rules.
func loadedMismatch(want map[string]standGroup, got map[string][]engineGroup) string {
	var diffs []string
	for _, name := range standGroups {
		w := want[name]
		gs := got[name]
		if len(gs) != 1 {
			diffs = append(diffs, fmt.Sprintf("%s: loaded %d times", name, len(gs)))
			continue
		}
		g := gs[0]
		if iv := time.Duration(g.Interval * float64(time.Second)); iv != w.interval {
			diffs = append(diffs, fmt.Sprintf("%s: interval %s, rendered %s", name, iv, w.interval))
		}
		var wantNames, gotNames []string
		for _, r := range w.rules {
			wantNames = append(wantNames, r.name)
		}
		for _, r := range g.Rules {
			gotNames = append(gotNames, r.Name)
		}
		sort.Strings(wantNames)
		sort.Strings(gotNames)
		if !slices.Equal(wantNames, gotNames) {
			diffs = append(diffs, fmt.Sprintf("%s: %d rules loaded %v, %d rendered %v", name, len(gotNames), gotNames, len(wantNames), wantNames))
		}
	}
	return strings.Join(diffs, "; ")
}

// groupStats accumulates what the observation loop sees of one group.
type groupStats struct {
	last      time.Time
	durations []float64          // seconds, one per distinct evaluation seen
	ruleMax   map[string]float64 // slowest evaluation of each rule, seconds
}

func (s *groupStats) observe(g engineGroup) bool {
	if g.LastEvaluation.IsZero() || !g.LastEvaluation.After(s.last) {
		return false
	}
	d, complete := g.duration()
	if !complete {
		return false
	}
	s.last = g.LastEvaluation
	s.durations = append(s.durations, d)
	for _, r := range g.Rules {
		s.ruleMax[r.Name] = max(s.ruleMax[r.Name], r.EvaluationTime)
	}
	return true
}

func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	return s[int(q*float64(len(s)-1)+0.5)]
}

func ms(seconds float64) string { return strconv.FormatFloat(seconds*1000, 'f', 1, 64) + "ms" }

// standRecord is a record as rendered, with the interval of the group that writes it.
type standRecord struct {
	expr     string
	interval time.Duration
}

// recordsReadByAlerts returns the records any of the groups writes that the alerts group reads.
func recordsReadByAlerts(groups map[string]standGroup) map[string]standRecord {
	written := map[string]standRecord{}
	for _, g := range groups {
		for _, r := range g.rules {
			if r.record {
				written[r.name] = standRecord{expr: r.expr, interval: g.interval}
			}
		}
	}
	read := map[string]standRecord{}
	for _, r := range groups[standAlertsGroup].rules {
		for _, ref := range standRecordRef.FindAllString(r.expr, -1) {
			if rec, ok := written[ref]; ok {
				read[ref] = rec
			}
		}
	}
	return read
}

var standSubqueryStep = regexp.MustCompile(`\[[0-9a-z]+:((?:[0-9]+(?:ms|s|m|h))+)\]`)

// subqueryFirstValue is the earliest time the engine can write a record whose expression has a
// subquery stepped coarser than the record's group, e.g. [24h:30m], given input data from inputsFrom.
// Both engines place subquery points at multiples of the step since the epoch, so on a fresh stand
// the record waits for the first multiple after its input appeared, then for an evaluation of its
// group (plus vmalert's evalDelay and the remote-write round trip). Zero when no such subquery delays
// the record.
func subqueryFirstValue(r standRecord, inputsFrom time.Time) time.Time {
	var step time.Duration
	for _, m := range standSubqueryStep.FindAllStringSubmatch(r.expr, -1) {
		if d, err := time.ParseDuration(m[1]); err == nil && d > r.interval && d > step {
			step = d
		}
	}
	if step == 0 {
		return time.Time{}
	}
	s := step.Milliseconds()
	boundary := time.UnixMilli((inputsFrom.UnixMilli()/s + 1) * s)
	return boundary.Add(r.interval + 2*time.Minute)
}

// recordInputs returns the records any group writes that expr reads, besides self.
func recordInputs(groups map[string]standGroup, expr, self string) []string {
	written := map[string]bool{}
	for _, g := range groups {
		for _, r := range g.rules {
			if r.record {
				written[r.name] = true
			}
		}
	}
	var in []string
	for _, ref := range standRecordRef.FindAllString(expr, -1) {
		if written[ref] && ref != self && !slices.Contains(in, ref) {
			in = append(in, ref)
		}
	}
	return in
}

// inputsFrom is the latest of the earliest samples of inputs written since start, which is when a
// record reading all of them can first see data; ok is false while one of them has none yet. Earliest
// samples found are kept in first. Without record inputs the raw series predate start.
func (e standEnv) inputsFrom(t *testing.T, inputs []string, start time.Time, first map[string]time.Time) (time.Time, bool) {
	t.Helper()
	from := start
	for _, in := range inputs {
		at, seen := first[in]
		if !seen {
			window := time.Since(start) + 5*time.Minute
			series, err := rawSamples(e.queryURL, fmt.Sprintf("%s[%ds]", in, int(window.Seconds())), time.Now())
			if err != nil || len(series) == 0 {
				return time.Time{}, false
			}
			for _, s := range series {
				if len(s.Points) > 0 && (at.IsZero() || s.Points[0].T.Before(at)) {
					at = s.Points[0].T
				}
			}
			first[in] = at
		}
		if at.After(from) {
			from = at
		}
	}
	return from, true
}

// recordSeries counts the series of a record written within the last two of its group's evaluations
// plus a margin for vmalert's remote-write round trip and vmsingle's latency offset.
func (e standEnv) recordSeries(t *testing.T, record string, interval time.Duration) (int, bool) {
	t.Helper()
	window := 2*interval + 2*time.Minute
	vec, ok := promQuery(t, e.queryURL, fmt.Sprintf("count(last_over_time(%s[%ds])) or vector(0)", record, int(window.Seconds())))
	if !ok || len(vec.Data.Result) != 1 {
		return 0, false
	}
	s, _ := vec.Data.Result[0].Value[1].(string)
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0
}

// standDedup is the -dedup.minScrapeInterval the VM leg exists to run under, as vmsingle's /flags
// prints it.
const standDedup = `-dedup.minScrapeInterval="1m0s"`

// checkVMFlags logs the flags vmsingle and vmalert run with besides their defaults (/flags lists only
// those) and fails if vmsingle sets -search.maxQueryLen (the length check measures against the
// default) or runs without the 60s dedup that gives the leg its production shape.
func (e standEnv) checkVMFlags(t *testing.T) {
	t.Helper()
	for _, c := range []struct{ name, url string }{{"vmsingle", e.queryURL}, {"vmalert", e.rulesURL}} {
		status, _, data, err := request(t, http.MethodGet, c.url+"/flags", nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("%s /flags: status %d, err %v", c.name, status, err)
		}
		flags := strings.Fields(string(data))
		t.Logf("stand-flags %s %s", c.name, strings.Join(flags, " "))
		if c.name == "vmsingle" && strings.Contains(string(data), "-search.maxQueryLen=") {
			t.Errorf("vmsingle runs with a non-default -search.maxQueryLen; the stand must keep the default %d", vmMaxQueryLen)
		}
		if c.name == "vmsingle" && !slices.Contains(flags, standDedup) {
			t.Errorf("vmsingle runs without %s; the VM leg must deduplicate as production does", standDedup)
		}
	}
}

var vmalertIteration = regexp.MustCompile(`^vmalert_iteration_duration_seconds(_sum|_count)?\{group="([^"]+)"[^}]*?(?:quantile="([^"]+)")?\} (\S+)$`)

// logEngineDurations logs each group's evaluation time as the engine measures it, next to the
// stand-eval lines sampled from the rules API: vmalert's iteration summary (since its start), and
// Prometheus' last-duration gauge over the time its self-scrape has kept.
func (e standEnv) logEngineDurations(t *testing.T) {
	t.Helper()
	if e.engine == "vmalert" {
		status, _, data, err := request(t, http.MethodGet, e.rulesURL+"/metrics", nil)
		if err != nil || status != http.StatusOK {
			t.Logf("vmalert /metrics: status %d, err %v", status, err)
			return
		}
		type summary struct {
			sum, count float64
			q          map[string]float64
		}
		groups := map[string]*summary{}
		for line := range strings.SplitSeq(string(data), "\n") {
			m := vmalertIteration.FindStringSubmatch(line)
			if m == nil || !slices.Contains(standGroups, m[2]) {
				continue
			}
			v, err := strconv.ParseFloat(m[4], 64)
			if err != nil {
				continue
			}
			s := groups[m[2]]
			if s == nil {
				s = &summary{q: map[string]float64{}}
				groups[m[2]] = s
			}
			switch {
			case m[1] == "_sum":
				s.sum = v
			case m[1] == "_count":
				s.count = v
			case m[3] != "":
				s.q[m[3]] = v
			}
		}
		for _, name := range standGroups {
			if s := groups[name]; s != nil && s.count > 0 {
				t.Logf("stand-eval-engine engine=vmalert group=%s source=vmalert_iteration_duration_seconds iterations=%.0f mean=%s p50=%s p99=%s max=%s",
					name, s.count, ms(s.sum/s.count), ms(s.q["0.5"]), ms(s.q["0.99"]), ms(s.q["1"]))
			}
		}
		return
	}
	sel := `prometheus_rule_group_last_duration_seconds{rule_group=~".*;kconmon-.*"}`
	stats := map[string]map[string]float64{}
	for _, f := range []struct{ name, query string }{
		{"count", "count_over_time(" + sel + "[1h])"},
		{"median", "quantile_over_time(0.5, " + sel + "[1h])"},
		{"max", "max_over_time(" + sel + "[1h])"},
	} {
		vec, ok := promQuery(t, e.queryURL, f.query)
		if !ok {
			t.Logf("Prometheus %s: query failed", f.query)
			return
		}
		for _, r := range vec.Data.Result {
			_, group, _ := strings.Cut(r.Metric["rule_group"], ";")
			s, _ := r.Value[1].(string)
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				continue
			}
			if stats[group] == nil {
				stats[group] = map[string]float64{}
			}
			stats[group][f.name] = v
		}
	}
	for _, name := range standGroups {
		if s := stats[name]; s != nil {
			t.Logf("stand-eval-engine engine=prometheus group=%s source=prometheus_rule_group_last_duration_seconds samples=%.0f median=%s max=%s",
				name, s["count"], ms(s["median"]), ms(s["max"]))
		}
	}
}

// TestStand is the stand's entry point. stand.sh runs one subtest at a time (-run
// '^TestStand$/^rules$', '/^chaos$' or '/^uplink$'); every other suite skips it with -skip '^TestStand$'.
func TestStand(t *testing.T) {
	t.Run("rules", standRules)
	t.Run("chaos", standChaos)
	t.Run("uplink", standUplink)
}

// standRules checks the chart's rules in the stand's engine: all four groups load with every
// rule the chart rendered, every rule evaluates without an error over a few evaluations, no
// expression is longer than VictoriaMetrics' default -search.maxQueryLen, and the records the alerts
// group reads exist as series or have proven empty conditions. It logs each group's evaluation durations ("stand-eval" lines) and
// the record series counts ("stand-record" lines) for the cost estimates.
func standRules(t *testing.T) {
	env := standFromEnv(t)
	want := env.renderedGroups(t)
	if env.engine == "vmalert" {
		env.checkVMFlags(t)
	}

	// Lengths from the render: Prometheus' API returns the expression re-printed, and the render is
	// what vmalert sends to vmselect.
	for _, name := range standGroups {
		var longest standRule
		for _, r := range want[name].rules {
			if len(r.expr) > len(longest.expr) {
				longest = r
			}
			if len(r.expr) > vmMaxQueryLen {
				msg := fmt.Sprintf("%s/%s: expression is %d bytes, VictoriaMetrics refuses more than %d (-search.maxQueryLen)",
					name, r.name, len(r.expr), vmMaxQueryLen)
				if env.engine == "vmalert" {
					t.Error(msg)
				} else {
					t.Log(msg)
				}
			}
		}
		t.Logf("stand-length engine=%s group=%s rules=%d longest=%s bytes=%d headroom=%d",
			env.engine, name, len(want[name].rules), longest.name, len(longest.expr), vmMaxQueryLen-len(longest.expr))
	}

	var got map[string][]engineGroup
	deadline := time.Now().Add(standLoadBudget)
	lastDiff := "the rules API never answered"
	for {
		var ok bool
		if got, ok = env.engineGroups(t); ok {
			diff := loadedMismatch(want, got)
			if diff == "" {
				break
			}
			if diff != lastDiff {
				t.Logf("not loaded yet: %s", diff)
				lastDiff = diff
			}
		}
		if time.Now().After(deadline) {
			if env.engine == "vmalert" {
				t.Logf("VMRule status: %s", env.kubectl(t, "-n", standNamespace, "get", "vmrule", standRelease, "-o", "jsonpath={.status}"))
			}
			t.Fatalf("after %s the %s does not hold the rendered rules: %s", standLoadBudget, env.engine, lastDiff)
		}
		time.Sleep(standPoll)
	}
	t.Logf("%s loaded all %d groups as rendered", env.engine, len(standGroups))

	records := recordsReadByAlerts(want)
	if len(records) == 0 {
		t.Fatalf("%s reads no record of the rule groups; the record check would pass on nothing", standAlertsGroup)
	}
	stats := map[string]*groupStats{}
	for _, name := range standGroups {
		stats[name] = &groupStats{ruleMax: map[string]float64{}}
	}
	type ruleError struct{ group, rule, err string }
	errorsSeen := map[ruleError]int{}
	present := map[string]int{}
	evidence := map[string]string{}
	empty := map[string]bool{}
	query := func(q string) (string, bool) {
		vec, ok := promQuery(t, env.queryURL, q)
		if !ok || len(vec.Data.Result) != 1 {
			return "", false
		}
		v, ok := vec.Data.Result[0].Value[1].(string)
		return v, ok
	}
	firstSeen := map[string]time.Duration{}
	slow := want[standSlowGroup].interval
	budget := (standSlowEvaluations+1)*slow + 5*time.Minute
	deadline = time.Now().Add(budget)
	nextRecordCheck := time.Now()
	start := time.Now()
	// A record behind a coarse subquery has its first possible time only once its inputs exist: the
	// step multiple after the latest of their earliest samples. Until then it counts as waiting.
	delayed := map[string][]string{}
	for rec, r := range records {
		if !subqueryFirstValue(r, start).IsZero() {
			delayed[rec] = recordInputs(want, r.expr, rec)
		}
	}
	notBefore := map[string]time.Time{}
	inputFirst := map[string]time.Time{}
	for {
		if groups, ok := env.engineGroups(t); ok {
			for _, name := range standGroups {
				if len(groups[name]) != 1 {
					t.Fatalf("group %s is loaded %d times now", name, len(groups[name]))
				}
				g := groups[name][0]
				if !stats[name].observe(g) {
					continue
				}
				for _, r := range g.Rules {
					if r.LastError == "" && r.Health != "err" {
						continue
					}
					key := ruleError{name, r.Name, r.LastError}
					if errorsSeen[key] == 0 {
						t.Logf("%s/%s: health %q, lastError %q", name, r.Name, r.Health, r.LastError)
					}
					errorsSeen[key]++
				}
			}
		}
		evaluated := true
		for _, name := range standGroups {
			evaluated = evaluated && len(stats[name].durations) >= standEvaluationsNeeded(name)
		}
		// From the start, so the stand-record lines say when each record first had series.
		if time.Now().After(nextRecordCheck) {
			for rec, r := range records {
				n, ok := env.recordSeries(t, rec, r.interval)
				delete(empty, rec)
				switch {
				case !ok:
					evidence[rec] = "record count query failed or invalid"
				case n == 0:
					evidence[rec] = "waiting for evaluations"
					if evaluated {
						evidence[rec], empty[rec] = sparseEvidence(rec, r.expr, query)
					}
				default:
					present[rec] = n
					if _, seen := firstSeen[rec]; !seen {
						firstSeen[rec] = time.Since(start)
					}
				}
			}
			for rec, inputs := range delayed {
				if _, known := notBefore[rec]; !known {
					if from, ok := env.inputsFrom(t, inputs, start, inputFirst); ok {
						notBefore[rec] = subqueryFirstValue(records[rec], from)
					}
				}
			}
			nextRecordCheck = time.Now().Add(15 * time.Second)
		}
		waiting := 0
		for rec := range records {
			if _, ok := present[rec]; !ok && !empty[rec] && !notBefore[rec].After(deadline) {
				waiting++
			}
		}
		if evaluated && waiting == 0 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(standPoll)
	}
	t.Logf("observed %s for %s after the rules loaded", env.engine, time.Since(start).Round(time.Second))

	for _, name := range standGroups {
		s := stats[name]
		slowest, slowestS := "", -1.0
		for _, r := range slices.Sorted(maps.Keys(s.ruleMax)) {
			if s.ruleMax[r] > slowestS {
				slowest, slowestS = r, s.ruleMax[r]
			}
		}
		t.Logf("stand-eval engine=%s group=%s interval=%s rules=%d evaluations=%d median=%s p90=%s max=%s slowest_rule=%s slowest_rule_max=%s",
			env.engine, name, want[name].interval, len(want[name].rules), len(s.durations),
			ms(quantile(s.durations, 0.5)), ms(quantile(s.durations, 0.9)), ms(quantile(s.durations, 1)),
			slowest, ms(slowestS))
		if need := standEvaluationsNeeded(name); len(s.durations) < need {
			t.Errorf("group %s: %d evaluations seen in %s, want %d", name, len(s.durations), budget, need)
		}
	}
	env.logEngineDurations(t)
	for _, key := range slices.SortedFunc(maps.Keys(errorsSeen), func(a, b ruleError) int {
		return strings.Compare(a.group+a.rule+a.err, b.group+b.rule+b.err)
	}) {
		t.Errorf("%s/%s failed %d of the evaluations seen: %s", key.group, key.rule, errorsSeen[key], key.err)
	}
	for _, rec := range slices.Sorted(maps.Keys(records)) {
		n, ok := present[rec]
		switch {
		case ok:
			t.Logf("stand-record engine=%s record=%s series=%d first_seen=%s", env.engine, rec, n, firstSeen[rec].Round(time.Second))
		case empty[rec]:
			t.Logf("stand-record engine=%s record=%s series=0 %s", env.engine, rec, evidence[rec])
		case time.Now().Before(notBefore[rec]):
			t.Logf("stand-record engine=%s record=%s series=0 expected_from=%s (its subquery steps sit at whole multiples of the step)",
				env.engine, rec, notBefore[rec].Sub(start).Round(time.Second))
		default:
			t.Errorf("record %s, read by %s, has no series after %s (%s)", rec, standAlertsGroup, time.Since(start).Round(time.Second), evidence[rec])
		}
	}

	// Not asserted (the chaos scenarios own the firing set), but a quiet stand that fires is worth
	// seeing next to the numbers.
	if groups, ok := env.engineGroups(t); ok {
		for _, name := range standGroups {
			for _, g := range groups[name] {
				for _, r := range g.Rules {
					if r.Type == "alerting" && (r.State == "firing" || r.State == "pending") {
						t.Logf("stand-alert engine=%s alert=%s state=%s", env.engine, r.Name, r.State)
					}
				}
			}
		}
	}
}
