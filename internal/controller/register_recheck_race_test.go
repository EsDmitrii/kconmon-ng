package controller

import (
	"maps"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
)

/*
Fable review g3b, B2. A Register passes the binding and then waits for the registry, which publishes
one change at a time (a fleet registering with a new leader queues there). A call that passed while
there was no pod informer and landed after presence came on was in no list recheckRegistrations went
over, so a Register forged for a hung node and sent in a loop around a leader change still stayed,
uncounted. Such a call is checked again once it has landed: the forged one is dropped and refused,
the node reads lost, and an agent's own call from its tunnel address stays as the counted first use.
*/
func TestARegisterThatLandsAfterPresenceCameOnIsCheckedToo(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
	r.nodes.onNodeEvent(withReady(zonedNode("node-a", "zone-a"), corev1.ConditionUnknown, "NodeStatusUnknown"))
	r.pod("node-a", "10.244.1.5")
	r.pod("node-b", "10.244.2.7")

	busy, release := make(chan struct{}), make(chan struct{})
	go r.c.registry.WithSnapshot(func([]model.AgentInfo) { close(busy); <-release })
	<-busy

	forged, own := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := r.c.grpcServer.Register(from("10.9.9.9:40000"), &pb.RegisterRequest{Agent: &pb.AgentMeta{
			Id: agentID("node-a"), NodeName: "node-a", PodName: podName("node-a"), PodIp: "10.244.1.5",
		}})
		forged <- err
	}()
	go func() { own <- r.registerFrom("192.168.88.64:40000", "node-b", "10.244.2.7", podUID("node-b")) }()
	// Neither caller is the address its registration advertises: both are counted once they are past
	// the binding, and then wait for the registry.
	waitUntil(t, "both calls passed the binding without the informer", func() bool {
		return exportedSeries(t, r.c, unboundFamily)["call=register,reason=unverified"] == 2
	})

	presenceOn(t, r, release)

	if err := <-forged; codeOf(err) != codes.PermissionDenied {
		t.Errorf("the Register forged for hung node-a: %v, want PermissionDenied", err)
	}
	if err := <-own; err != nil {
		t.Errorf("node-b's own Register from its tunnel address: %v", err)
	}
	r.clock.set(presenceNow)
	if _, ok := r.c.registry.GetByNodeName("node-a"); ok {
		t.Errorf("node-a has a registration from %v", r.c.registry.NodeCallers("node-a"))
	}
	if got := r.agentSeries(t, "node-a"); !maps.Equal(got, wantAgentSeries("node-a", "zone-a", PresenceLost)) {
		t.Errorf("node-a %v, want lost", got)
	}
	if got := r.agentSeries(t, "node-b"); !maps.Equal(got, wantAgentSeries("node-b", "zone-a", PresenceRegistered)) {
		t.Errorf("node-b %v, want registered", got)
	}
	want := map[string]float64{"call=register,reason=unverified": 2, "call=register,reason=first_use_pod": 1}
	if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
		t.Errorf("counted %v, want %v", got, want)
	}
}

// presenceOn gives the server its sources while the registry is still held, then lets the registry
// go, so the calls waiting for it land after presence came on and after the recheck. The recheck
// needs the registry only to drop something: if it has not returned shortly, it waits for that, and
// the registry is let go so the test fails on what it finds instead of hanging.
func presenceOn(t *testing.T, r *lostRig, release chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	close(release)
	<-done
}

/*
callerBinding off (a mesh sidecar on the controller hands every call over from loopback): the binding
refuses nothing there, so neither the recheck nor the check after landing may drop a registration.
*/
func TestCallerBindingOffIsLeftAloneWhenPresenceComesOn(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
	r.c.grpcServer.binding = config.CallerBindingOff
	r.pod("node-a", "10.244.1.5")
	r.pod("node-b", "10.244.2.7")
	// Taken before the sync.
	if err := r.registerFrom("127.0.0.6:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatal(err)
	}
	// Waiting for the registry while presence comes on.
	busy, release := make(chan struct{}), make(chan struct{})
	go r.c.registry.WithSnapshot(func([]model.AgentInfo) { close(busy); <-release })
	<-busy
	landed := make(chan error, 1)
	go func() { landed <- r.registerFrom("127.0.0.6:40001", "node-b", "10.244.2.7", podUID("node-b")) }()
	waitUntil(t, "node-b's call passed the binding without the informer", func() bool {
		return exportedSeries(t, r.c, unboundFamily)["call=register,reason=unverified"] == 2
	})

	presenceOn(t, r, release)

	if err := <-landed; err != nil {
		t.Errorf("node-b's Register through the sidecar: %v", err)
	}
	for _, node := range []string{"node-a", "node-b"} {
		if _, ok := r.c.registry.Get(agentID(node)); !ok {
			t.Errorf("%s: its registration was dropped under callerBinding off", node)
		}
	}
}
