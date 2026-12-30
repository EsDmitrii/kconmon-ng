package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

type mockChecker struct {
	name  model.CheckType
	mu    sync.Mutex
	calls int
}

func (m *mockChecker) Name() model.CheckType { return m.name }

func (m *mockChecker) MaxProbeDuration() time.Duration { return time.Millisecond }

func (m *mockChecker) Check(_ context.Context, target checker.Target) model.CheckResult {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()

	return model.CheckResult{
		Type:        m.name,
		Success:     true,
		Destination: target.NodeName,
		Duration:    1 * time.Millisecond,
		Timestamp:   time.Now(),
	}
}

func (m *mockChecker) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func TestSchedulerRunsCheckers(t *testing.T) {
	source := checker.Target{
		AgentID:  "test-agent",
		NodeName: "test-node",
		PodIP:    "10.0.0.1",
		Zone:     "zone-a",
	}

	var results []model.CheckResult
	var mu sync.Mutex

	handler := func(r model.CheckResult) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
	}

	s := NewScheduler(source, handler)

	mc := &mockChecker{name: model.CheckTCP}
	s.AddChecker(mc, SchedulerConfig{
		Interval: 50 * time.Millisecond,
		Jitter:   5 * time.Millisecond,
	})

	s.UpdatePeers([]checker.Target{
		{AgentID: "peer-1", NodeName: "node-1", PodIP: "10.0.0.2", Zone: "zone-b", Port: 8080},
		{AgentID: "peer-2", NodeName: "node-2", PodIP: "10.0.0.3", Zone: "zone-a", Port: 8080},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	s.Run(ctx)

	mu.Lock()
	count := len(results)
	mu.Unlock()

	if count < 2 {
		t.Errorf("expected at least 2 results (one per peer), got %d", count)
	}

	if mc.CallCount() < 2 {
		t.Errorf("expected at least 2 checker calls, got %d", mc.CallCount())
	}
}

func TestSchedulerSetSourceZone(t *testing.T) {
	source := checker.Target{AgentID: "a", NodeName: "test-node", PodIP: "10.0.0.1"}

	var results []model.CheckResult
	var mu sync.Mutex
	handler := func(r model.CheckResult) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
	}

	s := NewScheduler(source, handler)
	s.SetSourceZone("zone-a")
	s.AddChecker(&mockChecker{name: model.CheckTCP}, SchedulerConfig{Interval: 50 * time.Millisecond})
	s.UpdatePeers([]checker.Target{{AgentID: "peer-1", NodeName: "node-1", PodIP: "10.0.0.2", Port: 8080}})

	/* The window is CI-sized on purpose: the first round only needs the goroutine scheduled once,
	   but a hosted runner can stall that for tens of milliseconds (GC, CFS throttling), and a
	   120ms window left under 120ms of slack for it. */
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	s.Run(ctx)

	mu.Lock()
	defer mu.Unlock()
	if len(results) == 0 {
		t.Fatal("expected at least one result")
	}
	for _, r := range results {
		if r.SourceZone != "zone-a" {
			t.Fatalf("expected SourceZone zone-a after SetSourceZone, got %q", r.SourceZone)
		}
	}
}

func TestResolveZone(t *testing.T) {
	cases := []struct {
		name     string
		env      string
		resolved string
		want     string
	}{
		{"env wins over resolved", "zone-env", "zone-ctrl", "zone-env"},
		{"adopt resolved when env empty", "", "zone-ctrl", "zone-ctrl"},
		{"keep empty when both empty", "", "", ""},
		{"keep env when resolved empty", "zone-env", "", "zone-env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveZone(tc.env, tc.resolved); got != tc.want {
				t.Errorf("resolveZone(%q, %q) = %q, want %q", tc.env, tc.resolved, got, tc.want)
			}
		})
	}
}

func TestSchedulerUpdatePeersFiltersSelf(t *testing.T) {
	source := checker.Target{
		AgentID:  "self-agent",
		NodeName: "self-node",
		PodIP:    "10.0.0.1",
		Zone:     "zone-a",
	}
	s := NewScheduler(source, func(_ model.CheckResult) {})

	s.UpdatePeers([]checker.Target{
		{AgentID: "self-agent", NodeName: "self-node", PodIP: "10.0.0.1"}, // same ID + IP
		{AgentID: "other-1", NodeName: "n1", PodIP: "10.0.0.2"},
		{AgentID: "other-2", NodeName: "n2", PodIP: "10.0.0.3"},
		{AgentID: "sneaky", NodeName: "n3", PodIP: "10.0.0.1"}, // different ID, same IP
	})

	s.mu.RLock()
	peers := make([]checker.Target, len(s.peers))
	copy(peers, s.peers)
	s.mu.RUnlock()

	if len(peers) != 2 {
		t.Fatalf("expected 2 peers after self-filter, got %d", len(peers))
	}
	for _, p := range peers {
		if p.AgentID == source.AgentID || p.PodIP == source.PodIP {
			t.Errorf("self or IP-duplicate peer leaked through: %+v", p)
		}
	}
}

func TestSchedulerUpdatePeers(t *testing.T) {
	source := checker.Target{AgentID: "test", NodeName: "test-node"}
	s := NewScheduler(source, func(_ model.CheckResult) {})

	s.UpdatePeers([]checker.Target{
		{AgentID: "p1", NodeName: "n1"},
	})

	s.mu.RLock()
	if len(s.peers) != 1 {
		t.Errorf("expected 1 peer, got %d", len(s.peers))
	}
	s.mu.RUnlock()

	s.UpdatePeers([]checker.Target{
		{AgentID: "p1", NodeName: "n1"},
		{AgentID: "p2", NodeName: "n2"},
		{AgentID: "p3", NodeName: "n3"},
	})

	s.mu.RLock()
	if len(s.peers) != 3 {
		t.Errorf("expected 3 peers after update, got %d", len(s.peers))
	}
	s.mu.RUnlock()
}

func TestSchedulerNodeLocalRunsOnce(t *testing.T) {
	source := checker.Target{AgentID: "test", NodeName: "test-node", Zone: "zone-a"}

	var mu sync.Mutex
	var results []model.CheckResult
	handler := func(r model.CheckResult) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
	}

	s := NewScheduler(source, handler)
	mc := &mockChecker{name: model.CheckDNS}
	s.AddLocalChecker(mc, SchedulerConfig{
		Interval: 50 * time.Millisecond,
		Jitter:   5 * time.Millisecond,
	})

	/* peerCount is far above the ticks a 500ms window can produce (~11 at a 50ms interval), so the
	   per-peer regression stays unmistakable while the window itself is CI-sized: the old
	   120ms/5-peer shape left under 120ms of slack for the first round to be scheduled at all. */
	const peerCount = 50
	peers := make([]checker.Target, peerCount)
	for i := range peers {
		peers[i] = checker.Target{AgentID: fmt.Sprintf("p%d", i), NodeName: fmt.Sprintf("n%d", i)}
	}
	s.UpdatePeers(peers)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	s.Run(ctx)

	mu.Lock()
	resultsCopy := make([]model.CheckResult, len(results))
	copy(resultsCopy, results)
	mu.Unlock()

	calls := mc.CallCount()

	if calls == 0 {
		t.Fatal("expected at least one checker call")
	}

	// NodeLocal: checker is called once per tick, not once per peer per tick.
	// In ~500ms at 50ms interval we get at most a dozen ticks.
	// If it ran per-peer, calls would be peerCount × ticks — far more than ticks alone.
	if calls >= peerCount {
		t.Errorf("NodeLocal checker should not run per-peer: got %d calls with %d peers", calls, peerCount)
	}

	// Results count must equal checker call count (one result per invocation).
	if len(resultsCopy) != calls {
		t.Errorf("result count %d != call count %d", len(resultsCopy), calls)
	}

	// Destination must be empty for node-local checks.
	for _, r := range resultsCopy {
		if r.Destination != "" {
			t.Errorf("NodeLocal result should have empty Destination, got %q", r.Destination)
		}
	}
}

func TestSchedulerNoPeers(t *testing.T) {
	source := checker.Target{AgentID: "test", NodeName: "test-node"}

	callCount := 0
	var mu sync.Mutex
	handler := func(_ model.CheckResult) {
		mu.Lock()
		callCount++
		mu.Unlock()
	}

	s := NewScheduler(source, handler)
	mc := &mockChecker{name: model.CheckTCP}
	s.AddChecker(mc, SchedulerConfig{
		Interval: 50 * time.Millisecond,
		Jitter:   5 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	s.Run(ctx)

	mu.Lock()
	if callCount != 0 {
		t.Errorf("expected 0 calls with no peers, got %d", callCount)
	}
	mu.Unlock()
}

// The loader floors checker intervals, but the scheduler takes any SchedulerConfig: an interval
// under 10ns left no room for jitter and rand.Int64N(0) panicked the agent.
func TestRunCheckerSurvivesAnIntervalWithNoRoomForJitter(t *testing.T) {
	s := NewScheduler(checker.Target{AgentID: "a", NodeName: "node-a"}, func(model.CheckResult) {})
	mc := &mockChecker{name: model.CheckTCP}
	s.UpdatePeers([]checker.Target{{AgentID: "b", NodeName: "node-b", PodIP: "10.0.0.2", Port: 8080}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s.runChecker(ctx, PeerSchedule(mc, SchedulerConfig{Interval: 5 * time.Nanosecond}))
	if mc.CallCount() == 0 {
		t.Error("the checker never ran")
	}
}

/*
virtualProbes is a peer checker on a virtual clock, so a round of multi-second probes runs in
milliseconds and its length comes out exact. A probe costs cost(peer) of virtual time: zero returns
at once, anything longer blocks until runVirtualRound moves the clock past it. Results succeed: the
fan-out does not look at them.
*/
type virtualProbes struct {
	name     model.CheckType
	probeMax time.Duration
	cost     func(peer string) time.Duration

	mu          sync.Mutex
	now         time.Duration
	blocked     []virtualProbe
	finished    int
	inflight    int
	maxInflight int
	finishedAt  map[string]time.Duration
}

type virtualProbe struct {
	wake time.Duration
	done chan struct{}
}

func newVirtualProbes(name model.CheckType, probeMax time.Duration, cost func(peer string) time.Duration) *virtualProbes {
	return &virtualProbes{name: name, probeMax: probeMax, cost: cost, finishedAt: make(map[string]time.Duration)}
}

func (v *virtualProbes) Name() model.CheckType { return v.name }

func (v *virtualProbes) MaxProbeDuration() time.Duration { return v.probeMax }

func (v *virtualProbes) Check(ctx context.Context, target checker.Target) model.CheckResult {
	cost := v.cost(target.NodeName)
	v.mu.Lock()
	v.inflight++
	v.maxInflight = max(v.maxInflight, v.inflight)
	if cost > 0 {
		p := virtualProbe{wake: v.now + cost, done: make(chan struct{})}
		v.blocked = append(v.blocked, p)
		v.mu.Unlock()
		select {
		case <-p.done:
		case <-ctx.Done():
		}
		v.mu.Lock()
	}
	v.inflight--
	v.finished++
	v.finishedAt[target.NodeName] = v.now
	v.mu.Unlock()
	return model.CheckResult{Type: v.name, Success: true, Destination: target.NodeName, Timestamp: time.Now()}
}

// settled reports that the clock may move: every slot of the fan-out holds a probe waiting on the
// clock, or every probe not yet finished does.
func (v *virtualProbes) settled(peers, workers int) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.blocked) == min(workers, peers-v.finished)
}

// advance moves the clock to the earliest wake-up and releases every probe due then; false when
// nothing waits on the clock.
func (v *virtualProbes) advance() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.blocked) == 0 {
		return false
	}
	next := v.blocked[0].wake
	for _, p := range v.blocked[1:] {
		next = min(next, p.wake)
	}
	v.now = next
	kept := v.blocked[:0]
	for _, p := range v.blocked {
		if p.wake == next {
			close(p.done)
		} else {
			kept = append(kept, p)
		}
	}
	v.blocked = kept
	return true
}

func (v *virtualProbes) clock() time.Duration {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.now
}

func (v *virtualProbes) peak() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.maxInflight
}

func (v *virtualProbes) doneAt(peer string) (time.Duration, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	at, ok := v.finishedAt[peer]
	return at, ok
}

/*
runVirtualRound runs one round of v over the scheduler's peers and returns its length on v's clock.
The clock moves only once the round has settled for a fan-out of workers: a round that runs fewer
probes at once never settles and fails the test, one that runs more shows in v.peak().
*/
func runVirtualRound(t *testing.T, s *Scheduler, v *virtualProbes, cfg SchedulerConfig, workers int) time.Duration {
	t.Helper()
	peers := len(s.Peers())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runRound(ctx, PeerSchedule(v, cfg), &fanoutWarning{})
	}()
	ended := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	for {
		waitCond(t, fmt.Sprintf("every probe that can hold one of %d slots to wait on the clock", workers), func() bool {
			return ended() || v.settled(peers, workers)
		})
		if ended() || !v.advance() {
			waitCond(t, "the round to end", ended)
			return v.clock()
		}
	}
}

// lostEveryFourth marks node-0, node-4, ... as lost: 10 of makePeers(40).
func lostEveryFourth(peer string) bool {
	var i int
	if _, err := fmt.Sscanf(peer, "node-%d", &i); err != nil {
		return false
	}
	return i%4 == 0
}

/*
Lost peers are probed like any other and wait out the whole timeout. 40 peers, 10 of them lost at
the 3s TCP timeout, a 5s interval: one 3s wave fits the 4s budget, so all 40 go out at once, the
live peers answer within milliseconds and the round ends one timeout after it started.
*/
func TestRoundBudgetLostPeersDoNotStretchTheRound(t *testing.T) {
	const peers = 40
	const interval = 5 * time.Second
	const rtt = 2 * time.Millisecond
	probeMax := checker.NewTCPChecker(3 * time.Second).MaxProbeDuration()

	v := newVirtualProbes(model.CheckTCP, probeMax, func(peer string) time.Duration {
		if lostEveryFourth(peer) {
			return probeMax
		}
		return rtt
	})
	var delivered sync.Map
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, func(r model.CheckResult) {
		delivered.Store(r.Destination, true)
	})
	cfg := SchedulerConfig{Interval: interval}
	s.AddChecker(v, cfg)
	s.UpdatePeers(makePeers(peers))

	fan := sizeRoundFanout(peers, probeMax, interval)
	if fan.workers != peers || !fan.fits {
		t.Fatalf("fan-out for %d peers at %v of %v = %+v, want %d workers that fit", peers, probeMax, interval, fan, peers)
	}
	round := runVirtualRound(t, s, v, cfg, fan.workers)

	if budget := interval * 4 / 5; round > budget {
		t.Errorf("round took %v, past its %v budget of the %v interval", round, budget, interval)
	}
	for _, p := range makePeers(peers) {
		if _, ok := delivered.Load(p.NodeName); !ok {
			t.Errorf("no result for %s", p.NodeName)
		}
		if lostEveryFourth(p.NodeName) {
			continue
		}
		if at, _ := v.doneAt(p.NodeName); at >= probeMax {
			t.Errorf("live peer %s was probed at %v, behind the lost peers' %v timeout", p.NodeName, at, probeMax)
		}
	}
	if got := v.peak(); got > fan.workers {
		t.Errorf("%d probes in flight, the fan-out is %d", got, fan.workers)
	}
}

/*
A source that went dark, or a fleet where every peer is lost, times out on every probe. Probes are
atomic, so the round is whole waves of the timeout: 40 peers at the 3s TCP timeout must go out in
one wave to end inside a 5s interval.
*/
func TestRoundBudgetFitsWhenEveryPeerTimesOut(t *testing.T) {
	const peers = 40
	const interval = 5 * time.Second
	probeMax := checker.NewTCPChecker(3 * time.Second).MaxProbeDuration()

	v := newVirtualProbes(model.CheckTCP, probeMax, func(string) time.Duration { return probeMax })
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, nil)
	cfg := SchedulerConfig{Interval: interval}
	s.AddChecker(v, cfg)
	s.UpdatePeers(makePeers(peers))

	fan := sizeRoundFanout(peers, probeMax, interval)
	round := runVirtualRound(t, s, v, cfg, fan.workers)

	if round > interval {
		t.Errorf("round with every peer timing out took %v, past the %v interval (fan-out %d)", round, interval, fan.workers)
	}
}

/*
A UDP probe holds its slot for its own pacing, (packets-1) x packetGap, even when every echo comes
back at once, so a healthy round over P peers costs ceil(P / workers) x that. At 2000 peers and the
default burst the round is 8 waves of 80ms; the fixed 32 it replaces needed 63 waves, past the
interval.
*/
func TestRoundBudgetCoversTheUDPPacingOfAHealthyFleet(t *testing.T) {
	const peers = 2000
	udp := config.DefaultConfig().Checkers.UDP
	probeMax := checker.NewUDPChecker(udp.ProbeTimeout, udp.PacketGap, udp.Packets, 0).MaxProbeDuration()
	pacing := time.Duration(udp.Packets-1) * udp.PacketGap
	if pacing != 80*time.Millisecond {
		t.Fatalf("default UDP pacing = %v, want 80ms", pacing)
	}

	v := newVirtualProbes(model.CheckUDP, probeMax, func(string) time.Duration { return pacing })
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, nil)
	cfg := SchedulerConfig{Interval: udp.Interval}
	s.AddChecker(v, cfg)
	s.UpdatePeers(makePeers(peers))

	fan := sizeRoundFanout(peers, probeMax, udp.Interval)
	round := runVirtualRound(t, s, v, cfg, fan.workers)

	if budget := udp.Interval * 4 / 5; round > budget {
		t.Errorf("healthy round over %d peers took %v, past its %v budget (fan-out %d)", peers, round, budget, fan.workers)
	}
	if want := 8 * pacing; round != want {
		t.Errorf("healthy round took %v, want %v: 8 waves of %v over %d workers", round, want, pacing, fan.workers)
	}
}

func TestSizeRoundFanout(t *testing.T) {
	const tcp, udp, icmp, pmtu = 3 * time.Second, 1080 * time.Millisecond, time.Second, 30 * time.Second
	const interval = 5 * time.Second
	tests := []struct {
		name     string
		peers    int
		probeMax time.Duration
		interval time.Duration
		workers  int
		need     int
		fits     bool
	}{
		// One 3s wave fits a 4s budget: every peer at once.
		{"tcp, the plan's case", 40, tcp, interval, 40, 40, true},
		{"tcp, a small fleet gets the floor", 3, tcp, interval, 8, 3, true},
		{"no peers", 0, tcp, interval, 8, 0, true},
		{"tcp at the cap", 256, tcp, interval, 256, 256, true},
		{"tcp past the cap", 257, tcp, interval, 256, 257, false},
		// Three 1.08s waves fit.
		{"udp defaults", 40, udp, interval, 14, 14, true},
		{"udp at the cap", 768, udp, interval, 256, 256, true},
		{"udp past the cap", 2000, udp, interval, 256, 667, false},
		// Four 1s waves fit.
		{"icmp, 150 nodes", 149, icmp, interval, 38, 38, true},
		{"icmp past the cap", 1025, icmp, interval, 256, 257, false},
		// One 30s wave fits the 48s budget of a minute.
		{"pmtu defaults, 150 nodes", 149, pmtu, time.Minute, 149, 149, true},
		{"pmtu past the cap", 257, pmtu, time.Minute, 256, 257, false},
		// Past the 0.8 headroom but inside the interval: one wave still ends in time.
		{"probe between 0.8 and 1.0 of the interval", 40, 4500 * time.Millisecond, interval, 40, 40, true},
		{"same, a small fleet gets the floor", 3, 4500 * time.Millisecond, interval, 8, 3, true},
		{"same, past the cap", 300, 4500 * time.Millisecond, interval, 256, 300, false},
		// A probe as long as the interval overruns at any fan-out.
		{"probe as long as the interval", 10, interval, interval, 10, 10, false},
		{"probe past the interval", 10, 6 * time.Second, interval, 10, 10, false},
		{"no interval to fit", 40, tcp, 0, 256, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sizeRoundFanout(tt.peers, tt.probeMax, tt.interval)
			want := roundFanout{workers: tt.workers, need: tt.need, fits: tt.fits}
			if got != want {
				t.Fatalf("sizeRoundFanout(%d, %v, %v) = %+v, want %+v", tt.peers, tt.probeMax, tt.interval, got, want)
			}
		})
	}
}

// A fleet past the cap warns once per checker loop with the numbers, not once per round, and again
// only after it fitted in between.
func TestRoundBudgetPastTheCapWarnsOnce(t *testing.T) {
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	v := newVirtualProbes(model.CheckTCP, 3*time.Second, func(string) time.Duration { return 0 })
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, nil)
	cfg := SchedulerConfig{Interval: 5 * time.Second}
	s.AddChecker(v, cfg)
	warnings := func() int { return strings.Count(logs.String(), "level=WARN") }

	var warn fanoutWarning
	s.UpdatePeers(makePeers(400))
	s.runRound(context.Background(), PeerSchedule(v, cfg), &warn)
	s.runRound(context.Background(), PeerSchedule(v, cfg), &warn)
	if got := warnings(); got != 1 {
		t.Fatalf("%d warnings after two rounds past the cap, want 1:\n%s", got, logs.String())
	}
	for _, attr := range []string{"checker=tcp", "peers=400", "probeMax=3s", "interval=5s", "workersNeeded=400", "workers=256"} {
		if !strings.Contains(logs.String(), attr) {
			t.Errorf("warning lacks %s:\n%s", attr, logs.String())
		}
	}

	s.UpdatePeers(makePeers(40))
	s.runRound(context.Background(), PeerSchedule(v, cfg), &warn)
	s.UpdatePeers(makePeers(400))
	s.runRound(context.Background(), PeerSchedule(v, cfg), &warn)
	if got := warnings(); got != 2 {
		t.Fatalf("%d warnings, want a second one once the fleet grew past the cap again:\n%s", got, logs.String())
	}
}

/*
A probe past the 0.8 headroom but shorter than the interval still fits the interval in one wave: 40
peers that all time out at 4.5s on a 5s interval go out at once, end inside the interval, and warn
about nothing.
*/
func TestRoundBudgetSlowProbeFitsTheIntervalInOneWave(t *testing.T) {
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const peers = 40
	const interval = 5 * time.Second
	const probeMax = 4500 * time.Millisecond
	v := newVirtualProbes(model.CheckTCP, probeMax, func(string) time.Duration { return probeMax })
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, nil)
	cfg := SchedulerConfig{Interval: interval}
	s.AddChecker(v, cfg)
	s.UpdatePeers(makePeers(peers))

	fan := sizeRoundFanout(peers, probeMax, interval)
	if fan.workers != peers || !fan.fits {
		t.Fatalf("fan-out for %d peers at %v of %v = %+v, want %d workers that fit", peers, probeMax, interval, fan, peers)
	}
	if round := runVirtualRound(t, s, v, cfg, fan.workers); round > interval {
		t.Errorf("round took %v, past the %v interval", round, interval)
	}
	if out := logs.String(); strings.Contains(out, "level=WARN") {
		t.Errorf("a round that fits its interval warned:\n%s", out)
	}
}

// A probe as long as the interval, or longer, cannot fit at any fan-out and warns with the numbers.
func TestRoundBudgetWarnsForAProbeAsLongAsTheInterval(t *testing.T) {
	for _, probeMax := range []time.Duration{5 * time.Second, 6 * time.Second} {
		t.Run(probeMax.String(), func(t *testing.T) {
			logs := &lockedBuffer{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			v := newVirtualProbes(model.CheckICMP, probeMax, func(string) time.Duration { return 0 })
			s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, nil)
			cfg := SchedulerConfig{Interval: 5 * time.Second}
			s.AddChecker(v, cfg)
			s.UpdatePeers(makePeers(10))

			var warn fanoutWarning
			s.runRound(context.Background(), PeerSchedule(v, cfg), &warn)
			out := logs.String()
			if got := strings.Count(out, "level=WARN"); got != 1 {
				t.Fatalf("%d warnings for a %v probe on a 5s interval, want 1:\n%s", got, probeMax, out)
			}
			for _, attr := range []string{"checker=icmp", "peers=10", "probeMax=" + probeMax.String(), "interval=5s", "workers=10"} {
				if !strings.Contains(out, attr) {
					t.Errorf("warning lacks %s:\n%s", attr, out)
				}
			}
		})
	}
}
