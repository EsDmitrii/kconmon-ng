package controller

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"
)

const (
	// informerSyncTimeout bounds how long a new leader waits for its node and pod informers before it
	// serves the 2.5 lists instead. Every replica runs them, so on a takeover they are normally warm.
	informerSyncTimeout = 30 * time.Second
	// presenceRecheckInterval: a degraded leader tries again this often, whatever the reason; a
	// leader with presence collects the departures of gone pods as often.
	presenceRecheckInterval = 60 * time.Second
	// syncPollInterval is how often a sync wait looks at the informers; the deadline is the clock's.
	syncPollInterval = 100 * time.Millisecond
	stateLoadTimeout = 10 * time.Second
	// stateShutdownFlushTimeout is the part of the controller's termination grace the last state
	// write may take before the lease is handed back.
	stateShutdownFlushTimeout = 5 * time.Second
	// defaultStepDownWindow is how long a leader goes on taking departures after SIGTERM.
	defaultStepDownWindow = 2 * time.Second
	// defaultTermStopWait bounds how long a demotion waits for its term to notice: everything the
	// term waits on follows its context.
	defaultTermStopWait = 5 * time.Second
	// stateWriteFailureLimit is how long a leader with presence keeps it while its state writes fail.
	// Past it departures cannot be recorded, and the agents would turn every planned shutdown lost
	// by retrying into a leader that answers Unavailable.
	stateWriteFailureLimit = 30 * time.Second
)

// The reasons a leader serves without presence, as controller_degraded labels them.
const (
	degradedForbidden = "forbidden"
	degradedUnsynced  = "unsynced"
	degradedStore     = "store"
)

var degradedReasons = []string{degradedForbidden, degradedUnsynced, degradedStore}

// presenceWiring is where presence lives in the cluster, known once Run has its client.
type presenceWiring struct {
	client    kubernetes.Interface
	namespace string
	stateName string
}

// presenceTerm is one leadership's presence: begun by lead, ended by demote.
type presenceTerm struct {
	cancel context.CancelFunc
	done   chan struct{}
	// store is the one presence runs on; the error series appear with the term's first. Degraded,
	// the term stops it and drops it (nil), and the next attempt builds a fresh one. Written under
	// termMu by the term's goroutine.
	store *StateStore
	// reason is the degraded reason last reported, "" with presence on; the term's goroutine only.
	reason string
	// writes wakes the term when its store reported a write; health is what the reports say.
	writes chan struct{}
	health writeHealth
}

// writeHealth is what the store's write reports say: a refusal no retry fixes, or since when the
// writes have failed in a row.
type writeHealth struct {
	mu      sync.Mutex
	refusal error
	since   time.Time
	last    error
}

func (t *presenceTerm) observeWrite(now time.Time, err error) {
	h := &t.health
	h.mu.Lock()
	switch {
	case err == nil:
		h.since, h.last = time.Time{}, nil
	case errors.Is(err, ErrStateForbidden), errors.Is(err, ErrStateVersion):
		h.refusal = err
	default:
		if h.since.IsZero() {
			h.since = now
		}
		h.last = err
	}
	h.mu.Unlock()
	select {
	case t.writes <- struct{}{}:
	default:
	}
}

func (t *presenceTerm) writeHealth() (refusal error, since time.Time, last error) {
	t.health.mu.Lock()
	defer t.health.mu.Unlock()
	return t.health.refusal, t.health.since, t.health.last
}

// forgetWrites starts the write health over, as presence comes on again.
func (t *presenceTerm) forgetWrites() {
	t.health.mu.Lock()
	t.health.refusal, t.health.since, t.health.last = nil, time.Time{}, nil
	t.health.mu.Unlock()
}

/*
startWatchers starts the node and agent pod informers. Every replica runs them, so a new leader's
caches are warm; the node one is waited for (bounded) before the caller goes on to serve and
contend, as 2.5 waited for it unbounded, so the first registrations get their zones.
*/
func (c *Controller) startWatchers(ctx context.Context, client kubernetes.Interface, cfg *config.Config) {
	ns := controllerNamespace()
	c.wiring.Store(&presenceWiring{client: client, namespace: ns, stateName: cfg.Controller.StateConfigMap.Name})

	nw := NewNodeWatcherWithContext(ctx, client, cfg.FailureDomainLabel)
	pw, err := NewPodWatcher(client, ns, cfg.Controller.AgentPodSelector, AgentContainerName)
	if err != nil {
		slog.Warn("agent pod watcher unavailable, the leader serves without presence", "error", err)
	} else {
		pw.Start(ctx)
		c.podWatcher.Store(pw)
	}
	if !waitSynced(ctx, c.clock, informerSyncTimeout, nil, nw.HasSynced) {
		slog.Warn("node informer not synced, serving without it for now", "timeout", informerSyncTimeout)
	}
	c.useNodeWatcher(nw)
	slog.Info("NodeWatcher started", "failureDomainLabel", cfg.FailureDomainLabel)
}

/*
lead is OnStartedLeading, and the start of the one replica when leader election is off. It runs the
term until ctx is done: wait for the informers, read the state, and only then give Register and
Deregister their sources and the fleet one FULL_SYNC; degraded (the 2.5 lists) when any of that
fails, looked at again every minute.
*/
func (c *Controller) lead(ctx context.Context) {
	c.termMu.Lock()
	// client-go starts this in a goroutine: the lease may be gone, and demote done, before it runs.
	if ctx.Err() != nil {
		c.termMu.Unlock()
		return
	}
	tctx, cancel := context.WithCancel(ctx)
	t := &presenceTerm{cancel: cancel, done: make(chan struct{}), writes: make(chan struct{}, 1)}
	c.term = t
	c.SetLeader(true)
	t.store = c.termStore(t)
	c.publishDegraded("")
	c.termMu.Unlock()

	c.seedKept(tctx)
	c.runTerm(tctx, t)
}

func (c *Controller) runTerm(ctx context.Context, t *presenceTerm) {
	defer close(t.done)
	// Armed before the first attempt, so a minute is counted from the term's start.
	tick := c.clock.NewTicker(presenceRecheckInterval)
	defer tick.Stop()

	// failing is armed while presence is on and the state writes keep failing.
	var failing clock.Timer
	disarm := func() {
		if failing != nil {
			failing.Stop()
			failing = nil
		}
	}
	defer disarm()

	up := c.raisePresence(ctx, t)
	if up {
		c.storePendingDepartures(ctx, t)
	}
	for {
		var expired <-chan time.Time
		if failing != nil {
			expired = failing.C()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C():
			switch {
			case up && c.informersRefused():
				up = !c.dropPresenceFor(ctx, t, degradedForbidden,
					errors.New("a synced node or agent pod informer is refused (403) and has heard nothing since"))
			case up:
				c.collectDepartures(ctx, t)
			default:
				up = c.raisePresence(ctx, t)
			}
			if up {
				c.storePendingDepartures(ctx, t)
			}
		case <-t.writes:
		case <-expired:
			failing = nil
		}
		if !up {
			disarm()
			continue
		}
		refusal, since, last := t.writeHealth()
		switch {
		case refusal != nil:
			up = !c.dropPresence(ctx, t, refusal)
		case since.IsZero():
			disarm()
		case c.clock.Since(since) >= stateWriteFailureLimit:
			up = !c.dropPresence(ctx, t, last)
		case failing == nil:
			failing = c.clock.NewTimer(stateWriteFailureLimit - c.clock.Since(since))
		}
		if !up {
			disarm()
		}
	}
}

// dropPresence degrades a leader whose state writes fail (store): without recorded departures a
// planned shutdown cannot be told from a lost agent. It reports whether it did; the minute brings
// presence back once the state can be read again.
func (c *Controller) dropPresence(ctx context.Context, t *presenceTerm, err error) bool {
	return c.dropPresenceFor(ctx, t, degradedStore, err)
}

// informersRefused: a synced node or agent pod informer whose grant was revoked under it (M1). Its
// cache is frozen, and presence decided on it would hide every change since.
func (c *Controller) informersRefused() bool {
	nw, pw := c.nodeWatcher.Load(), c.podWatcher.Load()
	return (nw != nil && nw.HasSynced() && nw.forbidden()) || (pw != nil && pw.HasSynced() && pw.forbidden())
}

// dropPresenceFor degrades a leader that had presence, with reason.
func (c *Controller) dropPresenceFor(ctx context.Context, t *presenceTerm, reason string, err error) bool {
	c.termMu.Lock()
	defer c.termMu.Unlock()
	if c.term != t || ctx.Err() != nil {
		return false
	}
	c.grpcServer.SetPresenceSources(nil, nil)
	c.grpcServer.SetDegraded(true)
	c.publishDegraded(reason)
	retireStore(t)
	slog.Warn("serving without presence: peer lists from registrations and the nodes kept silent, departures recorded once the state can be written",
		"reason", reason, "retryIn", presenceRecheckInterval, "error", err)
	t.reason = reason
	if reason == degradedForbidden {
		c.publishInformerSynced()
	}
	return true
}

// termStore builds a state store for t that reports its writes to t; nil without a cluster.
func (c *Controller) termStore(t *presenceTerm) *StateStore {
	w := c.wiring.Load()
	if w == nil {
		return nil
	}
	store := c.newStateStore(w.client, w.namespace, w.stateName)
	store.SetWriteObserver(func(err error) { t.observeWrite(c.clock.Now(), err) })
	return store
}

// retireStore stops the store of a term that goes degraded: no background retry, counted error or
// warning while presence is off. Caller holds termMu.
func retireStore(t *presenceTerm) {
	if t.store != nil {
		t.store.Stop()
		t.store = nil
	}
}

// attemptStore is the store an attempt runs on: the term's, or a fresh one after a degraded spell.
func (c *Controller) attemptStore(t *presenceTerm) *StateStore {
	c.termMu.Lock()
	defer c.termMu.Unlock()
	if t.store == nil && c.term == t {
		t.store = c.termStore(t)
	}
	return t.store
}

/*
raisePresence makes one attempt to put presence on and reports whether it is on; failing, the
leader is degraded with the reason. Coming out of degraded, the attempt also writes the state back
(Probe): a grant that reads but cannot update would otherwise turn presence on every minute only to
lose it at the next departure.
*/
func (c *Controller) raisePresence(ctx context.Context, t *presenceTerm) bool {
	reason, err := c.presenceReady(ctx, c.attemptStore(t), t.reason != "")

	c.termMu.Lock()
	defer c.termMu.Unlock()
	if c.term != t || ctx.Err() != nil {
		return false
	}
	if reason != "" {
		retireStore(t)
		c.grpcServer.SetDegraded(true)
		c.publishDegraded(reason)
		if reason != t.reason {
			slog.Warn("serving without presence: peer lists from registrations and the nodes kept silent, departures recorded once the state can be written",
				"reason", reason, "retryIn", presenceRecheckInterval, "error", err)
		} else {
			slog.Debug("still without presence", "reason", reason, "error", err)
		}
		t.reason = reason
		return false
	}
	t.forgetWrites()
	// The sources first: LeaderSyncedAt is taken from this call, the start of every lost grace.
	c.grpcServer.SetPresenceSources(t.store, c.podWatcher.Load())
	c.grpcServer.SetDegraded(false)
	c.publishDegraded("")
	if t.reason != "" {
		slog.Info("presence on", "was", t.reason)
	} else {
		slog.Info("presence on")
	}
	t.reason = ""
	// Under termMu, so a demotion cannot slip between the check above and a view it would not clear.
	c.registry.WithSnapshot(func(agents []model.AgentInfo) { c.applyPeers(agents, true) })
	return true
}

// presenceReady waits for the informers, reads the state and, with probe, writes it back; it
// returns the degraded reason, "" when presence can go on.
func (c *Controller) presenceReady(ctx context.Context, store *StateStore, probe bool) (string, error) {
	nw, pw := c.nodeWatcher.Load(), c.podWatcher.Load()
	if nw == nil || pw == nil {
		return degradedUnsynced, errors.New("no node or agent pod informer")
	}
	/* A refused list is not waited out: the standby's informers have been refused all along, and a
	   leader that sat out the timeout would answer Unavailable to the departures of its first 30 s,
	   longer than an agent's grace to retry them. Degraded, it takes them. */
	refused := func() bool { return nw.forbidden() || pw.forbidden() }
	synced := waitSynced(ctx, c.clock, informerSyncTimeout, refused, nw.HasSynced, pw.HasSynced)
	c.publishInformerSynced()
	if !synced {
		if nw.forbidden() || pw.forbidden() {
			return degradedForbidden, errors.New("listing nodes or agent pods is forbidden")
		}
		return degradedUnsynced, errors.New("informers not synced within the timeout")
	}
	// Synced but refused since its last word (M1): the cache is frozen, and presence put back on over
	// it would be dropped again on the next minute, for as long as the grant is gone.
	if refused() {
		return degradedForbidden, errors.New("a synced node or agent pod informer is refused (403) and has heard nothing since")
	}
	if store == nil {
		return degradedStore, errors.New("no state store")
	}

	lctx, cancel := context.WithTimeout(ctx, stateLoadTimeout)
	defer cancel()
	_, err := store.Load(lctx)
	switch {
	case err == nil:
	case errors.Is(err, ErrStateCorrupt):
		// The facts can be rebuilt; refusing would refuse every departure until someone edits it.
		slog.Warn("the controller state cannot be read, going on with an empty one; the next write replaces it",
			"error", err)
	case errors.Is(err, ErrStateForbidden):
		return degradedForbidden, err
	default:
		return degradedStore, err
	}
	if !probe {
		return "", nil
	}
	switch err := store.Probe(lctx); {
	case err == nil:
		return "", nil
	case errors.Is(err, ErrStateForbidden):
		return degradedForbidden, err
	default:
		return degradedStore, err
	}
}

// storePendingDepartures writes the departures acknowledged without presence; on failure they stay
// pending, on the Lease too, for the next minute or the next leader.
func (c *Controller) storePendingDepartures(ctx context.Context, t *presenceTerm) {
	c.termMu.Lock()
	store := t.store
	c.termMu.Unlock()
	if store == nil {
		return
	}
	if err := c.recordPendingDepartures(ctx, store); err != nil {
		slog.Warn("the departures acknowledged without presence are not recorded yet, retrying", "error", err)
	}
}

// collectDepartures drops the facts of pods that no longer exist.
func (c *Controller) collectDepartures(ctx context.Context, t *presenceTerm) {
	pw := c.podWatcher.Load()
	if pw == nil || t.store == nil || ctx.Err() != nil {
		return
	}
	live, synced := pw.LiveUIDs()
	if n := t.store.GCDeparted(live, synced, c.grpcServer.now()); n > 0 {
		slog.Info("dropping the departures of gone agent pods", "count", n)
	}
}

/*
demote is OnStoppedLeading. The lease is gone already: the store stops first, so nothing it still
has in flight writes on its own, counts an error or reports to the term after the series are gone;
then leadership (the series go with it), the term, and presence and the degraded flag (a replica
elected again must not acknowledge departures without a record in its next sync window).
*/
func (c *Controller) demote() {
	c.termMu.Lock()
	t := c.term
	c.term = nil
	var store *StateStore
	if t != nil {
		store = t.store
	}
	c.termMu.Unlock()

	if store != nil {
		store.Stop()
	}
	c.SetLeader(false)
	if t != nil {
		t.cancel()
		select {
		case <-t.done:
		case <-time.After(c.termStopWait):
			slog.Warn("the leader's presence term did not stop in time", "wait", c.termStopWait)
		}
	}
	c.grpcServer.SetPresenceSources(nil, nil)
	c.grpcServer.SetDegraded(false)
}

// leaderStore is the current term's state store, nil on a standby.
func (c *Controller) leaderStore() *StateStore {
	c.termMu.Lock()
	defer c.termMu.Unlock()
	if c.term == nil {
		return nil
	}
	return c.term.store
}

/*
stepDown is the SIGTERM path: departures are still taken for stepDownWindow, then no more coalesced
writes, then the queue is written. With an election, a departure that names its pod goes to the next
leader from then on, after the ones being recorded
have returned: the caller releases the lease only after this (client-go hands it back inside renew,
before OnStoppedLeading could write anything), and a fact written after the release could be missed
by a new leader that read the state already. Without one there is no other leader to send it to, and
departures are recorded until the process exits.
*/
func (c *Controller) stepDown(election bool) {
	/* A reboot of the leader's own node stops its agent with it, and that agent's Deregister lands
	   after this SIGTERM. Turned away, it may find no leader before its node is gone, and the next
	   leader would read the node lost. So the departures are still taken for a moment: recorded in
	   the state, or degraded kept on the Lease, before the hand-back either way. */
	if election && c.IsLeader() {
		time.Sleep(c.stepDownWindow)
	}
	if store := c.leaderStore(); store != nil {
		store.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), stateShutdownFlushTimeout)
		defer cancel()
		if err := store.Flush(ctx); err != nil {
			slog.Warn("the controller state was not written before shutdown", "error", err)
		}
	}
	if !election {
		return
	}
	select {
	case <-c.grpcServer.closeDepartures():
	case <-time.After(stateShutdownFlushTimeout):
		slog.Warn("departures still being recorded when the lease is handed back")
	}
	if ks := c.keptStore.Load(); ks != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stateShutdownFlushTimeout)
		defer cancel()
		if !ks.flush(ctx) {
			slog.Warn("the kept peers were not written to the lease before shutdown")
		}
	}
}

// waitSynced waits until every synced reports true, stop (nil: never) reports true, timeout on clk
// passes or ctx is done, and reports whether they all synced.
func waitSynced(ctx context.Context, clk clock.Clock, timeout time.Duration, stop func() bool, synced ...func() bool) bool {
	all := func() bool {
		for _, s := range synced {
			if !s() {
				return false
			}
		}
		return true
	}
	if all() {
		return true
	}
	if stop != nil && stop() {
		return false
	}
	deadline := clk.NewTimer(timeout)
	defer deadline.Stop()
	poll := time.NewTicker(syncPollInterval)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C():
			return all()
		case <-poll.C:
			if all() {
				return true
			}
			if stop != nil && stop() {
				return false
			}
		}
	}
}

/*
listAccess remembers whether an informer's last list or watch was refused and whether it has heard
anything (a list or an event) since, which tells a missing grant from a slow apiserver once the sync
wait runs out, and a grant revoked under a synced informer from one that came back (T4.13 M1). The
order is a sequence, not a clock: a refusal and an event may land in the same instant.
*/
type listAccess struct {
	seq, refusedAt, heardAt atomic.Int64
}

func (a *listAccess) observe(ctx context.Context, r *cache.Reflector, err error) {
	a.note(err)
	cache.DefaultWatchErrorHandler(ctx, r, err)
}

// note takes a list or watch error: a refusal, or any other error, which ends the refusal's word.
func (a *listAccess) note(err error) {
	if apierrors.IsForbidden(err) {
		a.refusedAt.Store(a.seq.Add(1))
	} else {
		a.refusedAt.Store(0)
	}
}

// heard takes a list or an event delivered to the handler.
func (a *listAccess) heard() { a.heardAt.Store(a.seq.Add(1)) }

// forbidden: the last error was a refusal and nothing was heard since.
func (a *listAccess) forbidden() bool {
	r := a.refusedAt.Load()
	return r != 0 && a.heardAt.Load() < r
}
