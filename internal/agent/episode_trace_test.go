package agent

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// traceRig drives an episodeTracer on a fake clock. Started traces wait in pending until the test
// finishes them, so "running" is exactly what the test has not finished yet.
type traceRig struct {
	t       *testing.T
	clock   time.Time
	tracer  *episodeTracer
	ring    *traceRing
	pending []func()
}

func defaultTraceLimits() traceLimits {
	return traceLimitsFrom(&config.DefaultConfig().Checkers.MTR)
}

func newTraceRig(t *testing.T, limits traceLimits) *traceRig { //nolint:gocritic // test helper
	t.Helper()
	r := &traceRig{t: t, clock: time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)}
	r.ring = newTraceRing()
	r.ring.now = func() time.Time { return r.clock }
	base := func() model.TraceReport {
		return model.TraceReport{SourceNode: "n1", SourceAddress: "10.0.0.1", NetworkMode: model.TraceNetworkHost}
	}
	r.tracer = newEpisodeTracer(context.Background(), limits, r.ring, base)
	r.tracer.now = func() time.Time { return r.clock }
	r.tracer.spawn = func(f func()) { r.pending = append(r.pending, f) }
	r.tracer.run = func(_ context.Context, dst netip.Addr, cfg trace.Config) (trace.Result, error) {
		start := r.clock
		return trace.Result{
			Destination: dst, Mode: model.TraceModeICMP, Size: cfg.Size, Cycles: cfg.Cycles,
			Interval: cfg.Interval, Start: start, End: start.Add(time.Duration(cfg.Cycles) * cfg.Interval),
			Reached: true, Hops: []model.TraceHop{{Number: 1, Address: dst.String(), Sent: cfg.Cycles, Received: cfg.Cycles}},
		}, nil
	}
	return r
}

func (r *traceRig) running() int {
	r.tracer.mu.Lock()
	defer r.tracer.mu.Unlock()
	return r.tracer.running
}

// finishAll completes every started trace.
func (r *traceRig) finishAll() {
	p := r.pending
	r.pending = nil
	for _, f := range p {
		f()
	}
}

// finishOne completes the oldest started trace.
func (r *traceRig) finishOne() {
	if len(r.pending) == 0 {
		r.t.Fatal("no trace to finish")
	}
	f := r.pending[0]
	r.pending = r.pending[1:]
	f()
}

// lossyFeed sends a peer's packets with a steady loss: bursts of 10 UDP packets every 5s plus one
// ICMP echo, the loss spread evenly so a 4% loss loses one packet in 25.
type lossyFeed struct {
	target traceTarget
	ratio  float64
	credit float64
}

func (f *lossyFeed) burst(e *episodeTracer, sent int) {
	f.credit += float64(sent) * f.ratio
	lost := int(f.credit)
	f.credit -= float64(lost)
	e.observePackets(f.target, sent, lost)
}

func peerTarget(name, addr, scope string) traceTarget {
	return traceTarget{Kind: traceKindPeer, Name: name, Address: addr, Scope: scope}
}

// G1: a 1-minute and a 17-minute 4% episode on one peer pair. Each trace starts within 60s of its
// onset, and the pair is traced at most once per 15m.
func TestEpisodeTraceG1StartsWithinAMinuteOncePer15m(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	feed := &lossyFeed{target: peerTarget("n10", "10.0.0.10", peerScopeFar)}
	var starts []time.Time
	r.tracer.spawn = func(f func()) {
		starts = append(starts, r.clock)
		r.pending = append(r.pending, f)
	}

	step := 5 * time.Second
	advance := func(d time.Duration, ratio float64) {
		feed.ratio = ratio
		for end := r.clock.Add(d); r.clock.Before(end); r.clock = r.clock.Add(step) {
			feed.burst(r.tracer, 11)
			r.finishAll() // a trace's length does not matter here
		}
	}

	advance(10*time.Minute, 0) // clean history
	onset1 := r.clock
	advance(time.Minute, 0.04)
	advance(30*time.Minute, 0)
	onset2 := r.clock
	advance(17*time.Minute, 0.04)
	advance(10*time.Minute, 0)

	if len(starts) != 3 {
		t.Fatalf("traces started at %v, want 3 (one in the 1m episode, two in the 17m one)", starts)
	}
	if d := starts[0].Sub(onset1); d < 0 || d > time.Minute {
		t.Errorf("first episode traced %s after its onset, want within 60s", d)
	}
	if d := starts[1].Sub(onset2); d < 0 || d > time.Minute {
		t.Errorf("second episode traced %s after its onset, want within 60s", d)
	}
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap < 15*time.Minute {
			t.Errorf("traces %d and %d of one target %s apart, want at least 15m", i-1, i, gap)
		}
	}
}

// A peer failure during rollout can trace a healthy anchor before the uplink fault.
// The anchor can then trigger a new peer trace while its own path is on cooldown.
func TestEpisodeTraceAnchorTriggersPeerDuringCooldown(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	anchor := traceTarget{Kind: traceKindAnchor, Name: "edge", Address: "192.0.2.1"}
	old := peerTarget("n2", "10.0.0.2", peerScopeNear)
	next := peerTarget("n3", "10.0.0.3", peerScopeNear)
	r.tracer.observePackets(anchor, 10, 0)
	r.tracer.observePackets(old, 10, 3)
	r.finishAll()
	first := r.ring.reports()
	if len(first) != 2 || first[0].Destination.Kind != traceKindAnchor || first[0].Destination.Name != anchor.Name ||
		first[0].Trigger.Kind != traceKindPeer || first[0].Trigger.Target != old.Name || first[1].Destination.Name != old.Name {
		t.Fatalf("want the healthy anchor and the failing peer traced on peer loss, got %+v", first)
	}

	// Both slots are free, the old loss has expired, and one episode pick remains.
	r.clock = r.clock.Add(4 * time.Minute)
	r.tracer.observePackets(anchor, 10, 4)
	if len(r.pending) != 0 {
		t.Fatal("retraced the anchor inside its 15m cooldown")
	}
	r.tracer.observePackets(next, 10, 3)
	r.finishAll()
	reports := r.ring.reports()
	if len(reports) != 3 || reports[2].Destination.Kind != traceKindPeer || reports[2].Destination.Name != next.Name ||
		reports[2].Trigger.Kind != traceKindAnchor || reports[2].Trigger.Target != anchor.Name || !reports[2].Start.Equal(r.clock) {
		t.Fatalf("want only a new peer trace triggered by the anchor, got %+v", reports)
	}
}

// A 0.5% background loss on a pair never makes 3 lost packets and 2% in a minute: no trace (the
// mutant "trigger on one lost packet" traces it every 15m).
func TestEpisodeTraceBackgroundLossTracesNothing(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	feed := &lossyFeed{target: peerTarget("n10", "10.0.0.10", peerScopeFar), ratio: 0.005}
	for range 12 * 60 { // one hour of 5s rounds
		feed.burst(r.tracer, 11)
		r.clock = r.clock.Add(5 * time.Second)
	}
	if len(r.pending) != 0 {
		t.Fatalf("%d traces on a 0.5%% background loss, want none", len(r.pending))
	}
}

// Two failed TCP probes of the last 12 make a peer lossy with clean packets (30.11).
func TestEpisodeTraceTCPOnlyPeerTriggers(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	p := peerTarget("n10", "10.0.0.10", peerScopeFar)
	r.tracer.observePackets(p, 11, 0)
	r.tracer.observeTCP(p, true)
	r.tracer.observeTCP(p, false)
	if len(r.pending) != 0 {
		t.Fatal("one failed TCP probe started a trace")
	}
	r.tracer.observeTCP(p, false)
	if len(r.pending) != 1 {
		t.Fatalf("%d traces after two failed TCP probes, want 1", len(r.pending))
	}
	r.finishAll()
	rep := r.ring.reports()[0]
	if rep.Trigger.Kind != traceKindPeer || rep.Trigger.Detail == "" || rep.Destination.Address != "10.0.0.10" {
		t.Fatalf("report trigger %+v destination %+v, want a TCP peer trigger toward the node address", rep.Trigger, rep.Destination)
	}
}

// segmentFleet is n1's view of S7: n2-n4 share its gateway, n5-n7 do not; two anchors.
func segmentFleet() []traceTarget {
	out := []traceTarget{
		{Kind: traceKindAnchor, Name: "a1", Address: "192.0.2.1"},
		{Kind: traceKindAnchor, Name: "a2", Address: "192.0.2.2"},
	}
	for i := 2; i <= 7; i++ {
		scope := peerScopeFar
		if i <= 4 {
			scope = peerScopeNear
		}
		out = append(out, peerTarget(fmt.Sprintf("n%d", i), fmt.Sprintf("10.0.0.%d", i), scope))
	}
	return out
}

// G2: every pair of 7 nodes fails at once. At most 2 traces run per node, at most 3 per episode.
func TestEpisodeTraceG2ClusterWideEventIsBounded(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	fleet := segmentFleet()
	round := func() {
		for _, tg := range fleet {
			r.tracer.observePackets(tg, 10, 10)
			if r.running() > 2 {
				t.Fatalf("%d traces running on one node, want at most 2", r.running())
			}
		}
		r.tracer.observeBreak()
		r.clock = r.clock.Add(5 * time.Second)
	}

	round()
	if got := len(r.pending); got != 2 {
		t.Fatalf("%d traces started at the onset, want 2 (maxConcurrent)", got)
	}
	r.finishOne()
	round()
	if got := len(r.pending); got != 2 {
		t.Fatalf("%d traces running after one finished, want the third pick started", got)
	}
	r.finishAll()
	for range 12 * 10 { // the event goes on for 10 more minutes
		round()
		r.finishAll()
	}
	reps := r.ring.reports()
	if len(reps) != 3 {
		t.Fatalf("%d traces in one episode, want 3", len(reps))
	}
	picked := map[string]bool{}
	for i := range reps {
		picked[reps[i].Destination.Name] = true
	}
	// The worst anchor, the worst far peer and the worst near peer: all equally bad, so by name.
	for _, want := range []string{"a1", "n5", "n2"} {
		if !picked[want] {
			t.Errorf("picks %v, want %s among them", picked, want)
		}
	}
}

// G2, the hourly cap: episodes one after another, each with fresh targets, start at most 6 traces
// in any hour; a refusal stamps nothing, so the target is traced once the hour frees a slot.
func TestEpisodeTraceG2SixPerHour(t *testing.T) {
	limits := defaultTraceLimits()
	r := newTraceRig(t, limits)
	var starts []time.Time
	r.tracer.spawn = func(f func()) {
		starts = append(starts, r.clock)
		r.pending = append(r.pending, f)
	}
	for i := range 8 { // an episode every 7 minutes, on a peer nobody traced yet: 8 inside the hour
		p := peerTarget(fmt.Sprintf("p%02d", i), fmt.Sprintf("10.0.1.%d", i+1), peerScopeFar)
		for range 12 { // one lossy minute
			r.tracer.observePackets(p, 10, 5)
			r.finishAll()
			r.clock = r.clock.Add(5 * time.Second)
		}
		r.clock = r.clock.Add(episodeQuiet + time.Minute) // clean: the episode ends
		r.tracer.observePackets(p, 10, 0)
	}
	for i := range starts {
		n := 0
		for j := i; j < len(starts) && starts[j].Sub(starts[i]) < time.Hour; j++ {
			n++
		}
		if n > 6 {
			t.Fatalf("%d traces within an hour from %s, want at most 6", n, starts[i])
		}
	}
	if len(starts) != 6 {
		t.Fatalf("%d traces in the hour of 8 episodes, want 6", len(starts))
	}
}

// fakeController stands in for the leader: it stores reports by id, as the controller does, and
// fails every call while the node is cut.
type fakeController struct {
	mu     sync.Mutex
	cut    bool
	calls  int
	stored map[string]int // id -> times stored as new
	err    error
}

func (c *fakeController) ReportTrace(_ context.Context, rep *model.TraceReport) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.cut {
		return status.Error(codes.Unavailable, "connection refused")
	}
	if c.err != nil {
		return c.err
	}
	if c.stored == nil {
		c.stored = map[string]int{}
	}
	if _, ok := c.stored[rep.ID]; !ok {
		c.stored[rep.ID]++
	}
	return nil
}

// G3: the node is cut while it traces and comes back after 10m. The trace finishes locally, and
// reaches the controller after the return, once.
func TestEpisodeTraceG3CutNodeDeliversAfterReturn(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	ctrl := &fakeController{}
	p := peerTarget("n10", "10.0.0.10", peerScopeFar)
	r.tracer.observePackets(p, 10, 5)
	if len(r.pending) != 1 {
		t.Fatalf("%d traces started, want 1", len(r.pending))
	}

	ctrl.cut = true
	r.clock = r.clock.Add(3*time.Minute + 20*time.Second)
	r.finishAll() // the trace ends while the node is cut
	if len(r.ring.reports()) != 1 {
		t.Fatal("the finished trace is not in the agent's ring")
	}
	for range 20 { // ten minutes of retries
		if r.ring.deliver(context.Background(), ctrl) {
			t.Fatal("delivery reported done while the node is cut")
		}
		r.clock = r.clock.Add(30 * time.Second)
	}

	ctrl.cut = false
	// The first successful ACK drains this one-entry ring. Fail immediately
	// on duplicate delivery instead of spinning inside deliver.
	attempts := ctrl.calls
	once := ringSenderFunc(func(ctx context.Context, rep *model.TraceReport) error {
		if ctrl.calls != attempts {
			t.Fatalf("unexpected delivery attempt %d", ctrl.calls+1)
		}
		return ctrl.ReportTrace(ctx, rep)
	})
	if !r.ring.deliver(context.Background(), once) {
		t.Fatal("delivery failed after the node came back")
	}
	calls := ctrl.calls
	if !r.ring.deliver(context.Background(), ctrl) || ctrl.calls != calls {
		t.Fatal("a delivered report was sent again without a reconnect")
	}
	// A reconnect (maybe to a new leader) offers the ring again; the controller keeps it once.
	r.ring.resendAll()
	if !r.ring.deliver(context.Background(), ctrl) {
		t.Fatal("re-send after a reconnect failed")
	}
	if len(ctrl.stored) != 1 {
		t.Fatalf("controller holds %d reports, want 1", len(ctrl.stored))
	}
	for id, n := range ctrl.stored {
		if n != 1 {
			t.Fatalf("report %s stored %d times, want once", id, n)
		}
	}
}

// The delivery loop retries on its own and stops on the context.
func TestTraceRingRunRetriesUntilACK(t *testing.T) {
	ring := newTraceRing()
	ctrl := &fakeController{cut: true}
	ring.add(&model.TraceReport{ID: "r1", End: time.Now()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ring.run(ctx, ctrl)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	ctrl.mu.Lock()
	ctrl.cut = false
	ctrl.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctrl.mu.Lock()
		n := len(ctrl.stored)
		ctrl.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("report not delivered after the controller came back")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}

// An older controller answers Unimplemented: the report stays in the ring and is not retried
// until the next reconnect.
func TestTraceRingParksOnUnimplemented(t *testing.T) {
	ring := newTraceRing()
	ctrl := &fakeController{err: status.Error(codes.Unimplemented, "unknown method")}
	ring.add(&model.TraceReport{ID: "r1", End: time.Now()})
	for range 2 {
		if !ring.deliver(context.Background(), ctrl) {
			t.Fatal("an Unimplemented answer is retried")
		}
	}
	if ctrl.calls != 1 || len(ring.reports()) != 1 {
		t.Fatalf("calls %d, ring %d; want 1 call and the report kept", ctrl.calls, len(ring.reports()))
	}
}

// The ring keeps the last 32 reports and none older than a day.
func TestTraceRingBounds(t *testing.T) {
	ring := newTraceRing()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ring.now = func() time.Time { return now }
	ring.add(&model.TraceReport{ID: "old", End: now.Add(-25 * time.Hour)})
	for i := range 40 {
		ring.add(&model.TraceReport{ID: fmt.Sprintf("r%02d", i), End: now})
	}
	reps := ring.reports()
	if len(reps) != traceRingSize || reps[0].ID != "r08" {
		t.Fatalf("ring holds %d from %s, want %d from r08", len(reps), reps[0].ID, traceRingSize)
	}
}

// The reverse trace the controller asks for is under the per-target cooldown, outside any episode.
func TestEpisodeTraceRequestedUnderTargetCooldown(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	why := model.TraceTrigger{Kind: traceKindReverse, Detail: "of r1", At: r.clock}
	tg := peerTarget("n10", "10.0.0.10", "")
	if got := r.tracer.startRequested(tg, why, 200, 1000, time.Second); got != refusedNone {
		t.Fatalf("first reverse trace refused: %s", got)
	}
	r.finishAll()
	r.clock = r.clock.Add(5 * time.Minute)
	if got := r.tracer.startRequested(tg, why, 200, 1000, time.Second); got != refusedCooldown {
		t.Fatalf("second reverse trace inside 15m: %q, want cooldown", got)
	}
	rep := r.ring.reports()[0]
	if rep.Trigger.Kind != traceKindReverse || rep.Cycles != 200 || rep.Size != 1000 {
		t.Fatalf("reverse report trigger %+v cycles %d size %d", rep.Trigger, rep.Cycles, rep.Size)
	}
}

// A trace that could not run at all (no socket) leaves nothing in the ring and frees its slot.
func TestEpisodeTraceFailedRunFreesTheSlot(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	r.tracer.run = func(context.Context, netip.Addr, trace.Config) (trace.Result, error) {
		return trace.Result{}, errors.New("socket denied")
	}
	r.tracer.observePackets(peerTarget("n10", "10.0.0.10", peerScopeFar), 10, 5)
	r.finishAll()
	if r.running() != 0 || len(r.ring.reports()) != 0 {
		t.Fatalf("running %d, ring %d after a failed run; want 0 and 0", r.running(), len(r.ring.reports()))
	}
}

// A peer that stops being probed (it left, or TCP was turned off) does not stay lossy on its old
// TCP failures: the episode ends and the peer is not traced again.
func TestEpisodeTraceSilentPeerLeavesTheEpisode(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	gone := peerTarget("gone", "10.0.0.9", peerScopeFar)
	live := peerTarget("live", "10.0.0.2", peerScopeFar)
	r.tracer.observeTCP(gone, false)
	r.tracer.observeTCP(gone, false)
	r.finishAll()
	for range 12 * 20 { // twenty minutes of clean probes to another peer
		r.clock = r.clock.Add(5 * time.Second)
		r.tracer.observePackets(live, 11, 0)
		r.tracer.observeTCP(live, true)
	}
	if n := len(r.ring.reports()); n != 1 || len(r.pending) != 0 {
		t.Fatalf("%d traces, %d pending; want the one taken while the peer failed", n, len(r.pending))
	}
	r.tracer.mu.Lock()
	defer r.tracer.mu.Unlock()
	if r.tracer.episode != nil {
		t.Fatal("the episode is still open twenty minutes after its last lossy target went silent")
	}
	if _, ok := r.tracer.targets[gone.key()]; ok {
		t.Fatal("the silent peer is still watched")
	}
}

// An episode stays open through a pause shorter than episodeQuiet: the loss that comes back is the
// same episode and its cap holds; after episodeQuiet without loss it ends.
func TestEpisodeEndsAfterFiveQuietMinutes(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	p := peerTarget("n10", "10.0.0.10", peerScopeFar)
	r.tracer.observePackets(p, 10, 5)
	r.tracer.mu.Lock()
	opened := r.tracer.episode.opened
	r.tracer.mu.Unlock()
	r.clock = r.clock.Add(3 * time.Minute)
	r.tracer.observePackets(p, 10, 0)
	r.clock = r.clock.Add(5 * time.Second)
	r.tracer.observePackets(p, 10, 5)
	r.tracer.mu.Lock()
	same := r.tracer.episode != nil && r.tracer.episode.opened.Equal(opened)
	r.tracer.mu.Unlock()
	if !same {
		t.Fatal("a 3-minute pause ended the episode")
	}
	r.clock = r.clock.Add(episodeQuiet - time.Second)
	r.tracer.observePackets(p, 10, 0)
	r.tracer.mu.Lock()
	still := r.tracer.episode != nil
	r.tracer.mu.Unlock()
	if !still {
		t.Fatal("the episode ended before episodeQuiet")
	}
	r.clock = r.clock.Add(2 * time.Second)
	r.tracer.observePackets(p, 10, 0)
	r.tracer.mu.Lock()
	ended := r.tracer.episode == nil
	r.tracer.mu.Unlock()
	if !ended {
		t.Fatal("the episode is still open after episodeQuiet without loss")
	}
}

// uplinkFeed drives the gateway and one clean anchor every 5s for d, the gateway losing lost of 10.
func uplinkFeed(r *traceRig, d time.Duration, lost int) {
	gw := traceTarget{Kind: traceKindGateway, Name: "gateway", Address: "213.133.96.127"}
	anchor := traceTarget{Kind: traceKindAnchor, Name: "hetzner", Address: "185.12.64.1"}
	for end := r.clock.Add(d); r.clock.Before(end); r.clock = r.clock.Add(5 * time.Second) {
		r.tracer.observePackets(anchor, 10, 0)
		r.tracer.observePackets(gw, 10, lost)
		r.finishAll()
	}
}

// A gateway that stops answering echo for good opens no episode once half of the 15m median window
// shows it (NodeUplinkDegraded's gatewaySilent rule): no anchor trace every 15m for as long as it lasts.
func TestSilentGatewayOpensNoEpisodes(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	var starts []time.Time
	r.tracer.spawn = func(f func()) {
		starts = append(starts, r.clock)
		r.pending = append(r.pending, f)
	}
	// Young: the first minutes cannot tell a silent gateway from a cut uplink, so one episode opens.
	uplinkFeed(r, 20*time.Minute, 10)
	r.tracer.mu.Lock()
	open := r.tracer.episode != nil
	r.tracer.mu.Unlock()
	if open {
		t.Fatal("an episode is open 20m into a silent gateway")
	}
	young := len(starts)
	if young != 1 {
		t.Fatalf("%d traces in the first 20m, want the one anchor trace of the young episode", young)
	}
	uplinkFeed(r, time.Hour, 10)
	if len(starts) != young {
		t.Fatalf("%d more traces while the gateway stayed silent, want none", len(starts)-young)
	}
}

// A partial loss keeps opening episodes: the anchor is traced again after its 15m cooldown.
func TestPartialGatewayLossStillTraces(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	var starts []time.Time
	r.tracer.spawn = func(f func()) {
		starts = append(starts, r.clock)
		r.pending = append(r.pending, f)
	}
	uplinkFeed(r, 40*time.Minute, 6)
	if len(starts) < 3 {
		t.Fatalf("%d traces over 40m of a 60%% gateway loss, want one per 15m", len(starts))
	}
	r.tracer.mu.Lock()
	open := r.tracer.episode != nil
	r.tracer.mu.Unlock()
	if !open {
		t.Fatal("no episode open during a partial gateway loss")
	}
}

type ringSenderFunc func(context.Context, *model.TraceReport) error

func (s ringSenderFunc) ReportTrace(ctx context.Context, r *model.TraceReport) error {
	return s(ctx, r)
}

func TestReconnectDuringACK(t *testing.T) {
	r := newTraceRing()
	r.add(&model.TraceReport{ID: "first", End: time.Now()})
	calls := 0
	send := ringSenderFunc(func(context.Context, *model.TraceReport) error {
		calls++
		if calls == 1 {
			r.resendAll()
		} // new leader registered before the old RPC returned
		return nil
	})
	r.deliver(t.Context(), send)
	r.deliver(t.Context(), send) // consume reconnect wake
	if calls < 2 {
		t.Fatal("old ACK suppressed replay to new leader")
	}
}

func TestHealthyPeerChurn(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	for i := range 100 {
		r.tracer.observePackets(peerTarget(fmt.Sprint(i), "192.0.2.1", peerScopeFar), 10, 0)
		r.clock = r.clock.Add(2 * r.tracer.limits.window)
	}
	if n := len(r.tracer.targets); n > 1 {
		t.Errorf("retained %d targets for one active peer", n)
	}
}

func TestPeerLosingHostIP(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	r.tracer.observePackets(peerTarget("n2", "192.0.2.2", peerScopeFar), 10, 0)
	r.clock = r.clock.Add(2 * r.tracer.limits.window)
	r.tracer.observePackets(peerTarget("n2", "", peerScopeFar), 10, 5)
	r.finishAll()
	if reps := r.ring.reports(); len(reps) > 0 {
		t.Errorf("peer no longer has host_ip, traced %s", reps[0].Destination.Address)
	}
}

func TestRequestedTraceBounds(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	r.tracer.startRequested(peerTarget("peer", "192.0.2.1", peerScopeFar), model.TraceTrigger{}, 1001, 65001, time.Second)
	r.finishAll()
	for _, rep := range r.ring.reports() {
		if rep.Cycles > 1000 || rep.Size > 65000 {
			t.Errorf("engine ran with cycles=%d size=%d", rep.Cycles, rep.Size)
		}
	}
}

func TestReversePreservesZeroSize(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	if refused := r.tracer.startRequested(peerTarget("peer", "192.0.2.2", peerScopeFar), model.TraceTrigger{Kind: traceKindReverse}, 200, 0, time.Second); refused != refusedNone {
		t.Fatal(refused)
	}
	r.finishAll()
	if got := r.ring.reports()[0].Size; got != 0 {
		t.Errorf("original size 0, reverse size %d", got)
	}
}

func TestMissingHostIPDoesNotBlockOtherPeers(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	r.tracer.observePackets(peerTarget("legacy", "", peerScopeFar), 10, 10)
	r.tracer.observePackets(peerTarget("current", "192.0.2.2", peerScopeFar), 10, 5)
	r.finishAll()
	if reps := r.ring.reports(); len(reps) != 1 || reps[0].Destination.Name != "current" {
		t.Errorf("expected trace for current, got %v", reps)
	}
}

func TestEpisodeStopsWithAgent(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	root, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.tracer.root = root
	r.tracer.run = func(ctx context.Context, _ netip.Addr, _ trace.Config) (trace.Result, error) {
		cancel()
		if ctx.Err() == nil {
			t.Error("engine still has a live context after agent cancellation")
		}
		return trace.Result{}, context.Canceled
	}
	r.tracer.observePackets(peerTarget("peer", "192.0.2.2", peerScopeFar), 10, 5)
	r.finishAll()
}
