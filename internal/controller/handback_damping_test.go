package controller

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The fake tracker accepts stale updates. Two electors can then overwrite
// each other's renewals and even move the transition count backwards.
// Serialize the version check and write as the API server does.
func newContendedLeaseClient() *fake.Clientset {
	client := fake.NewClientset()
	tracker := client.Tracker()
	var mu sync.Mutex
	var version int
	client.PrependReactor("update", "leases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		next := a.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease).DeepCopy()
		current, err := tracker.Get(a.GetResource(), a.GetNamespace(), next.Name)
		if err != nil {
			return true, nil, err
		}
		if next.ResourceVersion != current.(*coordinationv1.Lease).ResourceVersion {
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), next.Name, errors.New("stale lease version"))
		}
		version++
		next.ResourceVersion = strconv.Itoa(version)
		if err := tracker.Update(a.GetResource(), next, a.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, next, nil
	})
	return client
}

/*
leaseReplica is one controller replica contending for the Lease on a shared client, with an agent
TTL of 100 ms (a hand-back after 200 ms unheard), a running agent pod in its informer, and its peer
view refreshed every 20 ms as runPeerRefresh does in production. While it leads and hears is set,
its agent beats. The lease is a whole second: under one the record's LeaseDurationSeconds is 0, no
replica respects another's Lease, and two replicas take it from each other on every retry.
*/
type leaseReplica struct {
	c      *Controller
	hears  atomic.Bool
	cancel context.CancelFunc
	done   chan struct{}
}

func startLeaseReplica(t *testing.T, client *fake.Clientset, identity string, hears bool) *leaseReplica {
	t.Helper()
	c := newElectionController(t)
	c.registry.SetTTL(100 * time.Millisecond)
	pw := newTestPodWatcher(t)
	pw.synced = func() bool { return true }
	pw.onPodEvent(agentPodObject("agent-a", "uid-a", "node-a", 0))
	c.podWatcher.Store(pw)

	ctx, cancel := context.WithCancel(t.Context())
	r := &leaseReplica{c: c, cancel: cancel, done: make(chan struct{})}
	r.hears.Store(hears)
	var wg sync.WaitGroup
	wg.Add(3)
	opts := testElectionOptions(client, identity)
	opts.leaseDuration, opts.renewDeadline, opts.retryPeriod = time.Second, 700*time.Millisecond, 100*time.Millisecond
	go func() { defer wg.Done(); c.runLeaderElection(ctx, opts) }()
	go func() { defer wg.Done(); c.runPeerRefresh(ctx, 20*time.Millisecond) }()
	go func() {
		defer wg.Done()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if c.IsLeader() && r.hears.Load() {
				c.registry.Register(model.AgentInfo{ID: "a", NodeName: "node-a", PodUID: "uid-a"})
			}
		}
	}()
	go func() { wg.Wait(); close(r.done) }()
	t.Cleanup(r.stop)
	return r
}

// stop ends the replica as a SIGTERM does: the Lease is released if it holds it.
func (r *leaseReplica) stop() {
	r.cancel()
	<-r.done
}

func leaseRecord(t *testing.T, client *fake.Clientset) (holder string, transitions int32) {
	t.Helper()
	l, err := client.CoordinationV1().Leases("kconmon").Get(t.Context(), "kconmon-controller", metav1.GetOptions{})
	if err != nil {
		return "", -1
	}
	if l.Spec.HolderIdentity != nil {
		holder = *l.Spec.HolderIdentity
	}
	if l.Spec.LeaseTransitions != nil {
		transitions = *l.Spec.LeaseTransitions
	}
	return holder, transitions
}

/*
leaseSettles waits, for at most settleWithin, until one replica has held the Lease for settleHold
without a transition, and returns it with the Lease's transition count. A released Lease does not
count as held. settleHold is several times a term that ends in a hand-back (200 ms unheard), so a
Lease that keeps moving never settles.
*/
func leaseSettles(t *testing.T, client *fake.Clientset) (holder string, transitions int32) {
	t.Helper()
	deadline := time.Now().Add(settleWithin)
	var since time.Time
	var lastHolder string
	var lastTransitions int32 = -2
	for time.Now().Before(deadline) {
		h, n := leaseRecord(t, client)
		switch {
		case h != lastHolder || n != lastTransitions:
			t.Logf("%s Lease holder %q, %d transitions", time.Now().Format("05.000"), h, n)
			lastHolder, lastTransitions, since = h, n, time.Now()
		case h != "" && time.Since(since) >= settleHold:
			return h, n
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the Lease did not settle for %v within %v: holder %q, %d transitions", settleHold, settleWithin, lastHolder, lastTransitions)
	return "", 0
}

const (
	settleHold   = 1500 * time.Millisecond
	settleWithin = 10 * time.Second
)

/*
Owner question 1 of the presence review (W1): when no replica hears the agents while their pods run,
each replica hands the Lease back once and then keeps it, instead of passing it on every two TTLs.
*/
func TestNoReplicaHearsAgentsTheLeaseSettles(t *testing.T) {
	client := newContendedLeaseClient()
	a := startLeaseReplica(t, client, "pod-a", false)
	b := startLeaseReplica(t, client, "pod-b", false)

	holder, transitions := leaseSettles(t, client)
	// The first holder, the other after its hand-back, the first again. One more if a slow renewal
	// lost a term under the race detector.
	if transitions > 3 {
		t.Errorf("settled on %s after %d transitions, want at most one hand-back per replica", holder, transitions)
	}
	if a.c.handedBackAt.Load() == 0 || b.c.handedBackAt.Load() == 0 {
		t.Errorf("hand-backs: pod-a %v, pod-b %v, want one from each before the Lease settles",
			a.c.handedBackAt.Load() != 0, b.c.handedBackAt.Load() != 0)
	}
}

/*
Owner call 3, the case it was made for: the leader's node loses its pod network while the standby
hears the agents. The leader hands the Lease over once and the standby keeps it. A replica that has
heard an agent since its hand-back is not damped: when its node loses the pod network again, it
hands the Lease over again.
*/
func TestALeaderThatCannotHearHandsOverOnceAndAgainAfterHearing(t *testing.T) {
	client := newContendedLeaseClient()
	a := startLeaseReplica(t, client, "pod-a", true)
	waitForLeadership(t, a.c, true)
	b := startLeaseReplica(t, client, "pod-b", true)
	time.Sleep(300 * time.Millisecond)
	if !a.c.IsLeader() {
		t.Fatal("pod-a lost the Lease while it heard its agents")
	}

	a.hears.Store(false)
	if holder, n := leaseSettles(t, client); holder != "pod-b" || n != 1 {
		t.Fatalf("pod-a's overlay down: settled on %q after %d transitions, want pod-b after one", holder, n)
	}

	// The fault moves to pod-b's node: pod-a takes the Lease back and hears its agents there.
	a.hears.Store(true)
	b.hears.Store(false)
	if holder, _ := leaseSettles(t, client); holder != "pod-a" {
		t.Fatalf("pod-b's overlay down: settled on %q, want pod-a", holder)
	}

	// And back to pod-a's node: having heard an agent since its hand-back, pod-a hands over again.
	b.hears.Store(true)
	a.hears.Store(false)
	if holder, _ := leaseSettles(t, client); holder != "pod-b" {
		t.Fatalf("pod-a's overlay down again: settled on %q, want pod-b", holder)
	}
}

/*
The damping is in memory: a restarted replica has handed nothing back and may do it once more. With
no replica hearing the agents, the Lease settles again after the holder restarts, and after the
replica that took over restarts too.
*/
func TestTheLeaseSettlesAgainAfterAReplicaRestart(t *testing.T) {
	client := newContendedLeaseClient()
	replicas := map[string]*leaseReplica{
		"pod-a": startLeaseReplica(t, client, "pod-a", false),
		"pod-b": startLeaseReplica(t, client, "pod-b", false),
	}
	holder, before := leaseSettles(t, client)

	for range 2 {
		replicas[holder].stop()
		replicas[holder] = startLeaseReplica(t, client, holder, false)
		var after int32
		holder, after = leaseSettles(t, client)
		// The other replica takes the released Lease; at most a hand-back from each fresh one after.
		if after-before > 3 {
			t.Errorf("after the restart: %d transitions before settling on %s", after-before, holder)
		}
		before = after
	}
}

// The damping lasts handBackDampingWindow from the hand-back, and lifts earlier once the replica has
// heard an agent while leading.
func TestTheHandBackDampingExpires(t *testing.T) {
	c := newElectionController(t)
	if c.handBackDamping != 30*time.Minute {
		t.Fatalf("damping window %v, want 30m", c.handBackDamping)
	}
	if c.handBackDamped() {
		t.Error("damped without a hand-back")
	}
	for _, tc := range []struct {
		ago  time.Duration
		want bool
	}{
		{time.Minute, true},
		{29 * time.Minute, true},
		{30*time.Minute + time.Second, false},
		{2 * time.Hour, false},
	} {
		c.handedBackAt.Store(time.Now().Add(-tc.ago).UnixNano())
		if got := c.handBackDamped(); got != tc.want {
			t.Errorf("handed back %v ago, nothing heard: damped %v, want %v", tc.ago, got, tc.want)
		}
	}
	c.handedBackAt.Store(time.Now().Add(-time.Minute).UnixNano())
	c.registry.Register(model.AgentInfo{ID: "a", NodeName: "node-a", PodUID: "uid-a"})
	if c.handBackDamped() {
		t.Error("damped after hearing an agent since the hand-back")
	}
}
