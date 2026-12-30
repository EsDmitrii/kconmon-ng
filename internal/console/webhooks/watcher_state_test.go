package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// fakeStateStore is the database every replica shares: one advisory lock (try-lock, as
// pg_try_advisory_lock) and one state row.
type fakeStateStore struct {
	lock sync.Mutex

	mu      sync.Mutex
	row     json.RawMessage
	loadErr error
	saveErr error
	saves   int
}

func (f *fakeStateStore) WithAdvisoryLock(ctx context.Context, key int64, fn func(context.Context) error) (bool, error) {
	if key != AlertWatcherLockKey {
		return false, errors.New("unexpected lock key")
	}
	if !f.lock.TryLock() {
		return false, nil
	}
	defer f.lock.Unlock()
	return true, fn(ctx)
}

func (f *fakeStateStore) LoadAlertWatcherState(context.Context) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	return append(json.RawMessage(nil), f.row...), nil
}

func (f *fakeStateStore) SaveAlertWatcherState(_ context.Context, state json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return f.saveErr
	}
	f.row = append(json.RawMessage(nil), state...)
	f.saves++
	return nil
}

func (f *fakeStateStore) set(fn func(*fakeStateStore)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// liveSource is Prometheus as every replica sees it: whatever the test last set.
type liveSource struct {
	mu    sync.Mutex
	body  json.RawMessage
	calls int
}

func (l *liveSource) Alerts(context.Context) (json.RawMessage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.body, nil
}

func (l *liveSource) show(body json.RawMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.body = body
}

// newReplica is one console process: its own watcher and notifier on the shared store.
func newReplica(t *testing.T, src AlertSource, st AlertStateStore, mt MaintenanceSource) (*AlertWatcher, *fakeAlertNotifier) {
	t.Helper()
	n := &fakeAlertNotifier{}
	w, err := NewAlertWatcher(AlertWatcherDeps{
		Alerts: src, Notifier: n, Maintenance: mt, Interval: 30 * time.Second, State: st,
	})
	if err != nil {
		t.Fatalf("NewAlertWatcher: %v", err)
	}
	w.now = func() time.Time { return testNow }
	return w, n
}

func countEvents(event string, ns ...*fakeAlertNotifier) int {
	c := 0
	for _, n := range ns {
		for _, s := range n.recorded() {
			if s.event == event {
				c++
			}
		}
	}
	return c
}

// Two replicas poll the same Prometheus: each edge is posted once between them.
func TestAlertWatcherTwoReplicasPostEachEdgeOnce(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	a, na := newReplica(t, src, st, nil)
	b, nb := newReplica(t, src, st, nil)

	a.tick(ctx)
	b.tick(ctx)
	src.show(promBody(t, managedAlert(testRuleID, "EdgePairLoss", nil)))
	a.tick(ctx)
	b.tick(ctx)
	a.tick(ctx)
	src.show(promBody(t))
	b.tick(ctx)
	a.tick(ctx)
	b.tick(ctx)

	if f, r := countEvents(store.WebhookEventAlertFired, na, nb), countEvents(store.WebhookEventAlertResolved, na, nb); f != 1 || r != 1 {
		t.Fatalf("fired %d, resolved %d across two replicas, want 1 and 1: a=%+v b=%+v", f, r, na.recorded(), nb.recorded())
	}
	if got := nb.recorded(); len(got) != 1 || got[0].event != store.WebhookEventAlertResolved || got[0].alert.RuleID != testRuleID {
		t.Errorf("replica b = %+v, want the resolve of the alert replica a posted", got)
	}
}

// The same with both replicas polling at once, round after round.
func TestAlertWatcherTwoReplicasPollingConcurrentlyPostEachEdgeOnce(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	a, na := newReplica(t, src, st, nil)
	b, nb := newReplica(t, src, st, nil)
	both := func() {
		var wg sync.WaitGroup
		for _, w := range []*AlertWatcher{a, b} {
			wg.Go(func() { w.tick(ctx) })
		}
		wg.Wait()
		a.tick(ctx) // at least one poll per round sees the change
	}
	alerts := []promAlert{managedAlert(testRuleID, "EdgePairLoss", nil), managedAlert(testOtherRuleID, "NodeAgentMissing", nil)}
	both()
	for round := range 6 {
		src.show(promBody(t, alerts[:round%3]...))
		both()
	}
	// Rounds show 0, 1, 2, 0, 1, 2 alerts after the empty baseline: four starts, two ends.
	if f, r := countEvents(store.WebhookEventAlertFired, na, nb), countEvents(store.WebhookEventAlertResolved, na, nb); f != 4 || r != 2 {
		t.Fatalf("fired %d, resolved %d, want 4 and 2: a=%d b=%d", f, r, len(na.recorded()), len(nb.recorded()))
	}
}

// A FIRING posted before a restart is resolved by the next process, and not posted again.
func TestAlertWatcherRestartBetweenEdgesKeepsTheFiringSet(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	first, n1 := newReplica(t, src, st, nil)
	first.tick(ctx)
	src.show(promBody(t, managedAlert(testRuleID, "NodeAgentMissing", nil)))
	first.tick(ctx)
	if got := n1.recorded(); len(got) != 1 || got[0].event != store.WebhookEventAlertFired {
		t.Fatalf("before the restart: %+v, want one alert.fired", got)
	}

	second, n2 := newReplica(t, src, st, nil)
	second.tick(ctx)
	if got := n2.recorded(); len(got) != 0 {
		t.Fatalf("after the restart, still firing: %+v, want nothing", got)
	}
	src.show(promBody(t))
	second.tick(ctx)
	got := n2.recorded()
	if len(got) != 1 || got[0].event != store.WebhookEventAlertResolved || got[0].alert.RuleID != testRuleID ||
		!got[0].alert.FiredAt.Equal(testActiveAt) || got[0].alert.ResolvedAt == nil {
		t.Fatalf("after the restart, resolved: %+v, want one alert.resolved of the alert posted before", got)
	}
}

// An alert that starts while no console runs (the pod rescheduled off the failing node) is posted by
// the next process, and its resolve follows.
func TestAlertWatcherRestartDeliversTheFiringItMissed(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	first, _ := newReplica(t, src, st, nil)
	first.tick(ctx)

	src.show(promBody(t, managedAlert(testRuleID, "NodeAgentMissing", nil)))
	second, n := newReplica(t, src, st, nil)
	second.tick(ctx)
	src.show(promBody(t))
	second.tick(ctx)
	got := n.recorded()
	if len(got) != 2 || got[0].event != store.WebhookEventAlertFired || got[1].event != store.WebhookEventAlertResolved {
		t.Fatalf("got %+v, want alert.fired then alert.resolved", got)
	}
}

// The first poll ever (no saved state, as right after the upgrade) is still a silent baseline.
func TestAlertWatcherFirstPollWithoutStateIsABaseline(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t, managedAlert(testRuleID, "NodeAgentMissing", nil))}
	st := &fakeStateStore{}
	w, n := newReplica(t, src, st, nil)
	w.tick(ctx)
	w.tick(ctx)
	if got := n.recorded(); len(got) != 0 {
		t.Fatalf("got %+v, want nothing for an alert firing before the first poll", got)
	}
	if st.saves != 1 {
		t.Errorf("saves = %d, want 1: the baseline, and nothing while the set is unchanged", st.saves)
	}
}

// A replica that does not get the lock does not poll: the holder does.
func TestAlertWatcherSkipsThePollWhileAnotherReplicaHoldsTheLock(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	w, n := newReplica(t, src, st, nil)
	w.tick(ctx)
	src.show(promBody(t, managedAlert(testRuleID, "NodeAgentMissing", nil)))
	st.lock.Lock()
	w.tick(ctx)
	st.lock.Unlock()
	if src.calls != 1 || len(n.recorded()) != 0 {
		t.Fatalf("polled %d times, delivered %+v, want the locked tick to do nothing", src.calls, n.recorded())
	}
	w.tick(ctx)
	if len(n.recorded()) != 1 {
		t.Fatalf("after the lock is free: %+v, want one alert.fired", n.recorded())
	}
}

// A failed save keeps this process ahead of the row, so it does not post the edge again; a failed
// read delivers nothing.
func TestAlertWatcherStateStoreFailures(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	w, n := newReplica(t, src, st, nil)
	w.tick(ctx)

	st.set(func(f *fakeStateStore) { f.saveErr = errors.New("db down") })
	src.show(promBody(t, managedAlert(testRuleID, "NodeAgentMissing", nil)))
	w.tick(ctx)
	w.tick(ctx)
	if got := n.recorded(); len(got) != 1 {
		t.Fatalf("with saves failing: %+v, want one alert.fired, not one per poll", got)
	}
	st.set(func(f *fakeStateStore) { f.saveErr = nil })
	w.tick(ctx)
	other, no := newReplica(t, src, st, nil)
	other.tick(ctx)
	if got := no.recorded(); len(got) != 0 {
		t.Fatalf("a replica after the save recovered: %+v, want nothing", got)
	}

	st.set(func(f *fakeStateStore) { f.loadErr = errors.New("db down") })
	src.show(promBody(t))
	calls := src.calls
	w.tick(ctx)
	if src.calls != calls || len(n.recorded()) != 1 {
		t.Fatalf("with reads failing: polled %d, delivered %+v, want no poll", src.calls-calls, n.recorded())
	}
}

// An edge a maintenance window held stays held across a restart and is posted when the window
// closes on the still-firing alert.
func TestAlertWatcherHeldEdgeSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	st := &fakeStateStore{}
	mt := &fakeMaintenance{windows: []store.MaintenanceWindow{windowAround("n1")}}
	first, n1 := newReplica(t, src, st, mt)
	first.tick(ctx)
	src.show(promBody(t, pairAlert()))
	first.tick(ctx)
	if got := n1.recorded(); len(got) != 0 {
		t.Fatalf("inside the window: %+v", got)
	}

	second, n2 := newReplica(t, src, st, mt)
	second.tick(ctx)
	if got := n2.recorded(); len(got) != 0 {
		t.Fatalf("after the restart, inside the window: %+v", got)
	}
	second.now = func() time.Time { return testNow.Add(2 * time.Hour) }
	second.tick(ctx)
	second.tick(ctx)
	if got := n2.recorded(); len(got) != 1 || got[0].event != store.WebhookEventAlertFired {
		t.Fatalf("after the window: %+v, want exactly one alert.fired", got)
	}
}

// A row of an unknown shape is no state: a fresh baseline, then normal service.
func TestAlertWatcherUnreadableStateTakesABaseline(t *testing.T) {
	ctx := context.Background()
	src := &liveSource{body: promBody(t, managedAlert(testRuleID, "NodeAgentMissing", nil))}
	st := &fakeStateStore{row: json.RawMessage(`{"v":99}`)}
	w, n := newReplica(t, src, st, nil)
	w.tick(ctx)
	if got := n.recorded(); len(got) != 0 {
		t.Fatalf("got %+v, want a silent baseline", got)
	}
	var saved watcherState
	if err := json.Unmarshal(st.row, &saved); err != nil || saved.V != alertWatcherStateVersion || len(saved.Firing) != 1 {
		t.Fatalf("saved %s (%v), want version %d with the firing alert", st.row, err, alertWatcherStateVersion)
	}
}
