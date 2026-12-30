package agent

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestGatewayMedianAndSampleExpiry(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	now := r.clock
	w := targetWindow{losses: []lossSample{{at: now.Add(-gatewaySilentSpan / 2), ratio: .8}, {at: now, ratio: 1}}}
	if !w.silentGateway(now) {
		t.Fatal("median at threshold after half span")
	}
	w.losses[0].ratio = .7
	if w.silentGateway(now) {
		t.Fatal("upper middle mistaken for median")
	}
	w.losses[0].at = now.Add(-gatewaySilentSpan)
	w.noteGatewayLoss(now, time.Minute)
	if len(w.losses) != 1 || w.losses[0].ratio != 1 {
		t.Fatalf("empty observation: %v", w.losses)
	}
}

func TestEpisodeExpiryBoundaries(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	now, e := r.clock, r.tracer
	p := peerTarget("x", "192.0.2.1", peerScopeFar)
	w := e.window(p)
	p.Scope = peerScopeNear
	if e.window(p).target.Scope != peerScopeNear {
		t.Fatal("stale scope")
	}
	cutoff := now.Add(-e.limits.window)
	w.last = cutoff
	w.samples = []packetSample{{at: cutoff, sent: 1, lost: 1}}
	w.tcp = []tcpOutcome{{at: cutoff, failed: true}}
	if n, _ := w.lossIn(now, e.limits.window); n != 0 || w.tcpFailures(now, e.limits.window) != 0 {
		t.Fatal("counted expired observations")
	}
	e.pruneLocked(w, now)
	if len(w.samples) != 0 {
		t.Fatal("retained expired packets")
	}
	e.breakAt = cutoff
	if e.brokenLocked(now) || !e.brokenLocked(now.Add(-time.Nanosecond)) {
		t.Fatal("break window")
	}
	e.episode = &traceEpisode{lastLossy: now.Add(-episodeQuiet)}
	e.evaluateLocked(now)
	if len(e.targets) != 0 || e.episode != nil {
		t.Fatal("stale target or episode")
	}
	e.window(p).last = cutoff
	e.lastStart[p.key()] = now.Add(-e.limits.targetCooldown)
	e.sweepLocked(now)
	if len(e.targets)+len(e.lastStart) != 0 {
		t.Fatal("sweep retained expired entries")
	}
}

func TestTraceSelectionAndTrigger(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	e := r.tracer
	e.limits.lostPackets = 2
	e.limits.lossRatio = .25
	p := peerTarget("x", "192.0.2.1", peerScopeFar)
	w := e.window(p)
	w.samples = []packetSample{{at: r.clock, sent: 8, lost: 2}}
	st := e.stateLocked(w, r.clock, false)
	why := e.triggerOf(&st, false, r.clock)
	if !st.lossy || why.LossRatio != .25 || why.Target != "x" || why.Window != e.limits.window {
		t.Fatalf("threshold: %+v", why)
	}
	other := st
	other.tcpFails = 1
	if !worse(&other, &st) {
		t.Fatal("equal packet loss must break ties by TCP failures")
	}
	other.lost = 1
	if !worse(&st, &other) || worse(&st, &st) {
		t.Fatal("loss ranking")
	}
	near := p
	near.Scope = peerScopeNear
	anchor := traceTarget{Kind: traceKindAnchor, Name: "a", Address: p.Address}
	if got := e.pickLocked([]targetState{{target: p}, {target: anchor}, {target: near, lost: 1}}); len(got) != 0 {
		t.Fatalf("unexpected picks %v", got)
	}
	for _, s := range []targetState{{target: p, lost: 1, sent: 20}, {target: p, tcpFails: 1}} {
		if got := e.pickLocked([]targetState{s}); len(got) != 1 || got[0] != p {
			t.Fatalf("missing far peer %+v", s)
		}
	}
}

func TestEpisodeAdmissionAndWorkerBudget(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	e := r.tracer
	p := peerTarget("x", "192.0.2.1", peerScopeFar)
	e.episode = &traceEpisode{started: maxTracesPerEpisode}
	e.hour = []time.Time{r.clock.Add(-time.Hour)}
	e.lastStart[p.key()] = r.clock.Add(-e.limits.targetCooldown)
	cfg := trace.Config{Cycles: 3, Interval: 2 * time.Second, Timeout: 5 * time.Second}
	start := func() refusal { return e.tryStartLocked(p, model.TraceTrigger{}, false, r.clock, cfg) }
	if got := start(); got != refusedEpisode {
		t.Fatalf("at limit: %s", got)
	}
	e.episode.started--
	if got := start(); got != refusedNone || e.episode.started != maxTracesPerEpisode || len(e.hour) != 1 {
		t.Fatalf("admission %s: %+v %v", got, e.episode, e.hour)
	}
	before := time.Now()
	e.run = func(ctx context.Context, _ netip.Addr, _ trace.Config) (trace.Result, error) {
		deadline, ok := ctx.Deadline()
		if !ok || deadline.Before(before.Add(41*time.Second)) || deadline.After(time.Now().Add(41*time.Second)) {
			t.Errorf("worker deadline %v", deadline)
		}
		return trace.Result{Start: r.clock, End: r.clock}, context.DeadlineExceeded
	}
	r.finishAll()
	if len(r.ring.reports()) != 0 || r.running() != 0 {
		t.Fatal("failed empty trace retained")
	}
}

func TestTraceUDPCounts(t *testing.T) {
	s := NewScheduler(checker.Target{AgentID: "a", NodeName: "self"}, nil)
	e := attachTestTracer(t, s).tracer
	p := checker.Target{NodeName: "peer", PodIP: "10.0.0.2"}
	result := model.CheckResult{Type: model.CheckUDP, Details: &model.UDPDetails{}}
	s.observeTrace(&p, &result)
	if len(e.targets) != 0 {
		t.Fatal("empty burst opened a window")
	}
	result.Details = &model.UDPDetails{PacketsSent: 10, PacketsRecv: 9}
	s.observeTrace(&p, &result)
	w := e.targets[e.peerTarget(&p).key()]
	if w == nil || len(w.samples) != 1 || w.samples[0].lost != 1 {
		t.Fatalf("UDP window %+v", w)
	}
}
