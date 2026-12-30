package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

var updateBreaksGolden = flag.Bool("update-breaks-golden", false, "rewrite hack/alert-sim/testdata/breaks-golden.json")

const breaksGolden = "../../hack/alert-sim/testdata/breaks-golden.json"

// breakRow is one line of card misc B2 (P9a): a window in which some peers fail, or the process stalls.
type breakRow struct {
	id      string
	peers   int
	failing int  // peers failing tcp in the window, counted from the first
	pings   bool // icmp fails too for the failing peers
	length  time.Duration
	stall   bool // no round runs in the window
	tcp     bool
	icmp    bool
	// The counters after the timeline; long < 0 is the unpinned 25s bar.
	breaks, long float64
}

var breakRows = []breakRow{
	{id: "A1 20s", peers: 6, failing: 6, pings: true, length: 20 * time.Second, tcp: true, icmp: true, breaks: 1},
	{id: "A2 30s", peers: 6, failing: 6, pings: true, length: 30 * time.Second, tcp: true, icmp: true, breaks: 1, long: 1},
	{id: "A2 60s", peers: 6, failing: 6, pings: true, length: time.Minute, tcp: true, icmp: true, breaks: 1, long: 1},
	{id: "A2 10m", peers: 6, failing: 6, pings: true, length: 10 * time.Minute, tcp: true, icmp: true, breaks: 1, long: 1},
	{id: "A3 stall 30s", peers: 6, length: 30 * time.Second, stall: true, tcp: true, icmp: true, breaks: 1, long: 1},
	{id: "A3 stall 20s", peers: 6, length: 20 * time.Second, stall: true, tcp: true, icmp: true, breaks: 1},
	{id: "A4 half 10m", peers: 6, failing: 3, pings: true, length: 10 * time.Minute, tcp: true, icmp: true},
	{id: "A4 one 10m", peers: 6, failing: 1, pings: true, length: 10 * time.Minute, tcp: true, icmp: true},
	{id: "A5 icmp off 20s", peers: 6, failing: 6, length: 20 * time.Second, tcp: true, breaks: 1},
	{id: "A5 icmp off 30s", peers: 6, failing: 6, length: 30 * time.Second, tcp: true, breaks: 1, long: 1},
	{id: "A5 sparse 2 of 3 20s", peers: 3, failing: 2, pings: true, length: 20 * time.Second, tcp: true, icmp: true, breaks: 1},
	{id: "A5 sparse 2 of 3 30s", peers: 3, failing: 2, pings: true, length: 30 * time.Second, tcp: true, icmp: true, breaks: 1, long: 1},
	{id: "A5 sparse 1 of 3 30s", peers: 3, failing: 1, pings: true, length: 30 * time.Second, tcp: true, icmp: true},
	{id: "tcp fails, pings answer 30s", peers: 6, failing: 6, length: 30 * time.Second, tcp: true, icmp: true},
	{id: "tcp off, icmp decides 30s", peers: 6, failing: 6, pings: true, length: 30 * time.Second, icmp: true, breaks: 1, long: 1},
	{id: "bar 15s", peers: 6, failing: 6, pings: true, length: 15 * time.Second, tcp: true, icmp: true, breaks: 1},
	{id: "bar 25s", peers: 6, failing: 6, pings: true, length: 25 * time.Second, tcp: true, icmp: true, breaks: 1, long: -1},
	{id: "bar 35s", peers: 6, failing: 6, pings: true, length: 35 * time.Second, tcp: true, icmp: true, breaks: 1, long: 1},
}

// breakRound is one completed round as the tracker takes it, with the counters after it.
type breakRound struct {
	at     time.Duration
	check  model.CheckType
	ok     []bool
	breaks float64
	long   float64
}

/*
breakTimeline lays one row out on the 5s round grid: tcp rounds at multiples of the interval, icmp
rounds lag behind them, the window starts phase into a tcp interval, 30s into the run. A probe is an
instant at its round's time. A stalled round does not run; after the stall each checker that missed a
round runs one at once (the ticker's buffered tick), then keeps its grid.
*/
func breakTimeline(row *breakRow, phase, lag time.Duration) []breakRound {
	start := 30*time.Second + phase
	end := start + row.length
	stop := end + 20*time.Second
	var rounds []breakRound
	add := func(check model.CheckType, offset time.Duration) {
		missed := false
		for at := offset; at < stop; at += breakInterval {
			if row.stall && at >= start && at < end {
				missed = true
				continue
			}
			if missed {
				missed = false
				if at > end {
					rounds = append(rounds, breakRound{at: end + offset%time.Second, check: check})
				}
			}
			rounds = append(rounds, breakRound{at: at, check: check})
		}
	}
	if row.tcp {
		add(model.CheckTCP, 0)
	}
	if row.icmp {
		add(model.CheckICMP, lag)
	}
	slices.SortStableFunc(rounds, func(a, b breakRound) int { return int(a.at - b.at) })
	for i := range rounds {
		r := &rounds[i]
		inWindow := !row.stall && r.at >= start && r.at < end
		r.ok = make([]bool, row.peers)
		for p := range r.ok {
			fails := inWindow && p < row.failing && (r.check == model.CheckTCP || row.pings)
			r.ok[p] = !fails
		}
	}
	return rounds
}

const breakInterval = 5 * time.Second

// replayBreaks runs rounds through a fresh tracker, filling in the counters after each round.
func replayBreaks(t *testing.T, rounds []breakRound, tcpOn, icmpOn bool, minRounds int) {
	t.Helper()
	reg := prometheus.NewRegistry()
	b := newBreakTracker(metrics.NewPrometheusMetrics("kconmon_ng", reg), "n7", minRounds)
	base := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for i := range rounds {
		r := &rounds[i]
		ok := make(map[string]bool, len(r.ok))
		for p, good := range r.ok {
			ok[fmt.Sprintf("p%d", p)] = good
		}
		b.round(&peerRound{check: r.check, interval: breakInterval, done: base.Add(r.at), ok: ok, tcpOn: tcpOn, icmpOn: icmpOn})
		r.breaks, r.long = testutil.ToFloat64(b.breaks), testutil.ToFloat64(b.long)
	}
}

func breakPhases(row *breakRow) (phases, lags []time.Duration) {
	for s := range 5 {
		phases = append(phases, time.Duration(s)*time.Second)
	}
	lags = []time.Duration{0}
	if row.tcp && row.icmp {
		lags = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond,
			3500 * time.Millisecond, 4500 * time.Millisecond}
	}
	return phases, lags
}

/*
TestPeerBreaks is card misc B2 (P9a), A1-A5: every row at every 1s phase of the window on the 5s tcp
grid and every icmp lag behind it. Besides the counters at the end it checks when they move: breaks
and long at the first healthy round after the window, never earlier; a tcp round is broken once the
latest icmp round has seen the window too (icmp off: at once).
*/
func TestPeerBreaks(t *testing.T) {
	for i := range breakRows {
		row := &breakRows[i]
		phases, lags := breakPhases(row)
		for _, phase := range phases {
			for _, lag := range lags {
				t.Run(fmt.Sprintf("%s phase %s lag %s", row.id, phase, lag), func(t *testing.T) {
					rounds := breakTimeline(row, phase, lag)
					replayBreaks(t, rounds, row.tcp, row.icmp, config.DefaultMinBreakRounds)
					last := rounds[len(rounds)-1]
					if last.breaks != row.breaks || (row.long >= 0 && last.long != row.long) {
						t.Fatalf("breaks %v long %v, want %v %v", last.breaks, last.long, row.breaks, row.long)
					}
					start := 30*time.Second + phase
					end := start + row.length
					deciding := model.CheckTCP
					if !row.tcp {
						deciding = model.CheckICMP
					}
					var icmpSeen bool
					var broken int
					var wantBreakAt time.Duration = -1
					for _, r := range rounds {
						inWindow := r.at >= start && r.at < end
						if r.check == model.CheckICMP && deciding == model.CheckTCP {
							icmpSeen = inWindow && row.pings
							continue
						}
						if !row.stall && inWindow && 2*row.failing > row.peers && (!row.icmp || deciding == model.CheckICMP || icmpSeen) {
							broken++
						}
						if wantBreakAt < 0 && r.at >= end && (broken > 0 || row.stall) {
							wantBreakAt = r.at
						}
					}
					if row.long >= 0 && !row.stall && (broken >= config.DefaultMinBreakRounds) != (last.long == 1) {
						t.Errorf("%d broken rounds, long = %v", broken, last.long)
					}
					for j, r := range rounds {
						var before breakRound
						if j > 0 {
							before = rounds[j-1]
						}
						if r.breaks != before.breaks && r.at != wantBreakAt {
							t.Errorf("breaks moved at %s, want at %s", r.at, wantBreakAt)
						}
						if r.long != before.long && r.at != wantBreakAt {
							t.Errorf("long moved at %s, want at %s (the end of the break, with breaks)", r.at, wantBreakAt)
						}
					}
				})
			}
		}
	}
}

// A tcp round in which every peer failed but whose pings were answered at the last icmp round is no
// broken round; the next one, after icmp saw the failures, is.
func TestPeerBreakWaitsForTheLatestPing(t *testing.T) {
	reg := prometheus.NewRegistry()
	b := newBreakTracker(metrics.NewPrometheusMetrics("kconmon_ng", reg), "n7", 2)
	base := time.Now()
	all := func(good bool) map[string]bool { return map[string]bool{"a": good, "b": good, "c": good} }
	feed := func(at time.Duration, check model.CheckType, good bool) {
		b.round(&peerRound{check: check, interval: breakInterval, done: base.Add(at), ok: all(good), tcpOn: true, icmpOn: true})
	}
	feed(0, model.CheckICMP, true)
	feed(time.Second, model.CheckTCP, false)
	feed(6*time.Second, model.CheckTCP, false)
	if got := testutil.ToFloat64(b.long); got != 0 {
		t.Fatalf("two tcp rounds with pings answering made a long break (%v)", got)
	}
	feed(7*time.Second, model.CheckICMP, false)
	feed(11*time.Second, model.CheckTCP, false)
	feed(16*time.Second, model.CheckTCP, false)
	if got := testutil.ToFloat64(b.long); got != 0 {
		t.Fatalf("long = %v while the break lasts, want 0 until it ends", got)
	}
	feed(21*time.Second, model.CheckTCP, true)
	if got := testutil.ToFloat64(b.long); got != 1 {
		t.Fatalf("two broken rounds at minRounds 2, ended: long = %v, want 1", got)
	}
}

// A reload that shortens the tcp interval, or turns tcp off so icmp decides, is no break: the gap
// since the old cadence's last round is not read as rounds missed on the new one. The same gap on an
// unchanged cadence is.
func TestPeerBreakGapAfterAReload(t *testing.T) {
	healthy := map[string]bool{"a": true, "b": true, "c": true}
	cases := []struct {
		name       string
		next       model.CheckType
		interval   time.Duration
		tcp        bool
		wantBreaks float64
	}{
		{"tcp 5s -> 1s", model.CheckTCP, time.Second, true, 0},
		{"tcp off, icmp decides", model.CheckICMP, breakInterval, false, 0},
		{"tcp 5s, unchanged", model.CheckTCP, breakInterval, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newBreakTracker(metrics.NewPrometheusMetrics("kconmon_ng", prometheus.NewRegistry()), "n7", 5)
			base := time.Now()
			b.round(&peerRound{check: model.CheckTCP, interval: breakInterval, done: base, ok: healthy, tcpOn: true, icmpOn: true})
			// The old loop is stopped mid-interval and the new one starts after its jitter.
			b.round(&peerRound{check: tc.next, interval: tc.interval, done: base.Add(16 * time.Second), ok: healthy,
				tcpOn: tc.tcp, icmpOn: true})
			if got := testutil.ToFloat64(b.breaks); got != tc.wantBreaks {
				t.Errorf("breaks = %v, want %v", got, tc.wantBreaks)
			}
		})
	}
}

// A6: the counters exist at zero from the agent's start, labelled with its node, so increase() over
// the first break sees it; a restart starts them over.
func TestPeerBreakCountersStartAtZero(t *testing.T) {
	cfg := testRunConfig(t, "127.0.0.1:1")
	cfg.Agent.NodeName = "n7"
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, family := range []string{"kconmon_ng_agent_peer_breaks_total", "kconmon_ng_agent_peer_breaks_long_total"} {
		got := familyCounters(t, a.promReg, family)
		if len(got) != 1 || got["source_node=n7"] != 0 {
			t.Errorf("%s = %v, want one series {source_node=n7} at 0", family, got)
		}
	}
}

func familyCounters(t *testing.T, reg prometheus.Gatherer, family string) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, m := range f.GetMetric() {
			var parts []string
			for _, lp := range m.GetLabel() {
				parts = append(parts, lp.GetName()+"="+lp.GetValue())
			}
			out[strings.Join(parts, ",")] = m.GetCounter().GetValue()
		}
	}
	return out
}

// failingChecker fails or passes every probe as fail says at the time of the probe.
type failingChecker struct {
	name model.CheckType
	fail func() bool
}

func (f *failingChecker) Name() model.CheckType           { return f.name }
func (f *failingChecker) MaxProbeDuration() time.Duration { return time.Millisecond }
func (f *failingChecker) Check(_ context.Context, target checker.Target) model.CheckResult {
	return model.CheckResult{Type: f.name, Success: !f.fail(), Destination: target.NodeName}
}

// The scheduler hands every completed tcp and icmp round to the tracker, and the agent's New wires
// one: five rounds of the scheduler's own with every peer failing make a long break, counted in both
// counters when the next healthy round ends it.
func TestSchedulerFeedsTheBreakTracker(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.NewPrometheusMetrics("kconmon_ng", reg)
	src := checker.Target{AgentID: "id-n7", NodeName: "n7"}
	s := NewScheduler(src, NewResultHandler(m, src))
	s.SetBreakTracker(newBreakTracker(m, "n7", config.DefaultMinBreakRounds))
	down := true
	tcp := &failingChecker{name: model.CheckTCP, fail: func() bool { return down }}
	icmp := &failingChecker{name: model.CheckICMP, fail: func() bool { return down }}
	udp := &failingChecker{name: model.CheckUDP, fail: func() bool { return !down }}
	s.AddChecker(tcp, SchedulerConfig{Interval: time.Minute})
	s.AddChecker(icmp, SchedulerConfig{Interval: time.Minute})
	s.AddChecker(udp, SchedulerConfig{Interval: time.Minute})
	s.UpdatePeers(makePeers(3))
	ctx := context.Background()
	for range config.DefaultMinBreakRounds {
		s.runCheckerOnce(ctx, icmp)
		s.runCheckerOnce(ctx, udp)
		s.runCheckerOnce(ctx, tcp)
	}
	breaks := m.AgentPeerBreaks.WithLabelValues("n7")
	long := m.AgentPeerBreaksLong.WithLabelValues("n7")
	if b, l := testutil.ToFloat64(breaks), testutil.ToFloat64(long); b != 0 || l != 0 {
		t.Fatalf("after five failed rounds: breaks %v long %v, want 0 0 (the break has not ended)", b, l)
	}
	down = false
	s.runCheckerOnce(ctx, udp)
	s.runCheckerOnce(ctx, tcp)
	if b, l := testutil.ToFloat64(breaks), testutil.ToFloat64(long); b != 1 || l != 1 {
		t.Fatalf("after the healthy round: breaks %v long %v, want 1 1", b, l)
	}
}

// goldenRound is a breakRound as the golden file holds it: [ms, check, "1" per peer ok, breaks, long].
type goldenBreakCase struct {
	ID     string  `json:"id"`
	TCP    bool    `json:"tcp"`
	ICMP   bool    `json:"icmp"`
	Rounds [][]any `json:"rounds"`
}

/*
TestPeerBreaksGolden writes and checks hack/alert-sim/testdata/breaks-golden.json: the rounds of every
row above with the counters this tracker gives after each, at each phase paired with one icmp lag (the
10m rows at the first phase only), to keep the file small. test_sim.py replays them through the simulator's BreakTracker, so the sim
counts breaks as the agent does.
*/
func TestPeerBreaksGolden(t *testing.T) {
	var cases []goldenBreakCase
	for i := range breakRows {
		row := &breakRows[i]
		phases, lags := breakPhases(row)
		if row.length > time.Minute {
			phases = phases[:1]
		}
		for i, phase := range phases {
			// The diagonal of phases and lags: every phase and every lag once keeps the file small.
			for _, lag := range lags[min(i, len(lags)-1):][:1] {
				rounds := breakTimeline(row, phase, lag)
				replayBreaks(t, rounds, row.tcp, row.icmp, config.DefaultMinBreakRounds)
				c := goldenBreakCase{ID: fmt.Sprintf("%s phase %s lag %s", row.id, phase, lag), TCP: row.tcp, ICMP: row.icmp}
				for _, r := range rounds {
					var ok strings.Builder
					for _, good := range r.ok {
						if good {
							ok.WriteByte('1')
						} else {
							ok.WriteByte('0')
						}
					}
					c.Rounds = append(c.Rounds, []any{r.at.Milliseconds(), string(r.check), ok.String(), r.breaks, r.long})
				}
				cases = append(cases, c)
			}
		}
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "{\"about\": %q,\n \"interval_ms\": %d,\n \"min_rounds\": %d,\n \"cases\": [\n",
		"Written by internal/agent TestPeerBreaksGolden (go test ./internal/agent -run TestPeerBreaksGolden "+
			"-update-breaks-golden); test_sim.py replays every round through sim.BreakTracker. A round is "+
			"[ms, check, one 1 or 0 per peer for its probe's success, breaks after it, long after it].",
		breakInterval.Milliseconds(), config.DefaultMinBreakRounds)
	for i, c := range cases {
		line, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		buf.WriteString("  ")
		buf.Write(line)
		if i < len(cases)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString(" ]\n}\n")
	if *updateBreaksGolden {
		if err := os.WriteFile(breaksGolden, buf.Bytes(), 0o644); err != nil { //nolint:gosec // a test fixture in the repository
			t.Fatal(err)
		}
		return
	}
	have, err := os.ReadFile(breaksGolden)
	if err != nil {
		t.Fatalf("%v (run with -update-breaks-golden)", err)
	}
	if !bytes.Equal(have, buf.Bytes()) {
		t.Errorf("%s is not what the tracker gives (run with -update-breaks-golden, then test_sim.py)", breaksGolden)
	}
}
