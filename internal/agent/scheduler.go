package agent

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/uplink"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

/*
A round's fan-out is sized in whole waves of the longest probe. A probe holds its slot until it
ends, so a round where every peer times out, a source gone dark or a fleet of lost peers, takes
ceil(peers / workers) x probeMax, and that round must still end inside the interval:
waves = max(1, floor(0.8 x interval / probeMax)), workers = ceil(peers / waves). The fifth of the
interval held back absorbs the start jitter and a slow source; a probe that fits the interval only
without it still goes out in one wave. Below 8 workers nothing is saved; 256 bounds the sockets one
checker holds at once. A probe as long as the interval, or a fleet that needs more than 256 workers,
cannot fit and is warned about.
*/
const (
	minPeerProbeWorkers = 8
	maxPeerProbeWorkers = 256
)

type SchedulerConfig struct {
	Interval time.Duration
	Jitter   time.Duration
}

type ResultHandler func(model.CheckResult)

type Scheduler struct {
	mu      sync.RWMutex
	entries []ScheduledChecker
	peers   []checker.Target
	handler ResultHandler
	source  checker.Target
	paused  bool
	pauseCh chan struct{}
	// traces is the episode trace trigger (uplink card 4.3); nil (tests) traces nothing.
	traces *episodeTracer
	// selfMetrics carries the agent self-observation series; nil (tests) records nothing.
	selfMetrics *metrics.PrometheusMetrics
	// breaks takes every completed tcp and icmp round; nil (tests) measures nothing.
	breaks *breakTracker
	// peersUpdatedAt is when ReplacePeers last swapped the list, feeding agent_peer_list_age_seconds.
	peersUpdatedAt time.Time
	peerGen        uint64            // bumped on every peer-list swap
	peerZones      map[string]string // current peers, node name -> zone

	// deliverMu is held for reading by every result delivery and for writing by peer-list and
	// assignment swaps, so a probe in flight during a swap cannot write back what the swap retired.
	deliverMu sync.RWMutex

	quietMu       sync.Mutex
	quietFailures map[string]struct{}

	// failLogMu guards failLogs, the per-peer warning throttles of logFailure.
	failLogMu sync.Mutex
	failLogs  map[failLogKey]logThrottle

	// loopMu serialises Run and SetCheckers over loops, the running checker loops by check type.
	loopMu  sync.Mutex
	runCtx  context.Context //nolint:containedctx // the Run context, the parent of every checker loop
	stopped bool
	loops   map[model.CheckType]*checkerLoop

	// uplinkGateway reads the gateway of the uplink checker in force (uplink.go), which sorts peer
	// packets into the near and far buckets. nil while the checker is off.
	uplinkGateway atomic.Pointer[func() string]
	uplinkChecker atomic.Pointer[uplink.Checker]
}

// checkerLoop is one checker's schedule; cancel stops it and done closes once its round has exited.
type checkerLoop struct {
	e      ScheduledChecker
	cancel context.CancelFunc
	done   chan struct{}
}

// ScheduledChecker is one entry of the set SetCheckers installs; PeerSchedule and LocalSchedule
// build it.
type ScheduledChecker struct {
	Checker checker.Checker
	Config  SchedulerConfig
	// peer is Checker probed once per peer each round; nil runs Checker once per interval against
	// an empty target (DNS, HTTP, external).
	peer checker.PeerChecker
}

// PeerSchedule probes every peer with c each round, sized from c's MaxProbeDuration.
func PeerSchedule(c checker.PeerChecker, cfg SchedulerConfig) ScheduledChecker {
	return ScheduledChecker{Checker: c, Config: cfg, peer: c}
}

// LocalSchedule runs c once per interval against an empty target.
func LocalSchedule(c checker.Checker, cfg SchedulerConfig) ScheduledChecker {
	return ScheduledChecker{Checker: c, Config: cfg}
}

func NewScheduler(source checker.Target, handler ResultHandler) *Scheduler { //nolint:gocritic // hugeParam: Target is a VALUE by design -- a checker must not be able to mutate the caller's copy, and one 80-byte copy per probe is nothing next to the probe itself
	return &Scheduler{
		handler: handler,
		source:  source,
		pauseCh: make(chan struct{}),
	}
}

// SetSelfMetrics wires the agent self-observation series; call before Run, like AddChecker.
func (s *Scheduler) SetSelfMetrics(m *metrics.PrometheusMetrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selfMetrics = m
}

// SetBreakTracker wires the measurement of this agent's own breaks; call before Run.
func (s *Scheduler) SetBreakTracker(b *breakTracker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.breaks = b
}

// reportRound hands one completed peer round to the break tracker, with the planes scheduled now.
func (s *Scheduler) reportRound(name model.CheckType, interval time.Duration, ok map[string]bool) {
	s.mu.RLock()
	b := s.breaks
	r := peerRound{check: name, interval: interval, done: time.Now(), ok: ok}
	for _, e := range s.entries {
		scheduled := e.Checker.Name()
		r.tcpOn = r.tcpOn || scheduled == model.CheckTCP
		r.icmpOn = r.icmpOn || scheduled == model.CheckICMP
	}
	s.mu.RUnlock()
	if b != nil {
		b.round(&r)
	}
}

func (s *Scheduler) getSelfMetrics() *metrics.PrometheusMetrics {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.selfMetrics
}

// PeerListUpdatedAt reports when the peer list last changed hands; zero means never.
func (s *Scheduler) PeerListUpdatedAt() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.peersUpdatedAt
}

func (s *Scheduler) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.paused {
		s.paused = true
		s.pauseCh = make(chan struct{})
		slog.Info("scheduler paused")
	}
}

func (s *Scheduler) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused {
		s.paused = false
		close(s.pauseCh)
		slog.Info("scheduler resumed")
	}
}

func (s *Scheduler) waitIfPaused(ctx context.Context) bool {
	s.mu.RLock()
	paused := s.paused
	ch := s.pauseCh
	s.mu.RUnlock()

	if !paused {
		return true
	}

	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

// AddChecker schedules a peer checker; call before Run.
func (s *Scheduler) AddChecker(c checker.PeerChecker, cfg SchedulerConfig) {
	s.add(PeerSchedule(c, cfg))
}

// AddLocalChecker schedules a checker that runs once per interval with no peer; call before Run.
func (s *Scheduler) AddLocalChecker(c checker.Checker, cfg SchedulerConfig) {
	s.add(LocalSchedule(c, cfg))
}

func (s *Scheduler) add(e ScheduledChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
}

// configFor is the config of the last entry scheduled under name.
func (s *Scheduler) configFor(name model.CheckType) SchedulerConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range slices.Backward(s.entries) {
		if e.Checker.Name() == name {
			return e.Config
		}
	}
	return SchedulerConfig{}
}

/*
SetCheckers replaces the checker set of a running (or not yet started) scheduler, which is what a
config reload does. A loop whose checker or config changed is stopped first: its in-flight round is
cancelled, its results are dropped, and it is waited for, so its successor never overlaps it. Loops
whose entry is unchanged keep running untouched. Peers, pause state and delivery are not affected.
It must not be called with deliverMu held: a stopping round may be waiting to deliver.
*/
func (s *Scheduler) SetCheckers(entries []ScheduledChecker) {
	s.loopMu.Lock()
	defer s.loopMu.Unlock()

	next := make(map[model.CheckType]ScheduledChecker, len(entries))
	for _, e := range entries {
		next[e.Checker.Name()] = e
	}
	for name, l := range s.loops {
		if e, ok := next[name]; ok && e.Checker == l.e.Checker && e.Config == l.e.Config {
			continue
		}
		l.cancel()
		<-l.done
		delete(s.loops, name)
	}

	s.mu.Lock()
	s.entries = append([]ScheduledChecker(nil), entries...)
	s.mu.Unlock()

	if s.runCtx == nil || s.stopped {
		return
	}
	for _, e := range entries {
		if _, running := s.loops[e.Checker.Name()]; !running {
			s.startLoopLocked(e)
		}
	}
}

func (s *Scheduler) startLoopLocked(e ScheduledChecker) {
	ctx, cancel := context.WithCancel(s.runCtx)
	l := &checkerLoop{e: e, cancel: cancel, done: make(chan struct{})}
	if s.loops == nil {
		s.loops = make(map[model.CheckType]*checkerLoop)
	}
	s.loops[e.Checker.Name()] = l
	go func() {
		defer close(l.done)
		s.runChecker(ctx, e)
	}()
}

// SetSourceZone changes the source zone stamped on every result; adoptZone calls it with no delivery
// in flight.
func (s *Scheduler) SetSourceZone(zone string) {
	s.mu.Lock()
	s.source.Zone = zone
	s.mu.Unlock()
}

func (s *Scheduler) sourceZone() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.source.Zone
}

// ReplacePeers runs retire against the old list and swaps in peers, with no delivery in flight.
func (s *Scheduler) ReplacePeers(peers []checker.Target, retire func()) {
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	if retire != nil {
		retire()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	filtered := make([]checker.Target, 0, len(peers))
	for _, p := range peers {
		isSelf := p.AgentID == s.source.AgentID ||
			(s.source.NodeName != "" && p.NodeName == s.source.NodeName) ||
			(s.source.PodIP != "" && p.PodIP == s.source.PodIP)
		if isSelf {
			slog.Debug("skipping self from peer list", "agentID", p.AgentID, "node", p.NodeName, "podIP", p.PodIP)
			continue
		}
		filtered = append(filtered, p)
	}
	s.peers = filtered
	s.peersUpdatedAt = time.Now()
	s.peerGen++
	s.peerZones = make(map[string]string, len(filtered))
	for i := range filtered {
		s.peerZones[filtered[i].NodeName] = filtered[i].Zone
	}
}

// whileNoDelivery runs fn with no result delivery in flight; see deliverMu.
func (s *Scheduler) whileNoDelivery(fn func()) {
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	fn()
}

// deliverPeer stamps a peer result and hands it to the handler, unless the peer list changed since
// gen and no longer holds this peer under the same zone. It reports whether it delivered.
func (s *Scheduler) deliverPeer(result *model.CheckResult, peer *checker.Target, gen uint64) bool {
	s.deliverMu.RLock()
	defer s.deliverMu.RUnlock()

	s.mu.RLock()
	assigned := s.peerGen == gen
	if !assigned {
		zone, ok := s.peerZones[peer.NodeName]
		assigned = ok && zone == peer.Zone
	}
	sourceZone := s.source.Zone
	s.mu.RUnlock()
	if !assigned {
		return false
	}

	result.Source = s.source.NodeName
	result.SourceZone = sourceZone
	result.Destination = peer.NodeName
	result.DestZone = peer.Zone
	if s.handler != nil {
		s.handler(*result)
	}
	return true
}

// deliverLocal is deliverPeer for a NodeLocal result, which has no peer to check.
func (s *Scheduler) deliverLocal(result *model.CheckResult) {
	s.deliverMu.RLock()
	defer s.deliverMu.RUnlock()
	result.Source = s.source.NodeName
	result.SourceZone = s.sourceZone()
	if s.handler != nil {
		s.handler(*result)
	}
}

// maxQuietFailures bounds the set of pmtu errors already reported once.
const maxQuietFailures = 64

// maxFailLogs bounds failLogs; a fleet that churns past it starts every throttle over.
const maxFailLogs = 8192

// failLogKey names one stream of failures: one check type toward one peer.
type failLogKey struct {
	checkType model.CheckType
	peer      string
}

// logFailure warns about a failed probe. A pmtu probe that failed before sending (no interface MTU,
// no DF) fails identically toward every peer each round, so each such error warns once, then debugs.
// Any other failing pair warns once, then once per echoLogInterval with the failures since; the rest
// debug, or an outage would log one warning per peer per round.
func (s *Scheduler) logFailure(result *model.CheckResult) {
	level := slog.LevelWarn
	unsized := result.Type == model.CheckPMTU && result.Details == nil
	if unsized {
		s.quietMu.Lock()
		if _, seen := s.quietFailures[result.Error]; seen {
			level = slog.LevelDebug
		} else if len(s.quietFailures) < maxQuietFailures {
			if s.quietFailures == nil {
				s.quietFailures = make(map[string]struct{})
			}
			s.quietFailures[result.Error] = struct{}{}
		}
		s.quietMu.Unlock()
	}
	attrs := []any{"type", result.Type, "source", result.Source}
	if result.Destination != "" {
		attrs = append(attrs, "destination", result.Destination)
	}
	attrs = append(attrs, "error", redactURLs(result.Error))
	if !unsized && result.Destination != "" {
		failed, ok := s.tickFailLog(failLogKey{result.Type, result.Destination}, time.Now())
		if !ok {
			level = slog.LevelDebug
		} else if failed > 1 {
			attrs = append(attrs, "failed", failed)
		}
	}
	slog.Log(context.Background(), level, "check failed", attrs...)
}

func (s *Scheduler) tickFailLog(key failLogKey, now time.Time) (int, bool) {
	s.failLogMu.Lock()
	defer s.failLogMu.Unlock()
	l, ok := s.failLogs[key]
	if !ok && len(s.failLogs) >= maxFailLogs {
		clear(s.failLogs)
	}
	if s.failLogs == nil {
		s.failLogs = make(map[failLogKey]logThrottle)
	}
	failed, logIt := l.tick(now)
	s.failLogs[key] = l
	return failed, logIt
}

// Peers returns a copy of the peer list actually probed, which is the registered set minus this
// agent itself.
func (s *Scheduler) Peers() []checker.Target {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]checker.Target(nil), s.peers...)
}

// Run starts one loop per checker and returns once ctx is done and every loop, including those a
// reload started, has exited.
func (s *Scheduler) Run(ctx context.Context) {
	s.loopMu.Lock()
	s.runCtx = ctx
	s.mu.RLock()
	entries := append([]ScheduledChecker(nil), s.entries...)
	s.mu.RUnlock()
	for _, e := range entries {
		s.startLoopLocked(e)
	}
	s.loopMu.Unlock()

	<-ctx.Done()

	s.loopMu.Lock()
	s.stopped = true
	loops := s.loops
	s.loops = nil
	s.loopMu.Unlock()
	for _, l := range loops {
		<-l.done
	}
}

func (s *Scheduler) runChecker(ctx context.Context, e ScheduledChecker) { //nolint:gocritic // hugeParam: the loop keeps its own copy of the entry it was started with
	cfg := e.Config
	jitter := cfg.Jitter
	if jitter == 0 {
		jitter = cfg.Interval / 10
	}

	select {
	case <-time.After(randomDelay(jitter)):
	case <-ctx.Done():
		return
	}

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	var warn fanoutWarning
	for {
		if !s.waitIfPaused(ctx) {
			return
		}
		s.runRound(ctx, e, &warn)

		select {
		case <-ticker.C:
			select {
			case <-time.After(randomDelay(jitter)):
			case <-ctx.Done():
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// randomDelay is up to upTo; none when an interval under 10ns leaves no room for jitter.
func randomDelay(upTo time.Duration) time.Duration {
	if upTo <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(upTo))) //nolint:gosec // G404: non-security jitter
}

// runRound is one round of e. A probe that returns after ctx ended (shutdown, or a reload stopping
// this loop) is dropped: its failure is the cancellation, not the network.
func (s *Scheduler) runRound(ctx context.Context, e ScheduledChecker, warn *fanoutWarning) { //nolint:gocritic // hugeParam: see runChecker
	c, cfg := e.Checker, e.Config
	/* Self-observation: the round's wall clock, and whether it blew its own interval. An overrun is
	   the cadence-collapse signal M9-1 exists to prevent — a counter an operator can alert on
	   instead of inferring it from probe-result gaps. A round truncated by shutdown is not a
	   reading: observing it would record the cancellation, not the network. */
	start := time.Now()
	defer func() {
		m := s.getSelfMetrics()
		if m == nil || ctx.Err() != nil {
			return
		}
		elapsed := time.Since(start)
		name := string(c.Name())
		m.AgentProbeCycleDuration.WithLabelValues(name).Observe(elapsed.Seconds())
		if cfg.Interval > 0 && elapsed > cfg.Interval {
			m.AgentProbeCycleOverruns.WithLabelValues(name).Inc()
		}
	}()

	if e.peer == nil {
		result := c.Check(ctx, checker.Target{})
		if ctx.Err() != nil {
			return
		}
		s.deliverLocal(&result)
		s.observeLocal(&result)
		if !result.Success {
			s.logFailure(&result)
		}
		return
	}

	s.mu.RLock()
	peers := make([]checker.Target, len(s.peers))
	copy(peers, s.peers)
	gen := s.peerGen
	s.mu.RUnlock()

	/* Bounded fan-out: probed one after another, every unreachable peer cost its full timeout
	   serially and a partition stretched the round to N x timeout. Sized per round, so a changed
	   peer list or a reloaded timeout is taken at the next round. Results within a round arrive
	   in completion order, not peer-list order. */
	probeMax := e.peer.MaxProbeDuration()
	fan := sizeRoundFanout(len(peers), probeMax, cfg.Interval)
	warn.observe(c.Name(), len(peers), probeMax, cfg.Interval, fan)
	sem := make(chan struct{}, fan.workers)
	var wg sync.WaitGroup
	// Only tcp and icmp decide a break; see breakTracker.
	var outcomeMu sync.Mutex
	var outcomes map[string]bool
	if name := c.Name(); name == model.CheckTCP || name == model.CheckICMP {
		outcomes = make(map[string]bool, len(peers))
	}
	for i := range peers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				// Shutting down: an unprobed peer emits no result, same as the serial loop's exit.
				return
			}
			defer func() { <-sem }()

			peer := peers[i]
			result := c.Check(ctx, peer)
			if ctx.Err() != nil {
				return
			}
			if !s.deliverPeer(&result, &peer, gen) {
				return
			}
			s.countPeerPackets(&peer, &result)
			if outcomes != nil {
				outcomeMu.Lock()
				outcomes[peer.NodeName] = result.Success
				outcomeMu.Unlock()
			}
			s.observeTrace(&peer, &result)
			if !result.Success {
				s.logFailure(&result)
			}
		}(i)
	}
	wg.Wait()
	if outcomes != nil && ctx.Err() == nil {
		s.reportRound(c.Name(), cfg.Interval, outcomes)
	}
}

// roundFanout is one round's probe concurrency.
type roundFanout struct {
	workers int
	// need is what the budget asks for before the bounds.
	need int
	// fits is false when a round of timeouts cannot end inside the interval: the cap is short of
	// need, or one probe already takes the interval.
	fits bool
}

// sizeRoundFanout sizes a round over peers whose probes take up to probeMax; see minPeerProbeWorkers.
func sizeRoundFanout(peers int, probeMax, interval time.Duration) roundFanout {
	budget := interval * 4 / 5
	if budget <= 0 {
		return roundFanout{workers: maxPeerProbeWorkers, fits: true}
	}
	waves := max(int(budget/max(probeMax, 1)), 1)
	need := (peers + waves - 1) / waves
	workers := min(max(need, minPeerProbeWorkers), maxPeerProbeWorkers)
	return roundFanout{workers: workers, need: need, fits: need <= maxPeerProbeWorkers && probeMax < interval}
}

// fanoutWarning is one checker loop's memory of the budget warning: a fleet past the cap warns
// once, not every round, and again only after a round that fitted.
type fanoutWarning struct {
	active bool
}

func (w *fanoutWarning) observe(name model.CheckType, peers int, probeMax, interval time.Duration, fan roundFanout) {
	if fan.fits {
		w.active = false
		return
	}
	if w.active {
		return
	}
	w.active = true
	slog.Warn("peer probe round does not fit its budget at this fan-out: peers that time out can stretch it past the interval",
		"checker", name, "peers", peers, "probeMax", probeMax, "interval", interval,
		"workersNeeded", fan.need, "workers", fan.workers)
}
