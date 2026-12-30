package controller

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// fakeDepartures is the state store as Deregister and Register see it. Like the real one, a recorded
// fact is in the view before its write returns; gate, when set, holds that write.
type fakeDepartures struct {
	mu      sync.Mutex
	facts   map[string]DepartedFact
	err     error
	gate    chan struct{}
	entered chan string
	clears  []string
	records int
	// externals is the external registry; puts counts PutExternal, removals RecordExternalRemoval.
	// A removal goes through gate and err like a departure.
	externals map[string]ExternalFact
	puts      []string
	removals  int
}

func newFakeDepartures() *fakeDepartures {
	return &fakeDepartures{
		facts: map[string]DepartedFact{}, externals: map[string]ExternalFact{}, entered: make(chan string, 16),
	}
}

func (f *fakeDepartures) External(id string) (ExternalFact, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fact, ok := f.externals[id]
	return fact, ok
}

func (f *fakeDepartures) PutExternal(id string, fact ExternalFact) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, id)
	f.externals[id] = fact
}

func (f *fakeDepartures) RefreshExternal(id string, fact ExternalFact, registered time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur, ok := f.externals[id]; ok && !cur.Removed.IsZero() && !cur.Removed.Before(registered) {
		return
	}
	f.externals[id] = fact
}

func (f *fakeDepartures) DeleteExternal(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.externals, id)
}

func (f *fakeDepartures) RecordExternalRemoval(ctx context.Context, id string, fact ExternalFact) error {
	f.mu.Lock()
	f.removals++
	f.externals[id] = fact
	gate, err := f.gate, f.err
	f.mu.Unlock()
	f.entered <- id
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (f *fakeDepartures) externalState() (map[string]ExternalFact, []string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.externals), slices.Clone(f.puts), f.removals
}

func (f *fakeDepartures) Departure(uid string) (DepartedFact, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fact, ok := f.facts[uid]
	return fact, ok
}

func (f *fakeDepartures) RecordDeparture(ctx context.Context, uid string, fact DepartedFact) error {
	f.mu.Lock()
	f.records++
	f.facts[uid] = fact
	gate, err := f.gate, f.err
	f.mu.Unlock()
	f.entered <- uid
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (f *fakeDepartures) ClearDeparture(uid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears = append(f.clears, uid)
	delete(f.facts, uid)
}

func (f *fakeDepartures) snapshot() (map[string]DepartedFact, []string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.facts), slices.Clone(f.clears), f.records
}

// testClock is a settable clock for the server's arrival times.
type testClock struct{ t atomic.Pointer[time.Time] }

func (c *testClock) set(t time.Time) { c.t.Store(&t) }
func (c *testClock) now() time.Time  { return *c.t.Load() }

func newPresenceServer(t *testing.T, leader bool) (*GRPCServer, *Registry, *testClock) {
	t.Helper()
	reg := NewRegistry(30 * time.Second)
	m := metrics.NewPrometheusMetrics("test", prometheus.NewRegistry())
	srv := NewGRPCServer(reg, m, true, func() bool { return leader }, false)
	clock := &testClock{}
	clock.set(presenceNow)
	srv.now = clock.now
	return srv, reg, clock
}

func presenceRegisterReq(uid string) *pb.RegisterRequest {
	a := agentOn("node-a", uid)
	return &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: a.ID, NodeName: a.NodeName, PodName: a.PodName, PodIp: a.PodIP, PodUid: uid,
	}}
}

func presenceDeregisterReq(uid string) *pb.DeregisterRequest {
	return &pb.DeregisterRequest{AgentId: agentOn("node-a", uid).ID, PodUid: uid}
}

func wantGRPCCode(t *testing.T, err error, code codes.Code, msg string) {
	t.Helper()
	st, ok := grpcstatus.FromError(err)
	if !ok || st.Code() != code {
		t.Fatalf("error %v, want %s", err, code)
	}
	if msg != "" && !strings.Contains(st.Message(), msg) {
		t.Errorf("message %q does not say %q", st.Message(), msg)
	}
}

func TestRegisterStoresThePodUID(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	if _, err := srv.Register(context.Background(), presenceRegisterReq("uid-a")); err != nil {
		t.Fatal(err)
	}
	if got, ok := reg.Get(agentOn("node-a", "uid-a").ID); !ok || got.PodUID != "uid-a" {
		t.Errorf("registration = %+v, want pod UID uid-a", got)
	}
}

// A host behind the gateway runs in no pod: whatever pod UID it sends must not name, supersede or
// depart a cluster pod.
func TestTheGatewayIgnoresPodUIDs(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, lookupOf(newPod))
	ctx := withGatewayCaller(context.Background())
	if _, err := srv.Register(ctx, presenceRegisterReq("uid-new")); err != nil {
		t.Fatal(err)
	}
	if got, _ := reg.Get(agentOn("node-a", "uid-new").ID); got.PodUID != "" {
		t.Errorf("a gateway registration kept pod UID %q", got.PodUID)
	}
	if _, err := srv.Deregister(ctx, presenceDeregisterReq("uid-new")); err != nil {
		t.Fatal(err)
	}
	if _, _, records := store.snapshot(); records != 0 {
		t.Errorf("a gateway Deregister recorded %d departures", records)
	}
	if reg.Count() != 0 {
		t.Error("the gateway Deregister left the registration")
	}
}

func TestRegisterFromAnOlderPodIsRefusedAsSuperseded(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	srv.SetPresenceSources(newFakeDepartures(), lookupOf(oldPod, newPod))
	if _, err := srv.Register(context.Background(), presenceRegisterReq("uid-new")); err != nil {
		t.Fatal(err)
	}
	_, err := srv.Register(context.Background(), presenceRegisterReq("uid-old"))
	wantGRPCCode(t, err, codes.FailedPrecondition, "superseded by a newer agent pod on this node")
	if got := registeredIDs(reg); !slices.Equal(got, []string{"node-a-agent-uid-new"}) {
		t.Errorf("registry = %v", got)
	}
}

func TestDeregisterIsLeaderOnly(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, false)
	reg.Register(agentOn("node-a", "uid-a"))
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	_, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a"))
	wantGRPCCode(t, err, codes.Unavailable, notLeaderMsg)
	if reg.Count() != 1 {
		t.Error("a standby removed a registration")
	}
	if _, _, records := store.snapshot(); records != 0 {
		t.Error("a standby recorded a departure")
	}
}

func TestDeregisterAnswersOnlyAfterTheFactIsWritten(t *testing.T) {
	srv, reg, clock := newPresenceServer(t, true)
	reg.Register(agentOn("node-a", "uid-a"))
	store := newFakeDepartures()
	store.gate = make(chan struct{})
	srv.SetPresenceSources(store, nil)
	clock.set(at(7 * time.Second))

	done := make(chan error, 1)
	go func() {
		_, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a"))
		done <- err
	}()
	<-store.entered
	select {
	case err := <-done:
		t.Fatalf("Deregister answered (%v) while the fact was being written", err)
	default:
	}
	if reg.Count() != 1 {
		t.Error("the registration went before the fact was written")
	}
	close(store.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	facts, _, _ := store.snapshot()
	if got := facts["uid-a"]; got.Node != "node-a" || !got.At.Equal(at(7*time.Second)) {
		t.Errorf("fact = %+v, want node-a at the Deregister's arrival", got)
	}
	if reg.Count() != 0 {
		t.Error("the registration outlived the acknowledged Deregister")
	}
}

func TestDeregisterThatCannotWriteTheFactIsRetryable(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	reg.Register(agentOn("node-a", "uid-a"))
	store := newFakeDepartures()
	store.err = errors.New("apiserver says no")
	srv.SetPresenceSources(store, nil)
	_, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a"))
	wantGRPCCode(t, err, codes.Unavailable, "")
	if reg.Count() != 1 {
		t.Error("the registration went although the departure is not on record")
	}
}

// After a failover the new leader has never seen the agent id; the pod watcher names the node.
func TestDeregisterOfAnUnknownAgentIDTakesTheNodeFromThePodWatcher(t *testing.T) {
	srv, _, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, lookupOf(newPod))
	if _, err := srv.Deregister(context.Background(), &pb.DeregisterRequest{AgentId: "never-seen", PodUid: "uid-new"}); err != nil {
		t.Fatal(err)
	}
	facts, _, _ := store.snapshot()
	if got, ok := facts["uid-new"]; !ok || got.Node != "node-a" {
		t.Errorf("fact = %+v (%v), want one on node-a", got, ok)
	}
}

func TestDeregisterWithoutAStoreOrAPodUIDIsThe25Deregister(t *testing.T) {
	cases := []struct {
		name     string
		store    DepartureStore
		degraded bool
		uid      string
	}{
		{"degraded: no store", nil, true, "uid-a"},
		{"degraded: a nil *StateStore", (*StateStore)(nil), true, "uid-a"},
		{"a 2.x agent: no pod_uid", newFakeDepartures(), false, ""},
		{"a 2.x agent before the store is loaded", nil, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, reg, _ := newPresenceServer(t, true)
			reg.Register(agentOn("node-a", tc.uid))
			srv.SetPresenceSources(tc.store, (*PodWatcher)(nil))
			srv.SetDegraded(tc.degraded)
			if _, err := srv.Deregister(context.Background(), presenceDeregisterReq(tc.uid)); err != nil {
				t.Fatal(err)
			}
			if reg.Count() != 0 {
				t.Error("the registration survived")
			}
			if f, ok := tc.store.(*fakeDepartures); ok {
				if _, _, records := f.snapshot(); records != 0 {
					t.Errorf("recorded %d departures", records)
				}
			}
		})
	}
}

/*
A leader that has not loaded its state yet cannot promise a departure, and is not degraded either:
answering the 2.5 ACK there would make a planned departure lost once the store is up. The agent
retries within its shutdown budget.
*/
func TestDeregisterBeforeTheStoreIsLoadedIsRetryable(t *testing.T) {
	for _, election := range []bool{true, false} {
		reg := NewRegistry(30 * time.Second)
		m := metrics.NewPrometheusMetrics("test", prometheus.NewRegistry())
		srv := NewGRPCServer(reg, m, election, func() bool { return true }, false)
		reg.Register(agentOn("node-a", "uid-a"))

		_, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a"))
		wantGRPCCode(t, err, codes.Unavailable, "")
		if reg.Count() != 1 {
			t.Fatalf("election %v: the registration went before the departure could be recorded", election)
		}

		store := newFakeDepartures()
		srv.SetPresenceSources(store, nil)
		if _, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a")); err != nil {
			t.Fatalf("election %v: after the store is set: %v", election, err)
		}
		if facts, _, _ := store.snapshot(); len(facts) != 1 || reg.Count() != 0 {
			t.Errorf("election %v: facts %v, %d registrations; want the fact written and the registration gone",
				election, facts, reg.Count())
		}

		// Taken away again, and degraded this time: the 2.5 Deregister.
		reg.Register(agentOn("node-a", "uid-a"))
		srv.SetPresenceSources(nil, nil)
		srv.SetDegraded(true)
		if _, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a")); err != nil || reg.Count() != 0 {
			t.Errorf("election %v: degraded Deregister = %v with %d registrations, want the 2.5 ACK", election, err, reg.Count())
		}
	}
}

func TestRegisterClearsAFactOlderThanItsArrival(t *testing.T) {
	srv, _, clock := newPresenceServer(t, true)
	store := newFakeDepartures()
	store.facts["uid-a"] = departedAt("node-a", at(-time.Minute))
	srv.SetPresenceSources(store, nil)
	clock.set(at(0))
	if _, err := srv.Register(context.Background(), presenceRegisterReq("uid-a")); err != nil {
		t.Fatal(err)
	}
	if facts, clears, _ := store.snapshot(); len(facts) != 0 || !slices.Equal(clears, []string{"uid-a"}) {
		t.Errorf("facts %v clears %v, want the fact cleared", facts, clears)
	}
}

// Clears are unconditional writes in the store; a rollout must not cost one per registration.
func TestRegisterWithoutAFactClearsNothing(t *testing.T) {
	srv, _, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	if _, err := srv.Register(context.Background(), presenceRegisterReq("uid-a")); err != nil {
		t.Fatal(err)
	}
	if _, clears, _ := store.snapshot(); len(clears) != 0 {
		t.Errorf("clears = %v, want none", clears)
	}
}

// A Register that was on its way before the SIGTERM may be handled after the ACK of the Deregister
// that followed it: the departure must survive it.
func TestARegisterInFlightBeforeTheDeregisterKeepsTheFact(t *testing.T) {
	srv, reg, clock := newPresenceServer(t, true)
	store := newFakeDepartures()
	store.gate = make(chan struct{})
	srv.SetPresenceSources(store, nil)
	reg.Register(agentOn("node-a", "uid-a"))

	clock.set(at(10 * time.Second))
	deregDone := make(chan error, 1)
	go func() {
		_, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a"))
		deregDone <- err
	}()
	<-store.entered

	clock.set(at(5 * time.Second))
	regDone := make(chan error, 1)
	go func() {
		_, err := srv.Register(context.Background(), presenceRegisterReq("uid-a"))
		regDone <- err
	}()
	close(store.gate)
	if err := <-deregDone; err != nil {
		t.Fatal(err)
	}
	if err := <-regDone; err != nil {
		t.Fatal(err)
	}
	facts, clears, _ := store.snapshot()
	if _, ok := facts["uid-a"]; !ok || len(clears) != 0 {
		t.Errorf("facts %v clears %v: the late Register erased the departure", facts, clears)
	}
}

/*
The old container's Deregister is still writing when the restarted container registers under the
same pod UID and agent id. Serialized, the registration lands after the removal and clears the fact;
interleaved, the late removal would take the fresh registration with it.
*/
func TestRegisterAndDeregisterOfOnePodAreSerialized(t *testing.T) {
	srv, reg, clock := newPresenceServer(t, true)
	store := newFakeDepartures()
	store.gate = make(chan struct{})
	srv.SetPresenceSources(store, nil)
	reg.Register(agentOn("node-a", "uid-a"))

	clock.set(at(0))
	deregDone := make(chan error, 1)
	go func() {
		_, err := srv.Deregister(context.Background(), presenceDeregisterReq("uid-a"))
		deregDone <- err
	}()
	<-store.entered

	clock.set(at(3 * time.Second))
	regDone := make(chan error, 1)
	go func() {
		_, err := srv.Register(context.Background(), presenceRegisterReq("uid-a"))
		regDone <- err
	}()
	select {
	case err := <-regDone:
		t.Fatalf("Register of the pod finished (%v) while its Deregister held the pod", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(store.gate)
	if err := <-deregDone; err != nil {
		t.Fatal(err)
	}
	if err := <-regDone; err != nil {
		t.Fatal(err)
	}
	if reg.Count() != 1 {
		t.Error("the restarted container's registration was removed by the old container's Deregister")
	}
	if facts, _, _ := store.snapshot(); len(facts) != 0 {
		t.Errorf("facts = %v, want the old departure cleared by the newer registration", facts)
	}
}

// The agent cancels its registration on SIGTERM before it deregisters; the cancellation reaches the
// controller ahead of the Deregister on the same connection.
func TestARegisterTheAgentCancelledChangesNothing(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	store.facts["uid-a"] = departedAt("node-a", at(-time.Minute))
	srv.SetPresenceSources(store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := srv.Register(ctx, presenceRegisterReq("uid-a"))
	wantGRPCCode(t, err, codes.Canceled, "")
	if reg.Count() != 0 {
		t.Error("a cancelled Register registered the agent")
	}
	if _, clears, _ := store.snapshot(); len(clears) != 0 {
		t.Error("a cancelled Register cleared the departure")
	}
}

func TestSetPresenceSourcesFeedsTheRegistry(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	srv.SetPresenceSources(nil, lookupOf(oldPod, newPod))
	if _, err := srv.Register(context.Background(), presenceRegisterReq("uid-new")); err != nil {
		t.Fatal(err)
	}
	_, err := srv.Register(context.Background(), presenceRegisterReq("uid-old"))
	wantGRPCCode(t, err, codes.FailedPrecondition, "")

	// Taken away again (demotion, degraded): the 2.5 registry.
	srv.SetPresenceSources(nil, nil)
	if _, err := srv.Register(context.Background(), presenceRegisterReq("uid-old")); err != nil {
		t.Fatalf("without a pod watcher: %v", err)
	}
	if reg.Count() != 2 {
		t.Errorf("registry holds %d, want both agents as in 2.5", reg.Count())
	}
}

// hostRegisterReq is the bare host node's agent registering through the gateway, as identity.go builds
// it (pod name = hostname).
func hostRegisterReq(node, ip string) *pb.RegisterRequest {
	return &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: model.AgentID(node, node), NodeName: node, PodName: node, PodIp: ip, Zone: "external",
		HttpPort: 8080, UdpPort: 8081, MetricsPort: 9091,
	}}
}

func hostDeregisterReq(node string) *pb.DeregisterRequest {
	return &pb.DeregisterRequest{AgentId: model.AgentID(node, node)}
}

func gatewayCtx() context.Context { return withGatewayCaller(context.Background()) }

// An external agent's registration goes into the state with everything a later leader needs to list
// it, and when it was seen; a re-registration within the hour that changes nothing writes nothing,
// one an hour later refreshes the sighting, and a changed address is written at once.
func TestAnExternalRegistrationIsStored(t *testing.T) {
	srv, _, clock := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	id := model.AgentID("edge-1", "edge-1")

	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	facts, puts, _ := store.externalState()
	want := ExternalFact{
		Node: "edge-1", Zone: "external", Address: "203.0.113.10",
		Ports:    map[string]int{"http": 8080, "udp": 8081, "metrics": 9091},
		Labels:   map[string]string{model.LabelExternal: "true"},
		LastSeen: presenceNow,
	}
	if !reflect.DeepEqual(facts[id], want) || len(puts) != 1 {
		t.Fatalf("stored %+v after %d puts\nwant %+v after 1", facts[id], len(puts), want)
	}

	clock.set(at(59 * time.Minute))
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	if _, puts, _ := store.externalState(); len(puts) != 1 {
		t.Errorf("%d puts: an unchanged re-registration within the hour was written", len(puts))
	}

	clock.set(at(time.Hour))
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	if facts, puts, _ := store.externalState(); len(puts) != 2 || !facts[id].LastSeen.Equal(at(time.Hour)) {
		t.Errorf("%d puts, lastSeen %v: a re-registration an hour later did not refresh the sighting", len(puts), facts[id].LastSeen)
	}

	clock.set(at(time.Hour + time.Minute))
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.11")); err != nil {
		t.Fatal(err)
	}
	if facts, _, _ := store.externalState(); facts[id].Address != "203.0.113.11" {
		t.Errorf("address %s: a moved host was not written", facts[id].Address)
	}

	// An in-cluster registration is no external agent, whatever labels it claims.
	req := presenceRegisterReq("uid-a")
	req.Agent.Labels = map[string]string{model.LabelExternal: "true"}
	if _, err := srv.Register(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if facts, _, _ := store.externalState(); len(facts) != 1 {
		t.Errorf("externals = %v, want edge-1 alone", facts)
	}
}

// The ACK of an external Deregister is the promise that a later leader reads the host as departed,
// so it comes only once the removal is written.
func TestAnExternalDeregisterAnswersOnlyAfterTheRemovalIsWritten(t *testing.T) {
	srv, reg, clock := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	store.gate = make(chan struct{})
	clock.set(at(7 * time.Second))

	done := make(chan error, 1)
	go func() {
		_, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1"))
		done <- err
	}()
	<-store.entered
	select {
	case err := <-done:
		t.Fatalf("Deregister answered (%v) while the removal was being written", err)
	default:
	}
	if reg.Count() != 1 {
		t.Error("the registration went before the removal was written")
	}
	close(store.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	facts, _, removals := store.externalState()
	got := facts[model.AgentID("edge-1", "edge-1")]
	if removals != 1 || !got.Removed.Equal(at(7*time.Second)) || got.Address != "203.0.113.10" || got.Node != "edge-1" {
		t.Errorf("%d removals, fact %+v; want edge-1 removed at the Deregister's arrival", removals, got)
	}
	if reg.Count() != 0 {
		t.Error("the registration outlived the acknowledged Deregister")
	}
	if _, _, records := store.snapshot(); records != 0 {
		t.Errorf("an external Deregister recorded %d pod departures", records)
	}
}

func TestAnExternalDeregisterThatCannotWriteIsRetryable(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	store.err = errors.New("apiserver says no")
	_, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1"))
	wantGRPCCode(t, err, codes.Unavailable, "")
	if reg.Count() != 1 {
		t.Error("the registration went although the removal is not on record")
	}
}

/*
After a failover the new leader holds no registration of the host, only its fact: the removal is
recorded on that. A host neither the state nor the registry knows has nothing to record, and its
Deregister is no error.
*/
func TestAnExternalDeregisterOnANewLeaderUsesTheStoredFact(t *testing.T) {
	srv, _, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	store.externals[model.AgentID("edge-1", "edge-1")] = ExternalFact{Node: "edge-1", Address: "203.0.113.10", LastSeen: at(-time.Hour)}
	srv.SetPresenceSources(store, nil)
	if _, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-9")); err != nil {
		t.Fatal(err)
	}
	facts, _, removals := store.externalState()
	if got := facts[model.AgentID("edge-1", "edge-1")]; removals != 1 || !got.Removed.Equal(presenceNow) || got.Address != "203.0.113.10" {
		t.Errorf("%d removals, edge-1 = %+v; want edge-1's stored fact removed now", removals, got)
	}
	if _, ok := facts[model.AgentID("edge-9", "edge-9")]; ok {
		t.Error("a host nobody knew got a fact")
	}
}

// A registration that arrives after the removal lifts it; one sent before it (handled after it) keeps
// it, since that agent is leaving and its registration runs out on its own.
func TestAnExternalRegistrationLiftsOnlyAnOlderRemoval(t *testing.T) {
	srv, _, clock := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	id := model.AgentID("edge-1", "edge-1")
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}

	store.gate = make(chan struct{})
	clock.set(at(10 * time.Second))
	deregDone := make(chan error, 1)
	go func() {
		_, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1"))
		deregDone <- err
	}()
	<-store.entered
	clock.set(at(5 * time.Second))
	regDone := make(chan error, 1)
	go func() {
		_, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10"))
		regDone <- err
	}()
	select {
	case err := <-regDone:
		t.Fatalf("the Register finished (%v) while the agent's Deregister held it", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(store.gate)
	if err := <-deregDone; err != nil {
		t.Fatal(err)
	}
	if err := <-regDone; err != nil {
		t.Fatal(err)
	}
	if facts, _, _ := store.externalState(); !facts[id].Removed.Equal(at(10 * time.Second)) {
		t.Fatalf("edge-1 = %+v: a registration sent before the removal lifted it", facts[id])
	}

	clock.set(at(time.Minute))
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	if facts, _, _ := store.externalState(); !facts[id].Removed.IsZero() || !facts[id].LastSeen.Equal(at(time.Minute)) {
		t.Errorf("edge-1 = %+v: the host back after its removal is still removed", facts[id])
	}
}

/*
Degraded, an external agent is the 2.5 one: nothing stored, the Deregister acknowledged at once. A
leader that has not loaded its state yet cannot promise the removal and is not degraded either, so
it answers Unavailable, as for a pod.
*/
func TestAnExternalAgentWithoutAStore(t *testing.T) {
	srv, reg, _ := newPresenceServer(t, true)
	store := newFakeDepartures()
	srv.SetPresenceSources(store, nil)
	srv.SetDegraded(true)
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1")); err != nil {
		t.Fatal(err)
	}
	if facts, puts, removals := store.externalState(); len(facts) != 0 || len(puts) != 0 || removals != 0 {
		t.Errorf("degraded: facts %v, %d puts, %d removals; want nothing stored", facts, len(puts), removals)
	}
	if reg.Count() != 0 {
		t.Error("degraded: the registration survived the Deregister")
	}

	srv.SetPresenceSources(nil, nil)
	srv.SetDegraded(false)
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	_, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1"))
	wantGRPCCode(t, err, codes.Unavailable, "")
	if reg.Count() != 1 {
		t.Error("the registration went before the removal could be recorded")
	}
	srv.SetDegraded(true)
	if _, err := srv.Deregister(gatewayCtx(), hostDeregisterReq("edge-1")); err != nil || reg.Count() != 0 {
		t.Errorf("degraded Deregister = %v with %d registrations, want the 2.5 ACK", err, reg.Count())
	}
}
