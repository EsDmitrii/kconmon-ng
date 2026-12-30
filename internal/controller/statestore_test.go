package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testStateName = "kc-controller-state"

var configMapsResource = schema.GroupResource{Resource: "configmaps"}

// fakeTimers stands in for time.AfterFunc: nothing fires until the test says so.
type fakeTimers struct {
	mu      sync.Mutex
	pending []func()
	delays  []time.Duration
}

func (f *fakeTimers) afterFunc(d time.Duration, fn func()) func() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delays = append(f.delays, d)
	i := len(f.pending)
	f.pending = append(f.pending, fn)
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		armed := f.pending[i] != nil
		f.pending[i] = nil
		return armed
	}
}

// fire runs every armed timer once and reports how many ran.
func (f *fakeTimers) fire() int {
	f.mu.Lock()
	fns := f.pending
	f.pending = make([]func(), len(fns))
	f.mu.Unlock()
	n := 0
	for _, fn := range fns {
		if fn != nil {
			fn()
			n++
		}
	}
	return n
}

func (f *fakeTimers) armed() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	var d []time.Duration
	for i, fn := range f.pending {
		if fn != nil {
			d = append(d, f.delays[i])
		}
	}
	return d
}

func stateConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: testStateName, Namespace: testAgentNamespace},
		Data:       data,
	}
}

func stateJSON(t *testing.T, st State) string {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type storeRig struct {
	client *fake.Clientset
	store  *StateStore
	timers *fakeTimers
	errs   *prometheus.CounterVec
}

func newStoreRig(t *testing.T, objects ...runtime.Object) *storeRig {
	t.Helper()
	client := fake.NewClientset(objects...)
	errs := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_controller_state_store_errors_total"}, []string{"op"})
	store := NewStateStore(client, testAgentNamespace, testStateName, errs)
	timers := &fakeTimers{}
	store.afterFunc = timers.afterFunc
	t.Cleanup(store.Stop)
	return &storeRig{client: client, store: store, timers: timers, errs: errs}
}

// stored decodes what the apiserver holds now.
func (r *storeRig) stored(t *testing.T) State {
	t.Helper()
	cm, err := r.client.CoreV1().ConfigMaps(testAgentNamespace).Get(t.Context(), testStateName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal([]byte(cm.Data[StateKey]), &st); err != nil {
		t.Fatalf("stored state %q: %v", cm.Data[StateKey], err)
	}
	return st
}

func (r *storeRig) errors(op string) float64 {
	return testutil.ToFloat64(r.errs.WithLabelValues(op))
}

func countActions(c *fake.Clientset, verb string) int {
	n := 0
	for _, a := range c.Actions() {
		if a.GetVerb() == verb && a.GetResource().Resource == "configmaps" {
			n++
		}
	}
	return n
}

func departed(node string, at time.Time) DepartedFact { return DepartedFact{Node: node, At: at} }

func TestStateStoreErrorCountersStartAtZero(t *testing.T) {
	r := newStoreRig(t)
	if n := testutil.CollectAndCount(r.errs); n != 2 {
		t.Fatalf("%d error series, want read and write preinitialized", n)
	}
	if r.errors("read") != 0 || r.errors("write") != 0 {
		t.Fatal("error counters do not start at 0")
	}
}

// The chart creates the ConfigMap without data, so the first leader finds no key at all.
func TestStateStoreLoadsAnEmptyConfigMapAsEmptyState(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	st, err := r.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != 1 || len(st.Departed) != 0 || len(st.External) != 0 {
		t.Fatalf("Load = %+v, want empty version 1", st)
	}
}

func TestStateStoreLoadsTheFacts(t *testing.T) {
	at := podEpoch.Add(time.Minute)
	want := State{
		Version:  1,
		Departed: map[string]DepartedFact{"uid-a": departed("node-a", at)},
		External: map[string]ExternalFact{"edge-1": {
			Address: "198.51.100.7",
			Ports:   map[string]int{"http": 8080},
			Labels:  map[string]string{"kconmon-ng.io/external": "true"},
		}},
	}
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: stateJSON(t, want)}))
	st, err := r.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Departed["uid-a"]; got.Node != "node-a" || !got.At.Equal(at) {
		t.Errorf("departed uid-a = %+v", got)
	}
	if got := st.External["edge-1"]; got.Address != "198.51.100.7" || got.Ports["http"] != 8080 || !got.Removed.IsZero() {
		t.Errorf("external edge-1 = %+v", got)
	}
	if f, ok := r.store.Departure("uid-a"); !ok || f.Node != "node-a" {
		t.Errorf("Departure(uid-a) = %+v, %v", f, ok)
	}
	if _, ok := r.store.Departure("uid-x"); ok {
		t.Error("Departure of an unknown UID")
	}
}

// The chart creates the object; without it the controller has nowhere to write and must say so.
func TestStateStoreMissingConfigMapIsAStoreError(t *testing.T) {
	r := newStoreRig(t)
	_, err := r.store.Load(t.Context())
	if !errors.Is(err, ErrStateNotFound) {
		t.Fatalf("Load error = %v, want ErrStateNotFound", err)
	}
	if errors.Is(err, ErrStateForbidden) {
		t.Fatal("a missing ConfigMap reported as forbidden")
	}
	if r.errors("read") != 1 {
		t.Fatalf("read errors = %v, want 1", r.errors("read"))
	}
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch)); !errors.Is(err, ErrStateNotFound) {
		t.Fatalf("RecordDeparture error = %v, want ErrStateNotFound", err)
	}
	if countActions(r.client, "create") != 0 {
		t.Fatal("the store created the ConfigMap; its Role grants no create")
	}
}

func forbid(verb string) k8stesting.ReactionFunc {
	return func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(configMapsResource, testStateName, errors.New(verb+" not granted"))
	}
}

func TestStateStoreTellsForbiddenApart(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	r.client.PrependReactor("get", "configmaps", forbid("get"))
	_, err := r.store.Load(t.Context())
	if !errors.Is(err, ErrStateForbidden) || errors.Is(err, ErrStateNotFound) {
		t.Fatalf("Load error = %v, want ErrStateForbidden only", err)
	}
	if !apierrors.IsForbidden(err) {
		t.Fatal("the apiserver's error is not wrapped")
	}

	r = newStoreRig(t, stateConfigMap(nil))
	if _, lerr := r.store.Load(t.Context()); lerr != nil {
		t.Fatal(lerr)
	}
	r.client.PrependReactor("update", "configmaps", forbid("update"))
	err = r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch))
	if !errors.Is(err, ErrStateForbidden) {
		t.Fatalf("RecordDeparture error = %v, want ErrStateForbidden", err)
	}
	if r.errors("write") != 1 || r.errors("read") != 0 {
		t.Fatalf("errors read=%v write=%v, want 0 and 1", r.errors("read"), r.errors("write"))
	}
}

// A downgrade must not destroy what a newer controller wrote.
func TestStateStoreRefusesANewerVersion(t *testing.T) {
	newer := `{"version":2,"departed":{},"external":{},"future":true}`
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: newer}))
	if _, err := r.store.Load(t.Context()); !errors.Is(err, ErrStateVersion) {
		t.Fatalf("Load error = %v, want ErrStateVersion", err)
	}
	err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch))
	if !errors.Is(err, ErrStateVersion) {
		t.Fatalf("RecordDeparture error = %v, want ErrStateVersion", err)
	}
	cm, _ := r.client.CoreV1().ConfigMaps(testAgentNamespace).Get(t.Context(), testStateName, metav1.GetOptions{})
	if cm.Data[StateKey] != newer {
		t.Fatalf("the newer state was overwritten: %s", cm.Data[StateKey])
	}
}

// Nothing can be read out of a mangled key, and the facts are rebuildable: the first write replaces
// it instead of keeping the controller degraded until someone edits the object by hand.
func TestStateStoreReplacesACorruptState(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: "{not json"}))
	st, err := r.store.Load(t.Context())
	if !errors.Is(err, ErrStateCorrupt) {
		t.Fatalf("Load error = %v, want ErrStateCorrupt", err)
	}
	if len(st.Departed) != 0 {
		t.Fatalf("Load = %+v, want empty", st)
	}
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch)); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(t); got.Version != 1 || got.Departed["uid-a"].Node != "node-a" {
		t.Fatalf("stored = %+v", got)
	}
}

// The gRPC ACK of a Deregister waits on this call: when it returns, the apiserver holds the fact.
func TestStateStoreDepartureIsWrittenBeforeItReturns(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	at := podEpoch.Add(time.Second)
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", at)); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(t).Departed["uid-a"]; got.Node != "node-a" || !got.At.Equal(at) {
		t.Fatalf("stored departure = %+v right after RecordDeparture returned", got)
	}
	if len(r.timers.armed()) != 0 {
		t.Fatal("a departure armed the coalescing timer instead of writing")
	}
}

func TestStateStoreDepartureNeedsAPodUID(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if err := r.store.RecordDeparture(t.Context(), "", departed("node-a", podEpoch)); err == nil {
		t.Fatal("a departure without a pod UID was accepted")
	}
	if countActions(r.client, "update") != 0 {
		t.Fatal("a departure without a pod UID was written")
	}
}

// A failed write keeps the fact queued: the agent retries Deregister, but a write that succeeds for
// another reason must carry it too.
func TestStateStoreFailedWriteKeepsTheFactQueued(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	fail := true
	r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, apierrors.NewInternalError(errors.New("etcd timeout"))
		}
		return false, nil, nil
	})
	err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch))
	if err == nil || errors.Is(err, ErrStateForbidden) || errors.Is(err, ErrStateConflict) {
		t.Fatalf("RecordDeparture error = %v, want a plain store error", err)
	}
	if r.errors("write") != 1 {
		t.Fatalf("write errors = %v, want 1", r.errors("write"))
	}
	if _, ok := r.store.Departure("uid-a"); !ok {
		t.Fatal("the in-memory view lost the fact")
	}

	// The agent may never call again (SIGKILL after its budget): the store retries on its own.
	if got := r.timers.armed(); len(got) != 1 || got[0] != stateRetryDelay {
		t.Fatalf("armed after a failed departure: %v, want one retry after %v", got, stateRetryDelay)
	}
	fail = false
	r.timers.fire()
	if _, ok := r.stored(t).Departed["uid-a"]; !ok {
		t.Fatal("the background retry did not write the queued fact")
	}
}

func TestStateStoreCoalescesEverythingButDepartures(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	r.store.PutExternal("edge-2", ExternalFact{Address: "198.51.100.8"})
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.9"})
	r.store.DeleteExternal("edge-2")
	if n := countActions(r.client, "update"); n != 0 {
		t.Fatalf("%d updates before the window closed, want 0", n)
	}
	if got := r.timers.armed(); len(got) != 1 || got[0] != stateCoalesceWindow {
		t.Fatalf("armed timers %v, want one of %v", got, stateCoalesceWindow)
	}
	if got := r.store.Snapshot().External; len(got) != 1 || got["edge-1"].Address != "198.51.100.9" {
		t.Fatalf("in-memory externals = %+v before the write", got)
	}

	r.timers.fire()
	if n := countActions(r.client, "update"); n != 1 {
		t.Fatalf("%d updates after the window, want 1", n)
	}
	st := r.stored(t)
	if len(st.External) != 1 || st.External["edge-1"].Address != "198.51.100.9" {
		t.Fatalf("stored externals = %+v", st.External)
	}

	// The window re-arms for the next change; an external re-registering unchanged queues nothing.
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.9"})
	if got := r.timers.armed(); len(got) != 0 {
		t.Fatalf("an unchanged external armed %v", got)
	}
	r.store.ClearDeparture("uid-404")
	r.store.PutExternal("edge-3", ExternalFact{Address: "198.51.100.10", Removed: podEpoch})
	if got := r.timers.armed(); len(got) != 1 {
		t.Fatalf("armed timers %v, want one", got)
	}
	r.timers.fire()
	if got := r.stored(t).External["edge-3"]; !got.Removed.Equal(podEpoch) {
		t.Fatalf("stored edge-3 = %+v", got)
	}
}

// A departure also carries whatever was queued, in order: a clear queued before a departure of the
// same UID must not erase it.
func TestStateStoreDepartureFlushesTheQueueInOrder(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: stateJSON(t, State{
		Version: 1, Departed: map[string]DepartedFact{"uid-a": departed("node-a", podEpoch)},
	})}))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	r.store.ClearDeparture("uid-a")
	later := podEpoch.Add(time.Minute)
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", later)); err != nil {
		t.Fatal(err)
	}
	st := r.stored(t)
	if got := st.Departed["uid-a"]; !got.At.Equal(later) {
		t.Fatalf("stored uid-a = %+v, want the later departure", got)
	}
	if _, ok := st.External["edge-1"]; !ok {
		t.Fatal("the queued external was not written with the departure")
	}
	if n := countActions(r.client, "update"); n != 1 {
		t.Fatalf("%d updates, want 1", n)
	}
	// The armed window finds nothing left.
	r.timers.fire()
	if n := countActions(r.client, "update"); n != 1 {
		t.Fatalf("%d updates after the window, want still 1", n)
	}
}

// conflictingWriter answers the first n updates with a Conflict, having slipped in a write of its
// own first: an old leader still flushing, or Helm relabelling the object.
func conflictingWriter(t *testing.T, client *fake.Clientset, n int, theirs func(*corev1.ConfigMap)) *int {
	t.Helper()
	updates := 0
	client.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updates++
		if updates > n {
			return false, nil, nil
		}
		obj, err := client.Tracker().Get(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			testAgentNamespace, testStateName)
		if err != nil {
			t.Fatal(err)
		}
		cm := obj.(*corev1.ConfigMap).DeepCopy()
		theirs(cm)
		if err := client.Tracker().Update(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			cm, testAgentNamespace); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewConflict(configMapsResource, testStateName, errors.New("the object has been modified"))
	})
	return &updates
}

func TestStateStoreRetriesAConflictOnTheFreshObject(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(map[string]string{"note": "kept"}))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	gets := countActions(r.client, "get")
	updates := conflictingWriter(t, r.client, 2, func(cm *corev1.ConfigMap) {
		cm.Labels = map[string]string{"helm.sh/chart": "kconmon-ng-3.0.1"}
		cm.Data[StateKey] = `{"version":1,"departed":{"uid-old":{"node":"node-o","at":"2026-10-25T08:00:00Z"}},"external":{}}`
	})
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch)); err != nil {
		t.Fatal(err)
	}
	if *updates != 3 {
		t.Fatalf("%d update attempts, want 3", *updates)
	}
	if n := countActions(r.client, "get") - gets; n != 2 {
		t.Fatalf("%d re-reads, want one per conflict", n)
	}
	st := r.stored(t)
	if _, ok := st.Departed["uid-a"]; !ok {
		t.Fatal("our departure was not written")
	}
	if _, ok := st.Departed["uid-old"]; !ok {
		t.Fatal("the other writer's fact was clobbered")
	}
	cm, _ := r.client.CoreV1().ConfigMaps(testAgentNamespace).Get(t.Context(), testStateName, metav1.GetOptions{})
	if cm.Data["note"] != "kept" || cm.Labels["helm.sh/chart"] != "kconmon-ng-3.0.1" {
		t.Fatalf("the rest of the object was not kept: labels %v data %v", cm.Labels, cm.Data)
	}
	if r.errors("write") != 0 {
		t.Fatal("a retried conflict counted as a write error")
	}
	if _, ok := r.store.Departure("uid-old"); !ok {
		t.Fatal("the in-memory view did not take the merged state")
	}
}

func TestStateStoreGivesUpOnEndlessConflicts(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	updates := conflictingWriter(t, r.client, 1000, func(cm *corev1.ConfigMap) { cm.Annotations = map[string]string{"n": "1"} })
	err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch))
	if !errors.Is(err, ErrStateConflict) {
		t.Fatalf("RecordDeparture error = %v, want ErrStateConflict", err)
	}
	if *updates != stateWriteAttempts {
		t.Fatalf("%d attempts, want %d", *updates, stateWriteAttempts)
	}
	if r.errors("write") != 1 {
		t.Fatalf("write errors = %v, want 1", r.errors("write"))
	}
}

// GC before the pod watcher synced would see no pods and wipe every fact on a leader start.
func TestStateStoreGCWaitsForThePodSync(t *testing.T) {
	now := podEpoch.Add(time.Hour)
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: stateJSON(t, State{
		Version: 1,
		Departed: map[string]DepartedFact{
			"uid-live":   departed("node-a", now.Add(-time.Hour)),
			"uid-gone":   departed("node-b", now.Add(-time.Hour)),
			"uid-recent": departed("node-c", now.Add(-time.Second)),
		},
	})}))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	live := map[string]struct{}{"uid-live": {}}

	if n := r.store.GCDeparted(live, false, now); n != 0 {
		t.Fatalf("GC before the sync removed %d facts", n)
	}
	if len(r.timers.armed()) != 0 {
		t.Fatal("GC before the sync queued a write")
	}

	// A departure recorded a moment ago may belong to a pod the informer has not delivered yet.
	if n := r.store.GCDeparted(live, true, now); n != 1 {
		t.Fatalf("GC removed %d facts, want 1 (uid-gone)", n)
	}
	r.timers.fire()
	st := r.stored(t)
	for uid, want := range map[string]bool{"uid-live": true, "uid-gone": false, "uid-recent": true} {
		if _, ok := st.Departed[uid]; ok != want {
			t.Errorf("stored %s present = %v, want %v", uid, ok, want)
		}
	}

	if n := r.store.GCDeparted(live, true, now.Add(time.Hour)); n != 1 {
		t.Fatalf("second GC removed %d, want 1 (uid-recent, now old)", n)
	}
	if n := r.store.GCDeparted(live, true, now.Add(time.Hour)); n != 0 {
		t.Fatalf("repeated GC removed %d, want 0", n)
	}
}

func TestStateStoreRefusesAnOversizedState(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.store.PutExternal("edge-1", ExternalFact{
		Address: "198.51.100.7",
		Labels:  map[string]string{"blob": strings.Repeat("x", maxStateBytes)},
	})
	err := r.store.Flush(t.Context())
	if !errors.Is(err, ErrStateTooLarge) {
		t.Fatalf("Flush error = %v, want ErrStateTooLarge", err)
	}
	if n := countActions(r.client, "update"); n != 0 {
		t.Fatalf("%d updates sent for an oversized state, want 0", n)
	}
	if r.errors("write") != 1 {
		t.Fatalf("write errors = %v, want 1", r.errors("write"))
	}

	// Removing what made it big lets the queue through.
	r.store.DeleteExternal("edge-1")
	if err := r.store.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(t).External; len(got) != 0 {
		t.Fatalf("stored externals = %v", got)
	}
}

// A background write that fails is retried later, not dropped until the next change.
func TestStateStoreRetriesAFailedBackgroundWrite(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	fail := true
	r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
		}
		return false, nil, nil
	})
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	r.timers.fire()
	if got := r.timers.armed(); len(got) != 1 || got[0] != stateRetryDelay {
		t.Fatalf("armed after a failed write: %v, want one retry after %v", got, stateRetryDelay)
	}
	if r.errors("write") != 1 {
		t.Fatalf("write errors = %v, want 1", r.errors("write"))
	}
	fail = false
	r.timers.fire()
	if _, ok := r.stored(t).External["edge-1"]; !ok {
		t.Fatal("the retry did not write the queued change")
	}
	if len(r.timers.armed()) != 0 {
		t.Fatal("a timer is still armed after the retry succeeded")
	}
}

func TestStateStoreStopDisarmsTheWindow(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	r.store.Stop()
	if r.timers.fire() != 0 {
		t.Fatal("the window still fired after Stop")
	}
	r.store.PutExternal("edge-2", ExternalFact{Address: "198.51.100.8"})
	if len(r.timers.armed()) != 0 {
		t.Fatal("a stopped store armed a timer")
	}
	if countActions(r.client, "update") != 0 {
		t.Fatal("a stopped store wrote on its own")
	}
	// The SIGTERM path: an explicit flush still writes what is queued.
	if err := r.store.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(t).External; len(got) != 2 {
		t.Fatalf("stored externals after the final flush = %v", got)
	}
}

// A Deregister that lands before the leader read the store still persists, on top of what is there.
func TestStateStoreWritesBeforeLoadOnTopOfTheStoredState(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: stateJSON(t, State{
		Version: 1, Departed: map[string]DepartedFact{"uid-old": departed("node-o", podEpoch)},
	})}))
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch)); err != nil {
		t.Fatal(err)
	}
	st := r.stored(t)
	if len(st.Departed) != 2 {
		t.Fatalf("stored departed = %v, want both facts", st.Departed)
	}

	// A change still queued when Load runs stays in the view and is written on top.
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	loaded, err := r.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Departed) != 2 {
		t.Fatalf("Load after the write = %v", loaded.Departed)
	}
	if _, ok := loaded.External["edge-1"]; !ok {
		t.Fatal("Load dropped a queued change from the view")
	}
	r.timers.fire()
	if st := r.stored(t); len(st.Departed) != 2 || len(st.External) != 1 {
		t.Fatalf("stored after the window = %+v", st)
	}
}

func TestStateStoreSnapshotIsACopy(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7", Ports: map[string]int{"http": 1}})
	snap := r.store.Snapshot()
	snap.External["edge-1"].Ports["http"] = 2
	delete(snap.External, "edge-1")
	if got := r.store.Snapshot().External["edge-1"]; got.Ports["http"] != 1 {
		t.Fatalf("store changed through a snapshot: %+v", got)
	}
}

// Concurrent callers (gRPC handlers, the GC loop, the window) must not race on the state.
func TestStateStoreConcurrentUse(t *testing.T) {
	stale := map[string]DepartedFact{}
	for i := range 8 {
		stale["stale-"+string(rune('a'+i))] = departed("node-gone", podEpoch.Add(-time.Hour))
	}
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: stateJSON(t, State{Version: 1, Departed: stale})}))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var (
		wg      sync.WaitGroup
		removed atomic.Int32
	)
	for i := range 8 {
		uid := string(rune('a' + i))
		wg.Go(func() {
			if err := r.store.RecordDeparture(ctx, uid, departed("node-"+uid, podEpoch)); err != nil {
				t.Error(err)
			}
			r.store.PutExternal("edge-"+uid, ExternalFact{Address: "198.51.100.7"})
			_ = r.store.Snapshot()
			// Each live set holds one fresh UID: the stale facts go, the fresh ones are too young to.
			removed.Add(int32(r.store.GCDeparted(map[string]struct{}{uid: {}}, true, podEpoch)))
			r.store.ClearDeparture("never-" + uid)
			r.timers.fire()
		})
	}
	wg.Wait()
	if err := r.store.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if n := removed.Load(); n != 8 {
		t.Errorf("GC removed %d facts in all, want the 8 stale ones", n)
	}
	st := r.stored(t)
	if len(st.Departed) != 8 || len(st.External) != 8 {
		t.Fatalf("stored %d departures and %d externals, want 8 and 8", len(st.Departed), len(st.External))
	}
	for uid := range st.Departed {
		if strings.HasPrefix(uid, "stale-") {
			t.Errorf("stale fact %s survived the GC", uid)
		}
	}
}

var configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

/*
enforceResourceVersions makes the fake behave like the apiserver: an update must carry the stored
resourceVersion and every write bumps it. It returns a writer standing for another controller (an old
leader still flushing).
*/
func enforceResourceVersions(t *testing.T, client *fake.Clientset) func(change func(*corev1.ConfigMap)) {
	t.Helper()
	var (
		mu sync.Mutex
		rv int
	)
	tracker := client.Tracker()
	stored := func() *corev1.ConfigMap {
		obj, err := tracker.Get(configMapsGVR, testAgentNamespace, testStateName)
		if err != nil {
			t.Error(err)
			return nil
		}
		return obj.(*corev1.ConfigMap).DeepCopy()
	}
	store := func(cm *corev1.ConfigMap) error {
		rv++
		cm.ResourceVersion = strconv.Itoa(rv)
		return tracker.Update(configMapsGVR, cm, testAgentNamespace)
	}
	if err := store(stored()); err != nil {
		t.Fatal(err)
	}
	client.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		next := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap).DeepCopy()
		if cur := stored(); cur == nil || next.ResourceVersion != cur.ResourceVersion {
			return true, nil, apierrors.NewConflict(configMapsResource, testStateName, errors.New("the object has been modified"))
		}
		if err := store(next); err != nil {
			return true, nil, err
		}
		return true, next.DeepCopy(), nil
	})
	return func(change func(*corev1.ConfigMap)) {
		mu.Lock()
		defer mu.Unlock()
		cm := stored()
		change(cm)
		if err := store(cm); err != nil {
			t.Fatal(err)
		}
	}
}

// A clear or delete the local view has nothing for must still reach the ConfigMap: another writer may
// have stored the fact since this leader read it.
func TestStateStoreClearsAndDeletesWhatAnotherWriterStored(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	other := enforceResourceVersions(t, r.client)
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	other(func(cm *corev1.ConfigMap) {
		cm.Data = map[string]string{StateKey: stateJSON(t, State{
			Version:  1,
			Departed: map[string]DepartedFact{"uid-x": departed("node-x", podEpoch), "uid-y": departed("node-y", podEpoch)},
			External: map[string]ExternalFact{"edge-x": {Address: "198.51.100.7"}},
		})}
	})
	r.store.ClearDeparture("uid-x")
	r.store.DeleteExternal("edge-x")
	if got := r.timers.armed(); len(got) != 1 {
		t.Fatalf("armed %v, want the window: the clear and the delete must be queued", got)
	}
	r.timers.fire()
	st := r.stored(t)
	if _, ok := st.Departed["uid-x"]; ok {
		t.Error("the other writer's uid-x survived ClearDeparture")
	}
	if _, ok := st.External["edge-x"]; ok {
		t.Error("the other writer's edge-x survived DeleteExternal")
	}
	if _, ok := st.Departed["uid-y"]; !ok {
		t.Error("the other writer's uid-y was clobbered")
	}
	if r.errors("write") != 0 {
		t.Fatalf("write errors = %v, want 0 (the conflict is retried)", r.errors("write"))
	}
}

// updateGate holds every configmaps update until the test releases it with the error to fail it with
// (nil lets it through). The fake clientset holds its lock while a reactor runs, so nothing else may
// call the client while an update is held.
type updateGate struct {
	entered chan struct{}
	release chan error
}

func gateUpdates(client *fake.Clientset) *updateGate {
	g := &updateGate{entered: make(chan struct{}, 16), release: make(chan error, 16)}
	client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		g.entered <- struct{}{}
		if err := <-g.release; err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	return g
}

// The ACK must not wait out a slow background write past the Deregister's own deadline.
func TestStateStoreDepartureGivesUpBehindASlowWrite(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	gate := gateUpdates(r.client)
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	background := make(chan struct{})
	go func() {
		r.timers.fire()
		close(background)
	}()
	<-gate.entered

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := r.store.RecordDeparture(ctx, "uid-a", departed("node-a", podEpoch)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RecordDeparture behind a held write = %v, want its deadline", err)
	}
	gate.release <- nil
	<-background

	if got := r.timers.armed(); len(got) != 1 || got[0] != stateRetryDelay {
		t.Fatalf("armed after the departure gave up: %v, want one retry after %v", got, stateRetryDelay)
	}
	gate.release <- nil
	r.timers.fire()
	st := r.stored(t)
	if _, ok := st.Departed["uid-a"]; !ok {
		t.Fatal("the departure that gave up was never written")
	}
	if _, ok := st.External["edge-1"]; !ok {
		t.Fatal("the background write was lost")
	}
}

// The background retry carries the fact of a failed Deregister; the agent calls again while that
// write is in flight, and the write fails. The second call must still return only after the fact
// is stored.
func TestStateStoreDepartureLandsWhenTheWriteCarryingItFails(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	gate := gateUpdates(r.client)
	unavailable := apierrors.NewServiceUnavailable("apiserver restarting")
	fact := departed("node-a", podEpoch)

	gate.release <- unavailable
	if err := r.store.RecordDeparture(t.Context(), "uid-a", fact); err == nil {
		t.Fatal("the first departure reported success over a failed write")
	}
	<-gate.entered

	background := make(chan struct{})
	go func() {
		r.timers.fire()
		close(background)
	}()
	<-gate.entered

	done := make(chan error, 1)
	go func() { done <- r.store.RecordDeparture(t.Context(), "uid-a", fact) }()
	select {
	case err := <-done:
		t.Fatalf("RecordDeparture returned %v while the write carrying its fact was in flight", err)
	case <-time.After(20 * time.Millisecond):
	}

	gate.release <- unavailable
	<-background
	<-gate.entered
	gate.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("RecordDeparture = %v, want the fact written", err)
	}
	if _, ok := r.stored(t).Departed["uid-a"]; !ok {
		t.Fatal("RecordDeparture returned before the fact was stored")
	}
}

// A newer controller's state cannot be retried away: one error, no timers, no writes until a Load.
func TestStateStoreStopsWritingAfterANewerVersion(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	other := enforceResourceVersions(t, r.client)
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	newer := `{"version":2,"departed":{},"external":{}}`
	other(func(cm *corev1.ConfigMap) { cm.Data = map[string]string{StateKey: newer} })

	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch)); !errors.Is(err, ErrStateVersion) {
		t.Fatalf("RecordDeparture = %v, want ErrStateVersion", err)
	}
	updates := countActions(r.client, "update")
	if got := r.timers.armed(); len(got) != 0 {
		t.Fatalf("armed %v after a version refusal, want nothing", got)
	}
	if err := r.store.RecordDeparture(t.Context(), "uid-b", departed("node-b", podEpoch)); !errors.Is(err, ErrStateVersion) {
		t.Fatalf("second RecordDeparture = %v, want ErrStateVersion", err)
	}
	r.store.PutExternal("edge-1", ExternalFact{Address: "198.51.100.7"})
	if got := r.timers.armed(); len(got) != 0 {
		t.Fatalf("armed %v while refused", got)
	}
	if n := countActions(r.client, "update"); n != updates {
		t.Fatalf("%d more updates while refused, want none", n-updates)
	}
	if r.errors("write") != 1 {
		t.Fatalf("write errors = %v, want exactly 1", r.errors("write"))
	}
	if cm, _ := r.client.CoreV1().ConfigMaps(testAgentNamespace).Get(t.Context(), testStateName, metav1.GetOptions{}); cm.Data[StateKey] != newer {
		t.Fatalf("the newer state was overwritten: %s", cm.Data[StateKey])
	}

	// The newer controller was rolled back and its state reset: the next Load lifts the refusal.
	other(func(cm *corev1.ConfigMap) { cm.Data = nil })
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.timers.armed(); len(got) != 1 {
		t.Fatalf("armed %v after the Load, want the window for the queued facts", got)
	}
	r.timers.fire()
	st := r.stored(t)
	if len(st.Departed) != 2 || len(st.External) != 1 {
		t.Fatalf("stored after the refusal was lifted = %+v", st)
	}
}

// A stopped store belongs to a term that ended: a read or write that fails after Stop must not
// bring the leader's error series back on a standby.
func TestStateStoreCountsNoErrorOnceStopped(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("down")
	})
	r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("down")
	})
	r.store.Stop()
	if _, err := r.store.Load(t.Context()); err == nil {
		t.Fatal("setup: the read did not fail")
	}
	if err := r.store.RecordDeparture(t.Context(), "uid-a", departed("node-a", podEpoch)); err == nil {
		t.Fatal("setup: the write did not fail")
	}
	if r.errors("read") != 0 || r.errors("write") != 0 {
		t.Errorf("errors after Stop: read %v, write %v, want none counted", r.errors("read"), r.errors("write"))
	}
}

// Every write attempt is reported, as Flush returns it, so the leader can tell a refusal from a
// passing failure; a stopped store reports nothing.
func TestStateStoreReportsEveryWriteResult(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	var mu sync.Mutex
	var got []error
	r.store.SetWriteObserver(func(err error) {
		mu.Lock()
		got = append(got, err)
		mu.Unlock()
	})
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	var fail atomic.Pointer[error]
	r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if e := fail.Load(); e != nil {
			return true, nil, *e
		}
		return false, nil, nil
	})
	record := func(uid string) {
		_ = r.store.RecordDeparture(t.Context(), uid, departed("node-a", podEpoch))
	}
	record("uid-1")
	forbidden := error(apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac")))
	fail.Store(&forbidden)
	record("uid-2")
	unavailable := error(apierrors.NewServiceUnavailable("down"))
	fail.Store(&unavailable)
	record("uid-3")
	r.store.Stop()
	record("uid-4")

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("%d reports, want 3 (none after Stop): %v", len(got), got)
	}
	if got[0] != nil || !errors.Is(got[1], ErrStateForbidden) || got[2] == nil || errors.Is(got[2], ErrStateForbidden) {
		t.Errorf("reports = %v, want nil, a forbidden refusal, another error", got)
	}
}

// Probe writes the stored object back as it is, under its resourceVersion: a grant that reads but
// cannot update shows up as a forbidden write, without anything changing in the state.
func TestStateStoreProbeWritesTheStateBackUnchanged(t *testing.T) {
	stored := stateJSON(t, State{Version: 1, Departed: map[string]DepartedFact{"uid-a": departed("node-a", podEpoch)}})
	obj := stateConfigMap(map[string]string{StateKey: stored, "other": "kept"})
	obj.ResourceVersion = "7"
	r := newStoreRig(t, obj)
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Pointer[corev1.ConfigMap]
	var refuse atomic.Bool
	r.client.PrependReactor("update", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if refuse.Load() {
			return true, nil, apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac"))
		}
		if cm, ok := a.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap); ok {
			sent.Store(cm.DeepCopy())
		}
		return false, nil, nil
	})
	if err := r.store.Probe(t.Context()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	cm := sent.Load()
	if cm == nil || cm.Data[StateKey] != stored || cm.Data["other"] != "kept" || cm.ResourceVersion != "7" {
		t.Errorf("probe sent %+v, want the stored object unchanged under its resourceVersion", cm)
	}
	refuse.Store(true)
	if err := r.store.Probe(t.Context()); !errors.Is(err, ErrStateForbidden) {
		t.Errorf("Probe without update rights = %v, want ErrStateForbidden", err)
	}
	if r.errors("write") != 1 {
		t.Errorf("write errors = %v, want the refused probe counted once", r.errors("write"))
	}
	if len(r.timers.armed()) != 0 {
		t.Error("a failed probe armed a retry")
	}
}

// An external agent's fact carries its node, zone and when it was last seen; a zero LastSeen stays out
// of the document.
func TestStateStoreKeepsTheExternalAgentsNodeZoneAndLastSeen(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	seen := podEpoch.Add(time.Hour)
	r.store.PutExternal("edge-1-edge-1", ExternalFact{
		Node: "edge-1", Zone: "external", Address: "198.51.100.7", LastSeen: seen,
	})
	r.store.PutExternal("edge-2-edge-2", ExternalFact{Node: "edge-2", Address: "198.51.100.8"})
	r.timers.fire()
	got := r.stored(t).External["edge-1-edge-1"]
	if got.Node != "edge-1" || got.Zone != "external" || !got.LastSeen.Equal(seen) {
		t.Fatalf("stored fact = %+v", got)
	}
	cm, err := r.client.CoreV1().ConfigMaps(testAgentNamespace).Get(t.Context(), testStateName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(cm.Data[StateKey], `"lastSeen"`); n != 1 {
		t.Errorf("lastSeen appears %d times in %s, want only for edge-1", n, cm.Data[StateKey])
	}
	if f, ok := r.store.External("edge-1-edge-1"); !ok || f.Address != "198.51.100.7" {
		t.Errorf("External(edge-1) = %+v, %v", f, ok)
	}
	if _, ok := r.store.External("edge-9"); ok {
		t.Error("External found an agent the state does not have")
	}
}

// The removal of an external agent is the Deregister's ACK, so it is written before it returns.
func TestStateStoreExternalRemovalIsWrittenBeforeItReturns(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	removed := podEpoch.Add(time.Minute)
	fact := ExternalFact{Node: "edge-1", Address: "198.51.100.7", Removed: removed}
	if err := r.store.RecordExternalRemoval(t.Context(), "edge-1-edge-1", fact); err != nil {
		t.Fatal(err)
	}
	if got := r.stored(t).External["edge-1-edge-1"]; !got.Removed.Equal(removed) || got.Node != "edge-1" {
		t.Fatalf("stored fact = %+v right after RecordExternalRemoval returned", got)
	}
	if len(r.timers.armed()) != 0 {
		t.Fatal("a removal armed the coalescing timer instead of writing")
	}
	if err := r.store.RecordExternalRemoval(t.Context(), "edge-2-edge-2", ExternalFact{Node: "edge-2"}); err == nil {
		t.Error("a removal without its time was accepted")
	}
}

/*
What the leader writes on its own (a registered agent's refresh) lifts only a removal older than the
registration, whether this view holds it or another writer stored it since: a registration sent
before the Deregister is a stale one that runs out on its own. PutExternal writes as it is told.
*/
func TestStateStoreRefreshLiftsOnlyAnOlderRemoval(t *testing.T) {
	r := newStoreRig(t, stateConfigMap(nil))
	other := enforceResourceVersions(t, r.client)
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	removed := ExternalFact{Node: "edge-1", Address: "198.51.100.7", Removed: podEpoch}
	if err := r.store.RecordExternalRemoval(t.Context(), "edge-1-edge-1", removed); err != nil {
		t.Fatal(err)
	}
	fresh := ExternalFact{Node: "edge-1", Address: "198.51.100.7", LastSeen: podEpoch.Add(time.Hour)}
	r.store.RefreshExternal("edge-1-edge-1", fresh, time.Time{})
	r.store.RefreshExternal("edge-1-edge-1", fresh, podEpoch)
	r.store.RefreshExternal("edge-1-edge-1", fresh, podEpoch.Add(-time.Second))
	if got := r.timers.armed(); len(got) != 0 {
		t.Fatalf("armed %v: a refresh for a registration not after the removal was queued", got)
	}

	r.store.RefreshExternal("edge-2-edge-2", ExternalFact{Node: "edge-2", Address: "198.51.100.8", LastSeen: podEpoch},
		podEpoch)
	other(func(cm *corev1.ConfigMap) {
		st := r.stored(t)
		st.External["edge-2-edge-2"] = ExternalFact{Node: "edge-2", Address: "198.51.100.8", Removed: podEpoch.Add(time.Second)}
		cm.Data = map[string]string{StateKey: stateJSON(t, st)}
	})
	r.timers.fire()
	st := r.stored(t)
	if got := st.External["edge-1-edge-1"]; !got.Removed.Equal(podEpoch) {
		t.Errorf("edge-1 = %+v, want its removal kept", got)
	}
	if got := st.External["edge-2-edge-2"]; !got.Removed.Equal(podEpoch.Add(time.Second)) {
		t.Errorf("edge-2 = %+v, want the other writer's newer removal kept", got)
	}

	r.store.RefreshExternal("edge-1-edge-1", fresh, podEpoch.Add(time.Second))
	r.timers.fire()
	if got := r.stored(t).External["edge-1-edge-1"]; !got.Removed.IsZero() || !got.LastSeen.Equal(fresh.LastSeen) {
		t.Errorf("edge-1 after a later registration's refresh = %+v, want the removal lifted", got)
	}
	if err := r.store.RecordExternalRemoval(t.Context(), "edge-1-edge-1", removed); err != nil {
		t.Fatal(err)
	}
	r.store.PutExternal("edge-1-edge-1", fresh)
	r.timers.fire()
	if got := r.stored(t).External["edge-1-edge-1"]; !got.Removed.IsZero() {
		t.Errorf("edge-1 after PutExternal = %+v, want the removal lifted", got)
	}
}

// The departures a leader acknowledged while it could not write go in one update; a fact already
// stored for the same pod that is newer stays.
func TestStateStoreDeparturesAreWrittenTogether(t *testing.T) {
	newer := podEpoch.Add(time.Hour)
	r := newStoreRig(t, stateConfigMap(map[string]string{StateKey: stateJSON(t, State{
		Version: stateVersion, Departed: map[string]DepartedFact{"uid-b": departed("node-b", newer)},
	})}))
	if _, err := r.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	at := podEpoch.Add(time.Minute)
	if err := r.store.RecordDepartures(t.Context(), map[string]DepartedFact{
		"uid-a": departed("node-a", at), "uid-b": departed("node-b", at),
	}); err != nil {
		t.Fatal(err)
	}
	got := r.stored(t).Departed
	if !got["uid-a"].At.Equal(at) || got["uid-a"].Node != "node-a" {
		t.Errorf("uid-a = %+v, want node-a at %v", got["uid-a"], at)
	}
	if !got["uid-b"].At.Equal(newer) {
		t.Errorf("uid-b = %+v, want the newer fact kept", got["uid-b"])
	}
}
