package controller

import (
	"bytes"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func hostAgentID(node string) string { return model.AgentID(node, node) }

// registerHost is node's host registering through the gateway at the address every test host uses.
func registerHost(t *testing.T, srv *GRPCServer, node string) {
	t.Helper()
	if _, err := srv.Register(gatewayCtx(), hostRegisterReq(node, "203.0.113.10")); err != nil {
		t.Fatalf("Register(%s): %v", node, err)
	}
}

// hostSeries is the external part of node_agent for node.
func hostSeries(all map[string]float64, node string) map[string]float64 {
	out := map[string]float64{}
	for k, v := range seriesOfNode(all, node) {
		if strings.Contains(k, "external=true") {
			out[k] = v
		}
	}
	return out
}

// wantHostSeries is node's external series one-hot on state, in the zone every test host registers in.
func wantHostSeries(node string, state PresenceState) map[string]float64 {
	out := map[string]float64{}
	for _, s := range PresenceStates {
		out[fmt.Sprintf("external=true,node=%s,state=%s,zone=external", node, s)] = boolValue(s == state)
	}
	return out
}

func (r *handoverRig) waitHost(node string, state PresenceState) {
	r.t.Helper()
	want := wantHostSeries(node, state)
	waitUntil(r.t, node+" reads "+string(state), func() bool {
		r.c.kickPeers()
		return maps.Equal(hostSeries(r.series("test_node_agent"), node), want)
	})
}

// lockedBuffer is a log sink the controller's goroutines can write to while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

// lastPeers is the peer list of the newest FULL_SYNC on stream, by id; it fails when none came.
func lastPeers(t *testing.T, stream *fakePeerStream) map[string]*pb.AgentMeta {
	t.Helper()
	updates := drainPeerUpdates(stream, 200*time.Millisecond)
	if len(updates) == 0 {
		t.Fatal("no FULL_SYNC arrived")
	}
	return byID(updates[len(updates)-1].GetPeers())
}

/*
An external agent on one leader: its registration is stored with when it was seen, and the sighting
is refreshed at most hourly while it stays registered, as one coalesced write. Silent past the grace
it is lost: the gauge says so and the cluster keeps probing it, flagged lost. A day later it leaves
the lists while it stays lost; a week later it is forgotten: its fact and its series go, with one
warning.
*/
func TestAnExternalAgentIsLostThenListedForADayThenForgotten(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
		stateObject(t, emptyState()))
	logs := captureLogs(t)
	r.start()
	r.lead()
	r.waitPresence()
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	registerHost(t, r.c.grpcServer, "edge-1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	r.waitHost("edge-1", PresenceRegistered)
	r.timers.fire()
	if got := storedState(t, r.client).External[hostAgentID("edge-1")]; got.Node != "edge-1" ||
		got.Address != "203.0.113.10" || !got.LastSeen.Equal(presenceNow) || !got.Removed.IsZero() {
		t.Fatalf("stored fact = %+v, want edge-1 seen at its registration", got)
	}
	if got := seriesOfNode(r.series("test_node_agent_pod"), "edge-1"); len(got) != 0 {
		t.Errorf("node_agent_pod of an external agent: %v", got)
	}

	r.clock.Step(30 * time.Minute)
	r.c.refreshPeers()
	if got := r.timers.armed(); len(got) != 0 {
		t.Fatalf("armed %v: a sighting half an hour old was rewritten", got)
	}
	r.clock.Step(31 * time.Minute)
	r.c.refreshPeers()
	r.c.refreshPeers()
	updates := r.stateActions("update")
	if n := r.timers.fire(); n != 1 {
		t.Fatalf("%d windows fired, want the refresh's one", n)
	}
	if n := r.stateActions("update") - updates; n != 1 {
		t.Errorf("%d state writes for the hourly refresh, want one", n)
	}
	refreshed := presenceNow.Add(61 * time.Minute)
	if got := storedState(t, r.client).External[hostAgentID("edge-1")]; !got.LastSeen.Equal(refreshed) {
		t.Fatalf("stored lastSeen = %v, want %v", got.LastSeen, refreshed)
	}

	expireRegistration(t, r.c, hostAgentID("edge-1"))
	r.waitHost("edge-1", PresenceDeparted) // inside the grace from when its registration ran out
	r.clock.Step(time.Minute + PresenceGrace)
	r.waitHost("edge-1", PresenceLost)
	peers := lastPeers(t, stream)
	if p, ok := peers[hostAgentID("edge-1")]; !ok || !p.GetLost() || p.GetPodIp() != "203.0.113.10" ||
		p.GetHttpPort() != 8080 || p.GetUdpPort() != 8081 || p.GetNodeName() != "edge-1" {
		t.Fatalf("node-1's FULL_SYNC lists edge-1 as %v (%v), want it lost at its stored address", p, ok)
	}

	r.clock.Step(24 * time.Hour)
	r.waitHost("edge-1", PresenceLost)
	if _, ok := lastPeers(t, stream)[hostAgentID("edge-1")]; ok {
		t.Error("edge-1 is still listed a day after it turned lost")
	}

	r.clock.Step(6 * 24 * time.Hour)
	r.c.refreshPeers()
	if got := seriesOfNode(r.series("test_node_agent"), "edge-1"); len(got) != 0 {
		t.Errorf("edge-1's series outlived the refresh that forgot it: %v", got)
	}
	r.c.refreshPeers()
	r.timers.fire()
	if _, ok := storedState(t, r.client).External[hostAgentID("edge-1")]; ok {
		t.Error("the fact of an agent lost for a week survived")
	}
	if n := strings.Count(logs.String(), "level=WARN msg=\"forgetting an external agent"); n != 1 {
		t.Errorf("%d warnings about forgetting edge-1, want one:\n%s", n, logs.String())
	}
	if got := seriesOfNode(r.series("test_node_agent"), "node-1"); !maps.Equal(got,
		wantAgentSeries("node-1", "zone-a", PresenceRegistered)) {
		t.Errorf("node-1's series = %v", got)
	}
}

// An external Deregister is on record before its ACK and reads departed; the agent back later lifts
// the removal and reads registered.
func TestAnExternalDeregisterIsOnRecordBeforeItsACK(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), stateObject(t, emptyState()))
	r.start()
	r.lead()
	r.waitPresence()
	registerHost(t, r.c.grpcServer, "edge-1")
	r.timers.fire()

	r.clock.Step(time.Minute)
	if _, err := r.c.grpcServer.Deregister(gatewayCtx(), hostDeregisterReq("edge-1")); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	removedAt := presenceNow.Add(time.Minute)
	if got := storedState(t, r.client).External[hostAgentID("edge-1")]; !got.Removed.Equal(removedAt) {
		t.Fatalf("stored fact = %+v when the Deregister returned, want it removed at %v", got, removedAt)
	}
	r.waitHost("edge-1", PresenceDeparted)
	r.clock.Step(time.Hour)
	r.waitHost("edge-1", PresenceDeparted)

	registerHost(t, r.c.grpcServer, "edge-1")
	r.waitHost("edge-1", PresenceRegistered)
	r.timers.fire()
	if got := storedState(t, r.client).External[hostAgentID("edge-1")]; !got.Removed.IsZero() {
		t.Errorf("stored fact = %+v after the agent came back, want the removal lifted", got)
	}
}

/*
Failover: the new leader holds no registration of any external agent, only the stored facts. Inside
its grace nothing reads lost; past it a host that came back is registered, a removed one departed,
a silent one lost (listed while it is less than a day lost, by its stored sighting), and one silent
for over a week is forgotten.
*/
func TestANewLeaderReadsTheExternalAgentsFromTheState(t *testing.T) {
	st := emptyState()
	fact := func(node string, seen time.Time) ExternalFact {
		return ExternalFact{
			Node: node, Zone: "external", Address: "203.0.113.10", Ports: map[string]int{"http": 8080, "udp": 8081},
			Labels: map[string]string{model.LabelExternal: "true"}, LastSeen: seen,
		}
	}
	st.External[hostAgentID("edge-back")] = fact("edge-back", presenceNow.Add(-5*time.Minute))
	gone := fact("edge-gone", presenceNow.Add(-2*time.Hour))
	gone.Removed = presenceNow.Add(-time.Hour)
	st.External[hostAgentID("edge-gone")] = gone
	st.External[hostAgentID("edge-quiet")] = fact("edge-quiet", presenceNow.Add(-2*time.Hour))
	st.External[hostAgentID("edge-old")] = fact("edge-old", presenceNow.Add(-30*time.Hour))
	st.External[hostAgentID("edge-ancient")] = fact("edge-ancient", presenceNow.Add(-8*24*time.Hour))

	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"), stateObject(t, st))
	logs := captureLogs(t)
	r.start()
	r.lead()
	r.waitPresence()
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	r.waitHost("edge-gone", PresenceDeparted)
	for _, host := range []string{"edge-quiet", "edge-old", "edge-ancient"} {
		if got := hostSeries(r.series("test_node_agent"), host); got[fmt.Sprintf(
			"external=true,node=%s,state=lost,zone=external", host)] != 0 {
			t.Errorf("%s reads lost inside the new leader's grace: %v", host, got)
		}
	}

	registerHost(t, r.c.grpcServer, "edge-back")
	r.clock.Step(PresenceGrace + time.Second)
	r.waitHost("edge-back", PresenceRegistered)
	r.waitHost("edge-gone", PresenceDeparted)
	r.waitHost("edge-quiet", PresenceLost)
	r.waitHost("edge-old", PresenceLost)
	waitUntil(t, "edge-ancient forgotten", func() bool {
		r.c.kickPeers()
		return len(seriesOfNode(r.series("test_node_agent"), "edge-ancient")) == 0
	})

	peers := lastPeers(t, stream)
	if p, ok := peers[hostAgentID("edge-quiet")]; !ok || !p.GetLost() {
		t.Errorf("edge-quiet listed as %v (%v), want lost", p, ok)
	}
	if p, ok := peers[hostAgentID("edge-back")]; !ok || p.GetLost() {
		t.Errorf("edge-back listed as %v (%v), want registered", p, ok)
	}
	for _, host := range []string{"edge-gone", "edge-old", "edge-ancient"} {
		if _, ok := peers[hostAgentID(host)]; ok {
			t.Errorf("%s is listed", host)
		}
	}
	r.timers.fire()
	stored := storedState(t, r.client).External
	if _, ok := stored[hostAgentID("edge-ancient")]; ok {
		t.Error("edge-ancient's fact survived")
	}
	if got := stored[hostAgentID("edge-gone")]; got.Removed.IsZero() {
		t.Error("edge-gone's removal was lost")
	}
	if !strings.Contains(logs.String(), "id="+hostAgentID("edge-ancient")) {
		t.Errorf("no warning names edge-ancient:\n%s", logs.String())
	}
}

// Degraded, external agents are the 2.5 ones: nothing stored, the Deregister acknowledged at once,
// and no presence series.
func TestADegradedLeaderServesExternalAgentsAsIn25(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"))
	r.start()
	r.lead()
	r.waitDegraded("store")
	registerHost(t, r.c.grpcServer, "edge-1")
	r.c.refreshPeers()
	if got := r.series("test_node_agent"); len(got) != 0 {
		t.Errorf("node_agent exported while degraded: %v", got)
	}
	if _, err := r.c.grpcServer.Deregister(gatewayCtx(), hostDeregisterReq("edge-1")); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if r.c.registry.Count() != 0 {
		t.Error("the registration survived the degraded Deregister")
	}
	if n := r.stateActions("update"); n != 0 {
		t.Errorf("%d state writes while degraded", n)
	}
}

/*
A host named like a cluster node is a separate entry everywhere: its own plan entry (the plan's
lists stay probersPerNode long, which a merged entry would break by listing both agents to the
node's probers), its own peer and its own node_agent series beside the node's, and neither one's
presence moves the other's.
*/
func TestAnExternalAgentNamedLikeANodeStaysApart(t *testing.T) {
	r := newLostRig(t, sparse(4), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a", "node-4/zone-a",
		"node-5/zone-a", "node-6/zone-a")
	r.lead()
	for i := 1; i <= 6; i++ {
		node := fmt.Sprintf("node-%d", i)
		r.pod(node, fmt.Sprintf("10.0.1.%d", i))
		r.register(node, fmt.Sprintf("10.0.1.%d", i))
	}
	if _, err := r.c.grpcServer.Register(gatewayCtx(), hostRegisterReq("node-3", "203.0.113.10")); err != nil {
		t.Fatal(err)
	}
	host := hostAgentID("node-3")

	plan := r.c.ProbePlan()
	for _, id := range []string{host, agentID("node-3")} {
		if _, ok := plan[id]; !ok {
			t.Fatalf("%s has no plan entry: %v", id, plan)
		}
	}
	probed := map[string]int{}
	for id, peers := range plan {
		if len(peers) != 4 {
			t.Errorf("%s probes %v, want 4 peers", id, peers)
		}
		for _, p := range peers {
			probed[p]++
		}
	}
	if probed[host] != 4 || probed[agentID("node-3")] != 4 {
		t.Errorf("the host is probed %d times and node-3's agent %d, want 4 each", probed[host], probed[agentID("node-3")])
	}

	r.c.refreshPeers()
	agents := exportedSeries(t, r.c, "test_node_agent")
	if got := hostSeries(agents, "node-3"); !maps.Equal(got, wantHostSeries("node-3", PresenceRegistered)) {
		t.Errorf("the host's series = %v", got)
	}
	if got := seriesOfNode(agents, "node-3"); len(got) != 2*len(PresenceStates) {
		t.Errorf("node-3 has %d node_agent series, want the node's and the host's: %v", len(got), got)
	}

	r.clock.set(presenceNow.Add(time.Hour))
	r.expire(agentID("node-3"))
	r.c.refreshPeers()
	agents = exportedSeries(t, r.c, "test_node_agent")
	if got := agents["external=false,node=node-3,state=lost,zone=zone-a"]; got != 1 {
		t.Errorf("node-3 does not read lost with the host still registered: %v", seriesOfNode(agents, "node-3"))
	}
	if got := hostSeries(agents, "node-3"); !maps.Equal(got, wantHostSeries("node-3", PresenceRegistered)) {
		t.Errorf("the host's series moved with node-3's agent: %v", got)
	}
	_, listed, _ := r.c.grpcServer.currentPeers()
	lost := map[string]bool{}
	for _, p := range listed {
		lost[p.ID] = p.Lost
	}
	if l, ok := lost[host]; !ok || l {
		t.Errorf("the registered host is listed %v (lost %v), want listed and not lost", ok, l)
	}
	if l, ok := lost[agentID("node-3")]; !ok || !l {
		t.Errorf("node-3's silent agent is listed %v (lost %v), want listed lost", ok, l)
	}
}

// Externals sharing a node name report one state, the liveliest; their series are one-hot with
// explicit zeros and carry the agent's own zone.
func TestExternalAgentsSharingANodeNameReportTheLiveliest(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a")
	old := ExternalFact{Node: "edge-1", Zone: "external", Address: "203.0.113.9", LastSeen: at(-5 * time.Hour),
		Labels: map[string]string{model.LabelExternal: "true"}}
	r.store.externals["edge-1-old-hostname"] = old
	r.lead()
	r.c.refreshPeers()
	agents := exportedSeries(t, r.c, "test_node_agent")
	if got := hostSeries(agents, "edge-1"); !maps.Equal(got, wantHostSeries("edge-1", PresenceLost)) {
		t.Fatalf("edge-1 = %v, want lost", got)
	}
	registerHost(t, r.c.grpcServer, "edge-1")
	agents = exportedSeries(t, r.c, "test_node_agent")
	if got := hostSeries(agents, "edge-1"); !maps.Equal(got, wantHostSeries("edge-1", PresenceRegistered)) {
		t.Errorf("edge-1 = %v, want registered: the live host speaks for the name", got)
	}
	keys := slices.Sorted(maps.Keys(hostSeries(agents, "edge-1")))
	if len(keys) != len(PresenceStates) {
		t.Errorf("edge-1 series %v, want one per state", keys)
	}
}

/*
A removed host comes back while the new leader cannot write yet (its sync window, where every agent
re-registers after a failover): the registration itself cannot lift the removal, so presence does once
it is on. Without that the stale removal would stay while the host is up: a later crash would read
departed instead of lost, and a removal a week old would forget the host.
*/
func TestARegistrationInTheSyncWindowLiftsAnOlderRemoval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		removed time.Duration
	}{{"removed an hour ago", time.Hour}, {"removed eight days ago", 8 * 24 * time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			st := emptyState()
			st.External[hostAgentID("edge-1")] = ExternalFact{
				Node: "edge-1", Zone: "external", Address: "203.0.113.10",
				Ports:    map[string]int{"http": 8080, "udp": 8081, "metrics": 9091},
				Labels:   map[string]string{model.LabelExternal: "true"},
				LastSeen: presenceNow.Add(-tc.removed), Removed: presenceNow.Add(-tc.removed),
			}
			r := newHandoverRig(t, readyNode("node-1", "zone-a"), stateObject(t, st))
			var hold atomic.Pointer[chan struct{}]
			var held atomic.Int32
			r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
				if gate := hold.Load(); gate != nil {
					held.Add(1)
					<-*gate
				}
				return false, nil, nil
			})
			gate := make(chan struct{})
			hold.Store(&gate)
			r.start()
			r.lead()
			waitUntil(t, "the term reads the state", func() bool { return held.Load() > 0 })
			registerHost(t, r.c.grpcServer, "edge-1")
			hold.Store(nil)
			close(gate)
			r.waitPresence()
			r.waitHost("edge-1", PresenceRegistered)
			r.timers.fire()
			if got := storedState(t, r.client).External[hostAgentID("edge-1")]; !got.Removed.IsZero() ||
				!got.LastSeen.Equal(presenceNow) {
				t.Fatalf("stored fact = %+v, want the removal lifted and the host seen at its registration", got)
			}

			r.clock.Step(2 * time.Hour)
			r.c.refreshPeers()
			expireRegistration(t, r.c, hostAgentID("edge-1"))
			r.clock.Step(time.Minute + PresenceGrace)
			r.waitHost("edge-1", PresenceLost)
			r.timers.fire()
			if _, ok := storedState(t, r.client).External[hostAgentID("edge-1")]; !ok {
				t.Error("the host's fact is gone")
			}
		})
	}
}

// One registration's refresh takes every sighting half an hour old with it, so many hosts cost about
// two writes an hour rather than one each.
func TestTheHourlyRefreshIsBatched(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), stateObject(t, emptyState()))
	r.start()
	r.lead()
	r.waitPresence()
	const hosts = 20
	for i := range hosts {
		registerHost(t, r.c.grpcServer, fmt.Sprintf("edge-%02d", i))
		r.c.refreshPeers()
		r.timers.fire()
		r.clock.Step(3 * time.Minute)
	}
	before := r.stateActions("update")
	for range 180 {
		r.clock.Step(time.Minute)
		r.c.refreshPeers()
		r.timers.fire()
	}
	writes := r.stateActions("update") - before
	if writes > 6 || writes < 3 {
		t.Errorf("%d state writes over three hours for %d hosts, want two an hour at most (and some)", writes, hosts)
	}
	now := r.c.grpcServer.now()
	for id, f := range storedState(t, r.client).External {
		if age := now.Sub(f.LastSeen); age >= time.Hour {
			t.Errorf("%s was last seen %v ago in the state", id, age)
		}
	}
}

// When a host's registration runs out, its last heartbeat is stored, so its lost time is not taken
// from a sighting up to an hour older.
func TestAnEvictionStoresTheLastHeartbeat(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), stateObject(t, emptyState()))
	r.start()
	r.lead()
	r.waitPresence()
	registerHost(t, r.c.grpcServer, "edge-1")
	r.c.refreshPeers()
	r.timers.fire()

	r.clock.Step(50 * time.Minute)
	heartbeat := presenceNow.Add(50 * time.Minute)
	r.c.registry.mu.Lock()
	a := r.c.registry.agents[hostAgentID("edge-1")]
	a.lastSeen, a.info.LastSeen = heartbeat, heartbeat
	r.c.registry.mu.Unlock()
	if n := r.c.registry.EvictStale(); n != 1 {
		t.Fatalf("%d evicted, want edge-1", n)
	}
	r.timers.fire()
	if got := storedState(t, r.client).External[hostAgentID("edge-1")]; !got.LastSeen.Equal(heartbeat) {
		t.Fatalf("stored lastSeen = %v, want the last heartbeat %v", got.LastSeen, heartbeat)
	}
	r.waitHost("edge-1", PresenceDeparted)
	r.clock.Step(time.Minute + PresenceGrace)
	r.waitHost("edge-1", PresenceLost)
}

// A registration sent before the host's Deregister and handled after it is a leaving agent's: presence
// does not lift the removal for it either, so its registration runs out into departed.
func TestPresenceKeepsARemovalNewerThanTheRegistration(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a")
	r.lead()
	registerHost(t, r.c.grpcServer, "edge-1")
	r.store.gate = make(chan struct{})
	r.clock.set(presenceNow.Add(10 * time.Second))
	deregDone := make(chan error, 1)
	go func() {
		_, err := r.c.grpcServer.Deregister(gatewayCtx(), hostDeregisterReq("edge-1"))
		deregDone <- err
	}()
	<-r.store.entered
	r.clock.set(presenceNow.Add(5 * time.Second))
	regDone := make(chan error, 1)
	go func() {
		_, err := r.c.grpcServer.Register(gatewayCtx(), hostRegisterReq("edge-1", "203.0.113.10"))
		regDone <- err
	}()
	close(r.store.gate)
	if err := <-deregDone; err != nil {
		t.Fatal(err)
	}
	if err := <-regDone; err != nil {
		t.Fatal(err)
	}
	r.clock.set(presenceNow.Add(time.Minute))
	r.c.refreshPeers()
	if f, _ := r.store.External(hostAgentID("edge-1")); !f.Removed.Equal(presenceNow.Add(10 * time.Second)) {
		t.Errorf("edge-1 = %+v: presence lifted a removal newer than the registration", f)
	}
}
