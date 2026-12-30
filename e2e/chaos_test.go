//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The chaos harness of the rules stand (TestStand/chaos, run by `stand.sh chaos`). A scenario takes
// one fault from chaos_faults_test.go, holds it, restores it and records, for every engine on the
// stand, each alert state change at the engine's own evaluation timestamps and the raw samples of
// the series the node and group alerts are built from. It writes one JSON per run and asserts the
// firing set: the alerts the scenario expects fire once within their window and stop after the
// restore, and no other alert fires but those the scenario ignores.
//
// Env: KCONMON_STAND_KUBECONFIG, KCONMON_STAND_CNI (cilium|calico), KCONMON_STAND_METRICS
// (prometheus|vm|both), KCONMON_CHAOS_OUT (directory for the JSON files) and KCONMON_CHAOS_SCENARIOS,
// a comma-separated list of scenario names, each with an optional *N for N repeats or #K for the
// K-th repeat alone (hang-1*3,zone,hang-beside-a-stall#2).

// chaosSeries are the series each run records: the controller's node presence, the agents' scrape,
// the pair and node verdicts and the group records the node and group alerts read, and the raw
// families that show the library's other faults biting (DNS, PMTU, TCP failure reasons).
var chaosSeries = []string{
	`kconmon_ng_dns_results_total`,
	`kconmon_ng_pmtu_bytes`,
	`kconmon_ng_tcp_failures_total`,
	`kconmon_ng_node_ready`,
	`kconmon_ng_node_schedulable`,
	`kconmon_ng_node_maintenance`,
	`kconmon:agent_missing:bool`,
	`kconmon:agent_starving:bool`,
	`kconmon:agent_starved:bool`,
	`kconmon:agent_unresponsive:bool`,
	`kconmon:dns_failing:state`,
	`kconmon:pair_pmtu_blackhole:ratio`,
	`kconmon:pmtu_node_blackhole:ratio`,
	`kconmon:pair_down_slow:bool`,
	`kconmon:node_degraded:ratio`,
	`kconmon:pair_loss:median15m`,
	`kconmon:pair_loss:baseline7d`,
	`kconmon:node_degraded_owner:state`,
	`kconmon:pair_udp_loss:ratio_fast`,
	`ALERTS_FOR_STATE{alertname="NodeNetworkDown"}`,
	`ALERTS{alertname="NodeNetworkDown"}`,
	`kconmon_ng_node_agent{external="false"}`,
	`kconmon_ng_node_agent_pod`,
	`kconmon_ng_controller_leader`,
	`up{job=~"kconmon-ng-(agent|controller)"}`,
	`kconmon:pair_down:bool`,
	`kconmon:pair_tcp_only_down:bool`,
	`kconmon:node_episode:bool`,
	`kconmon:node_explained:bool`,
	`kconmon:node_new:bool`,
	`kconmon:node_down:bool`,
	`kconmon:cluster_down:bool`,
	`kconmon:cluster_down_hold:bool`,
	`kconmon:zone_split:bool`,
	`kconmon:zone_split_hold:bool`,
}

// seriesDropLabels say nothing a timing needs and only repeat the scrape target.
var seriesDropLabels = []string{"container", "endpoint", "namespace", "prometheus", "service"}

// ---- HTTP and raw samples --------------------------------------------------------------------

var chaosClient = &http.Client{Timeout: 20 * time.Second}

func httpGet(u string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := chaosClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return data, fmt.Errorf("GET %s: status %d: %.300s", u, resp.StatusCode, data)
	}
	return data, nil
}

type rawPoint struct {
	T time.Time
	V float64
}

type rawSeries struct {
	Labels map[string]string
	Points []rawPoint
}

func unixTime(v any) (time.Time, bool) {
	f, ok := v.(float64)
	if !ok {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(math.Round(f * 1000))), true
}

// rawSamples runs a range selector as an instant query at ts: Prometheus and VictoriaMetrics both
// answer it with the stored samples (after VictoriaMetrics' deduplication), in time order.
func rawSamples(base, query string, ts time.Time) ([]rawSeries, error) {
	u := base + "/api/v1/query?" + url.Values{"query": {query}, "time": {strconv.FormatFloat(float64(ts.UnixMilli())/1000, 'f', 3, 64)}}.Encode()
	data, err := httpGet(u)
	if err != nil {
		return nil, err
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, fmt.Errorf("query %s: %w", query, err)
	}
	if body.Status != "success" {
		return nil, fmt.Errorf("query %s: status %q", query, body.Status)
	}
	var out []rawSeries
	for _, r := range body.Data.Result {
		s := rawSeries{Labels: r.Metric}
		for _, v := range r.Values {
			t, ok := unixTime(v[0])
			str, _ := v[1].(string)
			f, err := strconv.ParseFloat(str, 64)
			if ok && err == nil {
				s.Points = append(s.Points, rawPoint{t, f})
			}
		}
		sort.Slice(s.Points, func(i, j int) bool { return s.Points[i].T.Before(s.Points[j].T) })
		out = append(out, s)
	}
	return out, nil
}

// instantValues runs an instant query and returns each result's value.
func instantValues(base, query string) ([]float64, error) {
	data, err := httpGet(base + "/api/v1/query?" + url.Values{"query": {query}}.Encode())
	if err != nil {
		return nil, err
	}
	var vec promVector
	if err := json.Unmarshal(data, &vec); err != nil {
		return nil, fmt.Errorf("query %s: %w", query, err)
	}
	if vec.Status != "success" {
		return nil, fmt.Errorf("query %s: status %q", query, vec.Status)
	}
	var out []float64
	for _, r := range vec.Data.Result {
		s, _ := r.Value[1].(string)
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			out = append(out, f)
		}
	}
	return out, nil
}

// ---- port-forwards ---------------------------------------------------------------------------

var forwardingFrom = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:([0-9]+) `)

// portForward keeps a kubectl port-forward to a service alive for the whole run: a forward that
// exits (a dropped stream, an idle timeout) is started again on the same local port.
type portForward struct {
	kubeconfig, ns, svc string
	remote              int
	mu                  sync.Mutex
	local               int
	cmd                 *exec.Cmd
	stopped             bool
	logf                func(string, ...any)
	ctx                 context.Context
	cancel              context.CancelFunc
}

func (p *portForward) launch(local int) (*exec.Cmd, int, error) {
	ports := fmt.Sprintf(":%d", p.remote)
	if local > 0 {
		ports = fmt.Sprintf("%d:%d", local, p.remote)
	}
	cmd := exec.CommandContext(p.ctx, "kubectl", "--kubeconfig", p.kubeconfig, "-n", p.ns, "port-forward", "service/"+p.svc, ports)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	found := make(chan int, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sent := false
		for sc.Scan() {
			if m := forwardingFrom.FindStringSubmatch(sc.Text()); m != nil && !sent {
				port, _ := strconv.Atoi(m[1])
				found <- port
				sent = true
			}
		}
		if !sent {
			found <- 0
		}
	}()
	select {
	case port := <-found:
		if port == 0 {
			_ = cmd.Wait()
			return nil, 0, fmt.Errorf("port-forward to %s/%s exited before forwarding", p.ns, p.svc)
		}
		return cmd, port, nil
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, 0, fmt.Errorf("port-forward to %s/%s: no forwarding line within 30s", p.ns, p.svc)
	}
}

func (p *portForward) start() error {
	p.ctx, p.cancel = context.WithCancel(context.Background())
	cmd, port, err := p.launch(0)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.cmd, p.local = cmd, port
	p.mu.Unlock()
	go p.supervise()
	return nil
}

func (p *portForward) supervise() {
	for {
		p.mu.Lock()
		cmd := p.cmd
		p.mu.Unlock()
		_ = cmd.Wait()
		for {
			p.mu.Lock()
			stopped, local := p.stopped, p.local
			p.mu.Unlock()
			if stopped {
				return
			}
			time.Sleep(time.Second)
			next, port, err := p.launch(local)
			if err != nil {
				// The local port may be taken now; any free one will do, callers read url() each time.
				next, port, err = p.launch(0)
			}
			if err != nil {
				p.logf("port-forward %s/%s: %v (retrying)", p.ns, p.svc, err)
				continue
			}
			p.mu.Lock()
			p.cmd, p.local = next, port
			p.mu.Unlock()
			p.logf("port-forward %s/%s restarted on 127.0.0.1:%d", p.ns, p.svc, port)
			break
		}
	}
}

func (p *portForward) url() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("http://127.0.0.1:%d", p.local)
}

func (p *portForward) stop() {
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.cancel()
}

// ---- engines ---------------------------------------------------------------------------------

// chaosEngine is one rule engine of the stand and the TSDB it reads.
type chaosEngine struct {
	Name       string
	Resolution time.Duration
	RuleObject string
	rules      *portForward
	query      *portForward
}

func (e *chaosEngine) evalInterval() time.Duration { return 30 * time.Second }

func startEngines(t *testing.T, kubeconfig, metrics string) []*chaosEngine {
	t.Helper()
	fwd := func(svc string, port int) *portForward {
		p := &portForward{kubeconfig: kubeconfig, ns: "monitoring", svc: svc, remote: port, logf: t.Logf}
		if err := p.start(); err != nil {
			t.Fatalf("port-forward: %v", err)
		}
		t.Cleanup(p.stop)
		return p
	}
	var out []*chaosEngine
	if metrics == "prometheus" || metrics == "both" {
		p := fwd("kps-prometheus", 9090)
		out = append(out, &chaosEngine{Name: "prometheus", Resolution: 15 * time.Second, RuleObject: standRelease, rules: p, query: p})
	}
	if metrics == "vm" || metrics == "both" {
		obj := standRelease
		if metrics == "both" {
			obj = standRelease + "-60s"
		}
		out = append(out, &chaosEngine{Name: "vmalert", Resolution: time.Minute, RuleObject: obj,
			rules: fwd("vmalert-stand", 8080), query: fwd("vmsingle-stand", 8429)})
	}
	if len(out) == 0 {
		t.Fatalf("KCONMON_STAND_METRICS=%q, want prometheus, vm or both", metrics)
	}
	return out
}

// engineAlert is one active alert as the engine's API reports it, with the evaluation that produced
// that state: the rule's lastEvaluation.
type engineAlert struct {
	Name        string
	Labels      map[string]string
	Annotations map[string]string
	State       string
	ActiveAt    time.Time
	Eval        time.Time
}

func alertKey(name string, labels map[string]string) string {
	keys := slices.Sorted(maps.Keys(labels))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "alertname" {
			parts = append(parts, k+"="+labels[k])
		}
	}
	return name + "{" + strings.Join(parts, ",") + "}"
}

type apiAlert struct {
	Name        string            `json:"name"`
	RuleID      string            `json:"rule_id"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	State       string            `json:"state"`
	ActiveAt    time.Time         `json:"activeAt"`
}

type apiRule struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Type           string    `json:"type"`
	State          string    `json:"state"`
	Duration       float64   `json:"duration"`
	LastEvaluation time.Time `json:"lastEvaluation"`
}

type apiGroup struct {
	Name           string    `json:"name"`
	LastEvaluation time.Time `json:"lastEvaluation"`
	Rules          []apiRule `json:"rules"`
}

// rulesRead is one read of the rules API: the kconmon groups' last evaluations, and their alerting
// rules by name with the group each belongs to.
type rulesRead struct {
	groups map[string]time.Time
	rules  map[string]apiRule
	group  map[string]string
}

func (e *chaosEngine) readRules() (rulesRead, error) {
	// All rules, not only alerting ones: the verdicts and slow groups' evaluation times are part of
	// the record.
	data, err := httpGet(e.rules.url() + "/api/v1/rules")
	if err != nil {
		return rulesRead{}, err
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Groups []apiGroup `json:"groups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return rulesRead{}, fmt.Errorf("rules: %w", err)
	}
	if body.Status != "success" {
		return rulesRead{}, fmt.Errorf("rules: status %q", body.Status)
	}
	out := rulesRead{groups: map[string]time.Time{}, rules: map[string]apiRule{}, group: map[string]string{}}
	for _, g := range body.Data.Groups {
		if !slices.Contains(standGroups, g.Name) {
			continue
		}
		out.groups[g.Name] = g.LastEvaluation
		for _, r := range g.Rules {
			if r.Type == "alerting" {
				out.rules[r.Name] = r
				out.group[r.Name] = g.Name
			}
		}
	}
	return out, nil
}

func (e *chaosEngine) readAlerts() ([]apiAlert, error) {
	data, err := httpGet(e.rules.url() + "/api/v1/alerts")
	if err != nil {
		return nil, err
	}
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Alerts []apiAlert `json:"alerts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, fmt.Errorf("alerts: %w", err)
	}
	if body.Status != "success" {
		return nil, fmt.Errorf("alerts: status %q", body.Status)
	}
	return body.Data.Alerts, nil
}

// sameEvaluations says whether no kconmon group or alerting rule evaluated between two reads.
func sameEvaluations(a, b rulesRead) bool {
	if len(a.groups) != len(b.groups) || len(a.rules) != len(b.rules) {
		return false
	}
	for g, at := range a.groups {
		if !b.groups[g].Equal(at) {
			return false
		}
	}
	for name, r := range a.rules {
		if !b.rules[name].LastEvaluation.Equal(r.LastEvaluation) {
			return false
		}
	}
	return true
}

// poll returns the kconmon groups' active alerts by key with the evaluation that produced each state,
// and the rules read they belong to. The active alerts are read between two reads of the rules and
// kept only when no kconmon rule evaluated in between, so a state is never stamped with the
// evaluation before or after the one that set it.
func (e *chaosEngine) poll() (map[string]engineAlert, rulesRead, error) {
	for range 3 {
		before, err := e.readRules()
		if err != nil {
			return nil, rulesRead{}, err
		}
		alerts, err := e.readAlerts()
		if err != nil {
			return nil, rulesRead{}, err
		}
		after, err := e.readRules()
		if err != nil {
			return nil, rulesRead{}, err
		}
		if !sameEvaluations(before, after) {
			continue
		}
		// During a restart a successful API response may precede the
		// first evaluation. Missing state then is an observation gap.
		if after.groups["kconmon-alerts"].IsZero() {
			return nil, rulesRead{}, errors.New("waiting for alert evaluations")
		}
		active := map[string]engineAlert{}
		for _, a := range alerts {
			if a.State != "pending" && a.State != "firing" {
				continue
			}
			name := a.Name
			if name == "" {
				name = a.Labels["alertname"]
			}
			r, ok := after.rules[name]
			if !ok || (a.RuleID != "" && r.ID != "" && a.RuleID != r.ID) {
				continue
			}
			labels := maps.Clone(a.Labels)
			delete(labels, "alertname")
			active[alertKey(name, labels)] = engineAlert{Name: name, Labels: labels, Annotations: a.Annotations,
				State: a.State, ActiveAt: a.ActiveAt, Eval: r.LastEvaluation}
		}
		return active, after, nil
	}
	return nil, rulesRead{}, errors.New("a kconmon rule evaluated during each of three reads")
}

// ruleSHA identifies the render the engine evaluates.
func ruleSHA(s *chaosStand, obj string) string {
	out, err := s.kubectl("-n", standNamespace, "get", "prometheusrule", obj, "-o", "jsonpath={.spec}")
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(out))
	return hex.EncodeToString(sum[:])[:16]
}

// ---- observation -----------------------------------------------------------------------------

type alertTransition struct {
	State    string    `json:"state"` // pending, firing or inactive
	At       time.Time `json:"at"`    // the rule evaluation that produced the state
	ActiveAt time.Time `json:"active_at,omitzero"`
	Seen     time.Time `json:"seen"` // when the harness saw it, local clock
}

type alertTrack struct {
	Alert  string            `json:"alertname"`
	Labels map[string]string `json:"labels"`
	// Annotations are those of the first firing evaluation, what the page carries; Last are the latest
	// seen, which after a restore describe a recovering cluster.
	Annotations     map[string]string `json:"annotations,omitempty"`
	LastAnnotations map[string]string `json:"last_annotations,omitempty"`
	Transitions     []alertTransition `json:"transitions"`
	state           string
	lastFiring      time.Time
	lastActiveAt    time.Time
}

func (a *alertTrack) first(state string) (time.Time, bool) {
	for _, tr := range a.Transitions {
		if tr.State == state {
			return tr.At, true
		}
	}
	return time.Time{}, false
}

// observer follows one engine through a run.
type observer struct {
	engine      *chaosEngine
	alerts      map[string]*alertTrack
	groupEvals  map[string][]time.Time
	overloadCPU map[string][]rawSeries
	ruleFor     map[string]float64
	ruleGroup   map[string]string
	lastOK      time.Time
	gaps        [][2]time.Time
	lastErr     string
}

func newObserver(e *chaosEngine) *observer {
	return &observer{engine: e, alerts: map[string]*alertTrack{}, groupEvals: map[string][]time.Time{},
		ruleFor: map[string]float64{}, ruleGroup: map[string]string{}, lastOK: time.Now()}
}

func (o *observer) poll() {
	active, read, err := o.engine.poll()
	now := time.Now()
	if err != nil {
		o.lastErr = err.Error()
		return
	}
	if gap := now.Sub(o.lastOK); gap > 3*o.engine.evalInterval()/2 {
		o.gaps = append(o.gaps, [2]time.Time{o.lastOK, now})
	}
	o.lastErr = ""
	o.lastOK = now
	for g, at := range read.groups {
		ev := o.groupEvals[g]
		if !at.IsZero() && (len(ev) == 0 || at.After(ev[len(ev)-1])) {
			o.groupEvals[g] = append(ev, at)
		}
	}
	for name, r := range read.rules {
		o.ruleFor[name] = r.Duration
		o.ruleGroup[name] = read.group[name]
	}
	for key, a := range active {
		tr := o.alerts[key]
		if tr == nil {
			tr = &alertTrack{Alert: a.Name, Labels: a.Labels}
			o.alerts[key] = tr
		}
		if len(a.Annotations) > 0 {
			tr.LastAnnotations = a.Annotations
			if a.State == "firing" && tr.Annotations == nil {
				tr.Annotations = a.Annotations
			}
		}
		if a.State == "firing" {
			tr.lastFiring = now
			tr.lastActiveAt = a.ActiveAt
		}
		if tr.state != a.State {
			tr.Transitions = append(tr.Transitions, alertTransition{State: a.State, At: a.Eval, ActiveAt: a.ActiveAt, Seen: now})
			tr.state = a.State
		}
	}
	for key, tr := range o.alerts {
		if _, ok := active[key]; ok || tr.state == "inactive" || tr.state == "" {
			continue
		}
		tr.Transitions = append(tr.Transitions, alertTransition{State: "inactive", At: read.rules[tr.Alert].LastEvaluation, Seen: now})
		tr.state = "inactive"
	}
}

// busy lists the alerts of this engine that are pending or firing now and not ignored.
func (o *observer) busy(ignore []string) []string {
	var out []string
	for key, tr := range o.alerts {
		if (tr.state == "pending" || tr.state == "firing") && !slices.Contains(ignore, tr.Alert) {
			out = append(out, key+" "+tr.state)
		}
	}
	sort.Strings(out)
	return out
}

// ---- series traces ---------------------------------------------------------------------------

// seriesTrace is one series of a run, compressed to its first sample and every change of value, with
// the gaps between samples and the median offset of its samples within their own interval.
type seriesTrace struct {
	Labels   map[string]string `json:"labels"`
	Samples  int               `json:"samples"`
	First    time.Time         `json:"first"`
	Last     time.Time         `json:"last"`
	Changes  [][2]any          `json:"changes"` // [unix seconds, value]; "NaN" for a staleness marker
	Gaps     [][2]float64      `json:"gaps,omitempty"`
	StepS    float64           `json:"step_s"`
	PhaseS   float64           `json:"phase_s"`
	changeAt []rawPoint
}

func traceOf(s rawSeries) seriesTrace {
	labels := maps.Clone(s.Labels)
	for _, k := range seriesDropLabels {
		delete(labels, k)
	}
	tr := seriesTrace{Labels: labels, Samples: len(s.Points)}
	if len(s.Points) == 0 {
		return tr
	}
	tr.First, tr.Last = s.Points[0].T, s.Points[len(s.Points)-1].T
	var deltas []float64
	for i, p := range s.Points {
		if i == 0 || p.V != s.Points[i-1].V || math.IsNaN(p.V) != math.IsNaN(s.Points[i-1].V) {
			var v any = p.V
			if math.IsNaN(p.V) {
				v = "NaN"
			}
			tr.Changes = append(tr.Changes, [2]any{float64(p.T.UnixMilli()) / 1000, v})
			tr.changeAt = append(tr.changeAt, p)
		}
		if i > 0 {
			deltas = append(deltas, p.T.Sub(s.Points[i-1].T).Seconds())
		}
	}
	if len(deltas) > 0 {
		step := quantile(deltas, 0.5)
		tr.StepS = step
		for i := 1; i < len(s.Points); i++ {
			if d := s.Points[i].T.Sub(s.Points[i-1].T).Seconds(); d > 2.5*step {
				tr.Gaps = append(tr.Gaps, [2]float64{float64(s.Points[i-1].T.UnixMilli()) / 1000, float64(s.Points[i].T.UnixMilli()) / 1000})
			}
		}
		if grid := math.Round(step); grid >= 1 {
			var phases []float64
			for _, p := range s.Points {
				phases = append(phases, math.Mod(float64(p.T.UnixMilli())/1000, grid))
			}
			tr.PhaseS = math.Round(quantile(phases, 0.5)*1000) / 1000
		}
	}
	return tr
}

func matches(labels, sel map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// firstChange is the earliest change, at or after from, of a series matching sel to a value pred
// accepts. With pred false at from, it is when the input first showed the event.
func firstChange(traces []seriesTrace, sel map[string]string, from time.Time, pred func(float64) bool) (time.Time, bool) {
	var best time.Time
	for _, tr := range traces {
		if !matches(tr.Labels, sel) {
			continue
		}
		for _, p := range tr.changeAt {
			if !p.T.Before(from) && pred(p.V) {
				if best.IsZero() || p.T.Before(best) {
					best = p.T
				}
				break
			}
		}
	}
	return best, !best.IsZero()
}

func is(v float64) func(float64) bool { return func(x float64) bool { return x == v } }

// ---- scenarios -------------------------------------------------------------------------------

// simWindow is the window a simulator catalogue scenario gives an alert's first firing, at 15s and
// at 60s with dedup; the e2e bound adds two resolutions for the real scrape and evaluation offsets.
type simWindow struct {
	ref      string
	p15, p60 [2]time.Duration
}

func (w simWindow) at(res time.Duration) [2]time.Duration {
	if res >= time.Minute {
		return w.p60
	}
	return w.p15
}

func (w simWindow) deadline(res time.Duration) time.Duration { return w.at(res)[1] + 2*res }

var (
	winNodeLost = simWindow{"catalogue/09-node-hang-1h", [2]time.Duration{2 * time.Minute, 4 * time.Minute}, [2]time.Duration{3 * time.Minute, 6 * time.Minute}}
	winNND      = simWindow{"catalogue/11-pod-net-down, 13-ingress-cut", [2]time.Duration{5 * time.Minute, 7 * time.Minute}, [2]time.Duration{6 * time.Minute, 10 * time.Minute}}
	winNU       = simWindow{"catalogue/15-two-dead-n7", [2]time.Duration{2 * time.Minute, 4 * time.Minute}, [2]time.Duration{3 * time.Minute, 6 * time.Minute}}
	// NodesUnreachable waits for + L where its count makes ZonePartition plausible (T4.3c delay table,
	// group/dead-nodes-in-one-zone: 4m at 15s, 7m-8m at 60s).
	winNUBand = simWindow{"group/dead-nodes-in-one-zone", [2]time.Duration{3*time.Minute + 30*time.Second, 5 * time.Minute}, [2]time.Duration{6 * time.Minute, 9 * time.Minute}}
	winCND    = simWindow{"catalogue/17-third-unreachable", [2]time.Duration{2 * time.Minute, 4 * time.Minute}, [2]time.Duration{3 * time.Minute, 7 * time.Minute}}
	winZP     = simWindow{"catalogue/28-two-zones", [2]time.Duration{2 * time.Minute, 4 * time.Minute}, [2]time.Duration{3 * time.Minute, 7 * time.Minute}}
	// The windows below are from the first injection of a staged fault.
	winZPStaged   = simWindow{"group/zone-split-staged, zone-split-asym-onset-60s", [2]time.Duration{time.Minute, 6 * time.Minute}, [2]time.Duration{2 * time.Minute, 9 * time.Minute}}
	winNUStagger  = simWindow{"node/two-dead-staggered@stand-90s, two-dead-staggered-60s", [2]time.Duration{2 * time.Minute, 6 * time.Minute}, [2]time.Duration{3 * time.Minute, 8 * time.Minute}}
	winNodeLostSt = simWindow{"node/hang-beside-a-stall@stand-s100, @60s", [2]time.Duration{3 * time.Minute, 5*time.Minute + 30*time.Second}, [2]time.Duration{3 * time.Minute, 6 * time.Minute}}
	winNUIngress  = simWindow{"group/two-ingress-agent-crash", [2]time.Duration{time.Minute, 9 * time.Minute}, [2]time.Duration{2 * time.Minute, 14 * time.Minute}}
	winNNDPartial = simWindow{"node/partial-cut-after-nnd", [2]time.Duration{5 * time.Minute, 6*time.Minute + 30*time.Second}, [2]time.Duration{6 * time.Minute, 9 * time.Minute}}
)

// resolveBudget is how long after the restore an expected alert may keep firing (spec 2.4: two
// minutes, plus a resolution for the windows, as the catalogue's `to` ranges).
func resolveBudget(res time.Duration) time.Duration {
	if res >= time.Minute {
		return 5 * time.Minute
	}
	return 3 * time.Minute
}

// verdictTolerance is added to both edges of every window a verdict compares a first firing or a
// resolve against, once, here and not per event. The engines evaluate on their own grid and the
// harness reads rule evaluation timestamps against a measured clock offset, so a time that is exact
// in the simulator lands up to a few seconds off on the stand (Prometheus resolved a pair 2m31s after
// the repair against a 2m30s bound). Five seconds is one third of the 15s scrape and far below the
// 30s evaluation interval, so it hides jitter and never a missed evaluation.
const verdictTolerance = 5 * time.Second

// clearMargin is what a resolve budget adds to the simulator's `to`. That is the last firing
// evaluation, and the harness reads the first inactive one: one evaluation interval later, or one
// resolution at 60s, where the deduplicated series only moves once a minute (STH ruling).
func clearMargin(evalInterval, res time.Duration) time.Duration { return max(evalInterval, res) }

func (o *observer) groupPhase(group string) time.Duration {
	evaluations := o.groupEvals[group]
	phases := make([]float64, 0, len(evaluations))
	for _, at := range evaluations {
		phases = append(phases, float64(at.Sub(at.Truncate(o.engine.evalInterval()))))
	}
	return time.Duration(quantile(phases, 0.5)).Round(time.Millisecond)
}

// PairNetworkDown reads the slow verdict on epoch-aligned subquery points.
// gen.phase_shift models that read at the tick and reports the tick itself.
// The live rules API reports tick + group phase. Compare like clocks only
// for this recovery check. A missing phase leaves the wall time intact.
func (o *observer) clearTick(alert string, at time.Time) time.Time {
	if o.engine.Name == "prometheus" && alert == "PairNetworkDown" {
		return at.Add(-o.groupPhase(o.ruleGroup[alert]))
	}
	return at
}

// clearBudget is how long after the repair x may keep firing, tolerance not included.
func (x chaosExpect) clearBudget(res, evalInterval time.Duration) time.Duration {
	b := x.clear15
	if res >= time.Minute {
		b = x.clear60
	}
	if b == 0 {
		b = resolveBudget(res)
	}
	return b + clearMargin(evalInterval, res)
}

// firstFiringBounds classifies a first firing d after the injection: late is past the e2e bound
// (an error), outside is beyond the simulator's window by more than a resolution (a note). Both
// edges carry the tolerance.
func (w simWindow) firstFiringBounds(d, res time.Duration) (late, outside bool) {
	win := w.at(res)
	late = d > w.deadline(res)+verdictTolerance
	outside = d < win[0]-res-verdictTolerance || d > win[1]+res+verdictTolerance
	return late, outside
}

// clearedLate reports a resolve over its budget; endedEarly an alert that stopped before the repair.
func clearedLate(afterRepair, budget time.Duration) bool {
	return afterRepair > budget+verdictTolerance
}
func endedEarly(at, restored time.Time) bool { return at.Before(restored.Add(-verdictTolerance)) }

// chaosExpect is one alert a scenario expects: its labels (a subset) and annotations (exact). With
// MayEnd the trouble shrinks while the fault holds and the alert may resolve before the restore.
type chaosExpect struct {
	Alert            string            `json:"alert"`
	Labels           map[string]string `json:"labels,omitempty"`
	Annotations      map[string]string `json:"annotations,omitempty"`
	MayEnd           bool              `json:"may_end,omitempty"`
	window           simWindow
	clear15, clear60 time.Duration // maximum time from repair, when different from the default
	// optional: silence is an accepted outcome at any resolution (the trouble may heal inside the
	// alert's onset); a page that does come is judged as any other. silentAt15: silence is accepted
	// at the 15s resolution only.
	optional, silentAt15 bool
}

type chaosScenario struct {
	name    string
	size    int           // nodes down at once, for the timing tables; 0 when not a node-down event
	hold    time.Duration // exact fault duration, or zero to derive it from expected windows
	minHold time.Duration // at least this long when something is expected
	// known is how long the first victim must have been in the controller's node facts, on every
	// engine, before the injection: a rule that needs the node known for a window (AgentsMissing's
	// pod arm: podWindow, 15m) cannot fire in its catalogue window on a younger stand.
	known      time.Duration
	ignore     []string
	continuity bool // confirm firing on both sides of an engine interruption
	// xfail names the engines in which the scenario is known to fail, with the reason: their errors
	// are logged and recorded, not failed.
	xfail   map[string]string
	plan    func(s *chaosStand, rep int) (*chaosFault, string, error)
	expect  func(s *chaosStand, f *chaosFault) []chaosExpect
	library bool
}

func pick(nodes []chaosNode, i int) string { return nodes[i%len(nodes)].Name }

func zoneOf(s *chaosStand, node string) string { return s.node(node).Zone }

// plainIn are the plain workers in zone (in) or outside it.
func plainIn(s *chaosStand, zone string, in bool) []chaosNode {
	var out []chaosNode
	for _, n := range s.plainWorkers() {
		if (n.Zone == zone) == in {
			out = append(out, n)
		}
	}
	return out
}

func nodeLost(f *chaosFault) []chaosExpect {
	out := make([]chaosExpect, 0, len(f.Victims))
	for _, v := range f.Victims {
		out = append(out, chaosExpect{Alert: "NodeLost", Labels: map[string]string{"node": v, "scope": "node", "severity": "warning"}, window: winNodeLost})
	}
	return out
}

func sortedJoin(xs []string) string {
	ys := slices.Clone(xs)
	sort.Strings(ys)
	return strings.Join(ys, ", ")
}

// zoneSides are the control plane's zone and the other one.
func zoneSides(s *chaosStand) (home, other string) {
	home = zoneOf(s, s.observer())
	for _, n := range s.allNodes() {
		if n.Zone != home && n.Zone != "" {
			other = n.Zone
		}
	}
	return home, other
}

func zonePartition(a, b string) []chaosExpect {
	z := []string{a, b}
	sort.Strings(z)
	return []chaosExpect{{Alert: "ZonePartition", Labels: map[string]string{"scope": "zones", "severity": "critical"},
		Annotations: map[string]string{"zones": z[0] + " ↔ " + z[1]}, window: winZP}}
}

// pinLeader puts the controller lease on the control plane, the side a zone split leaves whole.
func pinLeader(s *chaosStand, note string) (string, error) {
	moved, err := s.moveLeader(s.observer())
	return note + "; " + moved, err
}

func nodesUnreachable(f *chaosFault, w simWindow) []chaosExpect {
	return []chaosExpect{{Alert: "NodesUnreachable", Labels: map[string]string{"scope": "nodes", "severity": "critical"},
		Annotations: map[string]string{"nodes": sortedJoin(f.Victims)}, window: w}}
}

// onePerZone is a plain worker in the control plane's zone and one in the other.
func onePerZone(s *chaosStand, rep int) (string, string, error) {
	home := zoneOf(s, s.observer())
	a, b := plainIn(s, home, true), plainIn(s, home, false)
	if len(a) == 0 || len(b) == 0 {
		return "", "", errors.New("needs a plain worker in each zone")
	}
	return pick(a, rep), pick(b, rep), nil
}

var chaosScenarios = map[string]chaosScenario{
	"vmalert-restart":    engineOutage("vmalert-restart", "vmalert", restartEngine("vmalert"), 0),
	"vmalert-write-cut":  engineOutage("vmalert-write-cut", "vmalert", cutWriter, 1),
	"prometheus-restart": engineOutage("prometheus-restart", "prometheus", restartEngine("prometheus"), 2),
	"controller-rollout-hang": {name: "controller-rollout-hang", size: 1, hold: 30 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return duringFault(faultHang(pick(s.plainWorkers(), rep)), 10*time.Minute, "controller rollout", rolloutControllers), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			x := nodeLost(f)
			x[0].window.ref = "catalogue/05-controller-rollout-during-hang"
			x[0].clear60 = 4 * time.Minute
			return x
		}},
	"zone-short": {name: "zone-short", hold: 3 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			note, err := pinLeader(s, "3m split")
			return faultZone(zoneSides(s)), note, err
		},
		expect: func(s *chaosStand, f *chaosFault) []chaosExpect {
			x := zonePartition(zoneSides(s))
			x[0].window = simWindow{"group/zone-split-short", [2]time.Duration{150 * time.Second, 4 * time.Minute}, [2]time.Duration{210 * time.Second, 6 * time.Minute}}
			x[0].clear15, x[0].clear60 = 90*time.Second, 210*time.Second
			// The 3m split heals inside ZonePartition's onset: one page or none (L5 ruling,
			// group/zone-split-short). Anything else that pages is an error.
			x[0].optional = true
			return x
		}},
	// history/planned-reboot-cordoned-no-deregister and node/cordoned-maintenance@notready.
	"cordon-before-hang": {name: "cordon-before-hang", hold: 10 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return cordonedHang(pick(s.plainWorkers(), rep+1), true), "planned maintenance: no page", nil
		}, expect: func(*chaosStand, *chaosFault) []chaosExpect { return nil }},
	"cordon-after-hang": {name: "cordon-after-hang", size: 1, hold: 40 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return cordonedHang(pick(s.plainWorkers(), rep+2), false), "cordon must not erase the existing page", nil
		}, expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			x := nodeLost(f)
			x[0].window.ref = "node/rv-fable-fb-hang-then-cordon; catalogue/09-node-hang-1h@60s"
			x[0].clear15, x[0].clear60 = 2*time.Minute, 4*time.Minute
			return x
		}},
	// target/dns-bursty-loss gives the waveform. Rulings: at 15s silence is the accepted edge (degraded
	// amendment 3 A3.1). On vmalert the short clean history admits the first
	// burst at 8m30s. With more history the second burst admits it at 16m30s
	// (stand/bursty-loss@first-hour). Both must hold one page through repair.
	"bursty-loss": {name: "bursty-loss", hold: 40 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return burstLoss(pick(s.plainWorkers(), rep)), "5 bursts; last ends at +39m30s", nil
		}, expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodeNetworkDegraded", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "warning"},
				window: simWindow{"p15 degraded B1 (S6 ruling); p60 stand/bursty-loss@60s and @first-hour",
					[2]time.Duration{14*time.Minute + 30*time.Second, 17*time.Minute + 30*time.Second},
					[2]time.Duration{8*time.Minute + 30*time.Second, 16*time.Minute + 30*time.Second}},
				silentAt15: true, clear15: 6 * time.Minute, clear60: 8 * time.Minute}}
		}},
	"hang-1": {name: "hang-1", size: 1,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultHang(pick(s.plainWorkers(), rep)), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect { return nodeLost(f) }},
	"hang-2": {name: "hang-2", size: 2,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			home := zoneOf(s, s.observer())
			a, b := plainIn(s, home, true), plainIn(s, home, false)
			if len(a) == 0 || len(b) == 0 {
				return nil, "", errors.New("hang-2 needs a plain worker in each zone")
			}
			return faultHang(pick(a, rep), pick(b, rep)), "one dead node in each zone: no upper alert is plausible", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodesUnreachable", Labels: map[string]string{"scope": "nodes", "severity": "critical"},
				Annotations: map[string]string{"nodes": sortedJoin(f.Victims)}, window: winNU}}
		}},
	"hang-2-zone": {name: "hang-2-zone", size: 2,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			b := plainIn(s, zoneOf(s, s.observer()), false)
			if len(b) < 2 {
				return nil, "", errors.New("hang-2-zone needs two plain workers outside the control plane's zone")
			}
			return faultHang(b[0].Name, b[1].Name), "two dead nodes in one zone: ZonePartition plausible, NodesUnreachable waits for + L", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodesUnreachable", Labels: map[string]string{"scope": "nodes", "severity": "critical"},
				Annotations: map[string]string{"nodes": sortedJoin(f.Victims)}, window: winNUBand}}
		}},
	"hang-3": {name: "hang-3", size: 3,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultHang(names(s.plainWorkers())...), "the cluster floor: three of five nodes", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "ClusterNetworkDown", Labels: map[string]string{"scope": "cluster", "severity": "critical"},
				Annotations: map[string]string{"nodes": sortedJoin(f.Victims)}, window: winCND}}
		}},
	"isolate-1": {name: "isolate-1", size: 1,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultIsolate(pick(s.plainWorkers(), rep+1)), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect { return nodeLost(f) }},
	"pause-1": {name: "pause-1", size: 1,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultPause(pick(s.plainWorkers(), rep+2)), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect { return nodeLost(f) }},
	"leader-hang": {name: "leader-hang", size: 1,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			var slot string
			for _, n := range s.allNodes() {
				if n.Controller && !n.ControlPlane {
					slot = n.Name
				}
			}
			if slot == "" {
				return nil, "", errors.New("leader-hang needs a worker with a controller slot")
			}
			note, err := s.moveLeader(slot)
			return faultHang(slot), note, err
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect { return nodeLost(f) }},
	"podnet-1": {name: "podnet-1",
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultPodNet(pick(s.plainWorkers(), rep)), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodeNetworkDown", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "critical"}, window: winNND}}
		}},
	"ingress-1": {name: "ingress-1",
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultIngress(pick(s.plainWorkers(), rep+1)), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodeNetworkDown", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "critical"},
				Annotations: map[string]string{"direction": "ingress: its peers cannot reach it"}, window: winNND}}
		}},
	"zone": {name: "zone",
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			home, other := zoneSides(s)
			note, err := pinLeader(s, "controller leader, Prometheus and vmalert on the control plane's side")
			return faultZone(home, other), note, err
		},
		expect: func(s *chaosStand, f *chaosFault) []chaosExpect { return zonePartition(zoneSides(s)) }},
	// A probe split whose directions start 30 s (staged) or 60 s (asym) apart; nodes and the API stay up.
	"zone-split-staged": {name: "zone-split-staged",
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			home, other := zoneSides(s)
			note, err := pinLeader(s, "probe split, "+home+" -> "+other+" first, the other way 30s later")
			return faultZoneStaged(home, other, 30*time.Second), note, err
		},
		expect: func(s *chaosStand, f *chaosFault) []chaosExpect {
			x := zonePartition(zoneSides(s))
			x[0].window = winZPStaged
			return x
		}},
	"zone-split-asym": {name: "zone-split-asym",
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			home, other := zoneSides(s)
			note, err := pinLeader(s, "probe split, "+home+" -> "+other+" first, the other way 60s later")
			return faultZoneStaged(home, other, time.Minute), note, err
		},
		expect: func(s *chaosStand, f *chaosFault) []chaosExpect {
			x := zonePartition(zoneSides(s))
			x[0].window = winZPStaged
			return x
		}},
	// Two nodes hang 90 s apart, one per zone. At a 60 s scrape the first node's NodeLost runs its
	// for before the second reaches the count (T4.12 defect 3, owner call O2).
	"two-dead-staggered": {name: "two-dead-staggered",
		xfail: map[string]string{"vmalert": "pending in the simulator at 60s (node/two-dead-staggered-60s, owner call O2): NodeLost{first} before NodesUnreachable"},
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			a, b, err := onePerZone(s, rep)
			if err != nil {
				return nil, "", err
			}
			return faultHangStaggered(a, b, 90*time.Second), "a cascade: the second node 90s after the first, one per zone", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect { return nodesUnreachable(f, winNUStagger) }},
	// One node hangs for good; another stalls 90 s from +70 s (r1) or +100 s (r2) and resumes.
	"hang-beside-a-stall": {name: "hang-beside-a-stall",
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			w := s.plainWorkers()
			at := 70 * time.Second
			if rep%2 == 1 {
				at = 100 * time.Second
			}
			dead, stalled := pick(w, rep), pick(w, rep+1)
			return faultHangStall(dead, stalled, at, 90*time.Second), fmt.Sprintf("%s dead, %s stalled 90s from +%s", dead, stalled, at), nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodeLost", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "warning"}, window: winNodeLostSt}}
		}},
	// A majority cut of one node's probes that settles inside NodeNetworkDown's hysteresis band:
	// three of its four peers for 7 minutes, then two to the end (T4.12 defect 1). The victim is the
	// worker with a controller slot, which the hang scenarios leave alone, so NodeNetworkDown's
	// flapping hold does not apply to it after a batch of hangs; the cut is the agents' only.
	"partial-cut-after-nnd": {name: "partial-cut-after-nnd", minHold: 32 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			var victim string
			for _, n := range s.allNodes() {
				if n.Controller && !n.ControlPlane {
					victim = n.Name
				}
			}
			plain := names(s.plainWorkers())
			if victim == "" || len(plain) < 3 {
				return nil, "", errors.New("partial cut needs a worker with a controller slot and three plain workers")
			}
			kept := []string{s.observer(), pick(s.plainWorkers(), rep)}
			released := pick(s.plainWorkers(), rep+1)
			return faultPartialCut(victim, kept, []string{released}, 7*time.Minute),
				fmt.Sprintf("%s cut from %v to the end and from %s for 7m; %s stays reachable", victim, kept, released, pick(s.plainWorkers(), rep+2)), nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodeNetworkDown", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "critical"}, MayEnd: true, window: winNNDPartial}}
		}},
	// Two nodes lose their probe ingress for 20 minutes, one per zone; one agent crashes for a
	// moment at 10m (T4.12 defect 2).
	"two-ingress-agent-crash": {name: "two-ingress-agent-crash", minHold: 20 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			a, b, err := onePerZone(s, rep)
			if err != nil {
				return nil, "", err
			}
			return faultIngressCrash(a, 10*time.Minute, a, b), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect { return nodesUnreachable(f, winNUIngress) }},
	"pair": {name: "pair", hold: 10 * time.Minute, library: true,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			w := s.plainWorkers()
			return faultPair(pick(w, rep), pick(w, rep+1)), "one series per pair", nil
		},
		// The 3.0 pair identity is one series per unordered pair, source_* the name that sorts first
		// in byte order (_rules_pair.tpl, pair.canon). The reverse series is not expected, and judge
		// fails a firing it did not match.
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			w := simWindow{"catalogue/21-pair-blocked-10m", [2]time.Duration{3 * time.Minute, 5 * time.Minute}, [2]time.Duration{5 * time.Minute, 8 * time.Minute}}
			ends := slices.Sorted(slices.Values(f.Victims))
			return []chaosExpect{{Alert: "PairNetworkDown", Labels: map[string]string{"source_node": ends[0], "destination_node": ends[1], "scope": "pair", "severity": "warning"}, window: w,
				clear15: 2 * time.Minute, clear60: 7 * time.Minute}}
		}},
	"pmtu-1": {name: "pmtu-1", library: true,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultPMTU(pick(s.plainWorkers(), rep+2)), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodePathMTUBlackHole", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "warning"},
				window: simWindow{"catalogue/29-pmtu-node", [2]time.Duration{9 * time.Minute, 9 * time.Minute}, [2]time.Duration{8 * time.Minute, 12 * time.Minute}}, clear15: 5 * time.Minute, clear60: 7 * time.Minute}}
		}},
	// AgentsMissing's pod arm needs the node known for podWindow (15m, `$known` in _rules_agent.tpl):
	// the event waits for that history instead of loosening the window, which is a long-lived stand's.
	"crashloop-1": {name: "crashloop-1", library: true, hold: 30 * time.Minute, known: 15 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultCrashLoop(pick(s.plainWorkers(), rep), 20*time.Second), "", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "KconmonAgentsMissing", Labels: map[string]string{"node": f.Victims[0], "scope": "agent", "severity": "warning"},
				window: simWindow{"catalogue/23-agent-crashloop", [2]time.Duration{8 * time.Minute, 11 * time.Minute}, [2]time.Duration{8 * time.Minute, 13 * time.Minute}}, clear15: 10 * time.Minute, clear60: 12 * time.Minute}}
		}},
	"overload-1": {name: "overload-1", library: true, hold: 20 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultOverload(pick(s.plainWorkers(), rep+1), "1000 500000"), "", nil
		},
		// A CPU quota with no restarts and no destination failure is case 25, KconmonAgentStarved alone
		// (S6 ruling; Unresponsive is case 24, back-offs). The bounds are the live ones: the starved
		// gauge rises about 12m after the quota, where the simulator's gauges are immediate
		// (P 10m30s, V 11m-11m30s there), and the page follows by a for.
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "KconmonAgentStarved", Labels: map[string]string{"node": f.Victims[0], "scope": "agent", "severity": "warning"},
				window: simWindow{"agent/agent-starved, S6 ruling (case 25)", [2]time.Duration{10*time.Minute + 30*time.Second, 14 * time.Minute}, [2]time.Duration{11*time.Minute + 30*time.Second, 14 * time.Minute}}, clear15: 2 * time.Minute, clear60: 6 * time.Minute}}
		}},
	"coredns": {name: "coredns", hold: 10 * time.Minute, library: true,
		plan: func(*chaosStand, int) (*chaosFault, string, error) { return faultCoreDNS(), "", nil },
		expect: func(*chaosStand, *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "DNSFailingClusterWide", Labels: map[string]string{"scope": "target", "severity": "warning", "resolver": "system"},
				window: simWindow{"catalogue/30-coredns-down", [2]time.Duration{2 * time.Minute, 4 * time.Minute}, [2]time.Duration{6 * time.Minute, 9 * time.Minute}}, clear15: 2 * time.Minute, clear60: 5 * time.Minute}}
		}},
	"reboot-1": {name: "reboot-1", hold: 3 * time.Minute, library: true,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			return faultReboot(pick(s.plainWorkers(), rep+2)), "planned: nothing may page", nil
		},
		expect: func(*chaosStand, *chaosFault) []chaosExpect { return nil }},
}

// flappingEpisodes is NodeNetworkFlapping's episode count over 7d (the chart's default). From it on
// NodeNetworkDown waits its flapping for, so a run starts only while every node has fewer than
// flappingEpisodes - 1 episodes (each run gives its victims one), and NodeNetworkFlapping is expected
// only for a node the run itself takes to flappingEpisodes.
const flappingEpisodes = 3

// NodeNetworkLossChronic takes the median of a pair's 15m windows over 24h. On a cluster younger than
// 24h whose faults, each with the 15m after it, cover at least chronicFaultShare of its life, that
// median can be made of the faults' windows alone: the alert is excused there, with the condition in
// the record, and fails the run anywhere else.
const chronicFaultShare = 0.5

// chronicExcuse says whether NodeNetworkLossChronic is excused at now, and why or why not.
func (r *chaosRunner) chronicExcuse(cur *chaosFault, now time.Time) (bool, string) {
	created := r.stand.created
	if created.IsZero() {
		return false, "cluster age unknown"
	}
	age := now.Sub(created)
	if age >= 24*time.Hour {
		return false, fmt.Sprintf("cluster %s old", age.Round(time.Minute))
	}
	spans := slices.Clone(r.faults)
	if cur != nil && !cur.start().IsZero() {
		end := cur.Restored
		if end.IsZero() {
			end = now
		}
		spans = append(spans, [2]time.Time{cur.start(), end})
	}
	slices.SortFunc(spans, func(a, b [2]time.Time) int { return a[0].Compare(b[0]) })
	var covered time.Duration
	var last time.Time
	for _, sp := range spans {
		from, to := sp[0], sp[1].Add(15*time.Minute)
		if to.After(now) {
			to = now
		}
		if from.Before(last) {
			from = last
		}
		if from.Before(created) {
			from = created
		}
		if to.After(from) {
			covered += to.Sub(from)
			last = to
		}
	}
	share := covered.Seconds() / age.Seconds()
	why := fmt.Sprintf("cluster %s old, %d faults and the 15m after each cover %.0f%% of it (excused from %.0f%%)",
		age.Round(time.Minute), len(spans), 100*share, 100*chronicFaultShare)
	return share >= chronicFaultShare, why
}

func (r *chaosRunner) ignored(sc chaosScenario, cur *chaosFault, now time.Time) []string {
	out := slices.Clone(sc.ignore)
	if ok, _ := r.chronicExcuse(cur, now); ok {
		out = append(out, "NodeNetworkLossChronic")
	}
	return out
}

// loadFaults reads the fault spans of the earlier runs on this cluster from the records in r.out.
func (r *chaosRunner) loadFaults() {
	files, _ := filepath.Glob(filepath.Join(r.out, "*.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var rec struct {
			ClusterCreated time.Time `json:"cluster_created"`
			Fault          struct {
				Injected map[string]time.Time `json:"injected_at"`
				Restored time.Time            `json:"restored_at"`
			} `json:"fault"`
		}
		if json.Unmarshal(data, &rec) != nil || !rec.ClusterCreated.Equal(r.stand.created) || rec.Fault.Restored.IsZero() {
			continue
		}
		var start time.Time
		for _, at := range rec.Fault.Injected {
			if start.IsZero() || at.Before(start) {
				start = at
			}
		}
		if !start.IsZero() {
			r.faults = append(r.faults, [2]time.Time{start, rec.Fault.Restored})
		}
	}
}

type chaosRun struct {
	sc  chaosScenario
	rep int
}

func parseScenarios(spec string) ([]chaosRun, error) {
	var out []chaosRun
	for item := range strings.SplitSeq(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, count, first := item, 1, 0
		if n, k, ok := strings.Cut(item, "#"); ok {
			v, err := strconv.Atoi(k)
			if err != nil || v < 1 {
				return nil, fmt.Errorf("scenario %q: bad repeat number", item)
			}
			name, first = n, v-1
		} else if n, c, ok := strings.Cut(item, "*"); ok {
			v, err := strconv.Atoi(c)
			if err != nil || v < 1 {
				return nil, fmt.Errorf("scenario %q: bad repeat count", item)
			}
			name, count = n, v
		}
		sc, ok := chaosScenarios[name]
		if !ok {
			return nil, fmt.Errorf("unknown scenario %q (known: %s)", name, strings.Join(slices.Sorted(maps.Keys(chaosScenarios)), ", "))
		}
		for i := range count {
			out = append(out, chaosRun{sc: sc, rep: first + i})
		}
	}
	return out, nil
}

// ---- records ---------------------------------------------------------------------------------

type chaosVerdict struct {
	Pass    bool     `json:"pass"`
	XFail   string   `json:"xfail,omitempty"`
	Errors  []string `json:"errors,omitempty"`
	Ignored []string `json:"ignored_fired,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

type engineRecord struct {
	Engine      string        `json:"engine"`
	ResolutionS float64       `json:"resolution_s"`
	RuleObject  string        `json:"rule_object"`
	RuleSHA     string        `json:"rule_sha"`
	Alerts      []*alertTrack `json:"alerts"`
	// The `for` and the group of each alert in Alerts, from the rules API.
	RuleForS       map[string]float64       `json:"rule_for_s"`
	RuleGroup      map[string]string        `json:"rule_group"`
	PollGaps       [][2]time.Time           `json:"poll_gaps,omitempty"`
	GroupEvals     map[string][]time.Time   `json:"group_evaluations"`
	GroupPhaseS    map[string]float64       `json:"group_phase_s"`
	Series         map[string][]seriesTrace `json:"series"`
	OverloadCPU    map[string][]rawSeries   `json:"overload_cpu,omitempty"`
	SeriesErrors   []string                 `json:"series_errors,omitempty"`
	Delays         map[string]float64       `json:"delays_s"`
	EpisodesBefore map[string]float64       `json:"episodes_7d_before,omitempty"`
	EpisodesAfter  map[string]float64       `json:"episodes_7d_after,omitempty"`
	Verdict        chaosVerdict             `json:"verdict"`
}

type chaosRecord struct {
	Schema         int                   `json:"schema"`
	ClusterCreated time.Time             `json:"cluster_created"`
	Scenario       string                `json:"scenario"`
	Repeat         int                   `json:"repeat"`
	Size           int                   `json:"size,omitempty"`
	CNI            string                `json:"cni"`
	Metrics        string                `json:"metrics"`
	Note           string                `json:"note,omitempty"`
	Nodes          []chaosNode           `json:"nodes"`
	AgentsBefore   map[string]chaosAgent `json:"agents_before"`
	LeaderBefore   string                `json:"leader_before"`
	LeaderAfter    string                `json:"leader_after"`
	// Engine clock minus the harness's clock, from `date` on the control plane bracketed by local
	// reads; every delay is engine timestamps against injection times moved by it.
	ClockOffsetMS      float64         `json:"clock_offset_ms"`
	ClockUncertaintyMS float64         `json:"clock_uncertainty_ms"`
	PhaseDelayS        float64         `json:"phase_delay_s"`
	HoldS              float64         `json:"hold_s"`
	Start              time.Time       `json:"start"`
	End                time.Time       `json:"end"`
	Fault              *chaosFault     `json:"fault"`
	Expected           []chaosExpect   `json:"expected"`
	Engines            []*engineRecord `json:"engines"`
}

// clockOffset measures the engines' clock (the kind nodes share the docker host's kernel clock)
// against the harness's.
func clockOffset(s *chaosStand) (offset, uncertainty time.Duration, err error) {
	best := time.Duration(math.MaxInt64)
	for range 3 {
		before := time.Now()
		out, err := s.docker("exec", s.observer(), "date", "+%s%N")
		after := time.Now()
		if err != nil {
			return 0, 0, err
		}
		ns, err := strconv.ParseInt(out, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		half := after.Sub(before) / 2
		if half < best {
			best = half
			offset = time.Unix(0, ns).Sub(before.Add(half))
		}
	}
	return offset, best, nil
}

// ---- the runner ------------------------------------------------------------------------------

type chaosRunner struct {
	stand   *chaosStand
	engines []*chaosEngine
	out     string
	metrics string
	// probe (KCONMON_CHAOS_PROBE=1) only shows that each fault bites and the stand comes back: a
	// minute's hold and no firing-set assertion.
	probe bool
	// faults are the spans of the earlier runs on this cluster, from injection to restore.
	faults [][2]time.Time
}

func standChaos(t *testing.T) {
	spec := os.Getenv("KCONMON_CHAOS_SCENARIOS")
	if spec == "" {
		t.Skip("KCONMON_CHAOS_SCENARIOS not set; e2e/stand/stand.sh chaos runs this test")
	}
	r := &chaosRunner{
		stand: &chaosStand{kubeconfig: os.Getenv("KCONMON_STAND_KUBECONFIG"), cni: os.Getenv("KCONMON_STAND_CNI"), logf: t.Logf},
		out:   os.Getenv("KCONMON_CHAOS_OUT"), metrics: os.Getenv("KCONMON_STAND_METRICS"),
		probe: os.Getenv("KCONMON_CHAOS_PROBE") == "1",
	}
	if r.stand.kubeconfig == "" || r.out == "" || (r.stand.cni != "cilium" && r.stand.cni != "calico") {
		t.Fatal("KCONMON_STAND_KUBECONFIG, KCONMON_CHAOS_OUT and KCONMON_STAND_CNI (cilium|calico) must be set with KCONMON_CHAOS_SCENARIOS")
	}
	runs, err := parseScenarios(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.stand.loadNodes(); err != nil {
		t.Fatal(err)
	}
	r.loadFaults()
	if r.stand.observer() == "" || len(r.stand.plainWorkers()) < 3 {
		t.Fatalf("the stand needs a control plane and three workers without a controller slot, has %+v", r.stand.allNodes())
	}
	r.engines = startEngines(t, r.stand.kubeconfig, r.metrics)
	if done := r.stand.cleanupStand(); len(done) > 0 {
		t.Logf("chaos: undid a previous run: %s", strings.Join(done, "; "))
	}
	t.Cleanup(func() {
		if done := r.stand.cleanupStand(); len(done) > 0 {
			t.Logf("chaos: cleanup: %s", strings.Join(done, "; "))
		}
	})
	if changed, err := r.stand.labelAgents(); err != nil {
		t.Fatal(err)
	} else if changed {
		t.Log("chaos: labelled the agent pods for the ingress policy")
	}
	for _, run := range runs {
		t.Run(fmt.Sprintf("%s.r%d", run.sc.name, run.rep+1), func(t *testing.T) { r.run(t, run.sc, run.rep) })
	}
}

// quiet says whether every engine sees a settled stand: all agents registered and scraped, no node,
// pair or group verdict down, and no alert pending or firing but the ignored ones.
func (r *chaosRunner) quiet(obs []*observer, ignore []string) (bool, string) {
	n := len(r.stand.allNodes())
	for _, o := range obs {
		o.poll()
	}
	for _, o := range obs {
		if o.lastErr != "" {
			return false, o.engine.Name + ": " + o.lastErr
		}
		if b := o.busy(ignore); len(b) > 0 {
			return false, o.engine.Name + ": " + strings.Join(b, ", ")
		}
		q := o.engine.query.url()
		checks := []struct {
			query string
			ok    func([]float64) bool
		}{
			{`count(count by (node) (kconmon_ng_node_agent{external="false",state="registered"} == 1))`, func(v []float64) bool { return len(v) == 1 && int(v[0]) == n }},
			{`count(up{job="kconmon-ng-agent"} == 1)`, func(v []float64) bool { return len(v) == 1 && int(v[0]) == n }},
			{`max(kconmon:node_down:bool)`, func(v []float64) bool { return len(v) == 1 && v[0] == 0 }},
			{`max(kconmon:pair_down:bool)`, func(v []float64) bool { return len(v) == 1 && v[0] == 0 }},
			{`max(kconmon:cluster_down:bool)`, func(v []float64) bool { return len(v) == 1 && v[0] == 0 }},
			{`max(kconmon:zone_split:bool) or vector(0)`, func(v []float64) bool { return len(v) == 1 && v[0] == 0 }},
		}
		for _, c := range checks {
			v, err := instantValues(q, c.query)
			if err != nil {
				return false, o.engine.Name + ": " + err.Error()
			}
			if !c.ok(v) {
				return false, fmt.Sprintf("%s: %s = %v", o.engine.Name, c.query, v)
			}
		}
	}
	return true, ""
}

func (r *chaosRunner) waitQuiet(t *testing.T, obs []*observer, ignore []string) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Minute)
	var since time.Time
	last := ""
	for {
		ok, why := r.quiet(obs, ignore)
		switch {
		case !ok:
			since = time.Time{}
			if why != last {
				t.Logf("waiting for a quiet stand: %s", why)
				last = why
			}
		case since.IsZero():
			since = time.Now()
		case time.Since(since) >= 90*time.Second:
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stand did not settle within 25m: %s", why)
		}
		time.Sleep(10 * time.Second)
	}
}

// waitKnown waits until node has been in the controller's node facts for age on every engine,
// polling the observers meanwhile.
func (r *chaosRunner) waitKnown(t *testing.T, obs []*observer, node string, age time.Duration) {
	t.Helper()
	q := fmt.Sprintf(`count(last_over_time(kconmon_ng_node_ready{node=%q}[2m] offset %s))`, node, age)
	deadline := time.Now().Add(age + 10*time.Minute)
	last := ""
	for {
		why := ""
		for _, o := range obs {
			o.poll()
			v, err := instantValues(o.engine.query.url(), q)
			switch {
			case err != nil:
				why = o.engine.Name + ": " + err.Error()
			case len(v) == 0 || v[0] < 1:
				why = fmt.Sprintf("%s: %s not in the node facts %s ago", o.engine.Name, node, age)
			}
		}
		if why == "" {
			return
		}
		if why != last {
			t.Logf("waiting for the node history: %s", why)
			last = why
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s of history for %s within %s of waiting: %s", age, node, age+10*time.Minute, why)
		}
		time.Sleep(10 * time.Second)
	}
}

func (r *chaosRunner) hold(sc chaosScenario, exp []chaosExpect) time.Duration {
	if sc.hold > 0 || len(exp) == 0 {
		return sc.hold
	}
	var h time.Duration
	for _, e := range r.engines {
		for _, x := range exp {
			h = max(h, x.window.deadline(e.Resolution))
		}
	}
	// Room after the latest expected first firing, for a second page from another alert.
	return max(h+2*time.Minute, sc.minHold)
}

func (r *chaosRunner) run(t *testing.T, sc chaosScenario, rep int) {
	s := r.stand
	obs := make([]*observer, len(r.engines))
	for i, e := range r.engines {
		obs[i] = newObserver(e)
	}
	r.waitQuiet(t, obs, r.ignored(sc, nil, time.Now()))
	leader, _, _ := s.leaseHolder()
	f, note, err := sc.plan(s, rep)
	if err != nil {
		t.Fatalf("plan %s: %v", sc.name, err)
	}
	if now, _, _ := s.leaseHolder(); now != leader {
		// Moving the lease is itself an event; let it settle before the fault.
		r.waitQuiet(t, obs, r.ignored(sc, nil, time.Now()))
	}
	exp := sc.expect(s, f)
	rec := &chaosRecord{Schema: 2, ClusterCreated: s.created, Scenario: sc.name, Repeat: rep + 1, Size: sc.size, CNI: s.cni, Metrics: r.metrics, Note: note,
		Nodes: s.allNodes(), Fault: f, Start: time.Now()}
	rec.AgentsBefore, _ = s.agents()
	if pod, node, lerr := s.leaseHolder(); lerr == nil {
		rec.LeaderBefore = pod + "@" + node
	}
	episodes := r.episodes(obs)
	for i, ep := range episodes {
		for _, node := range slices.Sorted(maps.Keys(ep)) {
			if ep[node] >= flappingEpisodes-1 {
				t.Fatalf("%s counts %v episodes in 7d for %s: a run could take it to NodeNetworkFlapping and NodeNetworkDown's flapping for; recreate the stand", obs[i].engine.Name, ep[node], node)
			}
		}
	}

	phase := time.Duration(rand.Int64N(int64(time.Minute)))
	rec.PhaseDelayS = phase.Seconds()
	deadline := time.Now().Add(phase)
	for time.Now().Before(deadline) {
		for _, o := range obs {
			o.poll()
		}
		time.Sleep(min(5*time.Second, time.Until(deadline)+time.Millisecond))
	}
	if sc.known > 0 {
		r.waitKnown(t, obs, f.Victims[0], sc.known)
	}
	off, unc, err := clockOffset(s)
	if err != nil {
		t.Logf("clock offset: %v (taking 0)", err)
	}
	rec.ClockOffsetMS, rec.ClockUncertaintyMS = float64(off.Microseconds())/1000, float64(unc.Microseconds())/1000

	if f.prepare != nil {
		if err := f.prepare(s, f); err != nil {
			t.Errorf("prepare %s: %v", f.Kind, err)
			_ = f.restore(s, f)
			r.write(t, rec)
			return
		}
		for until := time.Now().Add(f.lead); time.Now().Before(until); {
			for _, o := range obs {
				o.poll()
			}
			time.Sleep(min(5*time.Second, time.Until(until)))
		}
	}
	if err := f.inject(s, f); err != nil {
		t.Errorf("inject %s: %v", f.Kind, err)
		_ = f.restore(s, f)
		r.write(t, rec)
		return
	}
	t0 := f.start()
	t.Logf("injected %s on %v at %s (%s)", f.Kind, f.Victims, t0.UTC().Format(time.TimeOnly), f.Mechanism)
	verified := make(chan struct{})
	go func() {
		defer close(verified)
		end := time.Now().Add(f.verifyBudget)
		for {
			ok, what := f.verify(s, f)
			f.check("inject", ok, what)
			if ok {
				f.mu.Lock()
				f.Effective = time.Now()
				f.mu.Unlock()
				return
			}
			if time.Now().After(end) {
				return
			}
			time.Sleep(2 * time.Second)
		}
	}()
	hold := r.hold(sc, exp)
	if r.probe {
		hold = time.Minute
	}
	rec.HoldS = hold.Seconds()
	for time.Since(t0) < hold {
		for _, o := range obs {
			o.poll()
		}
		time.Sleep(min(5*time.Second, time.Until(t0.Add(hold))))
	}
	<-verified
	confirmed := make([]bool, len(obs))
	if sc.continuity {
		for i, o := range obs {
			confirmed[i] = checkContinuity(f, o)
		}
	}
	if f.Effective.IsZero() {
		t.Errorf("%s did not bite within %s: %s", f.Kind, f.verifyBudget, lastCheck(f, "inject"))
	} else {
		t.Logf("%s bites: %s", f.Kind, lastCheck(f, "inject"))
	}

	if err := f.restore(s, f); err != nil {
		t.Errorf("restore %s: %v", f.Kind, err)
	}
	f.Restored = time.Now()
	t.Logf("restored %s at %s", f.Kind, f.Restored.UTC().Format(time.TimeOnly))
	minRecover := time.Duration(0)
	for _, e := range r.engines {
		minRecover = max(minRecover, resolveBudget(e.Resolution)+time.Minute)
	}
	if r.probe {
		minRecover = 0
	}
	recoverDeadline := f.Restored.Add(15 * time.Minute)
	for {
		for _, o := range obs {
			o.poll()
		}
		if f.Recovered.IsZero() {
			if ok, what := f.verifyRestored(s, f); ok {
				f.Recovered = time.Now()
				f.check("restore", true, what)
			} else if time.Since(f.Restored) > 3*time.Minute {
				f.check("restore", false, what)
			}
		}
		busy := 0
		for _, o := range obs {
			busy += len(o.busy(r.ignored(sc, f, time.Now())))
		}
		if time.Since(f.Restored) >= minRecover && busy == 0 && !f.Recovered.IsZero() {
			break
		}
		if time.Now().After(recoverDeadline) {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if f.Recovered.IsZero() {
		t.Errorf("the stand did not come back from %s within 15m: %s", f.Kind, lastCheck(f, "restore"))
	}
	if pod, node, err := s.leaseHolder(); err == nil {
		rec.LeaderAfter = pod + "@" + node
	}
	rec.End = time.Now()
	rec.Expected = exp

	r.faults = append(r.faults, [2]time.Time{f.start(), f.Restored})
	after := r.episodes(obs)
	excused, chronicWhy := r.chronicExcuse(nil, rec.End)
	for i, o := range obs {
		er := r.record(o, rec, f, off)
		er.EpisodesBefore, er.EpisodesAfter = episodes[i], after[i]
		ignore := slices.Clone(sc.ignore)
		if excused {
			ignore = append(ignore, "NodeNetworkLossChronic")
		}
		er.Verdict = judge(f, exp, o, off, rec.End, ignore, after[i], chronicWhy)
		if sc.continuity && !confirmed[i] {
			er.Verdict.Errors = append(er.Verdict.Errors, "NodeNetworkDown not confirmed firing on both sides of the second event")
			er.Verdict.Pass = false
		}
		xfail := sc.xfail[o.engine.Name]
		if xfail != "" {
			er.Verdict.XFail = xfail
			if er.Verdict.Pass {
				er.Verdict.Notes = append(er.Verdict.Notes, "XPASS: passed where a failure is known ("+xfail+")")
			}
		}
		rec.Engines = append(rec.Engines, er)
		for _, e := range er.Verdict.Errors {
			switch {
			case r.probe:
				t.Logf("%s: probe, not asserted: %s", o.engine.Name, e)
			case xfail != "":
				t.Logf("%s: known failure (%s): %s", o.engine.Name, xfail, e)
			default:
				t.Errorf("%s: %s", o.engine.Name, e)
			}
		}
		for _, n := range er.Verdict.Notes {
			t.Logf("%s: note: %s", o.engine.Name, n)
		}
		if len(er.Verdict.Ignored) > 0 {
			t.Logf("%s: ignored alerts fired: %s", o.engine.Name, strings.Join(er.Verdict.Ignored, "; "))
		}
		t.Logf("chaos-verdict scenario=%s rep=%d engine=%s cni=%s pass=%v xfail=%v", sc.name, rep+1, o.engine.Name, s.cni, er.Verdict.Pass, xfail != "")
		for _, k := range slices.Sorted(maps.Keys(er.Delays)) {
			t.Logf("chaos-delay scenario=%s engine=%s %s=%.1f", sc.name, o.engine.Name, k, er.Delays[k])
		}
	}
	r.write(t, rec)
}

func lastCheck(f *chaosFault, phase string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range slices.Backward(f.Checks) {
		if c.Phase == phase {
			return c.What
		}
	}
	return "no check ran"
}

// episodes reads each node's completed flap count over 7d: from three on, NodeNetworkDown holds a
// node's short episodes back, which the node scenarios must know.
func (r *chaosRunner) episodes(obs []*observer) []map[string]float64 {
	out := make([]map[string]float64, len(obs))
	for i, o := range obs {
		series, err := rawSamples(o.engine.query.url(), `kconmon:node_flaps:count7d[15m]`, time.Now())
		if err != nil {
			continue
		}
		out[i] = map[string]float64{}
		for _, s := range series {
			if len(s.Points) > 0 {
				out[i][s.Labels["node"]] = s.Points[len(s.Points)-1].V
			}
		}
	}
	return out
}

func (r *chaosRunner) write(t *testing.T, rec *chaosRecord) {
	t.Helper()
	name := fmt.Sprintf("%s-%s-%s-%s-r%d.json", rec.Start.UTC().Format("20060102T150405Z"), rec.CNI, rec.Metrics, rec.Scenario, rec.Repeat)
	data, err := json.MarshalIndent(rec, "", " ")
	if err != nil {
		t.Errorf("encode the run record: %v", err)
		return
	}
	path := filepath.Join(r.out, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Errorf("write %s: %v", path, err)
		return
	}
	t.Logf("chaos-record %s", path)
}

// record fetches the run's series from the engine's TSDB and derives the delays.
func (r *chaosRunner) record(o *observer, rec *chaosRecord, f *chaosFault, off time.Duration) *engineRecord {
	e := o.engine
	er := &engineRecord{Engine: e.Name, ResolutionS: e.Resolution.Seconds(), RuleObject: e.RuleObject, RuleSHA: ruleSHA(r.stand, e.RuleObject),
		Alerts: []*alertTrack{}, RuleForS: map[string]float64{}, RuleGroup: map[string]string{},
		PollGaps: o.gaps, GroupEvals: o.groupEvals, GroupPhaseS: map[string]float64{}, Series: map[string][]seriesTrace{}}
	for _, key := range slices.Sorted(maps.Keys(o.alerts)) {
		a := o.alerts[key]
		er.Alerts = append(er.Alerts, a)
		er.RuleForS[a.Alert], er.RuleGroup[a.Alert] = o.ruleFor[a.Alert], o.ruleGroup[a.Alert]
	}
	for g := range o.groupEvals {
		er.GroupPhaseS[g] = o.groupPhase(g).Seconds()
	}
	end := time.Now()
	window := end.Sub(rec.Start) + 5*time.Minute
	queries := chaosSeries
	if rec.Scenario == "overload-1" && e.Name == "prometheus" && e.Resolution == 15*time.Second {
		er.OverloadCPU = make(map[string][]rawSeries)
	}
	if rec.Scenario == "overload-1" {
		queries = slices.Concat(queries, []string{
			`kconmon_ng_agent_sched_latency_p99_seconds`,
			`kconmon_ng_agent_cpu_throttled_ratio`,
			`kconmon_ng_agent_cpu_pressure_some_ratio`,
			`kconmon:node_tcp_degraded:ratio`,
			// A stalled responder can distort PMTU in the reverse direction.
			// Keep the raw denominators before the alert canonicalizes the pair.
			`kconmon_ng_pmtu_results_total`,
			`kconmon_ng_pmtu_probe_bytes`,
		})
	}
	for _, q := range queries {
		series, err := rawSamples(e.query.url(), fmt.Sprintf("%s[%ds]", q, int(window.Seconds())), end)
		if err != nil {
			er.SeriesErrors = append(er.SeriesErrors, err.Error())
			continue
		}
		name := q
		if i := strings.IndexAny(q, "{"); i > 0 {
			name = q[:i]
		}
		for _, s := range series {
			if er.OverloadCPU != nil && strings.HasPrefix(name, "kconmon_ng_agent_") && slices.Contains(f.Victims, s.Labels["source_node"]) {
				er.OverloadCPU[name] = append(er.OverloadCPU[name], recoverySamples(s, f.Restored.Add(off)))
			}
			er.Series[name] = append(er.Series[name], traceOf(s))
		}
	}
	o.overloadCPU = er.OverloadCPU
	er.Delays = delays(er.Series, f, r.stand, off, o)
	return er
}

// delays turns the run into seconds: inputs and alerts against the injection (engine clock), and
// recoveries against the restore.
func delays(series map[string][]seriesTrace, f *chaosFault, s *chaosStand, off time.Duration, o *observer) map[string]float64 {
	d := map[string]float64{}
	t0 := f.start().Add(off)
	tr := f.Restored.Add(off)
	set := func(key string, at time.Time, ok bool, ref time.Time) {
		if ok {
			d[key] = math.Round(at.Sub(ref).Seconds()*10) / 10
		}
	}
	recovered := func(key, name string, sel map[string]string, pred func(float64) bool) {
		at, ok := firstChange(series[name], sel, tr, pred)
		set("recover/"+key, at, ok, tr)
	}
	down := func(v float64) bool { return v == 1 }
	var count time.Time
	countOK := true
	for _, v := range f.Victims {
		inj := f.Injected[v].Add(off)
		at, ok := firstChange(series["kconmon_ng_node_ready"], map[string]string{"node": v}, inj, is(0))
		set(v+"/ready0", at, ok, inj)
		at, ok = firstChange(series["kconmon_ng_node_agent"], map[string]string{"node": v, "state": "lost"}, inj, down)
		set(v+"/lost", at, ok, inj)
		at, ok = firstChange(series["kconmon_ng_node_agent"], map[string]string{"node": v, "state": "departed"}, inj, down)
		set(v+"/departed", at, ok, inj)
		at, ok = firstChange(series["up"], map[string]string{"node": v, "job": "kconmon-ng-agent"}, inj, is(0))
		set(v+"/up0", at, ok, inj)
		at, ok = firstChange(series["kconmon:node_episode:bool"], map[string]string{"node": v}, inj, down)
		set(v+"/node_episode", at, ok, inj)
		nd, ndOK := firstChange(series["kconmon:node_down:bool"], map[string]string{"node": v}, inj, down)
		set(v+"/node_down", nd, ndOK, inj)
		if !ndOK {
			countOK = false
		} else if nd.After(count) {
			count = nd
		}
		var first, all time.Time
		allOK, sources := true, 0
		for _, src := range s.allNodes() {
			if slices.Contains(f.Victims, src.Name) {
				continue
			}
			sources++
			at, ok := firstChange(series["kconmon:pair_down:bool"], map[string]string{"source_node": src.Name, "destination_node": v}, inj, down)
			if !ok {
				allOK = false
				continue
			}
			if first.IsZero() || at.Before(first) {
				first = at
			}
			if at.After(all) {
				all = at
			}
		}
		set(v+"/pair_down_first", first, !first.IsZero(), inj)
		set(v+"/pair_down_all", all, allOK && sources > 0, inj)
		if allOK && sources > 0 && ndOK {
			d["lead/"+v+"/pair_down_all-node_down"] = math.Round(all.Sub(nd).Seconds()*10) / 10
		}
		recovered(v+"/ready1", "kconmon_ng_node_ready", map[string]string{"node": v}, is(1))
		recovered(v+"/registered", "kconmon_ng_node_agent", map[string]string{"node": v, "state": "registered"}, down)
		recovered(v+"/node_down0", "kconmon:node_down:bool", map[string]string{"node": v}, is(0))
	}
	if countOK && len(f.Victims) > 0 {
		set("count_all", count, true, t0)
	}
	cd, cdOK := firstChange(series["kconmon:cluster_down:bool"], nil, t0, down)
	set("cluster_down", cd, cdOK, t0)
	if cdOK && countOK && len(f.Victims) > 0 {
		d["lead/cluster_down-count_all"] = math.Round(cd.Sub(count).Seconds()*10) / 10
	}
	zs, zsOK := firstChange(series["kconmon:zone_split:bool"], nil, t0, down)
	set("zone_split", zs, zsOK, t0)
	recovered("cluster_down0", "kconmon:cluster_down:bool", nil, is(0))
	recovered("zone_split0", "kconmon:zone_split:bool", nil, is(0))
	for key, a := range o.alerts {
		if at, ok := a.first("pending"); ok {
			set("alert/"+key+"/pending", at, true, t0)
		}
		if at, ok := a.first("firing"); ok {
			set("alert/"+key+"/firing", at, true, t0)
			for _, x := range a.Transitions {
				if x.State == "inactive" && x.At.After(at) && x.At.Before(tr) {
					set("alert/"+key+"/ended", x.At, true, t0)
					break
				}
			}
			for _, x := range a.Transitions {
				if x.State == "inactive" && x.At.After(at) && !x.At.Before(tr) {
					set("alert/"+key+"/resolved", x.At, true, tr)
					break
				}
			}
		}
	}
	return d
}

// judge asserts the firing set of one engine.
// after is each node's episode count over 7d at the end; chronic is NodeNetworkLossChronic's
// excuse condition, recorded whenever the alert shows.
func judge(f *chaosFault, exp []chaosExpect, o *observer, off time.Duration, end time.Time,
	ignored []string, after map[string]float64, chronic string) chaosVerdict {
	var v chaosVerdict
	res := o.engine.Resolution
	t0 := f.start().Add(off)
	restored := f.Restored.Add(off)
	rel := func(at time.Time) string { return "+" + at.Sub(t0).Round(time.Second).String() }
	firings := func(a *alertTrack) []string {
		var out []string
		for _, tr := range a.Transitions {
			if tr.State == "firing" {
				out = append(out, rel(tr.At))
			}
		}
		return out
	}
	matched := map[string]bool{}
	for _, x := range exp {
		var hits []*alertTrack
		for key, a := range o.alerts {
			if a.Alert == x.Alert && matches(a.Labels, x.Labels) {
				if _, fired := a.first("firing"); fired {
					hits = append(hits, a)
					matched[key] = true
				}
			}
		}
		slices.SortFunc(hits, func(p, q *alertTrack) int {
			fp, _ := p.first("firing")
			fq, _ := q.first("firing")
			return fp.Compare(fq)
		})
		name := alertKey(x.Alert, x.Labels)
		if len(hits) == 0 {
			if x.optional || (x.silentAt15 && res < time.Minute) {
				v.Notes = append(v.Notes, fmt.Sprintf("%s did not fire at %s: silence is accepted here (%s)", name, res, x.window.ref))
				continue
			}
			v.Errors = append(v.Errors, fmt.Sprintf("expected %s never fired (deadline %s)", name, x.window.deadline(res)))
			continue
		}
		if len(hits) > 1 {
			v.Errors = append(v.Errors, fmt.Sprintf("expected one %s, %d series fired", name, len(hits)))
		}
		a := hits[0]
		fired, _ := a.first("firing")
		if fs := firings(a); len(fs) > 1 {
			v.Errors = append(v.Errors, fmt.Sprintf("%s paged %d times, at %s", name, len(fs), strings.Join(fs, ", ")))
		}
		win := x.window.at(res)
		late, outside := x.window.firstFiringBounds(fired.Sub(t0), res)
		if late {
			v.Errors = append(v.Errors, fmt.Sprintf("%s fired at %s, after the e2e bound +%s (+%s tolerance; %s window %s-%s at %s)", name, rel(fired), x.window.deadline(res), verdictTolerance, x.window.ref, win[0], win[1], res))
		} else if outside {
			v.Notes = append(v.Notes, fmt.Sprintf("%s fired at %s, outside the simulator's %s window %s-%s (+-%s, +-%s tolerance)", name, rel(fired), x.window.ref, win[0], win[1], res, verdictTolerance))
		}
		var resolved time.Time
		for _, tr := range a.Transitions {
			if tr.State != "inactive" || !tr.At.After(fired) {
				continue
			}
			if endedEarly(tr.At, restored) {
				if x.MayEnd {
					v.Notes = append(v.Notes, fmt.Sprintf("%s resolved at %s while the fault held, as the shrunk trouble allows", name, rel(tr.At)))
				} else {
					v.Errors = append(v.Errors, fmt.Sprintf("%s stopped firing at %s while the fault held (restored at %s)", name, rel(tr.At), rel(restored)))
				}
			}
			resolved = tr.At
		}
		// Every budget is the simulator's: its `to` is the last firing evaluation, and the resolve read
		// here is the first inactive one, max(evaluation interval, resolution) later.
		budget := x.clearBudget(res, o.engine.evalInterval())
		switch {
		case a.state != "inactive":
			v.Errors = append(v.Errors, fmt.Sprintf("%s still %s %s after the restore", name, a.state, end.Add(off).Sub(restored).Round(time.Second)))
		case clearedLate(o.clearTick(x.Alert, resolved).Sub(restored), budget):
			if x.Alert == "KconmonAgentStarved" && o.overloadOnPhase(x.Labels["node"], restored, resolved) {
				v.Notes = append(v.Notes, fmt.Sprintf("%s cleared on the first eligible Prometheus evaluation after CPU recovery", name))
				break
			}
			v.Errors = append(v.Errors, fmt.Sprintf("%s resolved %s after the restore, over %s (+%s tolerance)", name, resolved.Sub(restored).Round(time.Second), budget, verdictTolerance))
		}
		for k, want := range x.Annotations {
			if got := a.Annotations[k]; got != want {
				v.Errors = append(v.Errors, fmt.Sprintf("%s annotation %s = %q, want %q", name, k, got, want))
			}
		}
	}
	// NodeNetworkFlapping is expected for a node the run took to flappingEpisodes, and only there.
	for _, node := range slices.Sorted(maps.Keys(after)) {
		if after[node] < flappingEpisodes {
			continue
		}
		found := false
		for key, a := range o.alerts {
			if _, fired := a.first("firing"); fired && a.Alert == "NodeNetworkFlapping" && a.Labels["node"] == node {
				found, matched[key] = true, true
				v.Notes = append(v.Notes, fmt.Sprintf("%s at %s, expected: the run took %s to %v episodes in 7d", key, strings.Join(firings(a), ", "), node, after[node]))
			}
		}
		if !found {
			v.Errors = append(v.Errors, fmt.Sprintf("NodeNetworkFlapping{node=%s} never fired, with %v episodes in 7d after the run", node, after[node]))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(o.alerts)) {
		a := o.alerts[key]
		fired, ok := a.first("firing")
		if a.Alert == "NodeNetworkLossChronic" {
			v.Notes = append(v.Notes, fmt.Sprintf("%s shown (firing %v): excuse condition: %s", key, ok, chronic))
		}
		if matched[key] {
			continue
		}
		switch {
		case ok && slices.Contains(ignored, a.Alert):
			v.Ignored = append(v.Ignored, fmt.Sprintf("%s firing at %s", key, rel(fired)))
		case ok:
			v.Errors = append(v.Errors, fmt.Sprintf("unexpected %s firing at %s", key, strings.Join(firings(a), ", ")))
		case !slices.Contains(ignored, a.Alert):
			if p, ok := a.first("pending"); ok {
				v.Notes = append(v.Notes, fmt.Sprintf("%s pending at %s, never fired", key, rel(p)))
			}
		}
	}
	for _, g := range o.gaps {
		v.Notes = append(v.Notes, fmt.Sprintf("no rules API answer from %s to %s: transitions there are late by up to the gap", rel(g[0].Add(off)), rel(g[1].Add(off))))
	}
	v.Pass = len(v.Errors) == 0
	return v
}
