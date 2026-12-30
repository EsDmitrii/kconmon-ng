package agent

import (
	"maps"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

/*
The series budget the docs quote (docs/metrics.md "Scaling and cardinality", docs/index.md,
docs/faq.md, docs/concepts/mesh-and-planes.md, docs/reference/helm-values.md, README.md and the
chart's README, values.yaml, values.schema.json and _helpers.tpl). These are counted, never written
down by hand: a new family, bucket or valve rule changes them here first, and the docs follow.
*/
const (
	// One directed pair after a healthy round of the default checkers, per agent.metrics.detail mode.
	seriesPerPairFull         = 83
	seriesPerPairCountersOnly = 17
	// What tcp_failures_total adds to a pair that has failed with every reason; 0 while healthy.
	seriesPerPairTCPFailures = 7
	// The zone family, per agent and destination zone.
	seriesPerZonePair = 79
)

// What switching one checker off saves per directed pair; probe_intended and pair_order stay with any
// of them.
var seriesPerPairByChecker = map[string]int{"tcp": 36, "udp": 22, "icmp": 19, "pmtu": 4}

const chartHelpers = "../../charts/kconmon-ng/templates/_helpers.tpl"

type exportedSeries struct {
	name   string
	labels map[string]string
}

// gatherSeries expands a registry into the series a scrape would store: a histogram is its buckets,
// +Inf included, plus _sum and _count.
func gatherSeries(t *testing.T, reg *prometheus.Registry) []exportedSeries {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []exportedSeries
	for _, f := range families {
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			with := func(name, key, value string) exportedSeries {
				l := make(map[string]string, len(labels)+1)
				maps.Copy(l, labels)
				if key != "" {
					l[key] = value
				}
				return exportedSeries{name: name, labels: l}
			}
			switch f.GetType() {
			case dto.MetricType_HISTOGRAM:
				buckets := m.GetHistogram().GetBucket()
				for _, b := range buckets {
					out = append(out, with(f.GetName()+"_bucket", "le", strconv.FormatFloat(b.GetUpperBound(), 'g', -1, 64)))
				}
				if len(buckets) == 0 || !math.IsInf(buckets[len(buckets)-1].GetUpperBound(), 1) {
					out = append(out, with(f.GetName()+"_bucket", "le", "+Inf"))
				}
				out = append(out, with(f.GetName()+"_sum", "", ""), with(f.GetName()+"_count", "", ""))
			case dto.MetricType_GAUGE, dto.MetricType_COUNTER, dto.MetricType_UNTYPED:
				out = append(out, with(f.GetName(), "", ""))
			case dto.MetricType_SUMMARY, dto.MetricType_GAUGE_HISTOGRAM:
				t.Fatalf("%s is a %s: teach gatherSeries how a scrape stores it", f.GetName(), f.GetType())
			}
		}
	}
	return out
}

type relabelRule struct {
	sourceLabels []string
	re           *regexp.Regexp
	action       string
}

var (
	valveDefine = regexp.MustCompile(`(?s)\{\{- define "kconmon-ng\.agent\.metricRelabelings" -\}\}(.*?)\{\{- end \}\}`)
	valveMode   = regexp.MustCompile(`(?s)eq \.Values\.agent\.metrics\.detail "([a-z-]+)" -\}\}(.*?)\{\{- (?:else|end)`)
	valvePrintf = regexp.MustCompile(`^\{\{ printf "([^"]*)" \.Values\.config\.metricsPrefix \}\}$`)
)

/*
chartValve reads the agent.metrics.detail metricRelabelings the chart renders for each mode straight
from its helper, so the counts below are what the valve does and not a copy of it. A rule form this
parser does not know fails the test rather than being skipped.
*/
func chartValve(t *testing.T, prefix string) map[string][]relabelRule {
	t.Helper()
	raw, err := os.ReadFile(chartHelpers)
	if err != nil {
		t.Fatalf("reading the chart's valve: %v", err)
	}
	def := valveDefine.FindSubmatch(raw)
	if def == nil {
		t.Fatalf("%s: no kconmon-ng.agent.metricRelabelings define", chartHelpers)
	}
	modes := map[string][]relabelRule{}
	for _, block := range valveMode.FindAllSubmatch(def[1], -1) {
		var rules []relabelRule
		var cur *relabelRule
		for line := range strings.SplitSeq(string(block[2]), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || line == "metricRelabelings:" {
				continue
			}
			if rest, ok := strings.CutPrefix(line, "- "); ok {
				rules = append(rules, relabelRule{})
				cur = &rules[len(rules)-1]
				line = rest
			}
			key, value, ok := strings.Cut(line, ": ")
			if cur == nil || !ok {
				t.Fatalf("%s, detail=%s: cannot read %q", chartHelpers, block[1], line)
			}
			switch key {
			case "sourceLabels":
				for l := range strings.SplitSeq(strings.Trim(value, "[]"), ",") {
					cur.sourceLabels = append(cur.sourceLabels, strings.TrimSpace(l))
				}
			case "regex":
				if m := valvePrintf.FindStringSubmatch(value); m != nil {
					if strings.Count(m[1], "%") != 1 || !strings.Contains(m[1], "%s") {
						t.Fatalf("%s, detail=%s: printf %q must take the prefix as its one verb", chartHelpers, block[1], m[1])
					}
					value = strings.Replace(m[1], "%s", prefix, 1)
				} else if strings.Contains(value, "{{") {
					t.Fatalf("%s, detail=%s: regex %q is a template form this test does not render", chartHelpers, block[1], value)
				}
				cur.re = regexp.MustCompile("^(?:" + value + ")$")
			case "action":
				if value != "drop" && value != "keep" {
					t.Fatalf("%s, detail=%s: action %q is not modelled here", chartHelpers, block[1], value)
				}
				cur.action = value
			default:
				t.Fatalf("%s, detail=%s: relabel key %q is not modelled here", chartHelpers, block[1], key)
			}
		}
		for _, r := range rules {
			if len(r.sourceLabels) == 0 || r.re == nil || r.action == "" {
				t.Fatalf("%s, detail=%s: incomplete rule %+v", chartHelpers, block[1], r)
			}
		}
		modes[string(block[1])] = rules
	}
	for _, mode := range []string{"counters-only", "zone-only"} {
		if len(modes[mode]) == 0 {
			t.Fatalf("%s: no metricRelabelings for detail=%s", chartHelpers, mode)
		}
	}
	return modes
}

// scrape keeps what the relabel rules keep, the way Prometheus applies metric_relabel_configs.
func scrape(series []exportedSeries, rules []relabelRule) []exportedSeries {
	var kept []exportedSeries
	for _, s := range series {
		keep := true
		for _, r := range rules {
			values := make([]string, len(r.sourceLabels))
			for i, l := range r.sourceLabels {
				if l == "__name__" {
					values[i] = s.name
				} else {
					values[i] = s.labels[l]
				}
			}
			match := r.re.MatchString(strings.Join(values, ";"))
			if (r.action == "drop" && match) || (r.action == "keep" && !match) {
				keep = false
				break
			}
		}
		if keep {
			kept = append(kept, s)
		}
	}
	return kept
}

func where(series []exportedSeries, keep func(exportedSeries) bool) []exportedSeries {
	var out []exportedSeries
	for _, s := range series {
		if keep(s) {
			out = append(out, s)
		}
	}
	return out
}

func byFamily(series []exportedSeries) string {
	counts := map[string]int{}
	for _, s := range series {
		name := s.name
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			name = strings.TrimSuffix(name, suffix)
		}
		counts[name]++
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString("\n  " + n + ": " + strconv.Itoa(counts[n]))
	}
	return b.String()
}

/*
TestSeriesPerDirectedPair pins what one directed pair costs Prometheus in every agent.metrics.detail
mode: the default checkers' peer series as the agent creates them (preinit, plan and one healthy
result per checker), scraped through the chart's own valve.
*/
func TestSeriesPerDirectedPair(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.NewPrometheusMetrics("kconmon_ng", reg)
	probes, err := buildProbes(config.DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatalf("buildProbes: %v", err)
	}
	source := checker.Target{NodeName: "node-a", Zone: "zone-a"}
	peer := checker.Target{NodeName: "node-b", Zone: "zone-b"}
	peers := []checker.Target{peer}
	preinitPeerResults(m, source, peers, probes.checkers)
	preinitZoneResults(m, source, peers, probes.checkers)
	markProbeIntended(m, source, peers)
	markPairOrder(m, source, peers)

	healthy := map[model.CheckType]any{
		model.CheckTCP:  &model.TCPDetails{ConnectTime: time.Millisecond, TotalTime: 2 * time.Millisecond},
		model.CheckUDP:  &model.UDPDetails{PacketsSent: 5, PacketsRecv: 5, MeanRTT: time.Millisecond, Jitter: 50 * time.Microsecond},
		model.CheckICMP: &model.ICMPDetails{RTT: time.Millisecond},
		model.CheckPMTU: &model.PMTUDetails{ProbeMTU: 1500, PathMTU: 1500, Verdict: model.PMTUVerdictOK},
	}
	handle := NewResultHandler(m, source)
	for checkType := range probes.checkers {
		if m.PeerResultCounter(string(checkType)) == nil {
			continue
		}
		details, ok := healthy[checkType]
		if !ok {
			t.Fatalf("default checker %s probes pairs: add its healthy result here so the budget counts it", checkType)
		}
		handle(model.CheckResult{
			Type: checkType, Source: source.NodeName, Destination: peer.NodeName,
			SourceZone: source.Zone, DestZone: peer.Zone, Success: true, Details: details,
		})
	}
	// The per-agent gauges, written as the agent writes them, must survive every mode.
	m.AgentSchedLatencyP99.WithLabelValues(source.NodeName).Set(0.001)
	m.AgentCPUThrottledRatio.WithLabelValues(source.NodeName).Set(0)
	m.AgentCPUPressureSomeRatio.WithLabelValues(source.NodeName).Set(0.01)
	newBreakTracker(m, source.NodeName, config.DefaultMinBreakRounds)

	all := gatherSeries(t, reg)
	valve := chartValve(t, "kconmon_ng")
	pair := where(all, func(s exportedSeries) bool { return s.labels["destination_node"] == peer.NodeName })
	t.Logf("full: %d series per directed pair%s", len(pair), byFamily(pair))
	countersOnly := scrape(pair, valve["counters-only"])
	t.Logf("counters-only: %d%s", len(countersOnly), byFamily(countersOnly))

	if len(pair) != seriesPerPairFull {
		t.Errorf("full: %d series per directed pair, docs say %d", len(pair), seriesPerPairFull)
	}
	if len(countersOnly) != seriesPerPairCountersOnly {
		t.Errorf("counters-only: %d series per directed pair, docs say %d", len(countersOnly), seriesPerPairCountersOnly)
	}
	for checkType, want := range seriesPerPairByChecker {
		got := len(where(pair, func(s exportedSeries) bool { return strings.HasPrefix(s.name, "kconmon_ng_"+checkType+"_") }))
		if got != want {
			t.Errorf("%s: %d series per directed pair, docs say switching it off saves %d", checkType, got, want)
		}
	}
	if kept := scrape(pair, valve["zone-only"]); len(kept) != 0 {
		t.Errorf("zone-only keeps %d series naming a destination node, want 0:%s", len(kept), byFamily(kept))
	}

	zone := where(all, func(s exportedSeries) bool {
		return strings.HasPrefix(s.name, "kconmon_ng_zone_") && s.labels["destination_zone"] == peer.Zone
	})
	t.Logf("zone family: %d series per agent and destination zone%s", len(zone), byFamily(zone))
	if len(zone) != seriesPerZonePair {
		t.Errorf("zone family: %d series per agent and destination zone, docs say %d", len(zone), seriesPerZonePair)
	}
	for mode, rules := range valve {
		if kept := scrape(zone, rules); len(kept) != len(zone) {
			t.Errorf("%s drops %d zone series, want none", mode, len(zone)-len(kept))
		}
	}

	agent := where(all, func(s exportedSeries) bool {
		return strings.HasPrefix(s.name, "kconmon_ng_agent_") && s.labels["source_node"] == source.NodeName
	})
	if len(agent) != 6 {
		t.Fatalf("per-agent source_node series = %d, want the 3 starvation gauges, agent_pmtu_probe_bytes and "+
			"the 2 peer break counters:%s", len(agent), byFamily(agent))
	}
	for mode, rules := range valve {
		if kept := scrape(agent, rules); len(kept) != len(agent) {
			t.Errorf("%s drops per-agent series, want every mode to keep them:%s", mode, byFamily(agent))
		}
	}
}

// A failing pair grows by one tcp_failures_total series per reason it has failed with, and
// counters-only keeps them all: the docs quote this ceiling next to the healthy figure.
func TestSeriesPerDirectedPairWhileTCPFails(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.NewPrometheusMetrics("kconmon_ng", reg)
	handle := NewResultHandler(m, checker.Target{NodeName: "node-a", Zone: "zone-a"})
	for _, reason := range model.TCPFailureReasons {
		handle(model.CheckResult{
			Type: model.CheckTCP, Source: "node-a", Destination: "node-b", SourceZone: "zone-a", DestZone: "zone-b",
			Details: &model.TCPDetails{Reason: reason},
		})
	}
	failures := where(gatherSeries(t, reg), func(s exportedSeries) bool {
		return s.name == "kconmon_ng_tcp_failures_total" && s.labels["destination_node"] == "node-b"
	})
	if len(failures) != seriesPerPairTCPFailures {
		t.Errorf("tcp_failures_total: %d series for a pair failing with every reason, docs say %d", len(failures), seriesPerPairTCPFailures)
	}
	if kept := scrape(failures, chartValve(t, "kconmon_ng")["counters-only"]); len(kept) != len(failures) {
		t.Errorf("counters-only keeps %d of %d tcp_failures_total series, want all", len(kept), len(failures))
	}
}
