package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// StateKey is the one key of the state ConfigMap the controller owns; other keys are left alone.
const StateKey = "state.json"

const (
	stateVersion = 1

	stateCoalesceWindow = 100 * time.Millisecond
	// stateRetryDelay paces a background write that failed; the queue is kept meanwhile.
	stateRetryDelay   = 2 * time.Second
	stateWriteTimeout = 10 * time.Second
	// stateWriteAttempts bounds the optimistic-concurrency loop: each conflict re-reads the object.
	stateWriteAttempts = 5

	// maxStateBytes stays under the apiserver's 1 MiB ConfigMap limit, so an oversized state fails
	// here with a clear error instead of an endless rejection loop.
	maxStateBytes = 900 << 10

	// departedGCMinAge spares a fact recorded a moment ago: its pod may not have reached the pod
	// watcher yet.
	departedGCMinAge = time.Minute
)

// Store errors, wrapped around the apiserver's error where there is one.
var (
	ErrStateForbidden = errors.New("state ConfigMap: access forbidden")
	ErrStateNotFound  = errors.New("state ConfigMap: not found")
	ErrStateConflict  = errors.New("state ConfigMap: update conflicts outlasted the retries")
	ErrStateVersion   = errors.New("state ConfigMap: written by a newer controller, refusing to overwrite it")
	ErrStateCorrupt   = errors.New("state ConfigMap: not a state document; the next write replaces it")
	ErrStateTooLarge  = errors.New("state ConfigMap: state exceeds the size limit")
)

// DepartedFact records that the pod with this UID left with an acknowledged Deregister.
type DepartedFact struct {
	Node string    `json:"node"`
	At   time.Time `json:"at"`
}

/*
ExternalFact is one external agent of the registry: what a leader that never saw it register lists it
with, and when it was last seen registered (refreshed hourly, so a lost agent's lost time survives a
failover to within that). Removed is when it was explicitly removed.
*/
type ExternalFact struct {
	Node     string            `json:"node"`
	Zone     string            `json:"zone,omitempty"`
	Address  string            `json:"address"`
	Ports    map[string]int    `json:"ports,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	Removed  time.Time         `json:"removed,omitzero"`
	LastSeen time.Time         `json:"lastSeen,omitzero"`
}

// The keys of ExternalFact.Ports.
const (
	externalHTTPPort    = "http"
	externalUDPPort     = "udp"
	externalMetricsPort = "metrics"
)

func (f *ExternalFact) clone() ExternalFact {
	c := *f
	c.Ports = maps.Clone(f.Ports)
	c.Labels = maps.Clone(f.Labels)
	return c
}

// The orders a cordon can be stored with (CordonFact.Order).
const (
	// cordonBefore: the node was Ready and its agent not lost when the leader saw the cordon.
	cordonBefore = "before"
	// cordonAfter: the node was already down when it was cordoned.
	cordonAfter = "after"
	// cordonAssumed: the leader first saw the node already cordoned and NotReady, with nothing stored.
	cordonAssumed = "assumed"
)

// CordonFact is the order in which the leader saw a node's cordon and its trouble, kept until the
// cordon is lifted or the node goes. The order never changes while the node stays cordoned.
type CordonFact struct {
	Seen  time.Time `json:"seen"`
	Order string    `json:"order"`
}

// ordered is a cordon placed for maintenance: before the trouble, or assumed so.
func (f CordonFact) ordered() bool { return f.Order == cordonBefore || f.Order == cordonAssumed }

// State is the document under StateKey.
type State struct {
	Version  int                     `json:"version"`
	Departed map[string]DepartedFact `json:"departed"`
	External map[string]ExternalFact `json:"external"`
	// Cordon is by node name; absent in a state written before 3.0's maintenance order.
	Cordon map[string]CordonFact `json:"cordon,omitempty"`
}

func emptyState() State {
	return State{Version: stateVersion, Departed: map[string]DepartedFact{}, External: map[string]ExternalFact{}}
}

func (st *State) clone() State {
	c := State{
		Version:  st.Version,
		Departed: maps.Clone(st.Departed),
		External: make(map[string]ExternalFact, len(st.External)),
		Cordon:   maps.Clone(st.Cordon),
	}
	if c.Departed == nil {
		c.Departed = map[string]DepartedFact{}
	}
	for id, f := range st.External {
		c.External[id] = f.clone()
	}
	return c
}

// stateOp is one mutation. Ops are replayed in order onto whatever the apiserver holds when a
// write conflicts, so a concurrent writer's facts survive and a deletion stays a deletion.
type stateOp func(*State)

/*
StateStore keeps the facts the apiserver cannot give back in a ConfigMap the chart creates: the pod
UIDs that left with an acknowledged Deregister, and the external agents. Departures and external
removals are written before RecordDeparture and RecordExternalRemoval return, because the Deregister
ACK is the promise that the fact survives a leader change; every other mutation is coalesced over
stateCoalesceWindow.
*/
type StateStore struct {
	client    kubernetes.Interface
	namespace string
	name      string
	errs      *prometheus.CounterVec
	backoff   wait.Backoff
	afterFunc func(time.Duration, func()) func() bool

	// writing serializes Load and the writes, so one apiserver round trip at a time owns cm. A channel,
	// not a mutex: a Deregister must give up when its deadline passes behind a slow background write.
	writing chan struct{}

	mu      sync.Mutex
	state   State             // last written or read state with pending applied: what readers see
	pending []stateOp         // applied to state, not yet written
	cm      *corev1.ConfigMap // last object seen, nil until read; its resourceVersion guards the next update
	disarm  func() bool
	stopped bool
	// refused is set once a newer controller's state was seen: no write, no retry until a Load.
	refused bool
	// onWrite hears the result of every write attempt; see SetWriteObserver.
	onWrite func(error)
}

// NewStateStore reads nothing yet; see Load. errs is the op-labelled error counter, whose read and
// write series appear here.
func NewStateStore(client kubernetes.Interface, namespace, name string, errs *prometheus.CounterVec) *StateStore {
	errs.WithLabelValues("read")
	errs.WithLabelValues("write")
	return &StateStore{
		client:    client,
		namespace: namespace,
		name:      name,
		errs:      errs,
		backoff:   wait.Backoff{Steps: stateWriteAttempts, Duration: 10 * time.Millisecond, Factor: 1, Jitter: 0.1},
		afterFunc: func(d time.Duration, fn func()) func() bool { return time.AfterFunc(d, fn).Stop },
		writing:   make(chan struct{}, 1),
		state:     emptyState(),
	}
}

func (s *StateStore) lockWrite(ctx context.Context) error {
	select {
	case s.writing <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("state ConfigMap %s/%s: waiting for the write in flight: %w", s.namespace, s.name, ctx.Err())
	}
}

func (s *StateStore) unlockWrite() { <-s.writing }

/*
Load reads the state. A ConfigMap without the key is an empty state; a missing ConfigMap is
ErrStateNotFound. A state written by a newer controller is ErrStateVersion and is never overwritten;
a key that is no state document is ErrStateCorrupt, and the next write replaces it. Changes made
before Load stay queued and are written on top of what it read; a Load that no longer finds a newer
version lifts the refusal.
*/
func (s *StateStore) Load(ctx context.Context) (State, error) {
	if err := s.lockWrite(ctx); err != nil {
		return emptyState(), err
	}
	defer s.unlockWrite()

	cm, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
	if err != nil {
		s.mu.Lock()
		s.countErrorLocked("read")
		s.mu.Unlock()
		return emptyState(), s.classify(err)
	}
	base, perr := parseState(cm)

	s.mu.Lock()
	s.cm = cm
	s.state = base
	for _, op := range s.pending {
		op(&s.state)
	}
	s.refused = errors.Is(perr, ErrStateVersion)
	if len(s.pending) > 0 {
		s.armLocked(stateCoalesceWindow)
	}
	if perr != nil {
		s.countErrorLocked("read")
	}
	snap := s.state.clone()
	s.mu.Unlock()
	return snap, perr
}

// Snapshot returns the state as this leader sees it, queued changes included, as a copy.
func (s *StateStore) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.clone()
}

func (s *StateStore) Departure(uid string) (DepartedFact, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.state.Departed[uid]
	return f, ok
}

// RecordDeparture writes the fact, with everything queued before it, and returns once the apiserver
// accepted the update. On error the fact stays queued and a background retry is armed, so it lands
// even if the agent gives up.
func (s *StateStore) RecordDeparture(ctx context.Context, uid string, fact DepartedFact) error {
	if uid == "" {
		return errors.New("state store: a departure needs the pod UID")
	}
	s.mu.Lock()
	s.applyLocked(func(st *State) { st.Departed[uid] = fact })
	s.mu.Unlock()
	return s.Flush(ctx)
}

/*
RecordDepartures writes several facts in one update, as RecordDeparture does one: the departures a
leader acknowledged while it could not write. A fact already stored for the pod that is not older
stays.
*/
func (s *StateStore) RecordDepartures(ctx context.Context, facts map[string]DepartedFact) error {
	s.mu.Lock()
	for uid, fact := range facts {
		if uid == "" {
			continue
		}
		s.applyLocked(func(st *State) {
			if cur, ok := st.Departed[uid]; !ok || cur.At.Before(fact.At) {
				st.Departed[uid] = fact
			}
		})
	}
	s.mu.Unlock()
	return s.Flush(ctx)
}

/*
ClearDeparture drops the fact of uid, as a registration of the same pod does. Coalesced. Queued even
when this view has no such fact: another writer (an old leader still flushing) may have stored one
since the last read, and the resourceVersion-guarded write replays the delete onto what is stored.
*/
func (s *StateStore) ClearDeparture(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueLocked(func(st *State) { delete(st.Departed, uid) })
}

// External returns the fact of the external agent id, as a copy.
func (s *StateStore) External(id string) (ExternalFact, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.state.External[id]
	return f.clone(), ok
}

// PutExternal is coalesced, and skipped when this view already holds the same fact: an external agent
// re-registers on every reconnect.
func (s *StateStore) PutExternal(id string, fact ExternalFact) { //nolint:gocritic // hugeParam: the store keeps its own copy of what it is given
	fact = fact.clone()
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.state.External[id]; ok && reflect.DeepEqual(cur, fact) {
		return
	}
	s.queueLocked(func(st *State) { st.External[id] = fact })
}

/*
RefreshExternal is PutExternal for what the leader writes on its own about a registered agent: it
lifts only a removal older than registered, when the registration arrived, whether this view holds
the removal or another writer stored it since. A registration sent before the Deregister is a leaving
agent's and runs out on its own; a zero registered lifts nothing.
*/
func (s *StateStore) RefreshExternal(id string, fact ExternalFact, registered time.Time) { //nolint:gocritic // hugeParam: as PutExternal
	fact = fact.clone()
	keeps := func(cur ExternalFact) bool { return !cur.Removed.IsZero() && !cur.Removed.Before(registered) }
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.state.External[id]; ok && (keeps(cur) || reflect.DeepEqual(cur, fact)) {
		return
	}
	s.queueLocked(func(st *State) {
		if cur, ok := st.External[id]; ok && keeps(cur) {
			return
		}
		st.External[id] = fact
	})
}

// RecordExternalRemoval writes an external agent's fact with its removal before it returns, like
// RecordDeparture: the external Deregister's ACK is the same promise.
func (s *StateStore) RecordExternalRemoval(ctx context.Context, id string, fact ExternalFact) error { //nolint:gocritic // hugeParam: as PutExternal
	if fact.Removed.IsZero() {
		return errors.New("state store: an external removal needs its time")
	}
	fact = fact.clone()
	s.mu.Lock()
	s.applyLocked(func(st *State) { st.External[id] = fact })
	s.mu.Unlock()
	return s.Flush(ctx)
}

// PutCordon stores a node's cordon order; coalesced, and never over a stored one (the order does not
// upgrade).
func (s *StateStore) PutCordon(node string, fact CordonFact) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Cordon[node]; ok {
		return
	}
	s.queueLocked(func(st *State) {
		if _, ok := st.Cordon[node]; ok {
			return
		}
		if st.Cordon == nil {
			st.Cordon = map[string]CordonFact{}
		}
		st.Cordon[node] = fact
	})
}

// DropCordon forgets a node's cordon order, at the uncordon or with the node; coalesced.
func (s *StateStore) DropCordon(node string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Cordon[node]; !ok {
		return
	}
	s.queueLocked(func(st *State) { delete(st.Cordon, node) })
}

// DeleteExternal is queued unconditionally, like ClearDeparture.
func (s *StateStore) DeleteExternal(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueLocked(func(st *State) { delete(st.External, id) })
}

/*
GCDeparted drops the departures whose pod object is gone, and returns how many it dropped. live is
the UID set of every agent pod object and synced whether the pod watcher had its initial list when
the set was taken: before that the set is partial and nothing is dropped, or a leader start would
wipe every fact. A fact younger than departedGCMinAge is kept. Coalesced.
*/
func (s *StateStore) GCDeparted(live map[string]struct{}, synced bool, now time.Time) int {
	if !synced {
		return 0
	}
	live = maps.Clone(live)
	cutoff := now.Add(-departedGCMinAge)
	gone := func(uid string, f DepartedFact) bool {
		_, ok := live[uid]
		return !ok && f.At.Before(cutoff)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for uid, f := range s.state.Departed {
		if gone(uid, f) {
			n++
		}
	}
	if n > 0 {
		s.queueLocked(func(st *State) { maps.DeleteFunc(st.Departed, gone) })
	}
	return n
}

/*
Flush writes everything queued and returns once the apiserver accepted it. It is the shutdown path
too: it writes after Stop. A failure keeps the queue and, unless stopped or refused, arms a retry
after stateRetryDelay.
*/
func (s *StateStore) Flush(ctx context.Context) error {
	if err := s.lockWrite(ctx); err != nil {
		s.mu.Lock()
		s.armLocked(stateRetryDelay)
		s.mu.Unlock()
		return err
	}
	defer s.unlockWrite()

	s.mu.Lock()
	if s.refused {
		s.mu.Unlock()
		return fmt.Errorf("%w: not writing until the state is loaded again", ErrStateVersion)
	}
	ops := s.pending
	s.pending = nil
	cm := s.cm
	s.mu.Unlock()
	if len(ops) == 0 {
		return nil
	}

	written, updated, err := s.write(ctx, cm, ops)
	err = s.settle(ops, written, updated, err)
	s.reportWrite(err)
	return err
}

// settle takes a write's result into the view: written state on success, the ops back in the queue
// and a retry armed on failure. It returns the error as Flush does.
func (s *StateStore) settle(ops []stateOp, written State, updated *corev1.ConfigMap, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		// Kept in order ahead of what arrived meanwhile; the ops are idempotent.
		s.pending = append(ops, s.pending...)
		if apierrors.IsConflict(err) {
			s.cm = nil
		}
		s.countErrorLocked("write")
		if errors.Is(err, ErrStateVersion) {
			// Retrying cannot help: only a Load (a leader start) looks again.
			s.refused = true
			slog.Warn("the controller state was written by a newer controller; not writing it until it is loaded again",
				"configmap", s.namespace+"/"+s.name, "error", err)
			return err
		}
		s.armLocked(stateRetryDelay)
		return s.classify(err)
	}
	s.cm = updated
	s.state = written
	for _, op := range s.pending {
		op(&s.state)
	}
	return nil
}

/*
Probe writes the stored object back unchanged, under its resourceVersion (re-read on a conflict): a
grant that reads the state but cannot update it is refused here (ErrStateForbidden) instead of at
the next departure. A failure is counted, but arms no retry and is not reported to the observer.
*/
func (s *StateStore) Probe(ctx context.Context) error {
	if err := s.lockWrite(ctx); err != nil {
		return err
	}
	defer s.unlockWrite()

	s.mu.Lock()
	if s.refused {
		s.mu.Unlock()
		return fmt.Errorf("%w: not writing until the state is loaded again", ErrStateVersion)
	}
	cm := s.cm
	s.mu.Unlock()

	var updated *corev1.ConfigMap
	err := retry.RetryOnConflict(s.backoff, func() error {
		if cm == nil {
			got, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			cm = got
		}
		if _, err := parseState(cm); errors.Is(err, ErrStateVersion) {
			return err
		}
		out, err := s.client.CoreV1().ConfigMaps(s.namespace).Update(ctx, cm.DeepCopy(), metav1.UpdateOptions{})
		if err != nil {
			if apierrors.IsConflict(err) {
				cm = nil
			}
			return err
		}
		updated = out
		return nil
	})

	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if apierrors.IsConflict(err) {
			s.cm = nil
		}
		s.countErrorLocked("write")
		if errors.Is(err, ErrStateVersion) {
			s.refused = true
			return err
		}
		return s.classify(err)
	}
	s.cm = updated
	return nil
}

/*
SetWriteObserver gives fn the result of every write attempt from now on, as Flush returns it: nil,
or an error that says a refusal (ErrStateForbidden, ErrStateVersion) from a passing failure. A
stopped store reports nothing. fn runs without the store's lock, on the writing goroutine.
*/
func (s *StateStore) SetWriteObserver(fn func(error)) {
	s.mu.Lock()
	s.onWrite = fn
	s.mu.Unlock()
}

func (s *StateStore) reportWrite(err error) {
	s.mu.Lock()
	fn := s.onWrite
	if s.stopped {
		fn = nil
	}
	s.mu.Unlock()
	if fn != nil {
		fn(err)
	}
}

// countErrorLocked counts a failed read or write, unless the store was stopped: its term is over,
// and the series belong to the leader.
func (s *StateStore) countErrorLocked(op string) {
	if !s.stopped {
		s.errs.WithLabelValues(op).Inc()
	}
}

// Stop disarms the coalescing window and stops counting and reporting. Queued changes stay; Flush
// still writes them.
func (s *StateStore) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if s.disarm != nil {
		s.disarm()
		s.disarm = nil
	}
}

func (s *StateStore) queueLocked(op stateOp) {
	s.applyLocked(op)
	s.armLocked(stateCoalesceWindow)
}

func (s *StateStore) applyLocked(op stateOp) {
	op(&s.state)
	s.pending = append(s.pending, op)
}

func (s *StateStore) armLocked(d time.Duration) {
	if s.stopped || s.refused || s.disarm != nil {
		return
	}
	s.disarm = s.afterFunc(d, s.flushWindow)
}

func (s *StateStore) flushWindow() {
	s.mu.Lock()
	s.disarm = nil
	stopped := s.stopped
	s.mu.Unlock()
	if stopped {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateWriteTimeout)
	defer cancel()
	if err := s.Flush(ctx); err != nil && !errors.Is(err, ErrStateVersion) {
		slog.Warn("writing the controller state failed, retrying", "configmap", s.namespace+"/"+s.name,
			"retryIn", stateRetryDelay, "error", err)
	}
}

// write replays ops onto the stored state and updates the object under its resourceVersion,
// re-reading it on every conflict. cm is the last object seen, nil to read it first.
func (s *StateStore) write(ctx context.Context, cm *corev1.ConfigMap, ops []stateOp) (State, *corev1.ConfigMap, error) {
	var (
		written State
		updated *corev1.ConfigMap
	)
	err := retry.RetryOnConflict(s.backoff, func() error {
		if cm == nil {
			got, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			cm = got
		}
		base, err := parseState(cm)
		switch {
		case errors.Is(err, ErrStateVersion):
			return err
		case err != nil:
			slog.Warn("replacing the controller state, it cannot be read", "configmap", s.namespace+"/"+s.name, "error", err)
		}
		for _, op := range ops {
			op(&base)
		}
		payload, err := json.Marshal(&base)
		if err != nil {
			return err
		}
		if size := configMapSize(cm, string(payload)); size > maxStateBytes {
			return fmt.Errorf("%w: %d bytes, limit %d", ErrStateTooLarge, size, maxStateBytes)
		}

		next := cm.DeepCopy()
		if next.Data == nil {
			next.Data = map[string]string{}
		}
		next.Data[StateKey] = string(payload)
		out, err := s.client.CoreV1().ConfigMaps(s.namespace).Update(ctx, next, metav1.UpdateOptions{})
		if err != nil {
			if apierrors.IsConflict(err) {
				cm = nil
			}
			return err
		}
		written, updated = base, out
		return nil
	})
	return written, updated, err
}

// configMapSize is the object's data as the apiserver counts it against its limit, with payload
// under StateKey.
func configMapSize(cm *corev1.ConfigMap, payload string) int {
	size := len(StateKey) + len(payload)
	for k, v := range cm.Data {
		if k != StateKey {
			size += len(k) + len(v)
		}
	}
	for k, v := range cm.BinaryData {
		size += len(k) + len(v)
	}
	return size
}

// parseState decodes the object's state. A corrupt document yields an empty state with the error,
// so a write can replace it; a newer version yields the error alone.
func parseState(cm *corev1.ConfigMap) (State, error) {
	raw, ok := cm.Data[StateKey]
	if !ok || strings.TrimSpace(raw) == "" {
		return emptyState(), nil
	}
	var st State
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return emptyState(), fmt.Errorf("%w: %w", ErrStateCorrupt, err)
	}
	switch {
	case st.Version > stateVersion:
		return emptyState(), fmt.Errorf("%w: version %d, this controller knows %d", ErrStateVersion, st.Version, stateVersion)
	case st.Version < 1:
		return emptyState(), fmt.Errorf("%w: version %d", ErrStateCorrupt, st.Version)
	}
	return st.clone(), nil
}

func (s *StateStore) classify(err error) error {
	switch {
	case errors.Is(err, ErrStateVersion), errors.Is(err, ErrStateTooLarge):
		return err
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %w", ErrStateForbidden, err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %w", ErrStateNotFound, err)
	case apierrors.IsConflict(err):
		return fmt.Errorf("%w: %w", ErrStateConflict, err)
	default:
		return fmt.Errorf("state ConfigMap %s/%s: %w", s.namespace, s.name, err)
	}
}
