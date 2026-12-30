package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"
)

const testZoneLabel = "topology.kubernetes.io/zone"

// leaderOnlyFamilies is every family a standby must not export. node_ready and node_schedulable are
// every replica's (publishNodeFacts).
var leaderOnlyFamilies = []string{
	"test_node_agent", "test_node_agent_pod", "test_node_maintenance", "test_node_agent_departed_since_seconds",
	"test_controller_informer_synced", "test_controller_degraded", "test_controller_state_store_errors_total",
}

/*
handoverRig is a replica wired to a fake apiserver the way Run wires it: the node and agent pod
informers, the state ConfigMap, and a fake clock for the sync timeout and the one-minute
re-evaluation. The state store's coalescing window only fires when the test says so. Reactors go on
the client before start: the fake client's reactor chain is not safe to change while informers run.
*/
type handoverRig struct {
	t      *testing.T
	c      *Controller
	client *fake.Clientset
	clock  *clocktesting.FakeClock
	timers *fakeTimers
	ctx    context.Context
}

func newHandoverRig(t *testing.T, objects ...runtime.Object) *handoverRig {
	t.Helper()
	t.Setenv("KCONMON_NG_POD_NAMESPACE", testAgentNamespace)
	cfg := &config.Config{MetricsPrefix: "test", FailureDomainLabel: testZoneLabel}
	cfg.Controller.AgentTTL = time.Minute
	cfg.Controller.LeaderElection = true
	cfg.Controller.AgentPodSelector = testAgentSelector
	cfg.Controller.StateConfigMap.Name = testStateName
	c := New(cfg)
	clk := clocktesting.NewFakeClock(presenceNow)
	c.clock = clk
	c.grpcServer.now = clk.Now
	c.grpcServer.peerBroadcastWindow = 20 * time.Millisecond
	timers := &fakeTimers{}
	c.newStateStore = fakeTimedStore(c, timers)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &handoverRig{t: t, c: c, client: fake.NewClientset(objects...), clock: clk, timers: timers, ctx: ctx}
}

func fakeTimedStore(c *Controller, timers *fakeTimers) func(kubernetes.Interface, string, string) *StateStore {
	return func(client kubernetes.Interface, namespace, name string) *StateStore {
		s := NewStateStore(client, namespace, name, c.metrics.ControllerStateStoreErrors)
		s.afterFunc = timers.afterFunc
		return s
	}
}

// start runs what every replica runs: the informers and the peer refresh.
func (r *handoverRig) start() {
	r.c.startWatchers(r.ctx, r.client, r.c.appliedConfig())
	go r.c.runPeerRefresh(r.ctx, peerRefreshInterval)
}

// lead runs a leadership term until demote, which ends it as a lost lease does: the leader context
// first, then OnStoppedLeading.
func (r *handoverRig) lead() (demote func()) {
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.c.lead(ctx)
	}()
	var once sync.Once
	demote = func() {
		once.Do(func() {
			cancel()
			r.c.demote()
			<-done
		})
	}
	r.t.Cleanup(demote)
	return demote
}

func (r *handoverRig) presenceOn() bool {
	_, ok := r.c.grpcServer.currentPresence()
	return ok
}

func (r *handoverRig) waitPresence() {
	r.t.Helper()
	waitLong(r.t, "presence is on", r.presenceOn)
}

func (r *handoverRig) waitDegraded(reason string) {
	r.t.Helper()
	want := degradedSeries(reason)
	waitLong(r.t, "controller_degraded reads "+reason, func() bool {
		return maps.Equal(r.series("test_controller_degraded"), want)
	})
}

// waitDeadline waits until a deadline is armed on the fake clock beside the term's minute ticker.
func (r *handoverRig) waitDeadline() {
	r.t.Helper()
	waitUntil(r.t, "a deadline beside the minute", func() bool { return r.clock.Waiters() >= 2 })
}

func (r *handoverRig) series(family string) map[string]float64 {
	r.t.Helper()
	return exportedSeries(r.t, r.c, family)
}

// deregisterNode2 is node-2's agent deregistering with its pod UID.
func (r *handoverRig) deregisterNode2() error {
	_, err := r.c.grpcServer.Deregister(context.Background(),
		&pb.DeregisterRequest{AgentId: agentID("node-2"), PodUid: podUID("node-2")})
	return err
}

// stateActions counts the fake apiserver calls of verb on ConfigMaps so far.
func (r *handoverRig) stateActions(verb string) int {
	n := 0
	for _, a := range r.client.Actions() {
		if a.GetVerb() == verb && a.GetResource().Resource == "configmaps" {
			n++
		}
	}
	return n
}

// waitLong is waitUntil with room for an informer's relist backoff after a refused list.
func waitLong(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting until %s", what)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// exportedSeries is the family as the replica exports it now, every series as its sorted labels ->
// value; empty when the family is not exported.
func exportedSeries(t *testing.T, c *Controller, family string) map[string]float64 {
	t.Helper()
	families, err := c.promReg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			v := m.GetGauge().GetValue()
			if m.GetCounter() != nil {
				v = m.GetCounter().GetValue()
			}
			out[strings.Join(labels, ",")] = v
		}
	}
	return out
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func degradedSeries(reason string) map[string]float64 {
	out := map[string]float64{}
	for _, r := range []string{"forbidden", "unsynced", "store"} {
		out["reason="+r] = boolValue(r == reason)
	}
	return out
}

// seriesOfNode is the part of a family that belongs to node.
func seriesOfNode(all map[string]float64, node string) map[string]float64 {
	out := map[string]float64{}
	for k, v := range all {
		if slices.Contains(strings.Split(k, ","), "node="+node) {
			out[k] = v
		}
	}
	return out
}

func wantAgentSeries(node, zone string, state PresenceState) map[string]float64 {
	out := map[string]float64{}
	for _, s := range PresenceStates {
		out[fmt.Sprintf("external=false,node=%s,state=%s,zone=%s", node, s, zone)] = boolValue(s == state)
	}
	return out
}

func wantAgentPodSeries(node string, state AgentPodState) map[string]float64 {
	out := map[string]float64{}
	for _, s := range AgentPodStates {
		out[fmt.Sprintf("node=%s,state=%s", node, s)] = boolValue(s == state)
	}
	return out
}

func agentPodOn(node, ip string) *corev1.Pod {
	p := agentPodObject(podName(node), podUID(node), node, 0)
	p.Status.PodIPs = []corev1.PodIP{{IP: ip}}
	return p
}

func notReadyNode(name, zone string) *corev1.Node {
	n := zonedNode(name, zone)
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
	return n
}

func stateObject(t *testing.T, st State) *corev1.ConfigMap {
	return stateConfigMap(map[string]string{StateKey: stateJSON(t, st)})
}

func stateWith(departed map[string]DepartedFact) State {
	st := emptyState()
	maps.Copy(st.Departed, departed)
	return st
}

func storedState(t *testing.T, client kubernetes.Interface) State {
	t.Helper()
	cm, err := client.CoreV1().ConfigMaps(testAgentNamespace).Get(context.Background(), testStateName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal([]byte(cm.Data[StateKey]), &st); err != nil {
		t.Fatalf("stored state %q: %v", cm.Data[StateKey], err)
	}
	return st
}

// registerAgent is node's 3.0 agent registering with its pod's UID.
func registerPodAgent(t *testing.T, srv *GRPCServer, node, ip string) {
	t.Helper()
	_, err := srv.Register(context.Background(), &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: agentID(node), NodeName: node, PodName: podName(node), PodIp: ip, PodUid: podUID(node),
		HttpPort: 8080, UdpPort: 9090, MetricsPort: 9091,
	}})
	if err != nil {
		t.Fatalf("Register(%s): %v", node, err)
	}
}

// The new leader decides on presence only once its informers synced and its state is read: the
// state read waits for the pods, and the sources (the lost grace's anchor) wait for the read.
// Meanwhile a departure is retryable, not acknowledged without its fact; then one FULL_SYNC goes out.
func TestLeaderStartSyncsTheInformersThenLoadsTheStateThenServesPresence(t *testing.T) {
	r := newHandoverRig(t,
		readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"),
		stateObject(t, emptyState()))
	var podsListable, loadSawSynced, loadSawSources atomic.Bool
	var loads atomic.Int32
	r.client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if podsListable.Load() {
			return false, nil, nil
		}
		return true, nil, apierrors.NewServiceUnavailable("not yet")
	})
	r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		loads.Add(1)
		loadSawSynced.Store(r.c.podWatcher.Load().HasSynced())
		loadSawSources.Store(r.c.grpcServer.presence.Load() != nil)
		return false, nil, nil
	})
	r.start()
	r.lead()
	r.waitDeadline() // the sync deadline beside the re-evaluation ticker
	r.clock.Step(10 * time.Second)

	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	if err := r.deregisterNode2(); status.Code(err) != codes.Unavailable {
		t.Errorf("Deregister before the state is read = %v, want Unavailable", err)
	}
	if n := loads.Load(); n != 0 {
		t.Errorf("the state was read %d times before the pods synced", n)
	}
	if r.presenceOn() || r.c.grpcServer.degraded.Load() {
		t.Errorf("presence %v, degraded %v while syncing, want neither", r.presenceOn(), r.c.grpcServer.degraded.Load())
	}
	if got := r.series("test_controller_degraded"); !maps.Equal(got, degradedSeries("")) {
		t.Errorf("controller_degraded while syncing = %v, want explicit zeros", got)
	}
	drainPeerUpdates(stream, 200*time.Millisecond)

	podsListable.Store(true)
	r.waitPresence()
	if !loadSawSynced.Load() || loadSawSources.Load() {
		t.Errorf("the state was read with pods synced %v and presence sources set %v, want synced and unset",
			loadSawSynced.Load(), loadSawSources.Load())
	}
	if got, want := r.c.grpcServer.presence.Load().syncedAt, presenceNow.Add(10*time.Second); !got.Equal(want) {
		t.Errorf("leader sync = %v, want %v: when presence came up, not when the term began", got, want)
	}
	if got := drainPeerUpdates(stream, 300*time.Millisecond); len(got) != 1 {
		t.Errorf("%d FULL_SYNCs once presence came up, want exactly 1", len(got))
	}
	if got := r.series("test_controller_degraded"); !maps.Equal(got, degradedSeries("")) {
		t.Errorf("controller_degraded with presence on = %v, want explicit zeros", got)
	}
}

// Each outcome of the state read: a refusal or an unusable state degrades the leader to 2.5 (a
// departure is acknowledged without a fact, nothing is written); an unreadable document is replaced
// by the next write and presence goes on with an empty state.
func TestLeaderStateLoadOutcomes(t *testing.T) {
	newer := stateConfigMap(map[string]string{StateKey: `{"version":99,"departed":{},"external":{}}`})
	corrupt := stateConfigMap(map[string]string{StateKey: "not a state document"})
	for _, tc := range []struct {
		name     string
		state    *corev1.ConfigMap
		getErr   error
		degraded string
	}{
		{"forbidden", stateObject(t, emptyState()), apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac")), "forbidden"},
		{"missing", nil, nil, "store"},
		{"newer version", newer, nil, "store"},
		{"apiserver error", stateObject(t, emptyState()), apierrors.NewInternalError(errors.New("etcd")), "store"},
		{"unreadable document", corrupt, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []runtime.Object{
				readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
				agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"),
			}
			if tc.state != nil {
				objects = append(objects, tc.state)
			}
			r := newHandoverRig(t, objects...)
			if tc.getErr != nil {
				r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.getErr
				})
			}
			r.start()
			r.lead()

			if tc.degraded == "" {
				r.waitPresence()
				if got := r.series("test_controller_degraded"); !maps.Equal(got, degradedSeries("")) {
					t.Errorf("controller_degraded = %v, want explicit zeros", got)
				}
				if got := r.series("test_controller_state_store_errors_total"); got["op=read"] != 1 || got["op=write"] != 0 {
					t.Errorf("state_store_errors = %v, want the unreadable read counted once", got)
				}
				if err := r.deregisterNode2(); err != nil {
					t.Fatalf("Deregister: %v", err)
				}
				if _, ok := storedState(t, r.client).Departed[podUID("node-2")]; !ok {
					t.Error("the departure did not replace the unreadable document")
				}
				return
			}

			r.waitDegraded(tc.degraded)
			if r.presenceOn() || !r.c.grpcServer.degraded.Load() {
				t.Errorf("presence %v, degraded flag %v, want 2.5", r.presenceOn(), r.c.grpcServer.degraded.Load())
			}
			registerPodAgent(t, r.c.grpcServer, "node-2", "10.0.1.2")
			if err := r.deregisterNode2(); err != nil {
				t.Errorf("degraded Deregister = %v, want the 2.5 ACK", err)
			}
			if _, ok := r.c.registry.Get(agentID("node-2")); ok {
				t.Error("the 2.5 Deregister kept the registration")
			}
			if n := r.stateActions("update"); n != 0 {
				t.Errorf("a degraded leader wrote the state %d times", n)
			}
		})
	}
}

// Agent pods that cannot be listed degrade the leader: a refusal at once (forbidden), anything else
// once the timeout runs out (unsynced). The state is not read without them.
func TestLeaderDegradesWhenTheAgentPodsDoNotSync(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"slow apiserver", apierrors.NewServiceUnavailable("overloaded"), "unsynced"},
		{"no grant", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("rbac")), "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
				stateObject(t, emptyState()))
			r.client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			r.start()
			r.lead()
			if tc.reason == "forbidden" {
				// Not waited out: the fake clock never moves.
				r.waitDegraded(tc.reason)
			} else {
				r.waitDeadline()
				r.clock.Step(informerSyncTimeout - time.Nanosecond)
				time.Sleep(50 * time.Millisecond)
				if r.c.grpcServer.degraded.Load() {
					t.Fatal("degraded before the sync timeout ran out")
				}
				r.clock.Step(time.Nanosecond)
				r.waitDegraded(tc.reason)
			}
			if got, want := r.series("test_controller_informer_synced"),
				map[string]float64{"informer=nodes": 1, "informer=pods": 0}; !maps.Equal(got, want) {
				t.Errorf("informer_synced = %v, want %v", got, want)
			}
			if n := r.stateActions("get"); n != 0 {
				t.Errorf("the state was read %d times without the pods", n)
			}
			if !r.c.grpcServer.degraded.Load() || r.presenceOn() {
				t.Error("the leader is not degraded to 2.5")
			}
		})
	}
}

/*
A degraded leader looks again every minute, whatever the reason, and recovers without a failover:
the fixed state is read, presence comes on with its grace anchored at the recovery, and one
FULL_SYNC goes out. Nothing recovers before the minute: a refused newer state stays refused until
that read.
*/
func TestDegradedLeaderRecoversOnTheMinute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		state  State
		// stateErr, podsErr: what the apiserver answers while broken is set.
		stateErr, podsErr error
		fix               func(r *handoverRig)
	}{
		{
			name: "state forbidden", reason: "forbidden", state: emptyState(),
			stateErr: apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac")),
		},
		{
			name: "newer state", reason: "store", state: State{Version: 99, Departed: map[string]DepartedFact{}},
			fix: func(r *handoverRig) {
				cm := stateObject(r.t, emptyState())
				if _, err := r.client.CoreV1().ConfigMaps(testAgentNamespace).Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
					r.t.Fatal(err)
				}
			},
		},
		{
			name: "pods unsynced", reason: "unsynced", state: emptyState(),
			podsErr: apierrors.NewServiceUnavailable("overloaded"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
				stateConfigMap(map[string]string{StateKey: stateJSON(t, tc.state)}))
			var broken atomic.Bool
			broken.Store(true)
			r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
				if broken.Load() && tc.stateErr != nil {
					return true, nil, tc.stateErr
				}
				return false, nil, nil
			})
			r.client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				if broken.Load() && tc.podsErr != nil {
					return true, nil, tc.podsErr
				}
				return false, nil, nil
			})
			r.start()
			r.lead()
			if tc.podsErr != nil {
				r.waitDeadline()
				r.clock.Step(informerSyncTimeout)
			}
			r.waitDegraded(tc.reason)
			registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
			stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))

			broken.Store(false)
			if tc.fix != nil {
				tc.fix(r)
			}
			time.Sleep(200 * time.Millisecond)
			if !maps.Equal(r.series("test_controller_degraded"), degradedSeries(tc.reason)) || r.presenceOn() {
				t.Fatal("recovered before the re-evaluation")
			}
			drainPeerUpdates(stream, 100*time.Millisecond)

			recovery := presenceNow.Add(presenceRecheckInterval)
			r.clock.SetTime(recovery)
			r.waitPresence()
			r.waitDegraded("")
			if r.c.grpcServer.degraded.Load() {
				t.Error("the degraded flag stayed on after recovery")
			}
			if got := r.c.grpcServer.presence.Load().syncedAt; !got.Equal(recovery) {
				t.Errorf("leader sync = %v, want the recovery %v", got, recovery)
			}
			if got := drainPeerUpdates(stream, 300*time.Millisecond); len(got) != 1 {
				t.Errorf("%d FULL_SYNCs on recovery, want exactly 1", len(got))
			}
		})
	}
}

// Demotion ends the term: the store stops writing, presence and the degraded flag go, and so does
// every leader-only series. A re-elected replica starts as a fresh leader would: in its sync window a
// departure is retryable, not the degraded 2.5 ACK of its last term.
func TestDemotionClearsPresenceTheDegradedFlagAndEverySeries(t *testing.T) {
	fact := map[string]DepartedFact{podUID("node-1"): {Node: "node-1", At: presenceNow.Add(-time.Hour)}}
	objects := func(t *testing.T, withState bool) []runtime.Object {
		o := []runtime.Object{
			readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
			agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"),
		}
		if withState {
			o = append(o, stateObject(t, stateWith(fact)))
		}
		return o
	}
	wantNoLeaderSeries := func(t *testing.T, r *handoverRig) {
		t.Helper()
		for _, f := range leaderOnlyFamilies {
			if got := r.series(f); len(got) != 0 {
				t.Errorf("%s still exported after demotion: %v", f, got)
			}
		}
	}

	t.Run("presence on", func(t *testing.T) {
		r := newHandoverRig(t, objects(t, true)...)
		r.start()
		demote := r.lead()
		r.waitPresence()
		// A registration clears the pod's old fact, queued for the coalescing window.
		registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
		waitUntil(t, "node gauges", func() bool { return len(r.series("test_node_agent")) > 0 })
		if len(r.timers.armed()) == 0 {
			t.Fatal("setup: the clear is not queued")
		}

		demote()
		if r.c.IsLeader() || r.c.grpcServer.presence.Load() != nil || r.c.grpcServer.degraded.Load() {
			t.Errorf("after demotion leader %v, sources %v, degraded %v, want none", r.c.IsLeader(),
				r.c.grpcServer.presence.Load() != nil, r.c.grpcServer.degraded.Load())
		}
		wantNoLeaderSeries(t, r)
		r.timers.fire()
		if n := r.stateActions("update"); n != 0 {
			t.Errorf("the stopped store wrote %d times after demotion", n)
		}
	})

	t.Run("degraded", func(t *testing.T) {
		r := newHandoverRig(t, objects(t, false)...)
		r.start()
		demote := r.lead()
		r.waitDegraded("store")
		demote()
		if r.c.grpcServer.degraded.Load() {
			t.Error("the degraded flag survived the demotion")
		}
		wantNoLeaderSeries(t, r)
	})

	t.Run("re-elected", func(t *testing.T) {
		r := newHandoverRig(t, objects(t, false)...)
		var hold atomic.Pointer[chan struct{}]
		var held atomic.Int32
		r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			if gate := hold.Load(); gate != nil {
				held.Add(1)
				<-*gate
			}
			return false, nil, nil
		})
		r.start()
		demote := r.lead()
		r.waitDegraded("store")
		demote()

		gate := make(chan struct{})
		hold.Store(&gate)
		r.lead()
		waitUntil(t, "the second term reads the state", func() bool { return held.Load() > 0 })
		if err := r.deregisterNode2(); status.Code(err) != codes.Unavailable {
			t.Errorf("Deregister in the re-elected leader's sync window = %v, want Unavailable", err)
		}
		hold.Store(nil)
		close(gate)
		r.waitDegraded("store")
	})
}

// On the leader the departures of pods that no longer exist are dropped every minute; the fact of a
// pod that is still there stays.
func TestLeaderDropsTheDeparturesOfGonePodsEveryMinute(t *testing.T) {
	old := presenceNow.Add(-10 * time.Minute)
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
		stateObject(t, stateWith(map[string]DepartedFact{
			"uid-gone":       {Node: "node-9", At: old},
			podUID("node-1"): {Node: "node-1", At: old},
		})))
	r.start()
	r.lead()
	r.waitPresence()
	if n := r.timers.fire(); n != 0 {
		t.Fatalf("%d writes queued before the first minute", n)
	}

	r.clock.Step(presenceRecheckInterval)
	waitUntil(t, "the collection queued its write", func() bool { return len(r.timers.armed()) > 0 })
	r.timers.fire()
	st := storedState(t, r.client)
	if _, ok := st.Departed["uid-gone"]; ok {
		t.Error("the fact of a gone pod survived the collection")
	}
	if _, ok := st.Departed[podUID("node-1")]; !ok {
		t.Error("the fact of a live pod was collected")
	}
}

/*
SIGTERM on the leader: the queued state is written before the lease is handed back, since client-go
releases the lease inside renew before OnStoppedLeading; a departure that arrives while that write
is in flight is still served over the listener, and recorded before the release too.
*/
func TestShutdownFlushesTheStateBeforeTheLeaseIsReleased(t *testing.T) {
	client := fake.NewClientset(
		readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		// node-1 registers and node-2 deregisters over loopback below, and both calls must come from
		// the pod they name.
		agentPodOn("node-1", "127.0.0.1"),
		agentPodOn("node-2", "127.0.0.1"),
		stateObject(t, stateWith(map[string]DepartedFact{
			podUID("node-1"): {Node: "node-1", At: time.Now().Add(-time.Hour)},
		})))
	var (
		mu       sync.Mutex
		events   []string
		holdNext atomic.Bool
		hold     = make(chan struct{})
	)
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	recorded := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(events)
	}
	client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		record("state")
		if holdNext.CompareAndSwap(true, false) {
			<-hold
		}
		return false, nil, nil
	})
	client.PrependReactor("update", "leases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if l, ok := a.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease); ok {
			if h := l.Spec.HolderIdentity; h == nil || *h == "" {
				record("release")
			}
		}
		return false, nil, nil
	})
	t.Setenv("KCONMON_NG_POD_NAMESPACE", testAgentNamespace)
	t.Setenv("KCONMON_NG_POD_NAME", "pod-a")
	t.Setenv("KCONMON_NG_LEASE_NAME", "kconmon-controller")

	cfg := &config.Config{MetricsPrefix: "test", HTTPPort: freePort(t), GRPCPort: freePort(t), MetricsPort: freePort(t),
		FailureDomainLabel: testZoneLabel}
	cfg.Controller.AgentTTL = 30 * time.Second
	cfg.Controller.LeaderElection = true
	cfg.Controller.AgentPodSelector = testAgentSelector
	cfg.Controller.StateConfigMap.Name = testStateName
	c := New(cfg)
	c.newClientset = func() (kubernetes.Interface, error) { return client, nil }
	timers := &fakeTimers{}
	c.newStateStore = fakeTimedStore(c, timers)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()
	waitForLeadership(t, c, true)
	waitLong(t, "presence is on", func() bool { _, ok := c.grpcServer.currentPresence(); return ok })

	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", cfg.GRPCPort), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	agents := pb.NewAgentRegistryClient(conn)
	// Re-registering clears the pod's old fact: queued, and the window never fires here.
	if _, err := agents.Register(ctx, &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: agentID("node-1"), NodeName: "node-1", PodName: podName("node-1"), PodIp: "10.0.1.1",
		PodUid: podUID("node-1"), HttpPort: 8080, UdpPort: 9090, MetricsPort: 9091,
	}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if len(recorded()) != 0 {
		t.Fatalf("setup: the state was written before the shutdown: %v", recorded())
	}

	holdNext.Store(true)
	cancel()
	waitUntil(t, "the shutdown flush is writing", func() bool { return slices.Contains(recorded(), "state") })
	deregistered := make(chan error, 1)
	go func() {
		_, err := agents.Deregister(context.Background(),
			&pb.DeregisterRequest{AgentId: agentID("node-2"), PodUid: podUID("node-2")})
		deregistered <- err
	}()
	waitUntil(t, "the departure reached the leader", func() bool {
		store := c.leaderStore()
		if store == nil {
			return false
		}
		_, ok := store.Departure(podUID("node-2"))
		return ok
	})
	close(hold)

	select {
	case err := <-deregistered:
		if err != nil {
			t.Errorf("Deregister during the shutdown = %v, want the ACK", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Deregister did not return")
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run returned an error on shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")
	}

	// Both writes before the release: the departure served during the flush is waited for, so a
	// new leader that reads the state right after the release has it.
	got := recorded()
	if want := []string{"state", "state", "release"}; !slices.Equal(got, want) {
		t.Errorf("shutdown order %v, want %v", got, want)
	}
	st := storedState(t, client)
	if _, ok := st.Departed[podUID("node-1")]; ok {
		t.Error("the queued clear was not flushed on shutdown")
	}
	if _, ok := st.Departed[podUID("node-2")]; !ok {
		t.Error("the departure served during the shutdown was not written")
	}
}

/*
The contract gauges, one-hot with explicit zeros: every presence state and every pod state shows up
once, the node gauges follow the informer, a removed node takes its series with it, and a relabelled
zone moves them.
*/
func TestPresenceGaugesAreOneHotWithExplicitZeros(t *testing.T) {
	cordoned := readyNode("node-2", "zone-b")
	cordoned.Spec.Unschedulable = true

	pending := agentPodOn("node-3", "")
	pending.Status.Phase = corev1.PodPending
	pending.Status.PodIPs = nil
	pending.Status.Conditions = nil
	pending.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  AgentContainerName,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
	}}

	notReady := agentPodOn("node-4", "10.0.1.4")
	notReady.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}

	crashing := agentPodOn("node-6", "10.0.1.6")
	crashing.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	crashing.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:         AgentContainerName,
		RestartCount: 4,
		State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			StartedAt: metav1.NewTime(podEpoch.Add(time.Minute)),
		}},
	}}

	r := newHandoverRig(t,
		readyNode("node-1", "zone-a"), cordoned, notReadyNode("node-3", "zone-a"),
		readyNode("node-4", "zone-b"), readyNode("node-5", "zone-a"), readyNode("node-6", "zone-b"),
		agentPodOn("node-1", "10.0.1.1"), pending, notReady, agentPodOn("node-5", "10.0.1.5"), crashing,
		stateObject(t, stateWith(map[string]DepartedFact{
			podUID("node-5"): {Node: "node-5", At: presenceNow.Add(-time.Minute)},
		})))
	r.start()
	r.lead()
	r.waitPresence()
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	r.clock.Step(PresenceGrace + time.Second) // the new leader's grace is over: silent pods are lost
	r.c.kickPeers()

	want := map[string]struct {
		zone        string
		ready       bool
		schedulable bool
		state       PresenceState
		pod         AgentPodState
	}{
		"node-1": {"zone-a", true, true, PresenceRegistered, AgentPodReady},
		"node-2": {"zone-b", true, false, PresenceNotExpected, AgentPodNone},
		"node-3": {"zone-a", false, true, PresenceAbsent, AgentPodPending},
		"node-4": {"zone-b", true, true, PresenceLost, AgentPodNotReady},
		"node-5": {"zone-a", true, true, PresenceDeparted, AgentPodReady},
		"node-6": {"zone-b", true, true, PresenceLost, AgentPodCrashLoop},
	}
	waitUntil(t, "node-4 reads lost", func() bool {
		return r.series("test_node_agent")["external=false,node=node-4,state=lost,zone=zone-b"] == 1
	})
	agentsAll, podsAll := r.series("test_node_agent"), r.series("test_node_agent_pod")
	readyAll, schedAll := r.series("test_node_ready"), r.series("test_node_schedulable")
	if len(agentsAll) != len(want)*len(PresenceStates) || len(podsAll) != len(want)*len(AgentPodStates) {
		t.Errorf("node_agent has %d series, node_agent_pod %d, want %d and %d", len(agentsAll), len(podsAll),
			len(want)*len(PresenceStates), len(want)*len(AgentPodStates))
	}
	for node, w := range want {
		if got := seriesOfNode(agentsAll, node); !maps.Equal(got, wantAgentSeries(node, w.zone, w.state)) {
			t.Errorf("node_agent of %s = %v, want %s one-hot", node, got, w.state)
		}
		if got := seriesOfNode(podsAll, node); !maps.Equal(got, wantAgentPodSeries(node, w.pod)) {
			t.Errorf("node_agent_pod of %s = %v, want %s one-hot", node, got, w.pod)
		}
		key := fmt.Sprintf("node=%s,zone=%s", node, w.zone)
		if got := seriesOfNode(readyAll, node); !maps.Equal(got, map[string]float64{key: boolValue(w.ready)}) {
			t.Errorf("node_ready of %s = %v, want %v", node, got, w.ready)
		}
		if got := seriesOfNode(schedAll, node); !maps.Equal(got, map[string]float64{key: boolValue(w.schedulable)}) {
			t.Errorf("node_schedulable of %s = %v, want %v", node, got, w.schedulable)
		}
	}
	if got, want := r.series("test_controller_informer_synced"),
		map[string]float64{"informer=nodes": 1, "informer=pods": 1}; !maps.Equal(got, want) {
		t.Errorf("informer_synced = %v, want %v", got, want)
	}

	if err := r.client.CoreV1().Nodes().Delete(context.Background(), "node-6", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	moved := readyNode("node-1", "zone-c")
	if _, err := r.client.CoreV1().Nodes().Update(context.Background(), moved, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "node-6 gone and node-1 in zone-c", func() bool {
		return len(seriesOfNode(r.series("test_node_ready"), "node-6")) == 0 &&
			r.series("test_node_ready")["node=node-1,zone=zone-c"] == 1
	})
	for _, f := range []string{"test_node_ready", "test_node_schedulable", "test_node_agent", "test_node_agent_pod"} {
		if got := seriesOfNode(r.series(f), "node-6"); len(got) != 0 {
			t.Errorf("%s of the removed node-6: %v", f, got)
		}
	}
	if got := seriesOfNode(r.series("test_node_agent"), "node-1"); !maps.Equal(got, wantAgentSeries("node-1", "zone-c", PresenceRegistered)) {
		t.Errorf("node_agent of the relabelled node-1 = %v, want only zone-c", got)
	}
	if got := seriesOfNode(r.series("test_node_ready"), "node-1"); len(got) != 1 {
		t.Errorf("node_ready of the relabelled node-1 = %v, want only zone-c", got)
	}
}

/*
Spec 4.1 #10: the leader was on a node that hung. Inside its sync grace the new leader has not heard
from that node's agent and exports no node_agent for it, only the pod's gauges: a departed there would
hold NodeLost back for the rules' departed window. An agent that registered reads registered, a node
with a departure fact departed, and the silent node lost once the grace is over.
*/
func TestNewLeaderWithholdsASilentAgentsStateInItsSyncGrace(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-b"), readyNode("node-3", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), agentPodOn("node-3", "10.0.1.3"),
		stateObject(t, stateWith(map[string]DepartedFact{
			podUID("node-3"): {Node: "node-3", At: presenceNow.Add(-time.Minute)},
		})))
	r.start()
	r.lead()
	r.waitPresence()
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	r.c.kickPeers()
	waitUntil(t, "node-1 reads registered and node-3 departed", func() bool {
		agents := r.series("test_node_agent")
		return maps.Equal(seriesOfNode(agents, "node-1"), wantAgentSeries("node-1", "zone-a", PresenceRegistered)) &&
			maps.Equal(seriesOfNode(agents, "node-3"), wantAgentSeries("node-3", "zone-a", PresenceDeparted))
	})
	if got := seriesOfNode(r.series("test_node_agent"), "node-2"); len(got) != 0 {
		t.Errorf("node_agent of the silent node-2 inside the sync grace = %v, want none", got)
	}
	if got := seriesOfNode(r.series("test_node_agent_pod"), "node-2"); !maps.Equal(got, wantAgentPodSeries("node-2", AgentPodReady)) {
		t.Errorf("node_agent_pod of node-2 inside the sync grace = %v, want ready", got)
	}
	if got := r.series("test_node_ready")["node=node-2,zone=zone-b"]; got != 1 {
		t.Errorf("node_ready of node-2 inside the sync grace = %v, want 1", got)
	}

	r.clock.Step(PresenceGrace + time.Second)
	r.c.kickPeers()
	waitUntil(t, "node-2 reads lost", func() bool {
		return maps.Equal(seriesOfNode(r.series("test_node_agent"), "node-2"),
			wantAgentSeries("node-2", "zone-b", PresenceLost))
	})
}

// A degraded leader knows its nodes but not its agents' presence: the node gauges stay, the agent
// ones are not exported at all, since a guessed state would page.
func TestDegradedLeaderExportsNodesButNoAgentState(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-b"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"))
	r.start()
	r.lead()
	r.waitDegraded("store")
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	r.c.kickPeers()
	waitUntil(t, "both nodes exported", func() bool { return len(r.series("test_node_ready")) == 2 })
	if got := r.series("test_node_schedulable"); len(got) != 2 {
		t.Errorf("node_schedulable = %v, want both nodes", got)
	}
	for _, f := range []string{"test_node_agent", "test_node_agent_pod"} {
		if got := r.series(f); len(got) != 0 {
			t.Errorf("%s exported while degraded: %v", f, got)
		}
	}
}

// A replica that never led exports none of the leader's families, though its informers run and its
// peer refresh ticks.
func TestStandbyExportsNoLeaderSeries(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
		stateObject(t, emptyState()))
	r.start()
	waitUntil(t, "the informers synced", func() bool {
		return r.c.nodeWatcher.Load().HasSynced() && r.c.podWatcher.Load().HasSynced()
	})
	r.c.kickPeers()
	r.c.registry.WithSnapshot(func(agents []model.AgentInfo) { r.c.applyPeers(agents, true) })
	time.Sleep(50 * time.Millisecond)
	for _, f := range leaderOnlyFamilies {
		if got := r.series(f); len(got) != 0 {
			t.Errorf("standby exports %s: %v", f, got)
		}
	}
}

/*
Presence end to end on one leader: its agents register, one of them falls silent and its
registration expires, so the node reads lost in the gauge and its peers keep it in their FULL_SYNC,
flagged lost; then the agent deregisters with its pod UID, the fact lands in the ConfigMap and the
node reads departed and leaves the lists.
*/
func TestPresenceEndToEndOnALeader(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-b"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))
	r.start()
	r.lead()
	r.waitPresence()
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	registerPodAgent(t, r.c.grpcServer, "node-2", "10.0.1.2")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	waitUntil(t, "node-2 reads registered", func() bool {
		return r.series("test_node_agent")["external=false,node=node-2,state=registered,zone=zone-b"] == 1
	})

	r.clock.Step(PresenceGrace + time.Second)
	expireRegistration(t, r.c, agentID("node-2"))
	waitUntil(t, "node-2 reads lost", func() bool {
		return maps.Equal(seriesOfNode(r.series("test_node_agent"), "node-2"),
			wantAgentSeries("node-2", "zone-b", PresenceLost))
	})
	updates := drainPeerUpdates(stream, 200*time.Millisecond)
	if len(updates) == 0 {
		t.Fatal("no FULL_SYNC after node-2 turned lost")
	}
	if p, ok := byID(updates[len(updates)-1].GetPeers())[agentID("node-2")]; !ok || !p.GetLost() {
		t.Fatalf("node-1's FULL_SYNC = %v, want node-2 listed lost", peerIDs(updates[len(updates)-1].GetPeers()))
	}

	if err := r.deregisterNode2(); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if fact, ok := storedState(t, r.client).Departed[podUID("node-2")]; !ok || fact.Node != "node-2" {
		t.Errorf("stored departure = %+v (%v), want node-2's", fact, ok)
	}
	waitUntil(t, "node-2 reads departed", func() bool {
		return maps.Equal(seriesOfNode(r.series("test_node_agent"), "node-2"),
			wantAgentSeries("node-2", "zone-b", PresenceDeparted))
	})
	updates = drainPeerUpdates(stream, 200*time.Millisecond)
	if len(updates) == 0 {
		t.Fatal("no FULL_SYNC after node-2 departed")
	}
	if _, ok := byID(updates[len(updates)-1].GetPeers())[agentID("node-2")]; ok {
		t.Error("the departed node-2 is still in node-1's FULL_SYNC")
	}
}

// expireRegistration lets an agent's registration run out its TTL, as a hung agent's does.
func expireRegistration(t *testing.T, c *Controller, id string) {
	t.Helper()
	c.registry.mu.Lock()
	a, ok := c.registry.agents[id]
	if ok {
		a.lastSeen = time.Time{}
	}
	c.registry.mu.Unlock()
	if !ok {
		t.Fatalf("expire(%s): not registered", id)
	}
	if n := c.registry.EvictStale(); n != 1 {
		t.Fatalf("expire(%s): %d evicted, want 1", id, n)
	}
}

// With leader election off the one replica runs the same start: its node watcher is wired (zones,
// expected_agents), and presence comes on once the informers synced and the state was read.
func TestRunWithoutElectionStartsPresence(t *testing.T) {
	client := fake.NewClientset(readyNode("node-1", "zone-a"), readyNode("node-2", "zone-b"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))
	t.Setenv("KCONMON_NG_POD_NAMESPACE", testAgentNamespace)
	cfg := &config.Config{MetricsPrefix: "test", HTTPPort: freePort(t), GRPCPort: freePort(t), MetricsPort: freePort(t),
		FailureDomainLabel: testZoneLabel}
	cfg.Controller.AgentTTL = 30 * time.Second
	cfg.Controller.AgentPodSelector = testAgentSelector
	cfg.Controller.StateConfigMap.Name = testStateName
	c := New(cfg)
	c.newClientset = func() (kubernetes.Interface, error) { return client, nil }

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("Run returned an error on shutdown: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})

	waitLong(t, "presence is on", func() bool { _, ok := c.grpcServer.currentPresence(); return ok })
	if got := testutil.ToFloat64(c.metrics.ControllerExpectedAgents.WithLabelValues()); got != 2 {
		t.Errorf("expected_agents = %v, want 2 from the node watcher", got)
	}
	registerPodAgent(t, c.grpcServer, "node-1", "10.0.1.1")
	if a, ok := c.registry.Get(agentID("node-1")); !ok || a.Zone != "zone-a" {
		t.Errorf("registration = %+v, want the zone from the node watcher", a)
	}
	if got := exportedSeries(t, c, "test_controller_degraded"); !maps.Equal(got, degradedSeries("")) {
		t.Errorf("controller_degraded = %v, want explicit zeros", got)
	}

	// No other leader to send a departure to: after the shutdown it is still recorded.
	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run returned an error on shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")
	}
	runErr <- nil
	if _, err := c.grpcServer.Deregister(context.Background(),
		&pb.DeregisterRequest{AgentId: agentID("node-2"), PodUid: podUID("node-2")}); err != nil {
		t.Errorf("Deregister after the shutdown without election = %v, want the ACK", err)
	}
	if _, ok := storedState(t, client).Departed[podUID("node-2")]; !ok {
		t.Error("the departure after the shutdown was not written")
	}
}

// client-go runs OnStartedLeading in a goroutine: when the lease is lost before it runs, demote has
// already happened and the late start must not make the replica a leader again.
func TestLeadAfterTheLeaseIsGoneDoesNothing(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), agentPodOn("node-1", "10.0.1.1"),
		stateObject(t, emptyState()))
	r.start()
	ctx, cancel := context.WithCancel(r.ctx)
	cancel()
	r.c.demote()
	r.c.lead(ctx)
	if r.c.IsLeader() || r.c.leaderStore() != nil {
		t.Errorf("a start after the lease was gone left leader %v, term %v", r.c.IsLeader(), r.c.leaderStore() != nil)
	}
	for _, f := range leaderOnlyFamilies {
		if got := r.series(f); len(got) != 0 {
			t.Errorf("%s exported by a replica that does not lead: %v", f, got)
		}
	}
}

// The shutdown runs the gRPC server beside a fake apiserver; shutdownRig is TestShutdown's setup:
// Run with leader election over the fake client, presence on, and an agent client on the listener.
type shutdownRig struct {
	c      *Controller
	client *fake.Clientset
	agents pb.AgentRegistryClient
	cancel context.CancelFunc
	runErr chan error
}

func newShutdownRig(t *testing.T, client *fake.Clientset) *shutdownRig {
	t.Helper()
	t.Setenv("KCONMON_NG_POD_NAMESPACE", testAgentNamespace)
	t.Setenv("KCONMON_NG_POD_NAME", "pod-a")
	t.Setenv("KCONMON_NG_LEASE_NAME", "kconmon-controller")
	cfg := &config.Config{MetricsPrefix: "test", HTTPPort: freePort(t), GRPCPort: freePort(t), MetricsPort: freePort(t),
		FailureDomainLabel: testZoneLabel}
	cfg.Controller.AgentTTL = 30 * time.Second
	cfg.Controller.LeaderElection = true
	cfg.Controller.AgentPodSelector = testAgentSelector
	cfg.Controller.StateConfigMap.Name = testStateName
	c := New(cfg)
	c.newClientset = func() (kubernetes.Interface, error) { return client, nil }
	c.newStateStore = fakeTimedStore(c, &fakeTimers{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &shutdownRig{c: c, client: client, cancel: cancel, runErr: make(chan error, 1)}
	go func() { r.runErr <- c.Run(ctx) }()
	waitUntil(t, "leadership", c.IsLeader)
	waitLong(t, "presence is on", func() bool { _, ok := c.grpcServer.currentPresence(); return ok })
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", cfg.GRPCPort), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	r.agents = pb.NewAgentRegistryClient(conn)
	return r
}

func (r *shutdownRig) waitRun(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.runErr:
		if err != nil {
			t.Errorf("Run returned an error on shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")
	}
}

/*
Once the shutdown wrote the state, departures go to the next leader: a fact written after the lease
is back could be missed by a new leader that read the state already, so the stepping-down leader
answers "not the leader" and the agent redials.
*/
func TestShutdownRefusesDeparturesOnceTheStateIsWritten(t *testing.T) {
	client := fake.NewClientset(
		readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"),
		stateObject(t, emptyState()))
	var releasing atomic.Int32
	hold := make(chan struct{})
	client.PrependReactor("update", "leases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if l, ok := a.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease); ok {
			if h := l.Spec.HolderIdentity; h == nil || *h == "" {
				releasing.Add(1)
				<-hold
			}
		}
		return false, nil, nil
	})
	r := newShutdownRig(t, client)
	released := false
	t.Cleanup(func() {
		if !released {
			close(hold)
		}
	})

	r.cancel()
	waitUntil(t, "the lease is being released", func() bool { return releasing.Load() > 0 })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := r.agents.Deregister(ctx, &pb.DeregisterRequest{AgentId: agentID("node-2"), PodUid: podUID("node-2")})
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != notLeaderMsg {
		t.Errorf("Deregister after the shutdown write = %v, want %q", err, notLeaderMsg)
	}
	if _, err := r.agents.Deregister(ctx, &pb.DeregisterRequest{AgentId: "legacy"}); err != nil {
		t.Errorf("a 2.x Deregister after the shutdown write = %v, want the 2.5 ACK", err)
	}
	released = true
	close(hold)
	r.waitRun(t)
	if _, ok := storedState(t, client).Departed[podUID("node-2")]; ok {
		t.Error("a departure refused at shutdown was written")
	}
}

// A write in flight across the demotion that fails afterwards must not bring
// state_store_errors_total back on the standby.
func TestAStateErrorAfterDemotionStaysOffTheStandby(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))
	var hold atomic.Pointer[chan struct{}]
	var held atomic.Int32
	r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if gate := hold.Load(); gate != nil {
			held.Add(1)
			<-*gate
			return true, nil, apierrors.NewServiceUnavailable("down")
		}
		return false, nil, nil
	})
	r.start()
	demote := r.lead()
	r.waitPresence()

	gate := make(chan struct{})
	hold.Store(&gate)
	done := make(chan error, 1)
	go func() { done <- r.deregisterNode2() }()
	waitUntil(t, "the write is in flight", func() bool { return held.Load() > 0 })
	demote()
	close(gate)
	if err := <-done; status.Code(err) != codes.Unavailable {
		t.Errorf("Deregister whose write failed = %v, want Unavailable", err)
	}
	if got := r.series("test_controller_state_store_errors_total"); len(got) != 0 {
		t.Errorf("state_store_errors_total on the standby: %v", got)
	}
}

/*
A term whose state read outlives its leadership changes nothing when the read returns: no sources,
no degraded flag, no series and no FULL_SYNC on the replica that is a standby by then.
*/
func TestAStaleTermChangesNothingAfterDemotion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		loadErr error
	}{
		{"read succeeds late", nil},
		{"read fails late", apierrors.NewServiceUnavailable("down")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
				agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))
			r.c.termStopWait = 50 * time.Millisecond
			gate := make(chan struct{})
			var held atomic.Int32
			r.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
				held.Add(1)
				<-gate
				if tc.loadErr != nil {
					return true, nil, tc.loadErr
				}
				return false, nil, nil
			})
			r.start()
			ctx, cancel := context.WithCancel(r.ctx)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				r.c.lead(ctx)
			}()
			waitUntil(t, "the term reads the state", func() bool { return held.Load() > 0 })
			registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
			stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
			drainPeerUpdates(stream, 100*time.Millisecond)

			cancel()
			r.c.demote() // gives up on the term after termStopWait: its read is still held
			close(gate)
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the term did not end")
			}
			if r.c.grpcServer.presence.Load() != nil || r.c.grpcServer.degraded.Load() {
				t.Errorf("the stale term left sources %v, degraded %v", r.c.grpcServer.presence.Load() != nil,
					r.c.grpcServer.degraded.Load())
			}
			for _, f := range leaderOnlyFamilies {
				if got := r.series(f); len(got) != 0 {
					t.Errorf("%s exported by the standby: %v", f, got)
				}
			}
			if got := drainPeerUpdates(stream, 200*time.Millisecond); len(got) != 0 {
				t.Errorf("the stale term sent %d FULL_SYNCs", len(got))
			}
		})
	}
}

/*
Departures that cannot be persisted cannot tell a planned shutdown from a lost agent, so a leader
with presence whose state writes fail goes degraded (store): at once on a refusal (403, a newer
controller's state), after 30s of failing writes otherwise; a write that succeeds in between starts
the 30s over. It recovers on the minute like any degraded leader.
*/
func TestFailingStateWritesDegradeALeaderWithPresence(t *testing.T) {
	type rig struct {
		*handoverRig
		fail     atomic.Pointer[error]
		conflict atomic.Bool
	}
	setup := func(t *testing.T) *rig {
		r := &rig{handoverRig: newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
			agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))}
		r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			if r.conflict.CompareAndSwap(true, false) {
				return true, nil, apierrors.NewConflict(configMapsResource, testStateName, errors.New("stale"))
			}
			if e := r.fail.Load(); e != nil {
				return true, nil, *e
			}
			return false, nil, nil
		})
		r.start()
		r.lead()
		r.waitPresence()
		return r
	}
	failWith := func(r *rig, err error) { r.fail.Store(&err) }
	deregister := func(r *rig, node string) error {
		_, err := r.c.grpcServer.Deregister(context.Background(),
			&pb.DeregisterRequest{AgentId: agentID(node), PodUid: podUID(node)})
		return err
	}
	wantDegradedTo25 := func(t *testing.T, r *rig) {
		t.Helper()
		r.waitDegraded("store")
		if r.presenceOn() || !r.c.grpcServer.degraded.Load() {
			t.Errorf("presence %v, degraded flag %v, want 2.5", r.presenceOn(), r.c.grpcServer.degraded.Load())
		}
		// The store is stopped with presence: its queued retry neither writes nor counts.
		updates, errs := r.stateActions("update"), r.series("test_controller_state_store_errors_total")
		r.timers.fire()
		time.Sleep(50 * time.Millisecond)
		if n := r.stateActions("update"); n != updates {
			t.Errorf("%d state writes while degraded", n-updates)
		}
		if got := r.series("test_controller_state_store_errors_total"); !maps.Equal(got, errs) {
			t.Errorf("state_store_errors while degraded went from %v to %v", errs, got)
		}
		if err := deregister(r, "node-2"); err != nil {
			t.Errorf("Deregister once degraded = %v, want the 2.5 ACK", err)
		}
	}
	recoverAt := func(t *testing.T, r *rig, at time.Time) {
		t.Helper()
		r.clock.SetTime(at)
		r.waitPresence()
		r.waitDegraded("")
		if err := deregister(r, "node-1"); err != nil {
			t.Fatalf("Deregister after recovery: %v", err)
		}
		if _, ok := storedState(t, r.client).Departed[podUID("node-1")]; !ok {
			t.Error("the departure after recovery was not written")
		}
		// The failures before the recovery are history: a good write must not drop presence again.
		time.Sleep(50 * time.Millisecond)
		if !r.presenceOn() {
			t.Error("presence dropped again after recovery")
		}
		// A fresh store, not the one stopped with the degraded spell: coalesced changes get written.
		r.c.leaderStore().ClearDeparture(podUID("node-1"))
		if len(r.timers.armed()) == 0 {
			t.Error("the recovered leader's store does not write coalesced changes")
		}
	}

	t.Run("forbidden", func(t *testing.T) {
		r := setup(t)
		failWith(r, apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac")))
		if err := deregister(r, "node-2"); status.Code(err) != codes.Unavailable {
			t.Errorf("Deregister with a forbidden write = %v, want Unavailable", err)
		}
		wantDegradedTo25(t, r)
		r.fail.Store(nil)
		recoverAt(t, r, presenceNow.Add(presenceRecheckInterval))
	})

	t.Run("newer state", func(t *testing.T) {
		r := setup(t)
		newer := stateConfigMap(map[string]string{StateKey: `{"version":99,"departed":{},"external":{}}`})
		if _, err := r.client.CoreV1().ConfigMaps(testAgentNamespace).Update(context.Background(), newer, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		r.conflict.Store(true)
		if err := deregister(r, "node-2"); status.Code(err) != codes.Unavailable {
			t.Errorf("Deregister over a newer state = %v, want Unavailable", err)
		}
		wantDegradedTo25(t, r)

		reads := r.stateActions("get")
		r.clock.SetTime(presenceNow.Add(presenceRecheckInterval))
		waitUntil(t, "the minute's read", func() bool { return r.stateActions("get") > reads })
		time.Sleep(50 * time.Millisecond)
		if r.presenceOn() {
			t.Fatal("recovered while the state is still a newer controller's")
		}
		if _, err := r.client.CoreV1().ConfigMaps(testAgentNamespace).Update(context.Background(),
			stateObject(t, emptyState()), metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		recoverAt(t, r, presenceNow.Add(2*presenceRecheckInterval))
	})

	t.Run("failing for 30s", func(t *testing.T) {
		r := setup(t)
		failWith(r, apierrors.NewServiceUnavailable("etcd"))
		if err := deregister(r, "node-2"); status.Code(err) != codes.Unavailable {
			t.Errorf("Deregister with a failing write = %v, want Unavailable", err)
		}
		r.waitDeadline() // the failure deadline beside the minute
		r.clock.Step(20 * time.Second)
		// The retry gets through: the 30s start over with the next failure.
		r.fail.Store(nil)
		r.timers.fire()
		// Wait for the term to consume the successful retry and disarm the
		// first deadline before advancing the fake clock for another failure.
		waitUntil(t, "only the minute ticker remains", func() bool { return r.clock.Waiters() == 1 })
		failWith(r, apierrors.NewServiceUnavailable("etcd"))
		if err := deregister(r, "node-1"); status.Code(err) != codes.Unavailable {
			t.Errorf("Deregister with a failing write = %v, want Unavailable", err)
		}
		r.waitDeadline()
		r.clock.Step(stateWriteFailureLimit - 5*time.Second)
		if !r.presenceOn() || r.c.grpcServer.degraded.Load() {
			t.Fatal("degraded before the writes failed for 30s in a row")
		}
		r.clock.Step(6 * time.Second)
		wantDegradedTo25(t, r)
		r.fail.Store(nil)
		recoverAt(t, r, presenceNow.Add(presenceRecheckInterval))
	})
}

/*
A grant that reads the state but cannot update it must not bring presence back every minute only
to lose it at the next departure: recovery writes the state back unchanged first, and a refused
probe keeps the leader degraded (forbidden), with no presence and no FULL_SYNC in between. A fixed
grant recovers once.
*/
func TestAGrantThatCannotWriteTheStateStaysDegraded(t *testing.T) {
	r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
		agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))
	var refuse atomic.Bool
	r.client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if refuse.Load() {
			return true, nil, apierrors.NewForbidden(configMapsResource, testStateName, errors.New("rbac"))
		}
		return false, nil, nil
	})
	r.start()
	r.lead()
	r.waitPresence()
	registerPodAgent(t, r.c.grpcServer, "node-1", "10.0.1.1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))

	refuse.Store(true)
	if err := r.deregisterNode2(); status.Code(err) != codes.Unavailable {
		t.Errorf("Deregister with a refused write = %v, want Unavailable", err)
	}
	r.waitDegraded("store")
	drainPeerUpdates(stream, 200*time.Millisecond)

	for i := 1; i <= 3; i++ {
		probes := r.stateActions("update")
		r.clock.SetTime(presenceNow.Add(time.Duration(i) * presenceRecheckInterval))
		waitUntil(t, "the minute's probe", func() bool { return r.stateActions("update") > probes })
		r.waitDegraded("forbidden")
		if r.presenceOn() {
			t.Fatalf("minute %d: presence came on with a grant that cannot write", i)
		}
	}
	if got := drainPeerUpdates(stream, 200*time.Millisecond); len(got) != 0 {
		t.Errorf("%d FULL_SYNCs while the grant cannot write, want none", len(got))
	}

	refuse.Store(false)
	r.clock.SetTime(presenceNow.Add(4 * presenceRecheckInterval))
	r.waitPresence()
	r.waitDegraded("")
	if got := drainPeerUpdates(stream, 300*time.Millisecond); len(got) != 1 {
		t.Errorf("%d FULL_SYNCs on recovery, want exactly 1", len(got))
	}
	r.clock.SetTime(presenceNow.Add(5 * presenceRecheckInterval))
	time.Sleep(50 * time.Millisecond)
	if !r.presenceOn() {
		t.Error("presence did not stay on after the grant was fixed")
	}
	if got := drainPeerUpdates(stream, 200*time.Millisecond); len(got) != 0 {
		t.Errorf("%d FULL_SYNCs after recovery, want none", len(got))
	}
}

/*
After its last shutdown write a leader sends departures that name their pod to the next leader,
but only when there is one: without leader election it keeps recording them until it exits. A
2.x agent's Deregister (no pod UID) is the 2.5 one either way.
*/
func TestSteppingDownRefusesDeparturesOnlyWithAnElection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		election bool
	}{
		{"leader election", true},
		{"no leader election", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHandoverRig(t, readyNode("node-1", "zone-a"), readyNode("node-2", "zone-a"),
				agentPodOn("node-1", "10.0.1.1"), agentPodOn("node-2", "10.0.1.2"), stateObject(t, emptyState()))
			r.start()
			r.lead()
			r.waitPresence()
			r.c.registry.Register(model.AgentInfo{ID: "legacy", NodeName: "node-1", PodIP: "10.0.1.9"})

			r.c.stepDown(tc.election)
			err := r.deregisterNode2()
			_, written := storedState(t, r.client).Departed[podUID("node-2")]
			if tc.election {
				if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != notLeaderMsg || written {
					t.Errorf("Deregister after stepping down = %v (written %v), want %q and nothing written",
						err, written, notLeaderMsg)
				}
			} else if err != nil || !written {
				t.Errorf("Deregister after stepping down = %v (written %v), want the ACK after the write", err, written)
			}
			if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{AgentId: "legacy"}); err != nil {
				t.Errorf("a 2.x Deregister after stepping down = %v, want the 2.5 ACK", err)
			}
			if _, ok := r.c.registry.Get("legacy"); ok {
				t.Error("the 2.x agent is still registered")
			}
		})
	}
}
