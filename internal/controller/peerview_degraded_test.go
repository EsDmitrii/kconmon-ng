package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	coordv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// newDegradedRig is the lost rig's controller leading degraded from the start (403 on pods: no
// presence sources), its nodes' agents registered at 10.0.0.<i> as "node-<i>/zone".
func newDegradedRig(t *testing.T, topology config.TopologyConfig, nodes ...string) *lostRig {
	t.Helper()
	r := newLostRig(t, topology, nodes...)
	r.c.grpcServer.SetDegraded(true)
	for i := range nodes {
		r.register(fmt.Sprintf("node-%d", i+1), fmt.Sprintf("10.0.0.%d", i+1))
	}
	return r
}

func (r *lostRig) watch(nodes ...string) map[string]*fakePeerStream {
	r.t.Helper()
	out := map[string]*fakePeerStream{}
	for _, n := range nodes {
		out[n] = subscribePeers(r.t.(*testing.T), r.c.grpcServer, agentID(n))
		drainPeerUpdates(out[n], 10*r.c.grpcServer.peerBroadcastWindow)
	}
	return out
}

// planned reports whether id is anybody's peer: in the plan, or in the view under full mesh.
func planned(r *lostRig, id string) bool {
	plan := r.c.ProbePlan()
	if plan == nil {
		return slices.ContainsFunc(r.c.grpcServer.view.Load().peers, func(a model.AgentInfo) bool { return a.ID == id })
	}
	for _, peers := range plan {
		if slices.Contains(peers, id) {
			return true
		}
	}
	return false
}

/*
A node that hangs while the leader is degraded: its registration runs out, and nothing else tells the
leader whether it left or died. It stays in every neighbour's list and in the plan, flagged lost, with
what it registered with, so its probes go on for the whole hang; the ticks that follow keep it.
*/
func TestADegradedLeaderKeepsANodeThatHangs(t *testing.T) {
	r := newLostRig(t, sparse(2), "node-1/zone-a", "node-2/zone-a", "node-3/zone-b", "node-4/zone-b", "node-5/zone-b")
	r.c.grpcServer.SetDegraded(true)
	for i := 1; i <= 5; i++ {
		node := fmt.Sprintf("node-%d", i)
		r.register(node, fmt.Sprintf("10.0.0.%d", i), func(m *pb.AgentMeta) {
			if node == "node-3" {
				m.Zone = "zone-x"
			}
		})
	}
	if !planned(r, agentID("node-3")) {
		t.Fatal("precondition: node-3 is nobody's peer")
	}
	streams := r.watch("node-1", "node-2", "node-4", "node-5")

	r.expire(agentID("node-3"))

	if !planned(r, agentID("node-3")) {
		t.Errorf("node-3 left the plan when its registration ran out: %v", r.c.ProbePlan())
	}
	for node, stream := range streams {
		u := r.lastSync(stream)
		if want := r.c.ProbePlan()[agentID(node)]; !slices.Equal(peerIDs(u.GetPeers()), want) {
			t.Errorf("%s: list %v, want the plan's %v", node, peerIDs(u.GetPeers()), want)
		}
		if slices.Contains(r.c.ProbePlan()[agentID(node)], agentID("node-3")) {
			wantLostPeer(t, node+" FULL_SYNC", u.GetPeers(), agentID("node-3"), "10.0.0.3", "zone-x", 18080, 19090)
		}
		if !slices.Contains(echoAddrs(u.GetFleetEchoes()), "10.0.0.3:19090") {
			t.Errorf("%s: echoes %v miss node-3's", node, echoAddrs(u.GetFleetEchoes()))
		}
	}

	r.c.refreshPeers()
	if !planned(r, agentID("node-3")) {
		t.Error("a refresh dropped node-3")
	}
	if got := len(r.c.grpcServer.view.Load().peers); got != 5 {
		t.Errorf("%d peers in the view, want 5", got)
	}
}

// A node lost when the leader degrades (its registration ran out with presence on) stays listed lost,
// at its registration's address: degrading must not resolve an outage already in progress.
func TestANodeLostWhenTheLeaderDegradesStaysListed(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.lead()
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	r.expire(agentID("node-2"))
	wantLostPeer(t, "with presence", r.lastSync(stream).GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 18080, 19090)

	// dropPresence's order: the sources go first, then the flag.
	r.c.grpcServer.SetPresenceSources(nil, nil)
	r.c.refreshPeers()
	r.c.grpcServer.SetDegraded(true)
	r.c.refreshPeers()
	wantLostPeer(t, "degraded", r.initialSync(agentID("node-1")).GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 18080, 19090)
	if got := collectFor(stream, 10*r.c.grpcServer.peerBroadcastWindow); len(got) != 0 {
		t.Errorf("%d FULL_SYNCs across the switch, want none: the lists did not change", len(got))
	}
}

/*
A graceful Deregister while degraded removes the node at once, whether its registration was still
there or had already run out (the registry then announces nothing), and a 2.x agent's (no pod UID)
the same.
*/
func TestADegradedLeaderDropsANodeThatDeregisters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(*lostRig)
		req    *pb.DeregisterRequest
	}{
		{"registered", func(*lostRig) {}, &pb.DeregisterRequest{AgentId: agentID("node-3"), PodUid: podUID("node-3")}},
		{"after its registration ran out", func(r *lostRig) { r.expire(agentID("node-3")) },
			&pb.DeregisterRequest{AgentId: agentID("node-3"), PodUid: podUID("node-3")}},
		{"2.x agent after its registration ran out", func(r *lostRig) { r.expire(agentID("node-3")) },
			&pb.DeregisterRequest{AgentId: agentID("node-3")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDegradedRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a")
			streams := r.watch("node-1", "node-2")
			tc.before(r)

			if _, err := r.c.grpcServer.Deregister(context.Background(), tc.req); err != nil {
				t.Fatalf("Deregister: %v", err)
			}
			for node, stream := range streams {
				if ids := peerIDs(r.lastSync(stream).GetPeers()); slices.Contains(ids, agentID("node-3")) {
					t.Errorf("%s: list %v still has node-3", node, ids)
				}
			}
			r.c.refreshPeers()
			if planned(r, agentID("node-3")) {
				t.Errorf("node-3 back in the plan after a refresh: %v", r.c.ProbePlan())
			}
		})
	}
}

// A kept node whose agent registers again is a member like any other, and kept again if it hangs again.
func TestAKeptNodeThatRegistersAgainIsAMember(t *testing.T) {
	r := newDegradedRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	stream := r.watch("node-1")["node-1"]
	r.expire(agentID("node-2"))
	wantLostPeer(t, "hung", r.lastSync(stream).GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 18080, 19090)

	r.register("node-2", "10.0.0.22") // a recreated sandbox, a new address
	u := r.lastSync(stream)
	if p := byID(u.GetPeers())[agentID("node-2")]; p == nil || p.GetLost() || p.GetPodIp() != "10.0.0.22" {
		t.Fatalf("back: node-2 listed as %v, want registered at 10.0.0.22", p)
	}
	if got := len(u.GetPeers()); got != 1 {
		t.Errorf("back: %d peers, want 1", got)
	}

	r.expire(agentID("node-2"))
	wantLostPeer(t, "hung again", r.lastSync(stream).GetPeers(), agentID("node-2"), "10.0.0.22", "zone-a", 18080, 19090)
}

/*
A kept node whose Node object is deleted drops out even while degraded, as soon as the node informer
says so; when degraded mode ends the lists come from the objects again, and a kept node whose pod is
still there and silent is lost by presence, at what it registered with.
*/
func TestLeavingDegradedModePlansFromTheObjects(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a", "node-4/zone-a")
	for i := 1; i <= 4; i++ {
		r.pod(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	r.c.grpcServer.SetDegraded(true)
	for i := 1; i <= 4; i++ {
		r.register(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	stream := r.watch("node-1")["node-1"]
	r.expire(agentID("node-3"))
	r.expire(agentID("node-4"))
	r.nodes.onNodeDelete(readyNode("node-4", "zone-a"))
	r.pods.onPodDelete(agentPodObject(podName("node-4"), podUID("node-4"), "node-4", 0))
	r.c.refreshPeers() // the node informer's change, as its callback kicks it
	if got := peerIDs(r.lastSync(stream).GetPeers()); !slices.Equal(got, []string{agentID("node-2"), agentID("node-3")}) {
		t.Fatalf("degraded: list %v, want node-2 and node-3 kept, node-4 deleted", got)
	}

	// raisePresence's order: the sources (the leader's sync, ten minutes back), then the flag.
	r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	r.c.grpcServer.SetDegraded(false)
	r.clock.set(presenceNow)
	r.c.refreshPeers()
	u := r.initialSync(agentID("node-1"))
	if got := peerIDs(u.GetPeers()); !slices.Equal(got, []string{agentID("node-2"), agentID("node-3")}) {
		t.Fatalf("presence on: list %v, want node-2 and node-3", got)
	}
	wantLostPeer(t, "presence on", u.GetPeers(), agentID("node-3"), "10.0.0.3", "zone-a", 18080, 19090)
}

/*
Presence coming back starts the leader's sync grace, in which a silent agent counts as departed: the
leader has not heard from it yet. A node the leader kept silent stays listed lost through it, at what
it registered with, until presence decides (lost here, once the grace is over); one it did not keep
waits for the grace as before.
*/
func TestASilentKeptNodeStaysListedThroughTheSyncGrace(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a")
	for i := 1; i <= 3; i++ {
		r.pod(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	r.c.grpcServer.SetDegraded(true)
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")
	stream := r.watch("node-1")["node-1"]
	r.expire(agentID("node-2"))
	wantLostPeer(t, "degraded", r.lastSync(stream).GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 18080, 19090)

	r.clock.set(presenceNow)
	r.c.grpcServer.SetPresenceSources(r.store, r.pods) // the sync grace runs from now
	r.c.grpcServer.SetDegraded(false)
	r.c.refreshPeers()
	if np := Presence(mustPresenceInput(t, r)); np["node-2"].Reason != whyLeaderSync {
		t.Fatalf("precondition: node-2 is %s/%s, want inside the sync grace", np["node-2"].State, np["node-2"].Reason)
	}
	u := r.initialSync(agentID("node-1"))
	if got := peerIDs(u.GetPeers()); !slices.Equal(got, []string{agentID("node-2")}) {
		t.Fatalf("in the grace: list %v, want node-2 kept, node-3 (never heard of) waiting", got)
	}
	wantLostPeer(t, "in the grace", u.GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 18080, 19090)

	r.clock.set(at(PresenceGrace + time.Second))
	r.c.refreshPeers()
	u = r.initialSync(agentID("node-1"))
	if got := peerIDs(u.GetPeers()); !slices.Equal(got, []string{agentID("node-2"), agentID("node-3")}) {
		t.Fatalf("after the grace: list %v, want node-2 and node-3 lost", got)
	}
	wantLostPeer(t, "after the grace", u.GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 18080, 19090)
}

func mustPresenceInput(t *testing.T, r *lostRig) *PresenceInput {
	t.Helper()
	in, ok := r.c.presenceInput(r.c.registry.GetAll())
	if !ok {
		t.Fatal("no presence input")
	}
	return in
}

/*
Two registrations of one node while degraded (a 2.x agent beside a 3.0 one): the newer one leaving
gracefully takes the node out, and the older one running out later does not bring it back. Only the
older one heartbeating after the departure, alive after all, keeps the node.
*/
func TestANewerDeregisterWinsOverAStaleRegistration(t *testing.T) {
	for _, alive := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale heartbeats %v", alive), func(t *testing.T) {
			r := newDegradedRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
			stale := "node-2-agent-old"
			r.c.registry.Register(model.AgentInfo{ID: stale, NodeName: "node-2", PodName: "agent-old", PodIP: "10.0.0.12",
				JoinedAt: time.Now().Add(-time.Hour)})
			r.register("node-2", "10.0.0.2") // the newer one is what the node is kept with
			stream := r.watch("node-1")["node-1"]

			if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
				AgentId: agentID("node-2"), PodUid: podUID("node-2"),
			}); err != nil {
				t.Fatalf("Deregister: %v", err)
			}
			if alive {
				r.c.registry.Heartbeat(stale)
				r.c.refreshPeers() // the next tick sees it
			}
			r.expire(stale)

			got := peerIDs(r.lastSync(stream).GetPeers())
			if want := alive; slices.Contains(got, stale) != want {
				t.Errorf("list %v: node-2 kept = %v, want %v", got, !want, want)
			}
			if slices.Contains(got, agentID("node-2")) {
				t.Errorf("list %v still has the agent that left", got)
			}
		})
	}
}

// leaseRig is a Lease held by ctrl-a, as the election leaves it, in a fake cluster.
func leaseRig(t *testing.T) (*fake.Clientset, func(string)) {
	t.Helper()
	holder := "ctrl-a"
	client := fake.NewClientset(&coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "kconmon-ng-controller", Namespace: "kconmon"},
		Spec:       coordv1.LeaseSpec{HolderIdentity: &holder},
	})
	hand := func(to string) {
		t.Helper()
		l, err := client.CoordinationV1().Leases("kconmon").Get(context.Background(), "kconmon-ng-controller", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		l.Spec.HolderIdentity = &to
		if _, err := client.CoordinationV1().Leases("kconmon").Update(context.Background(), l, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return client, hand
}

func leaseKept(t *testing.T, client *fake.Clientset) string {
	t.Helper()
	l, err := client.CoordinationV1().Leases("kconmon").Get(context.Background(), "kconmon-ng-controller", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l.Annotations[keptAnnotation]
}

// useLease gives r's controller the Lease writer as identity and starts its term's kept set.
func (r *lostRig) useLease(client *fake.Clientset, identity string) {
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	r.c.keptStore.Store(newKeptLease(client.CoordinationV1().Leases("kconmon"), "kconmon-ng-controller", identity))
	r.c.seedKept(ctx)
}

func (r *lostRig) flushKept() {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !r.c.keptStore.Load().flush(ctx) {
		r.t.Fatal("kept peers not written")
	}
}

/*
A leader change while degraded: the leader keeps its kept set on the Lease, and the next one takes it
over, so a node already hung at the handover (it never registers with the new leader) stays listed
lost at what it registered with. A node that left gracefully before the handover is not on it: the
Deregister is acknowledged once the set without it is written. The demoted replica keeps nothing, and
a leader with presence clears the set.
*/
func TestALeaderChangeWhileDegradedKeepsTheNodesTheOldLeaderKept(t *testing.T) {
	nodes := []string{"node-1/zone-a", "node-2/zone-a", "node-3/zone-a", "node-4/zone-a"}
	client, hand := leaseRig(t)

	old := newLostRig(t, fullMesh(), nodes...)
	old.useLease(client, "ctrl-a")
	old.c.grpcServer.SetDegraded(true)
	for i := 1; i <= 4; i++ {
		old.register(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	old.expire(agentID("node-3"))
	if _, err := old.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-4"), PodUid: podUID("node-4"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	stored := leaseKept(t, client)
	if !strings.Contains(stored, agentID("node-3")) || strings.Contains(stored, agentID("node-4")) {
		t.Fatalf("lease kept %s, want node-3 and not node-4 by the time the Deregister is acknowledged", stored)
	}

	hand("ctrl-b")
	old.c.SetLeader(false)
	if old.c.kept.byNode != nil {
		t.Errorf("the demoted replica still keeps %d nodes", len(old.c.kept.byNode))
	}

	r := newLostRig(t, fullMesh(), nodes...)
	r.c.grpcServer.SetDegraded(true)
	r.register("node-1", "10.0.0.1") // a registration that beats the read
	r.useLease(client, "ctrl-b")
	r.register("node-2", "10.0.0.2") // node-3 is still hung
	u := r.initialSync(agentID("node-1"))
	if got := peerIDs(u.GetPeers()); !slices.Equal(got, []string{agentID("node-2"), agentID("node-3")}) {
		t.Fatalf("new leader: list %v, want node-2 and node-3 kept, not node-4", got)
	}
	wantLostPeer(t, "new leader", u.GetPeers(), agentID("node-3"), "10.0.0.3", "zone-a", 18080, 19090)

	// The old replica writes nothing more: it is not the holder.
	old.c.keptStore.Load().set("[]", 0)
	old.flushKept()
	if got := leaseKept(t, client); !strings.Contains(got, agentID("node-3")) {
		t.Errorf("a replica that lost the lease overwrote the kept set: %q", got)
	}

	for i := 1; i <= 3; i++ {
		r.pod(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	r.c.grpcServer.SetDegraded(false)
	if err := r.c.recordPendingDepartures(context.Background(), r.store); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.store.Departure(podUID("node-4")); !ok {
		t.Error("presence on: node-4's departure, acknowledged by the old leader, is not in the state")
	}
	r.c.refreshPeers()
	r.flushKept()
	if got := leaseKept(t, client); got != "" {
		t.Errorf("presence on: the lease still keeps %s", got)
	}
}

func (f *fakeDepartures) RecordDepartures(ctx context.Context, facts map[string]DepartedFact) error {
	for uid, fact := range facts {
		if err := f.RecordDeparture(ctx, uid, fact); err != nil {
			return err
		}
	}
	return nil
}

/*
A graceful reboot acknowledged while degraded and still going on when presence comes back: the
departure the leader kept is written to the state as presence comes on, so after the sync grace the
pod reads departed (a planned departure, spec 2.2) rather than lost, and nobody probes the node.
*/
func TestADepartureWhileDegradedIsRecordedWhenPresenceReturns(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.c.grpcServer.SetDegraded(true)
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")
	deregisteredAt := r.clock.now()
	if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-2"), PodUid: podUID("node-2"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if got := r.c.kept.pendingDepartures(); !got[podUID("node-2")].At.Equal(deregisteredAt) || got[podUID("node-2")].Node != "node-2" {
		t.Fatalf("pending departures %+v, want node-2's at %v", got, deregisteredAt)
	}

	r.clock.set(presenceNow)
	r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	r.c.grpcServer.SetDegraded(false)
	if err := r.c.recordPendingDepartures(context.Background(), r.store); err != nil {
		t.Fatal(err)
	}
	if f, ok := r.store.Departure(podUID("node-2")); !ok || !f.At.Equal(deregisteredAt) || f.Node != "node-2" {
		t.Fatalf("state: departure of node-2's pod = %+v, %v", f, ok)
	}
	if got := r.c.kept.pendingDepartures(); len(got) != 0 {
		t.Errorf("still pending after the write: %+v", got)
	}

	r.clock.set(at(PresenceGrace + time.Second))
	r.c.refreshPeers()
	if np := Presence(mustPresenceInput(t, r))["node-2"]; np.State != PresenceDeparted || np.Reason != whyDeregistered {
		t.Errorf("after the grace node-2 is %s/%s, want departed/%s", np.State, np.Reason, whyDeregistered)
	}
	if got := peerIDs(r.initialSync(agentID("node-1")).GetPeers()); len(got) != 0 {
		t.Errorf("after the grace: list %v, want nobody", got)
	}
}

// A departure kept while degraded and not stored yet rides on the Lease: the next leader takes it over
// and writes it once it has the state, and only then the annotation goes.
func TestAPendingDepartureSurvivesAFailover(t *testing.T) {
	client, hand := leaseRig(t)
	old := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	old.useLease(client, "ctrl-a")
	old.c.grpcServer.SetDegraded(true)
	old.register("node-1", "10.0.0.1")
	old.register("node-2", "10.0.0.2")
	deregisteredAt := old.clock.now()
	if _, err := old.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-2"), PodUid: podUID("node-2"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if got := leaseKept(t, client); !strings.Contains(got, `"departed"`) || !strings.Contains(got, podUID("node-2")) {
		t.Fatalf("lease %s, want node-2's departure by the time the Deregister is acknowledged", got)
	}
	hand("ctrl-b")
	old.c.SetLeader(false)

	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.useLease(client, "ctrl-b")
	if got := r.c.kept.pendingDepartures(); !got[podUID("node-2")].At.Equal(deregisteredAt) {
		t.Fatalf("new leader: pending %+v, want node-2's departure taken over", got)
	}
	r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	r.c.refreshPeers() // presence on: the peers leave the annotation, the departure stays until stored
	r.flushKept()
	if got := leaseKept(t, client); strings.Contains(got, `"peers"`) || !strings.Contains(got, podUID("node-2")) {
		t.Fatalf("presence on, not stored yet: lease %s, want the departure alone", got)
	}
	if err := r.c.recordPendingDepartures(context.Background(), r.store); err != nil {
		t.Fatal(err)
	}
	if f, ok := r.store.Departure(podUID("node-2")); !ok || !f.At.Equal(deregisteredAt) {
		t.Fatalf("state: departure of node-2's pod = %+v, %v", f, ok)
	}
	r.c.refreshPeers()
	r.flushKept()
	if got := leaseKept(t, client); got != "" {
		t.Errorf("stored: the lease still carries %s", got)
	}
}

// A node that registers again after its departure while degraded needs the departure no more.
func TestARegistrationVoidsAPendingDeparture(t *testing.T) {
	r := newDegradedRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-2"), PodUid: podUID("node-2"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if len(r.c.kept.pendingDepartures()) != 1 {
		t.Fatal("precondition: no pending departure")
	}
	r.clock.set(r.clock.now().Add(time.Minute))
	r.register("node-2", "10.0.0.2")
	if got := r.c.kept.pendingDepartures(); len(got) != 0 {
		t.Errorf("pending after node-2 registered again: %+v", got)
	}
}
