package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"google.golang.org/grpc/codes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A Deregister records a departure only for a pod UID the leader can vouch for: anyone who reaches the
// in-cluster port can call it, and the rules read a departure as planned.
func TestDeregisterRecordsOnlyAPodTheLeaderKnows(t *testing.T) {
	cases := []struct {
		name       string
		registered string   // the pod UID registered under the caller's agent id, "" for none
		pods       []string // the agent pods the watcher lists
		uid        string
		wantFact   bool
		wantReg    bool // the caller's registration is still there afterwards
	}{
		{name: "registered here", registered: "uid-a", uid: "uid-a", wantFact: true},
		{name: "listed by the watcher, never registered here (after a failover)", pods: []string{"uid-a"}, uid: "uid-a", wantFact: true},
		{name: "nobody knows it", uid: "no-such-pod-uid"},
		{name: "another pod's id with a UID nobody knows", registered: "uid-a", uid: "uid-forged", wantReg: true},
		{name: "the watcher lists another pod", pods: []string{"uid-b"}, uid: "uid-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, reg, _ := newPresenceServer(t, true)
			pods := make([]AgentPod, 0, len(tc.pods))
			for _, uid := range tc.pods {
				pods = append(pods, AgentPod{UID: uid, NodeName: "node-a", Name: "agent-" + uid})
			}
			store := newFakeDepartures()
			srv.SetPresenceSources(store, lookupOf(pods...))
			caller := agentOn("node-a", "uid-a").ID
			if tc.registered != "" {
				if _, err := srv.Register(context.Background(), presenceRegisterReq(tc.registered)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := srv.Deregister(context.Background(), &pb.DeregisterRequest{AgentId: caller, PodUid: tc.uid}); err != nil {
				t.Fatalf("Deregister: %v", err)
			}
			facts, _, records := store.snapshot()
			if _, ok := facts[tc.uid]; ok != tc.wantFact || (records > 0) != tc.wantFact {
				t.Errorf("fact for %s recorded = %v (writes %d), want %v", tc.uid, ok, records, tc.wantFact)
			}
			if _, ok := reg.Get(caller); ok != tc.wantReg {
				t.Errorf("caller's registration present = %v, want %v", ok, tc.wantReg)
			}
		})
	}
}

// Degraded, the leader keeps a departure only for a pod its registry holds, or one it keeps a
// registration of (its own, or the previous leader's from the Lease).
func TestADegradedDeregisterKeepsOnlyAPodTheLeaderKnows(t *testing.T) {
	cases := []struct {
		name     string
		register bool // node-2's agent registered with this leader
		seed     bool // the previous leader's Lease keeps node-2's registration
		uid      string
		want     bool
	}{
		{name: "registered here", register: true, uid: podUID("node-2"), want: true},
		{name: "kept from the Lease, not registered here yet", seed: true, uid: podUID("node-2"), want: true},
		{name: "nobody knows it", uid: "uid-forged"},
		{name: "kept, but the UID is another one", seed: true, uid: "uid-forged"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
			r.c.grpcServer.SetDegraded(true)
			r.register("node-1", "10.0.0.1")
			if tc.register {
				r.register("node-2", "10.0.0.2")
			}
			if tc.seed {
				r.c.kept.seed([]model.AgentInfo{{ID: agentID("node-2"), NodeName: "node-2", PodName: podName("node-2"),
					PodUID: podUID("node-2"), PodIP: "10.0.0.2"}}, nil)
			}
			if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
				AgentId: agentID("node-2"), PodUid: tc.uid,
			}); err != nil {
				t.Fatalf("Deregister: %v", err)
			}
			_, kept := r.c.kept.pendingDepartures()[tc.uid]
			if kept != tc.want {
				t.Errorf("departure of %s kept = %v, want %v", tc.uid, kept, tc.want)
			}
		})
	}
}

// One pod UID longer than any Kubernetes UID is refused at the door, on both calls.
func TestAPodUIDIsCapped(t *testing.T) {
	cases := []struct {
		name string
		n    int
		ok   bool
	}{
		{"a Kubernetes UID", 36, true},
		{"at the cap", maxPodUIDLen, true},
		{"one past the cap", maxPodUIDLen + 1, false},
		{"one MiB", 1 << 20, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := newPresenceServer(t, true)
			store := newFakeDepartures()
			srv.SetPresenceSources(store, lookupOf())
			uid := strings.Repeat("u", tc.n)
			req := presenceRegisterReq(uid)
			// The id and the pod name embed the UID otherwise, and have bounds of their own.
			req.Agent.Id, req.Agent.PodName = "node-a-agent", "agent"
			_, err := srv.Register(context.Background(), req)
			if tc.ok != (err == nil) {
				t.Fatalf("Register with a %d-byte UID: %v, want ok=%v", tc.n, err, tc.ok)
			}
			if !tc.ok {
				wantGRPCCode(t, err, codes.InvalidArgument, "pod_uid")
			}
			_, err = srv.Deregister(context.Background(), presenceDeregisterReq(uid))
			if tc.ok != (err == nil) {
				t.Fatalf("Deregister with a %d-byte UID: %v, want ok=%v", tc.n, err, tc.ok)
			}
			if !tc.ok {
				wantGRPCCode(t, err, codes.InvalidArgument, "pod_uid")
				if _, _, records := store.snapshot(); records != 0 {
					t.Errorf("an oversized UID reached the store")
				}
			}
		})
	}
}

// Fable security probe E1, kept: a stranger names a pod UID no informer knows; the state ConfigMap
// gets no fact.
func TestFableProbeE1DeregisterPersistsNoFactForAnUnknownUID(t *testing.T) {
	rig := newStoreRig(t, stateConfigMap(nil))
	if _, err := rig.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := newPresenceServer(t, true)
	srv.SetPresenceSources(rig.store, lookupOf())

	if _, err := srv.Deregister(context.Background(), &pb.DeregisterRequest{AgentId: "nobody", PodUid: "no-such-pod-uid"}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if _, ok := rig.store.Snapshot().Departed["no-such-pod-uid"]; ok {
		t.Error("a departure fact for a pod UID no informer knows is in the state")
	}
	cm, err := rig.client.CoreV1().ConfigMaps(testAgentNamespace).Get(t.Context(), testStateName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cm.Data[StateKey], "no-such-pod-uid") {
		t.Errorf("a departure fact for a pod UID no informer knows was written to the ConfigMap: %s", cm.Data[StateKey])
	}
}

// Fable security probe E3, kept: one Deregister with a 1 MiB pod_uid, then the real agent leaves
// (node drain). The real departure is recorded.
func TestFableProbeE3AnOversizedUIDBlocksNoLaterDeparture(t *testing.T) {
	rig := newStoreRig(t, stateConfigMap(nil))
	if _, err := rig.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := newPresenceServer(t, true)
	srv.SetPresenceSources(rig.store, lookupOf())
	ctx := context.Background()

	if _, err := srv.Register(ctx, presenceRegisterReq("uid-a")); err != nil {
		t.Fatal(err)
	}
	_, err := srv.Deregister(ctx, &pb.DeregisterRequest{AgentId: "x", PodUid: strings.Repeat("u", 1<<20)})
	wantGRPCCode(t, err, codes.InvalidArgument, "pod_uid")
	if _, err := srv.Deregister(ctx, presenceDeregisterReq("uid-a")); err != nil {
		t.Fatalf("the real agent's Deregister after an oversized one: %v", err)
	}
	if _, ok := rig.stored(t).Departed["uid-a"]; !ok {
		t.Error("the real departure is not in the ConfigMap")
	}
}

/*
Fable security probe E2, the part this fixes: the forger needed the hung pod's UID, and the
controller's unauthenticated topology served it. A guessed UID turns nothing into a departure.
*/
func TestFableProbeE2AForgedDeregisterNeedsAUIDTheTopologyNoLongerServes(t *testing.T) {
	rig := newStoreRig(t, stateConfigMap(nil))
	if _, err := rig.store.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv, reg, clock := newPresenceServer(t, true)
	started := presenceNow.Add(-time.Hour)
	pod := AgentPod{UID: "uid-hung", NodeName: "node-hung", Name: "agent-hung", CreationTimestamp: started, StartedAt: started}
	srv.SetPresenceSources(rig.store, lookupOf(pod))
	clock.set(presenceNow)
	reg.Register(model.AgentInfo{ID: "node-hung-agent-hung", NodeName: "node-hung", PodName: "agent-hung",
		PodIP: "10.0.0.9", PodUID: "uid-hung"})

	rec := httptest.NewRecorder()
	NewTopologyHandler(reg, nil).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/topology", http.NoBody))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), "uid-hung") || strings.Contains(rec.Body.String(), "podUID") {
		t.Fatalf("the topology serves the pod UID: %s", rec.Body.String())
	}
	reg.Deregister("node-hung-agent-hung") // the hung agent's registration runs out

	in := &PresenceInput{
		Now:            presenceNow,
		Nodes:          []PresenceNode{{Name: "node-hung", Ready: false, Schedulable: true}},
		Pods:           map[string][]AgentPod{"node-hung": {pod}},
		LeaderSyncedAt: presenceNow.Add(-30 * time.Minute),
	}
	in.Departed = rig.store.Snapshot().Departed
	if got := Presence(in)["node-hung"].State; got != PresenceLost {
		t.Fatalf("precondition: presence %s, want lost", got)
	}
	if _, err := srv.Deregister(context.Background(), &pb.DeregisterRequest{AgentId: "x", PodUid: "uid-guessed"}); err != nil {
		t.Fatal(err)
	}
	in.Departed = rig.store.Snapshot().Departed
	if got := Presence(in)["node-hung"].State; got != PresenceLost {
		t.Errorf("after a Deregister with a guessed UID presence is %s, want lost", got)
	}
}
