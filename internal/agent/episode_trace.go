package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Trace target kinds (model.TraceDestination.Kind) and the trigger kinds beyond them.
const (
	traceKindPeer    = "peer"
	traceKindGateway = "gateway"
	traceKindAnchor  = "anchor"
	traceKindBreak   = "break"
	traceKindReverse = "reverse"
)

// Peer scopes: a peer behind the same gateway as this node is near, any other far.
const (
	peerScopeNear = "near"
	peerScopeFar  = "far"
)

// tcpTriggerHistory and tcpTriggerFailures: 2 failed TCP probes of the last 12 make a peer lossy,
// because on 30.11 TCP was the only signal (one ICMP flow per pair crossed a clean member).
const (
	tcpTriggerHistory  = 12
	tcpTriggerFailures = 2
)

// maxTracesPerEpisode bounds the picks of one episode: the worst anchor, far peer and near peer.
const maxTracesPerEpisode = 3

// episodeQuiet is how long an episode stays open without a lossy target.
const episodeQuiet = 5 * time.Minute

/*
A gateway that does not answer echo at all (a provider's policy, a NetworkPolicy) reads 100% with
nothing wrong. NodeUplinkDegraded's rule decides it: the median over 15m of the window loss at
gatewaySilentRatio or more, with at least half of the 15m measured. Such a gateway opens no episode;
a partial loss still does, and so does an anchor that loses.
*/
const (
	gatewaySilentRatio = 0.9
	gatewaySilentSpan  = 15 * time.Minute
)

// episodeTraceSlack is added to a trace's own length for its whole budget: a destination that
// stops answering costs each of the last cycle's probes its timeout.
const episodeTraceSlack = 30 * time.Second

// traceLimits is the agent-local trigger and the per-node limits of uplink card 4.3.
type traceLimits struct {
	window         time.Duration
	lostPackets    int
	lossRatio      float64
	targetCooldown time.Duration
	maxConcurrent  int
	maxPerHour     int
	engine         trace.Config
}

func traceLimitsFrom(m *config.MTRCheckerConfig) traceLimits {
	eng := trace.DefaultConfig()
	eng.MaxHops = min(m.MaxHops, trace.MaxHops)
	eng.Cycles = m.Cycles
	eng.Interval = m.Interval
	eng.Size = m.Size
	return traceLimits{
		window:         m.Trigger.Window,
		lostPackets:    m.Trigger.LostPackets,
		lossRatio:      m.Trigger.LossRatio,
		targetCooldown: m.TargetCooldown,
		maxConcurrent:  m.MaxConcurrent,
		maxPerHour:     m.MaxPerHour,
		engine:         eng,
	}
}

// traceTarget is one destination the detector watches. Name is the peer's node, the anchor's
// name or "gateway"; Address is where a trace goes (a peer's node address, never its pod IP).
type traceTarget struct {
	Kind    string
	Name    string
	Address string
	Scope   string // peers only
}

func (t traceTarget) key() string { return t.Kind + "/" + t.Name }

type packetSample struct {
	at         time.Time
	sent, lost int
}

type tcpOutcome struct {
	at     time.Time
	failed bool
}

// targetWindow is one target's last window of packets and its last TCP outcomes.
type targetWindow struct {
	target  traceTarget
	samples []packetSample
	tcp     []tcpOutcome // newest last, at most tcpTriggerHistory
	last    time.Time    // the last observation
	// losses is the gateway's window loss at each observation over gatewaySilentSpan (gateway only).
	losses []lossSample
}

type lossSample struct {
	at    time.Time
	ratio float64
}

// silentGateway reports whether the window loss had a median of gatewaySilentRatio or more over
// gatewaySilentSpan, half of it measured at least.
func (w *targetWindow) silentGateway(now time.Time) bool {
	if len(w.losses) == 0 || now.Sub(w.losses[0].at) < gatewaySilentSpan/2 {
		return false
	}
	r := make([]float64, len(w.losses))
	for i := range w.losses {
		r[i] = w.losses[i].ratio
	}
	slices.Sort(r)
	median := r[len(r)/2]
	if len(r)%2 == 0 {
		median = (r[len(r)/2-1] + r[len(r)/2]) / 2
	}
	return median >= gatewaySilentRatio
}

// noteGatewayLoss records the gateway's window loss now and forgets what is older than the span.
func (w *targetWindow) noteGatewayLoss(now time.Time, window time.Duration) {
	if sent, lost := w.lossIn(now, window); sent > 0 {
		w.losses = append(w.losses, lossSample{at: now, ratio: float64(lost) / float64(sent)})
	}
	keep := w.losses[:0]
	for _, s := range w.losses {
		if now.Sub(s.at) < gatewaySilentSpan {
			keep = append(keep, s)
		}
	}
	w.losses = keep
}

// lossIn is the target's packets over the window ending at now.
func (w *targetWindow) lossIn(now time.Time, window time.Duration) (sent, lost int) {
	for _, s := range w.samples {
		if now.Sub(s.at) < window {
			sent += s.sent
			lost += s.lost
		}
	}
	return sent, lost
}

// tcpFailures counts the failed probes among the last tcpTriggerHistory inside the window, so a peer
// whose TCP probes stopped (it left, or a reload turned TCP off) does not stay lossy.
func (w *targetWindow) tcpFailures(now time.Time, window time.Duration) int {
	n := 0
	for _, o := range w.tcp {
		if o.failed && now.Sub(o.at) < window {
			n++
		}
	}
	return n
}

// targetState is a target's standing at one evaluation.
type targetState struct {
	target     traceTarget
	sent, lost int
	tcpFails   int
	lossy      bool
}

func (s *targetState) ratio() float64 {
	if s.sent == 0 {
		return 0
	}
	return float64(s.lost) / float64(s.sent)
}

// worse orders targets for a pick: the higher loss ratio, then more TCP failures, then the name.
func worse(a, b *targetState) bool {
	if a.ratio() != b.ratio() {
		return a.ratio() > b.ratio()
	}
	if a.tcpFails != b.tcpFails {
		return a.tcpFails > b.tcpFails
	}
	return a.target.Name < b.target.Name
}

// traceRunFunc runs the engine; the seam tests replace.
type traceRunFunc func(ctx context.Context, dst netip.Addr, cfg trace.Config) (trace.Result, error)

/*
episodeTracer is the agent-local trace trigger of uplink card 4.3. It watches every target's packets
over a sliding window, opens an episode when one turns lossy, picks the worst anchor, the worst far
peer and the worst near peer (when near is lossy too) for it, and starts their traces under the
per-node limits: maxConcurrent at once, maxPerHour per hour, targetCooldown per target and
maxTracesPerEpisode per episode. A refused trace stamps nothing, so the next evaluation tries again.
Finished reports go to the ring, which delivers them to the controller.
*/
type episodeTracer struct {
	workers sync.WaitGroup
	mu      sync.Mutex
	limits  traceLimits
	now     func() time.Time
	run     traceRunFunc
	spawn   func(func())
	ring    *traceRing
	metrics *metrics.PrometheusMetrics
	base    func() model.TraceReport // source node, address, network mode, agent version
	// onReport sees every finished report (the scheduler feeds the mtr hop gauges from it).
	onReport func(traceTarget, *model.TraceReport)
	root     context.Context //nolint:containedctx // traces outlive the round that started them, not the agent
	// peerAddress is where a peer's trace goes, its node address; "" leaves the peer untraced.
	peerAddress func(*checker.Target) string
	// peerScope says whether a peer is behind this node's gateway (near) or not (far); nil is far.
	peerScope func(*checker.Target) string

	nextSweep time.Time
	targets   map[string]*targetWindow
	lastStart map[string]time.Time
	hour      []time.Time
	running   int
	breakAt   time.Time
	episode   *traceEpisode
}

type traceEpisode struct {
	opened    time.Time
	lastLossy time.Time
	started   int
}

func newEpisodeTracer(root context.Context, limits traceLimits, ring *traceRing, base func() model.TraceReport) *episodeTracer { //nolint:gocritic // the tracer keeps its own copy
	eng := trace.New()
	return &episodeTracer{
		limits:    limits,
		now:       time.Now,
		run:       eng.Run,
		spawn:     func(f func()) { go f() },
		ring:      ring,
		base:      base,
		root:      root,
		targets:   make(map[string]*targetWindow),
		lastStart: make(map[string]time.Time),
	}
}

// peerTarget is the trace target of a probed peer.
func (e *episodeTracer) peerTarget(p *checker.Target) traceTarget {
	t := traceTarget{Kind: traceKindPeer, Name: p.NodeName, Scope: peerScopeFar}
	if e.peerAddress != nil {
		t.Address = e.peerAddress(p)
	}
	if e.peerScope != nil && e.peerScope(p) == peerScopeNear {
		t.Scope = peerScopeNear
	}
	return t
}

// setLimits takes a reloaded configuration; windows, stamps and running traces are kept.
func (e *episodeTracer) setLimits(l traceLimits) { //nolint:gocritic // a value: the tracer keeps its own copy
	e.mu.Lock()
	defer e.mu.Unlock()
	e.limits = l
}

// Healthy rounds bypass evaluation. Retire departed targets there too,
// amortizing the scan across a full sample window.
func (e *episodeTracer) sweepLocked(now time.Time) {
	if now.Before(e.nextSweep) {
		return
	}
	e.nextSweep = now.Add(e.limits.window)
	for key, w := range e.targets {
		if now.Sub(w.last) >= e.limits.window {
			delete(e.targets, key)
		}
	}
	for key, last := range e.lastStart {
		if now.Sub(last) >= e.limits.targetCooldown {
			delete(e.lastStart, key)
		}
	}
}

func (e *episodeTracer) window(t traceTarget) *targetWindow {
	w, ok := e.targets[t.key()]
	if !ok || w.target.Address != t.Address {
		w = &targetWindow{target: t}
		e.targets[t.key()] = w
	}

	if t.Scope != "" {
		w.target.Scope = t.Scope
	}
	return w
}

// observePackets records sent and lost packets of a target (a UDP burst or an ICMP echo to a peer,
// an uplink burst to the gateway or an anchor) and evaluates.
func (e *episodeTracer) observePackets(t traceTarget, sent, lost int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.sweepLocked(now)
	w := e.window(t)
	w.last = now
	w.samples = append(w.samples, packetSample{at: now, sent: sent, lost: lost})
	e.pruneLocked(w, now)
	if t.Kind == traceKindGateway {
		w.noteGatewayLoss(now, e.limits.window)
	}
	e.maybeEvaluateLocked(w, now)
}

// observeTCP records one TCP probe of a peer and evaluates.
func (e *episodeTracer) observeTCP(t traceTarget, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.sweepLocked(now)
	w := e.window(t)
	w.last = now
	w.tcp = append(w.tcp, tcpOutcome{at: now, failed: !ok})
	if len(w.tcp) > tcpTriggerHistory {
		w.tcp = w.tcp[len(w.tcp)-tcpTriggerHistory:]
	}
	e.maybeEvaluateLocked(w, now)
}

// maybeEvaluateLocked skips the walk over every target when nothing can have started an episode:
// none is open, no break, and the target just observed is not lossy.
func (e *episodeTracer) maybeEvaluateLocked(w *targetWindow, now time.Time) {
	if e.episode == nil && !e.brokenLocked(now) && !e.stateLocked(w, now, false).lossy {
		return
	}
	e.evaluateLocked(now)
}

func (e *episodeTracer) brokenLocked(now time.Time) bool {
	return !e.breakAt.IsZero() && now.Sub(e.breakAt) < e.limits.window
}

// observeBreak marks a broken round of the break tracker: every target counts as lossy for a window.
func (e *episodeTracer) observeBreak() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	e.breakAt = now
	e.evaluateLocked(now)
}

func (e *episodeTracer) pruneLocked(w *targetWindow, now time.Time) {
	keep := w.samples[:0]
	for _, s := range w.samples {
		if now.Sub(s.at) < e.limits.window {
			keep = append(keep, s)
		}
	}
	w.samples = keep
}

func (e *episodeTracer) stateLocked(w *targetWindow, now time.Time, broken bool) targetState {
	st := targetState{target: w.target, tcpFails: w.tcpFailures(now, e.limits.window)}
	st.sent, st.lost = w.lossIn(now, e.limits.window)
	st.lossy = broken ||
		(st.lost >= e.limits.lostPackets && st.ratio() >= e.limits.lossRatio) ||
		(w.target.Kind == traceKindPeer && st.tcpFails >= tcpTriggerFailures)
	if st.lossy && !broken && w.target.Kind == traceKindGateway && w.silentGateway(now) {
		st.lossy = false
	}
	return st
}

func (e *episodeTracer) evaluateLocked(now time.Time) {
	broken := e.brokenLocked(now)
	states := make([]targetState, 0, len(e.targets))
	var trigger *targetState
	for key, w := range e.targets {
		// A target silent for a window (a departed peer, a removed anchor) has nothing left to say.
		if now.Sub(w.last) >= e.limits.window {
			delete(e.targets, key)
			continue
		}
		st := e.stateLocked(w, now, broken)
		states = append(states, st)
		if st.lossy && (trigger == nil || worse(&st, trigger)) {
			s := st
			trigger = &s
		}
	}
	if trigger == nil {
		// The episode ends episodeQuiet after its last lossy evaluation: a loss that pauses for a
		// minute or two is the same trouble, and its picks must not be traced again as a new one.
		if e.episode != nil && now.Sub(e.episode.lastLossy) >= episodeQuiet {
			slog.Info("trace episode ended", "opened", e.episode.opened, "traces", e.episode.started)
			e.episode = nil
		}
		return
	}
	if e.episode == nil {
		e.episode = &traceEpisode{opened: now}
	}
	e.episode.lastLossy = now
	why := e.triggerOf(trigger, broken, now)
	for _, pick := range e.pickLocked(states) {
		e.tryStartLocked(pick, why, false, now, e.limits.engine)
	}
}

// pickLocked is the episode's choice: the worst anchor that has data, the worst far peer with any
// loss signal, and the worst near peer when a near peer is lossy.
func (e *episodeTracer) pickLocked(states []targetState) []traceTarget {
	var anchor, far, near *targetState
	nearLossy := false
	for i := range states {
		st := &states[i]
		if st.target.Address == "" {
			continue
		}
		switch {
		case st.target.Kind == traceKindAnchor && st.sent > 0:
			if anchor == nil || worse(st, anchor) {
				anchor = st
			}
		case st.target.Kind == traceKindPeer && st.target.Scope == peerScopeNear:
			nearLossy = nearLossy || st.lossy
			if near == nil || worse(st, near) {
				near = st
			}
		case st.target.Kind == traceKindPeer && (st.lost > 0 || st.tcpFails > 0 || st.lossy):
			if far == nil || worse(st, far) {
				far = st
			}
		}
	}
	picks := make([]traceTarget, 0, maxTracesPerEpisode)
	if anchor != nil {
		picks = append(picks, anchor.target)
	}
	if far != nil {
		picks = append(picks, far.target)
	}
	if near != nil && nearLossy {
		picks = append(picks, near.target)
	}
	return picks
}

func (e *episodeTracer) triggerOf(st *targetState, broken bool, now time.Time) model.TraceTrigger {
	if broken {
		return model.TraceTrigger{Kind: traceKindBreak, Detail: "(most peers failing)", At: now.UTC()}
	}
	t := model.TraceTrigger{Kind: st.target.Kind, At: now.UTC()}
	if st.target.Kind != traceKindGateway { // the card's header reads "gateway loss 6.0% ..."
		t.Target = st.target.Name
	}
	if st.lost >= e.limits.lostPackets && st.ratio() >= e.limits.lossRatio {
		t.LossRatio = st.ratio()
		t.Window = e.limits.window
		return t
	}
	t.Detail = fmt.Sprintf("TCP %d of the last %d failed", st.tcpFails, tcpTriggerHistory)
	return t
}

// refusal is why a trace did not start; empty means it started.
type refusal string

const (
	refusedStopped   refusal = "stopped"
	refusedNone      refusal = ""
	refusedCooldown  refusal = "cooldown"
	refusedEpisode   refusal = "episode"
	refusedHourly    refusal = "hourly"
	refusedSaturated refusal = "saturated"
	refusedAddress   refusal = "address"
	refusedShape     refusal = "shape"
)

/*
tryStartLocked starts a trace of t unless a limit refuses it; nothing is stamped on a refusal. The
reverse trace the controller asks for (requested) is under the same per-target cooldown and per-node
limits, but outside any episode.
*/
func (e *episodeTracer) tryStartLocked(t traceTarget, why model.TraceTrigger, requested bool, now time.Time, eng trace.Config) refusal { //nolint:gocritic // values the trace keeps
	if e.root.Err() != nil {
		return refusedStopped
	}
	l := &e.limits
	if last, ok := e.lastStart[t.key()]; ok && now.Sub(last) < l.targetCooldown {
		e.coalesced(refusedCooldown)
		return refusedCooldown
	}
	if !requested && e.episode != nil && e.episode.started >= maxTracesPerEpisode {
		return refusedEpisode
	}
	e.pruneHourLocked(now)
	if len(e.hour) >= l.maxPerHour {
		e.coalesced(refusedHourly)
		return refusedHourly
	}
	if e.running >= l.maxConcurrent {
		e.coalesced(refusedSaturated)
		return refusedSaturated
	}
	dst, err := netip.ParseAddr(t.Address)
	if err != nil {
		return refusedAddress
	}

	e.lastStart[t.key()] = now
	e.hour = append(e.hour, now)
	e.running++
	if !requested && e.episode != nil {
		e.episode.started++
	}
	if e.metrics != nil {
		e.metrics.AgentMTRReactiveInflight.WithLabelValues().Inc()
	}
	slog.Info("episode trace started", "kind", t.Kind, "target", t.Name, "address", t.Address,
		"trigger", why.Kind, "triggerTarget", why.Target)
	e.workers.Add(1)
	e.spawn(func() { defer e.workers.Done(); e.runTrace(t, dst, why, eng) })
	return refusedNone
}

func (e *episodeTracer) pruneHourLocked(now time.Time) {
	keep := e.hour[:0]
	for _, at := range e.hour {
		if now.Sub(at) < time.Hour {
			keep = append(keep, at)
		}
	}
	e.hour = keep
}

func (e *episodeTracer) coalesced(r refusal) {
	if e.metrics != nil {
		e.metrics.AgentMTRReactiveCoalesced.WithLabelValues(string(r)).Inc()
	}
}

// runTrace runs one trace to its end (a trace that started is finished and reported, whatever
// happens to the round or the connection) and hands the report to the ring.
func (e *episodeTracer) runTrace(t traceTarget, dst netip.Addr, why model.TraceTrigger, eng trace.Config) { //nolint:gocritic // values the trace keeps
	defer func() {
		e.mu.Lock()
		e.running--
		e.mu.Unlock()
		if e.metrics != nil {
			e.metrics.AgentMTRReactiveInflight.WithLabelValues().Dec()
		}
	}()
	budget := time.Duration(eng.Cycles)*eng.Interval + eng.Timeout + episodeTraceSlack
	ctx, cancel := context.WithTimeout(e.root, budget)
	defer cancel()
	res, err := e.run(ctx, dst, eng)
	if err != nil && len(res.Hops) == 0 {
		slog.Warn("episode trace failed", "kind", t.Kind, "target", t.Name, "address", t.Address, "error", err)
		return
	}
	base := e.base()
	base.ID = uuid.NewString()
	base.Destination = model.TraceDestination{Kind: t.Kind, Name: t.Name}
	base.Trigger = why
	rep := res.Report(base)
	slog.Info("episode trace completed", "id", rep.ID, "kind", t.Kind, "target", t.Name,
		"reached", rep.Reached, "cycles", rep.Cycles, "mode", rep.Mode)
	e.ring.add(&rep)
	if e.onReport != nil {
		e.onReport(t, &rep)
	}
}

// startRequested starts the reverse trace the controller asked for: toward a node's address, with
// the request's shape, under the per-target cooldown and the per-node limits.
func (e *episodeTracer) startRequested(t traceTarget, why model.TraceTrigger, cycles, size int, interval time.Duration) refusal { //nolint:gocritic // values the trace keeps
	e.mu.Lock()
	defer e.mu.Unlock()
	if !trace.ValidReverseShape(cycles, size, interval) {
		return refusedShape
	}
	e.sweepLocked(e.now())
	eng := e.limits.engine
	eng.Cycles, eng.Size, eng.Interval = cycles, size, interval
	return e.tryStartLocked(t, why, true, e.now(), eng)
}
