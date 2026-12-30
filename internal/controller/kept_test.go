package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus/testutil"
	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
)

/*
F1 through the term: the leader is degraded (the state ConfigMap forbidden), node-2 deregisters, the
grant comes back on the minute. The departure is in the state right after presence comes on, inside
the sync grace, and nothing is left pending: the term writes it, not a later tick.
*/
func TestTheTermStoresADegradedDepartureAsPresenceComesOn(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"),
		stateConfigMap(map[string]string{StateKey: stateJSON(t, emptyState())}))
	var broken atomic.Bool
	broken.Store(true)
	r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if broken.Load() {
			return true, nil, apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac"))
		}
		return false, nil, nil
	})
	r.start()
	r.lead()
	r.waitDegraded("forbidden")
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	registerPodAgent(t, r.c.grpcServer, "node-2", "10.0.1.2")
	if err := r.deregisterNode2(); err != nil {
		t.Fatal(err)
	}
	if n := len(r.c.kept.pendingDepartures()); n != 1 {
		t.Fatalf("%d departures pending while degraded, want 1", n)
	}

	broken.Store(false)
	r.clock.SetTime(presenceNow.Add(presenceRecheckInterval))
	r.waitPresence()
	// RecordDepartures commits before settle clears the in-memory queue.
	// Wait for both without advancing the term's fake clock another tick.
	waitUntil(t, "node-2's departure stored and settled", func() bool {
		_, ok := storedState(t, r.client).Departed[podUID("node-2")]
		return ok && len(r.c.kept.pendingDepartures()) == 0
	})
}

/*
The failover half: a new leader with presence from its start takes a pending departure over from the
Lease, stores it as presence comes on and clears the annotation.
*/
func TestANewLeaderWithPresenceStoresTheDeparturesItTookOver(t *testing.T) {
	holder := "ctrl-b"
	lease := &coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "kconmon-ng-controller", Namespace: testAgentNamespace,
			Annotations: map[string]string{keptAnnotation: `{"departed":{"` + podUID("node-2") + `":{"node":"node-2","at":"` +
				presenceNow.Add(-time.Minute).UTC().Format(time.RFC3339Nano) + `"}}}`}},
		Spec: coordv1.LeaseSpec{HolderIdentity: &holder},
	}
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"),
		stateConfigMap(map[string]string{StateKey: stateJSON(t, emptyState())}), lease)
	r.c.keptStore.Store(newKeptLease(r.client.CoordinationV1().Leases(testAgentNamespace), "kconmon-ng-controller", holder))
	r.start()
	r.lead()
	r.waitPresence()
	waitUntil(t, "node-2's departure in the state", func() bool {
		_, ok := storedState(t, r.client).Departed[podUID("node-2")]
		return ok
	})
	waitUntil(t, "the annotation cleared", func() bool {
		l, err := r.client.CoordinationV1().Leases(testAgentNamespace).Get(context.Background(), "kconmon-ng-controller", metav1.GetOptions{})
		return err == nil && l.Annotations[keptAnnotation] == ""
	})
	if n := len(r.c.kept.pendingDepartures()); n != 0 {
		t.Errorf("%d departures still pending", n)
	}
}

// A pending departure goes with its Node object: the pod goes with it, and the state would only
// collect the fact again.
func TestAPendingDepartureOfADeletedNodeIsDropped(t *testing.T) {
	r := newDegradedRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-2"), PodUid: podUID("node-2"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if len(r.c.kept.pendingDepartures()) != 1 {
		t.Fatal("precondition: no pending departure")
	}
	r.nodes.onNodeDelete(readyNode("node-2", "zone-a"))
	r.c.refreshPeers()
	if got := r.c.kept.pendingDepartures(); len(got) != 0 {
		t.Errorf("pending after node-2 was deleted: %+v", got)
	}
}

// capRig is a kept set of five registered nodes, three silent ones and six departures, one a minute.
func capRig() *keptPeers {
	k := &keptPeers{}
	agents := make([]model.AgentInfo, 0, 8)
	for i := range 8 {
		a := model.AgentInfo{ID: fmt.Sprintf("node-%d-agent", i), NodeName: fmt.Sprintf("node-%d", i),
			PodIP: fmt.Sprintf("10.0.0.%d", i), PodUID: fmt.Sprintf("uid-%d", i), Zone: "zone-a", HTTPPort: 8080, UDPPort: 9090}
		agents = append(agents, a)
	}
	k.note(agents, nil)
	k.note(agents[:5], nil) // node-5..7 went silent
	for i := range 6 {
		k.depart(fmt.Sprintf("gone-%d", i), DepartedFact{Node: fmt.Sprintf("old-%d", i), At: presenceNow.Add(time.Duration(i) * time.Minute)})
	}
	return k
}

/*
Past its budget the annotation leaves out the oldest departures first, then registered nodes, and the
silent nodes (outages in progress) last; what is left always fits.
*/
func TestTheKeptAnnotationKeepsToItsBudget(t *testing.T) {
	saved := keptAnnotationBudget
	t.Cleanup(func() { keptAnnotationBudget = saved })
	k := capRig()
	keptAnnotationBudget = 1 << 20
	full, _, over := k.encoded(false)
	if over != (keptOverflow{}) {
		t.Fatalf("over at a large budget: %+v", over)
	}
	for budget := len(full); budget >= 0; budget -= 7 {
		keptAnnotationBudget = budget
		v, _, over := k.encoded(false)
		if len(v) > budget {
			t.Fatalf("budget %d: annotation is %d bytes", budget, len(v))
		}
		var doc keptDoc
		if v != "" {
			if err := json.Unmarshal([]byte(v), &doc); err != nil {
				t.Fatal(err)
			}
		}
		deps := make([]string, 0, len(doc.Departed))
		for uid := range doc.Departed {
			deps = append(deps, uid)
		}
		slices.Sort(deps)
		// The departures kept are the newest ones.
		if want := 6 - over.departures; len(deps) != want ||
			(want > 0 && deps[0] != fmt.Sprintf("gone-%d", over.departures)) {
			t.Fatalf("budget %d: departures %v with %d left out, want the newest %d", budget, deps, over.departures, want)
		}
		silentKept := 0
		for _, p := range doc.Peers {
			if p.Node >= "node-5" {
				silentKept++
			}
		}
		if over.nodes > 0 && over.departures != 6 {
			t.Fatalf("budget %d: %d nodes left out while %d departures stay", budget, over.nodes, 6-over.departures)
		}
		if silentKept < 3 && len(doc.Peers) != silentKept {
			t.Fatalf("budget %d: a silent node left out while registered ones stay: %v", budget, doc.Peers)
		}
		if over.nodes != 8-len(doc.Peers) {
			t.Fatalf("budget %d: %d nodes reported left out, %d listed", budget, over.nodes, len(doc.Peers))
		}
	}
}

// The overflow is exported, per kind, by the leader that writes the annotation.
func TestTheKeptOverflowIsExported(t *testing.T) {
	saved := keptAnnotationBudget
	t.Cleanup(func() { keptAnnotationBudget = saved })
	client, _ := leaseRig(t)
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a")
	r.useLease(client, "ctrl-a")
	r.c.grpcServer.SetDegraded(true)
	for i := 1; i <= 3; i++ {
		r.register(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	r.flushKept()
	gauge := func(kind string) float64 {
		return testutil.ToFloat64(r.c.metrics.ControllerKeptOverflow.WithLabelValues(kind))
	}
	if gauge("departure") != 0 || gauge("node") != 0 {
		t.Fatalf("overflow before the budget bites: departure %v node %v", gauge("departure"), gauge("node"))
	}
	keptAnnotationBudget = 200
	if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-3"), PodUid: podUID("node-3"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if gauge("departure")+gauge("node") == 0 {
		t.Error("the budget left entries out and the gauge says nothing")
	}
	r.flushKept()
	if got := leaseKept(t, client); len(got) > 200 {
		t.Errorf("annotation is %d bytes over a 200 byte budget", len(got))
	}
	r.c.SetLeader(false)
	if n := testutil.CollectAndCount(r.c.metrics.ControllerKeptOverflow); n != 0 {
		t.Errorf("a standby exports %d overflow series", n)
	}
}

/*
A value the apiserver refuses (too large, invalid) is tried once and given up until it changes: the
writer does not hammer the Lease the renewal also writes, and a Deregister waiting on it is not held.
*/
func TestARefusedLeaseWriteIsNotRetried(t *testing.T) {
	client, _ := leaseRig(t)
	var updates atomic.Int32
	client.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		updates.Add(1)
		return true, nil, apierrors.NewInvalid(schema.GroupKind{Group: "coordination.k8s.io", Kind: "Lease"}, "kconmon-ng-controller", nil)
	})
	ks := newKeptLease(client.CoordinationV1().Leases("kconmon"), "kconmon-ng-controller", "ctrl-a")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ks.start(ctx)
	ks.set(`{"peers":[]}`, 1)
	fctx, fcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer fcancel()
	if !ks.flush(fctx) {
		t.Fatal("flush held by a refused write")
	}
	time.Sleep(2*keptWritePace + keptWriteRetry)
	if n := updates.Load(); n != 1 {
		t.Errorf("%d updates of a refused value, want 1", n)
	}
}

/*
The degraded leader's own node reboots: SIGTERM reaches the controller and its agent together, and
the agent's Deregister lands after the leader began to step down. The leader still takes it for its
window and puts it on the Lease before the hand-back; the next leader does not list the node. A
Deregister after the step-down goes to the next leader, as before.
*/
func TestADegradedLeaderTakesADepartureWhileSteppingDown(t *testing.T) {
	client, hand := leaseRig(t)
	nodes := []string{"node-1/zone-a", "node-2/zone-a", "node-3/zone-a"}
	old := newLostRig(t, fullMesh(), nodes...)
	old.c.stepDownWindow = 500 * time.Millisecond
	old.useLease(client, "ctrl-a")
	old.c.grpcServer.SetDegraded(true)
	for i := 1; i <= 3; i++ {
		old.register(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	old.flushKept()

	done := make(chan struct{})
	go func() {
		defer close(done)
		old.c.stepDown(true)
	}()
	time.Sleep(50 * time.Millisecond) // the agent's Deregister, a round trip after the SIGTERM
	if _, err := old.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-1"), PodUid: podUID("node-1"),
	}); err != nil {
		t.Fatalf("Deregister while the leader steps down: %v", err)
	}
	<-done
	if _, err := old.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-2"), PodUid: podUID("node-2"),
	}); err == nil {
		t.Error("a Deregister after the step-down was taken by the leader that steps down")
	}
	var doc keptDoc
	if err := json.Unmarshal([]byte(leaseKept(t, client)), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Departed[podUID("node-1")]; !ok {
		t.Fatalf("node-1's departure is not on the lease at the hand-back: %+v", doc.Departed)
	}

	hand("ctrl-b")
	old.c.SetLeader(false)
	r := newLostRig(t, fullMesh(), nodes...)
	r.c.grpcServer.SetDegraded(true)
	r.useLease(client, "ctrl-b")
	r.register("node-2", "10.0.0.2")
	r.register("node-3", "10.0.0.3")
	if got := peerIDs(r.initialSync(agentID("node-2")).GetPeers()); !slices.Equal(got, []string{agentID("node-3")}) {
		t.Errorf("new leader lists %v for node-2, want node-3 alone: node-1 left", got)
	}
	if _, ok := r.c.kept.pendingDepartures()[podUID("node-1")]; !ok {
		t.Error("the new leader did not take node-1's departure over")
	}
}
