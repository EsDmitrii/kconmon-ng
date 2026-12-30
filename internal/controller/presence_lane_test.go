package controller

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

func withReady(n *corev1.Node, status corev1.ConditionStatus, reason string) *corev1.Node {
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, Reason: reason}}
	return n
}

// A node is silent when the node lifecycle controller set Ready Unknown on a kubelet that had reported;
// a kubelet that never reported, or that reports NotReady itself, is a joining node.
func TestNodeSilentIsTheKubeletsSilence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		node   *corev1.Node
		silent bool
	}{
		{"ready", withReady(node("n", false), corev1.ConditionTrue, "KubeletReady"), false},
		{"the kubelet reports NotReady (CNI not up)", withReady(node("n", false), corev1.ConditionFalse, "KubeletNotReady"), false},
		{"the kubelet stopped posting", withReady(node("n", false), corev1.ConditionUnknown, "NodeStatusUnknown"), true},
		{"the kubelet never posted", withReady(node("n", false), corev1.ConditionUnknown, nodeStatusNeverUpdated), false},
		{"no Ready condition yet", node("n", false), false},
	} {
		nw := newTestNodeWatcher()
		nw.onNodeEvent(tc.node)
		got := nw.PresenceNodes()
		if len(got) != 1 || got[0].Silent != tc.silent {
			t.Errorf("%s: %+v, want silent %v", tc.name, got, tc.silent)
		}
	}
	nw := newTestNodeWatcher()
	nw.onNodeEvent(withReady(node("n", false), corev1.ConditionUnknown, "NodeStatusUnknown"))
	nw.onNodeEvent(withReady(node("n", false), corev1.ConditionTrue, "KubeletReady"))
	if got := nw.PresenceNodes(); got[0].Silent {
		t.Error("a node whose kubelet reports again is still silent")
	}
}

// runningSince is p with its agent container running since the node-clock time start, after a run
// that started at prev (zero: the first run).
func runningSince(p *corev1.Pod, start, prev time.Time, restarts int32) *corev1.Pod {
	cs := &p.Status.ContainerStatuses[0]
	cs.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(start)}}
	cs.LastTerminationState = corev1.ContainerState{}
	if !prev.IsZero() {
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{StartedAt: metav1.NewTime(prev)}
	}
	cs.RestartCount = restarts
	return p
}

/*
The pod watcher stamps a start it sees live with its own clock, and a start it only inherits from the
initial list with the earlier of the node's startedAt and its first sight; a stamp is kept for the
run, and the previous run keeps its stamp when the container restarts.
*/
func TestPodWatcherStampsStartsOnItsOwnClock(t *testing.T) {
	ctrl := podEpoch.Add(time.Hour)
	synced := false
	pw := newTestPodWatcher(t)
	pw.now = func() time.Time { return ctrl }
	pw.synced = func() bool { return synced }

	// Listed: the node's clock 2h ahead, so first sight wins; and a node 2m behind keeps its own.
	ahead := runningSince(agentPodObject("a", "uid-a", "node-a", 0), ctrl.Add(2*time.Hour), time.Time{}, 0)
	behind := runningSince(agentPodObject("b", "uid-b", "node-b", 0), ctrl.Add(-2*time.Minute), time.Time{}, 0)
	pw.onPodEvent(ahead)
	pw.onPodEvent(behind)
	if p, _ := pw.PodByUID("uid-a"); !p.StartSeen.Equal(ctrl) {
		t.Errorf("listed start 2h ahead: stamp %v, want first sight %v", p.StartSeen, ctrl)
	}
	if p, _ := pw.PodByUID("uid-b"); !p.StartSeen.Equal(ctrl.Add(-2 * time.Minute)) {
		t.Errorf("listed start 2m behind: stamp %v, want its startedAt", p.StartSeen)
	}

	// Live: a restart seen 30s later is stamped then, whatever the node's clock says.
	synced = true
	firstRun := ctrl.Add(-2 * time.Minute)
	ctrl = ctrl.Add(30 * time.Second)
	secondRun := ctrl.Add(-3 * time.Minute)
	pw.onPodEvent(runningSince(agentPodObject("b", "uid-b", "node-b", 0), secondRun, firstRun, 1))
	p, _ := pw.PodByUID("uid-b")
	if !p.StartSeen.Equal(ctrl) || !p.PrevStartSeen.Equal(firstRun) {
		t.Errorf("live restart: stamps %v / %v, want %v / %v", p.StartSeen, p.PrevStartSeen, ctrl, firstRun)
	}
	// The same run seen again later keeps its stamp.
	seen := p.StartSeen
	ctrl = ctrl.Add(time.Minute)
	pw.onPodEvent(runningSince(agentPodObject("b", "uid-b", "node-b", 0), secondRun, firstRun, 1))
	if p, _ := pw.PodByUID("uid-b"); !p.StartSeen.Equal(seen) {
		t.Errorf("an update of the same run moved its stamp from %v to %v", seen, p.StartSeen)
	}
	pw.onPodDelete(behind)
	if _, ok := pw.starts["uid-b"]; ok {
		t.Error("a deleted pod's stamps are kept")
	}
}

/*
A23's store half: the leader writes the order it decides into the state ConfigMap, a new leader's
store reads it back, the order is never rewritten while the node stays cordoned, and the uncordon
drops it.
*/
func TestCordonOrderIsStoredAndReadBack(t *testing.T) {
	rig := newStoreRig(t, stateConfigMap(nil))
	if _, err := rig.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{MetricsPrefix: "test"}
	cfg.Controller.AgentTTL = time.Minute
	c := New(cfg)
	c.SetLeader(true)
	c.grpcServer.SetPresenceSources(rig.store, newTestPodWatcher(t))

	decide := func(n PresenceNode) {
		in := &PresenceInput{Nodes: []PresenceNode{n}, Cordons: rig.store.Snapshot().Cordon, Now: presenceNow}
		c.keepCordons(in, Presence(in))
		if err := rig.store.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	readBack := func() map[string]CordonFact {
		next := NewStateStore(rig.client, testAgentNamespace, testStateName, rig.errs)
		st, err := next.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return st.Cordon
	}

	decide(PresenceNode{Name: "n", Ready: true, Cordon: CordonSight{Ready: true}})
	if got := readBack()["n"]; got.Order != cordonBefore || !got.Seen.Equal(presenceNow) {
		t.Fatalf("stored cordon %+v, want before at %v", got, presenceNow)
	}
	// Seen again from a NotReady object (a watcher that restarted): the stored order stands.
	decide(PresenceNode{Name: "n", Cordon: CordonSight{FirstSight: true}})
	if got := readBack()["n"].Order; got != cordonBefore {
		t.Errorf("the stored order became %q", got)
	}
	decide(PresenceNode{Name: "n", Ready: true, Schedulable: true})
	if got, ok := readBack()["n"]; ok {
		t.Errorf("the uncordon left %+v stored", got)
	}
}

// The watcher keeps the object that first showed a cordon: the flip seen on a Ready node, a node
// listed already cordoned, and nothing once the cordon is lifted.
func TestNodeWatcherKeepsTheCordonsFirstObject(t *testing.T) {
	nw := newTestNodeWatcher()
	nw.onNodeEvent(withReady(node("flip", false), corev1.ConditionTrue, ""))
	nw.onNodeEvent(withReady(node("flip", true), corev1.ConditionTrue, ""))
	nw.onNodeEvent(withReady(node("flip", true), corev1.ConditionUnknown, "NodeStatusUnknown"))
	nw.onNodeEvent(withReady(node("listed", true), corev1.ConditionUnknown, "NodeStatusUnknown"))
	got := map[string]CordonSight{}
	for _, n := range nw.PresenceNodes() {
		got[n.Name] = n.Cordon
	}
	if want := (CordonSight{Ready: true}); got["flip"] != want {
		t.Errorf("flip: %+v, want %+v (the object of the flip, not the later NotReady one)", got["flip"], want)
	}
	if want := (CordonSight{FirstSight: true}); got["listed"] != want {
		t.Errorf("listed: %+v, want %+v", got["listed"], want)
	}
	nw.onNodeEvent(withReady(node("flip", false), corev1.ConditionTrue, ""))
	for _, n := range nw.PresenceNodes() {
		if n.Name == "flip" && n.Cordon != (CordonSight{}) {
			t.Errorf("uncordoned: %+v kept", n.Cordon)
		}
	}
}

// A degraded leader knows no order: node_maintenance is cordoned and NotReady, as before 3.0.
func TestDegradedMaintenanceIsCordonedAndNotReady(t *testing.T) {
	cfg := &config.Config{MetricsPrefix: "test"}
	c := New(cfg)
	c.SetLeader(true)
	c.publishNodeState([]PresenceNode{
		{Name: "down", Zone: "z"}, {Name: "live", Zone: "z", Ready: true}, {Name: "open", Zone: "z", Schedulable: true},
	}, nil, nil)
	got := exportedSeries(t, c, "test_node_maintenance")
	want := map[string]float64{"node=down": 1, "node=live": 0, "node=open": 0}
	if !maps.Equal(got, want) {
		t.Errorf("node_maintenance %v, want %v", got, want)
	}
}

// factsReplica is a replica with a node watcher over a Ready node-1 and a cordoned NotReady node-2,
// with an election whose Lease it read just now.
func factsReplica(t *testing.T, leader bool) *Controller {
	t.Helper()
	c := newElectionController(t)
	nw := newTestNodeWatcher()
	nw.onNodeEvent(readyNode("node-1", "zone-a"))
	nw.onNodeEvent(withReady(zonedNode("node-2", "zone-b"), corev1.ConditionUnknown, "NodeStatusUnknown"))
	n2 := withReady(zonedNode("node-2", "zone-b"), corev1.ConditionUnknown, "NodeStatusUnknown")
	n2.Spec.Unschedulable = true
	nw.onNodeEvent(n2)
	c.useNodeWatcher(nw)
	c.leaseDuration.Store(int64(15 * time.Second))
	c.leaseRead()
	if leader {
		c.SetLeader(true)
	}
	return c
}

var wantNodeFacts = map[string]map[string]float64{
	"test_node_ready":       {"node=node-1,zone=zone-a": 1, "node=node-2,zone=zone-b": 0},
	"test_node_schedulable": {"node=node-1,zone=zone-a": 1, "node=node-2,zone=zone-b": 0},
}

// A27, A29: a standby exports the node facts as the leader does, and none of the leader's own.
func TestEveryReplicaExportsTheNodeFacts(t *testing.T) {
	for _, leader := range []bool{false, true} {
		c := factsReplica(t, leader)
		c.refreshPeers()
		for family, want := range wantNodeFacts {
			if got := exportedSeries(t, c, family); !maps.Equal(got, want) {
				t.Errorf("leader %v: %s %v, want %v", leader, family, got, want)
			}
		}
		if leader {
			continue
		}
		for _, family := range leaderOnlyFamilies {
			if got := exportedSeries(t, c, family); len(got) > 0 {
				t.Errorf("the standby exports %s: %v", family, got)
			}
		}
	}
}

// A30: a replica that has not read the Lease for a lease duration deletes its node facts, and writes
// them again with the next read that works.
func TestAStaleReplicaDeletesItsNodeFacts(t *testing.T) {
	c := factsReplica(t, false)
	c.refreshPeers()
	c.leaseReadAt.Store(time.Now().Add(-16 * time.Second).UnixNano())
	c.refreshPeers()
	for family := range wantNodeFacts {
		if got := exportedSeries(t, c, family); len(got) > 0 {
			t.Errorf("stale: %s still exported: %v", family, got)
		}
	}
	c.leaseRead()
	select {
	case <-c.peersKick:
	default:
		t.Error("a Lease read after a stale spell did not ask for a refresh")
	}
	c.refreshPeers()
	for family, want := range wantNodeFacts {
		if got := exportedSeries(t, c, family); !maps.Equal(got, want) {
			t.Errorf("fresh again: %s %v, want %v", family, got, want)
		}
	}
	// Without an election the one replica has no Lease to read and always exports.
	c.leaseDuration.Store(0)
	c.leaseReadAt.Store(0)
	if !c.nodeFactsFresh() {
		t.Error("a replica without election counts as stale")
	}
}

// The Lease lock tells the replica of every read that worked, a missing Lease included, and of no
// failed one.
func TestObservedLockReportsReadsThatWork(t *testing.T) {
	client := fake.NewClientset()
	reads := 0
	lock := &observedLock{
		Interface: &resourcelock.LeaseLock{
			LeaseMeta: metav1.ObjectMeta{Name: "l", Namespace: "ns"}, Client: client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: "a"},
		},
		read: func() { reads++ },
	}
	if _, _, err := lock.Get(t.Context()); err == nil || reads != 1 {
		t.Fatalf("a missing Lease: err %v, reads %d, want NotFound and one read", err, reads)
	}
	client.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if _, _, err := lock.Get(t.Context()); err == nil || reads != 1 {
		t.Errorf("a failed read: err %v, reads %d, want an error and no read", err, reads)
	}
}

/*
A29: the leader keeps its node facts for as long as it renews the Lease. Whole-second timings, as in
production: with a lease duration under a second the elector reads the Lease on every renewal, and a
leader that stops reading (the fast path) would not show.
*/
func TestALeaderKeepsItsNodeFactsWhileItRenews(t *testing.T) {
	c := newElectionController(t)
	nw := newTestNodeWatcher()
	nw.onNodeEvent(readyNode("node-1", "zone-a"))
	c.useNodeWatcher(nw)
	opts := testElectionOptions(fake.NewClientset(), "pod-a")
	opts.leaseDuration, opts.renewDeadline, opts.retryPeriod = 2*time.Second, 1500*time.Millisecond, 200*time.Millisecond
	go c.runLeaderElection(t.Context(), opts)
	waitForLeadership(t, c, true)

	want := map[string]float64{"node=node-1,zone=zone-a": 1}
	c.refreshPeers()
	if got := exportedSeries(t, c, "test_node_ready"); !maps.Equal(got, want) {
		t.Fatalf("a new leader: node_ready %v, want %v", got, want)
	}
	time.Sleep(opts.leaseDuration * 3 / 2)
	if !c.IsLeader() {
		t.Fatal("the leader lost its Lease")
	}
	c.refreshPeers()
	for _, family := range []string{"test_node_ready", "test_node_schedulable"} {
		if got := exportedSeries(t, c, family); !maps.Equal(got, want) {
			t.Errorf("a leader one and a half lease durations into its term: %s %v, want %v", family, got, want)
		}
	}
}

// A renewal or a creation of the Lease that worked counts as a read of it; a failed one does not.
func TestObservedLockCountsWritesThatWork(t *testing.T) {
	client := fake.NewClientset()
	reads := 0
	lock := &observedLock{
		Interface: &resourcelock.LeaseLock{
			LeaseMeta: metav1.ObjectMeta{Name: "l", Namespace: "ns"}, Client: client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: "a"},
		},
		read: func() { reads++ },
	}
	rec := resourcelock.LeaderElectionRecord{HolderIdentity: "a", LeaseDurationSeconds: 15}
	if err := lock.Create(t.Context(), rec); err != nil || reads != 1 {
		t.Fatalf("a creation: err %v, reads %d, want one read", err, reads)
	}
	if err := lock.Update(t.Context(), rec); err != nil || reads != 2 {
		t.Fatalf("a renewal: err %v, reads %d, want two reads", err, reads)
	}
	client.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if err := lock.Update(t.Context(), rec); err == nil || reads != 2 {
		t.Errorf("a failed renewal: err %v, reads %d, want an error and no read", err, reads)
	}
	client.PrependReactor("create", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if err := lock.Create(t.Context(), rec); err == nil || reads != 2 {
		t.Errorf("a failed creation: err %v, reads %d, want an error and no read", err, reads)
	}
}

/*
Owner call 3: a leader that hears no agent for two agent TTLs while agent pods run hands the Lease
back and contends again after a pause; one that hears its agents, or sees no pod run, keeps it.
*/
func TestALeaderThatHearsNoAgentHandsTheLeaseBack(t *testing.T) {
	c := newElectionController(t)
	c.registry.SetTTL(100 * time.Millisecond)
	pw := newTestPodWatcher(t)
	pw.synced = func() bool { return true }
	c.podWatcher.Store(pw)
	client := fake.NewClientset()
	go c.runLeaderElection(t.Context(), testElectionOptions(client, "pod-a"))
	waitForLeadership(t, c, true)

	// A hand-back demotes within milliseconds and contends again only after 2 lease durations.
	keeps := func(why string) {
		t.Helper()
		c.refreshPeers()
		time.Sleep(200 * time.Millisecond)
		if !c.IsLeader() {
			t.Fatal("handed the Lease back " + why)
		}
	}
	time.Sleep(250 * time.Millisecond)
	keeps("with no agent pod running")

	pw.onPodEvent(agentPodObject("agent-a", "uid-a", "node-a", 0))
	c.registry.Register(model.AgentInfo{ID: "a", NodeName: "node-a", PodUID: "uid-a"})
	keeps("while hearing an agent")

	time.Sleep(250 * time.Millisecond)
	c.refreshPeers()
	waitForLeadership(t, c, false)
	// Alone, it takes the Lease again after the pause.
	waitForLeadership(t, c, true)
}

/*
A31 (T4.13 M1): the pods grant revoked under a running leader with presence. On the next minute the
synced informer that was refused and has heard nothing since degrades the leader (forbidden),
controller_informer_synced for it drops to 0 and node_agent goes; an event after the grant returns
brings presence back on the minute after.
*/
func TestARefusedSyncedInformerDegradesTheLeaderOnTheMinute(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
		stateObject(t, emptyState()))
	r.start()
	r.lead()
	r.waitPresence()
	// node_agent itself is withheld through the leader's sync grace, which the fake clock never ends.
	waitLong(t, "node_agent_pod exported", func() bool { return len(r.series("test_node_agent_pod")) > 0 })

	pw := r.c.podWatcher.Load()
	pw.access.note(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("rbac")))
	r.clock.Step(presenceRecheckInterval)
	r.waitDegraded("forbidden")
	if got, want := r.series("test_controller_informer_synced"),
		map[string]float64{"informer=nodes": 1, "informer=pods": 0}; !maps.Equal(got, want) {
		t.Errorf("informer_synced = %v, want %v", got, want)
	}
	waitLong(t, "the agent gauges withdrawn", func() bool {
		return len(r.series("test_node_agent_pod"))+len(r.series("test_node_agent")) == 0
	})

	pw.onPodEvent(agentPodOn("node-1", "10.0.1.1"))
	r.clock.Step(presenceRecheckInterval)
	r.waitPresence()
	r.waitDegraded("")
}

/*
A31 while the grant stays gone: every later minute keeps the leader degraded (forbidden), without
presence and without agent gauges, until the informer hears again. Presence put back on over the
frozen cache would export its stale states every other minute.
*/
func TestARefusedSyncedInformerKeepsTheLeaderDegraded(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
		stateObject(t, emptyState()))
	r.start()
	r.lead()
	r.waitPresence()
	waitLong(t, "node_agent_pod exported", func() bool { return len(r.series("test_node_agent_pod")) > 0 })

	pw := r.c.podWatcher.Load()
	pw.access.note(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("rbac")))
	r.clock.Step(presenceRecheckInterval)
	r.waitDegraded("forbidden")

	for minute := 2; minute <= 4; minute++ {
		loads := r.stateActions("get")
		r.clock.Step(presenceRecheckInterval)
		// The minute's attempt ends before it reads the state; give it time to have done so if it did.
		time.Sleep(200 * time.Millisecond)
		if r.presenceOn() || !maps.Equal(r.series("test_controller_degraded"), degradedSeries("forbidden")) {
			t.Fatalf("minute %d of the refusal: presence on %v, degraded %v, want off and forbidden",
				minute, r.presenceOn(), r.series("test_controller_degraded"))
		}
		if got := r.stateActions("get"); got != loads {
			t.Errorf("minute %d of the refusal: the attempt went on to read the state (%d reads)", minute, got-loads)
		}
		if n := len(r.series("test_node_agent_pod")) + len(r.series("test_node_agent")); n != 0 {
			t.Errorf("minute %d of the refusal: %d agent gauge series, want none", minute, n)
		}
	}

	pw.onPodEvent(agentPodOn("node-1", "10.0.1.1"))
	r.clock.Step(presenceRecheckInterval)
	r.waitPresence()
	r.waitDegraded("")
}

// The refusal's word: a 403 with nothing heard since; an event, a list, or another error ends it.
func TestListAccessForbiddenUntilHeardAgain(t *testing.T) {
	var a listAccess
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("rbac"))
	if a.forbidden() {
		t.Fatal("forbidden before any error")
	}
	a.heard()
	a.note(forbidden)
	if !a.forbidden() {
		t.Error("a 403 after the last event is not forbidden")
	}
	a.heard()
	if a.forbidden() {
		t.Error("an event after the 403 still reads forbidden")
	}
	a.note(forbidden)
	a.note(errors.New("connection reset"))
	if a.forbidden() {
		t.Error("another error after the 403 still reads forbidden")
	}
}

/*
A32, A25 (P8's export): agent_container_started_seconds is the decision pod's latest start on the
controller's clock, moved by every restart whether or not the agent registers, and absent before a
first start.
*/
func TestAgentContainerStartedFollowsTheSeenStart(t *testing.T) {
	cfg := &config.Config{MetricsPrefix: "test"}
	c := New(cfg)
	c.SetLeader(true)
	nodes := []PresenceNode{{Name: "n", Zone: "z", Ready: true, Schedulable: true}}
	gauge := func(p gPod, now float64) map[string]float64 {
		in := &PresenceInput{Nodes: nodes, Pods: map[string][]AgentPod{"n": {p.agentPod()}},
			LeaderSyncedAt: goldenT0.Add(-time.Hour), Now: goldenT0.Add(secs(now))}
		c.publishNodeState(nodes, Presence(in), nil)
		return exportedSeries(t, c, "test_agent_container_started_seconds")
	}
	at := func(v float64) map[string]float64 { return map[string]float64{"node=n": float64(goldenT0.Unix()) + v} }

	// The node's clock is 2h ahead: the stamp is the controller's.
	p := gRun("p1", 0, 7205).seen(5, nil)
	if got := gauge(p, 10); !maps.Equal(got, at(5)) {
		t.Errorf("first start: %v, want %v", got, at(5))
	}
	p = p.restart(7300).seen(100, fp(5))
	if got := gauge(p, 110); !maps.Equal(got, at(100)) {
		t.Errorf("restart, not registered: %v, want %v", got, at(100))
	}
	p = p.restart(7400).seen(200, fp(100))
	if got := gauge(p, 240); !maps.Equal(got, at(200)) {
		t.Errorf("second restart: %v, want %v", got, at(200))
	}
	if got := gauge(gPending("p2", 300), 301); len(got) != 0 {
		t.Errorf("a pod that never started: %v, want no series", got)
	}
}
