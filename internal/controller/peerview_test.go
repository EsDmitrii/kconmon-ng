package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/controller/meshplan"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// listedDepartures is fakeDepartures that also lists its facts, as the state store does.
type listedDepartures struct{ *fakeDepartures }

func (l listedDepartures) Snapshot() State {
	facts, _, _ := l.snapshot()
	externals, _, _ := l.externalState()
	return State{Version: stateVersion, Departed: facts, External: externals}
}

// lostRig is a leader with presence: the nodes, agent pods and departures it decides on, a settable
// clock, and the controller that builds the peer view from them.
type lostRig struct {
	t     testing.TB
	c     *Controller
	nodes *NodeWatcher
	pods  *PodWatcher
	store listedDepartures
	clock *testClock
}

func readyNode(name, zone string) *corev1.Node {
	n := zonedNode(name, zone)
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	return n
}

// newLostRig builds the rig over nodes given as "name/zone"; the clock stands ten minutes before
// presenceNow until lead.
func newLostRig(t testing.TB, topology config.TopologyConfig, nodes ...string) *lostRig {
	t.Helper()
	cfg := &config.Config{MetricsPrefix: "test"}
	cfg.Controller.AgentTTL = time.Minute
	cfg.Topology = topology
	c := New(cfg)
	c.grpcServer.peerBroadcastWindow = 20 * time.Millisecond
	clock := &testClock{}
	clock.set(at(-10 * time.Minute))
	c.grpcServer.now = clock.now

	nw := newTestNodeWatcher()
	for _, n := range nodes {
		name, zone, _ := strings.Cut(n, "/")
		nw.onNodeEvent(readyNode(name, zone))
	}
	c.useNodeWatcher(nw)
	pw, err := NewPodWatcher(fake.NewClientset(), testAgentNamespace, testAgentSelector, AgentContainerName)
	if err != nil {
		t.Fatal(err)
	}
	return &lostRig{t: t, c: c, nodes: nw, pods: pw, store: listedDepartures{newFakeDepartures()}, clock: clock}
}

// lead gives the controller its presence sources ten minutes before presenceNow, so the new leader's
// grace is long over at presenceNow, where the clock is left.
func (r *lostRig) lead() {
	r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	r.clock.set(presenceNow)
	r.c.refreshPeers()
}

func podName(node string) string { return "agent-" + node }
func podUID(node string) string  { return "uid-" + node }
func agentID(node string) string { return model.AgentID(node, podName(node)) }

// pod puts node's running agent pod, created and started hours before presenceNow, at address ip.
func (r *lostRig) pod(node, ip string, mods ...func(*corev1.Pod)) *corev1.Pod {
	p := agentPodObject(podName(node), podUID(node), node, 0)
	p.Status.PodIPs = []corev1.PodIP{{IP: ip}}
	for _, m := range mods {
		m(p)
	}
	r.pods.onPodEvent(p)
	return p
}

// register is node's agent registering as a 3.0 agent does, with ports other than the pod spec's,
// so that what the registration said can be told from what the pod watcher knows.
func (r *lostRig) register(node, ip string, mods ...func(*pb.AgentMeta)) *pb.RegisterResponse {
	r.t.Helper()
	m := &pb.AgentMeta{
		Id: agentID(node), NodeName: node, PodName: podName(node), PodIp: ip, PodUid: podUID(node),
		HttpPort: 18080, UdpPort: 19090, MetricsPort: 19091,
	}
	for _, mod := range mods {
		mod(m)
	}
	resp, err := r.c.grpcServer.Register(context.Background(), &pb.RegisterRequest{Agent: m})
	if err != nil {
		r.t.Fatalf("Register(%s): %v", m.GetId(), err)
	}
	return resp
}

// refreshOnlyOnKicks runs the refresh loop with a ticker that never fires in a test, after dropping
// a kick left from the setup, so only what the test does next can wake it.
func (r *lostRig) refreshOnlyOnKicks() {
	select {
	case <-r.c.peersKick:
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	go r.c.runPeerRefresh(ctx, time.Hour)
}

// expire lets the agent's registration run out its TTL, as a hung agent's does.
func (r *lostRig) expire(id string) {
	r.t.Helper()
	r.c.registry.mu.Lock()
	a, ok := r.c.registry.agents[id]
	if ok {
		a.lastSeen = time.Time{}
	}
	r.c.registry.mu.Unlock()
	if !ok {
		r.t.Fatalf("expire(%s): not registered", id)
	}
	if n := r.c.registry.EvictStale(); n != 1 {
		r.t.Fatalf("expire(%s): %d evicted, want 1", id, n)
	}
}

// lastSync is the newest FULL_SYNC a stream got once it went quiet; it fails when none came.
func (r *lostRig) lastSync(stream *fakePeerStream) *pb.PeerUpdate {
	r.t.Helper()
	got := drainPeerUpdates(stream, 10*r.c.grpcServer.peerBroadcastWindow)
	if len(got) == 0 {
		r.t.Fatal("no FULL_SYNC arrived")
	}
	return got[len(got)-1]
}

// initialSync is what a stream opened now gets first.
func (r *lostRig) initialSync(id string) *pb.PeerUpdate {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newFakePeerStream(ctx)
	go func() { _ = r.c.grpcServer.WatchPeers(&pb.WatchPeersRequest{AgentId: id}, stream) }()
	select {
	case u := <-stream.sent:
		return u
	case <-time.After(3 * time.Second):
		r.t.Fatalf("WatchPeers(%s) sent no initial FULL_SYNC", id)
	}
	return nil
}

func byID(peers []*pb.AgentMeta) map[string]*pb.AgentMeta {
	out := make(map[string]*pb.AgentMeta, len(peers))
	for _, p := range peers {
		out[p.GetId()] = p
	}
	return out
}

func echoAddrs(echoes []*pb.EchoEndpoint) []string {
	out := make([]string, 0, len(echoes))
	for _, e := range echoes {
		out = append(out, fmt.Sprintf("%s:%d", e.GetAddress(), e.GetPort()))
	}
	slices.Sort(out)
	return out
}

// wantLostPeer checks that the list carries id flagged lost, at the address, ports and zone given.
func wantLostPeer(t *testing.T, where string, peers []*pb.AgentMeta, id, ip, zone string, httpPort, udpPort uint32) {
	t.Helper()
	p, ok := byID(peers)[id]
	if !ok {
		t.Fatalf("%s: no peer %s in %v", where, id, peerIDs(peers))
	}
	if p.GetPodIp() != ip || p.GetZone() != zone || p.GetHttpPort() != httpPort || p.GetUdpPort() != udpPort ||
		!p.GetLost() {
		t.Errorf("%s: peer %s = %s zone %q http %d udp %d lost %v, want %s zone %q http %d udp %d lost", where, id,
			p.GetPodIp(), p.GetZone(), p.GetHttpPort(), p.GetUdpPort(), p.GetLost(), ip, zone, httpPort, udpPort)
	}
}

func fullMesh() config.TopologyConfig { return config.TopologyConfig{} }

func sparse(probers int) config.TopologyConfig {
	return config.TopologyConfig{
		Mode:   config.TopologyModeSparse,
		Sparse: config.SparseTopologyConfig{ProbersPerNode: probers},
	}
}

/*
A hung agent's registration runs out its TTL while its pod stays: the node turns lost, and every
neighbour keeps it in its peer list, flagged, with what the registration said (address, ports, zone),
so the probes that tell a dead node from a planned departure go on for the whole outage. A neighbour
that registers or subscribes afterwards is told the same.
*/
func TestALostPeerStaysInEveryNeighboursFullSync(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-b", "node-4/zone-b")
	for i := 1; i <= 4; i++ {
		r.pod(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	r.lead()
	for i := 1; i <= 4; i++ {
		node := fmt.Sprintf("node-%d", i)
		r.register(node, fmt.Sprintf("10.0.0.%d", i), func(m *pb.AgentMeta) {
			if node == "node-3" {
				m.Zone = "zone-x" // the agent's own zone, which no node label says
			}
		})
	}
	watchers := map[string]*fakePeerStream{}
	for _, node := range []string{"node-1", "node-2", "node-4"} {
		watchers[node] = subscribePeers(t, r.c.grpcServer, agentID(node))
	}

	r.expire(agentID("node-3"))

	for node, stream := range watchers {
		u := r.lastSync(stream)
		wantLostPeer(t, node+" FULL_SYNC", u.GetPeers(), agentID("node-3"), "10.0.0.3", "zone-x", 18080, 19090)
		for _, p := range u.GetPeers() {
			if p.GetId() != agentID("node-3") && p.GetLost() {
				t.Errorf("%s FULL_SYNC: registered peer %s flagged lost", node, p.GetId())
			}
		}
		if got := len(u.GetPeers()); got != 3 {
			t.Errorf("%s FULL_SYNC lists %d peers, want 3: %v", node, got, peerIDs(u.GetPeers()))
		}
		if !slices.Contains(echoAddrs(u.GetFleetEchoes()), "10.0.0.3:19090") {
			t.Errorf("%s FULL_SYNC echoes %v miss the lost agent's", node, echoAddrs(u.GetFleetEchoes()))
		}
	}

	resp := r.register("node-1", "10.0.0.1")
	wantLostPeer(t, "Register response", resp.GetPeers(), agentID("node-3"), "10.0.0.3", "zone-x", 18080, 19090)
	initial := r.initialSync(agentID("node-2"))
	wantLostPeer(t, "initial FULL_SYNC", initial.GetPeers(), agentID("node-3"), "10.0.0.3", "zone-x", 18080, 19090)
}

/*
A leader that never saw a lost node's agent register (it took over during the outage) publishes the
node from its pod: the primary pod IP, the agent container's named ports, the zone a registration
without a zone of its own would get from the node, or the chart's agent.zone when the pod carries it.
*/
func TestANeverRegisteredLostPodIsPublishedFromThePodWatcher(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mod      func(*corev1.Pod)
		wantZone string
	}{
		{name: "node zone", wantZone: "zone-b", mod: func(*corev1.Pod) {}},
		{name: "configured zone", wantZone: "dc-1", mod: func(p *corev1.Pod) {
			p.Annotations = map[string]string{agentZoneAnnotation: "dc-1"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-b")
			r.pod("node-1", "10.0.0.1")
			r.pod("node-2", "10.0.0.2", tc.mod, func(p *corev1.Pod) {
				p.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.2"}, {IP: "fd00::2"}}
			})
			r.lead()
			r.register("node-1", "10.0.0.1")

			u := r.initialSync(agentID("node-1"))
			wantLostPeer(t, "FULL_SYNC", u.GetPeers(), agentID("node-2"), "10.0.0.2", tc.wantZone, 8080, 9090)
			if got := r.c.ProbePlan(); got != nil {
				t.Errorf("full mesh plan = %v, want nil", got)
			}
		})
	}
}

// A lost pod without an address stays lost, but nobody can probe it: it is in no list and no plan.
func TestALostPodWithoutAnAddressIsLeftOut(t *testing.T) {
	r := newLostRig(t, sparse(2), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.pod("node-3", "10.0.0.3", func(p *corev1.Pod) { p.Status.PodIPs = nil })
	r.lead()
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")

	in, ok := r.c.presenceInput(r.c.registry.GetAll())
	if !ok {
		t.Fatal("presence is off")
	}
	if got := Presence(in)["node-3"].State; got != PresenceLost {
		t.Fatalf("precondition: node-3 is %s, want lost", got)
	}
	for _, id := range []string{agentID("node-1"), agentID("node-2")} {
		if ids := peerIDs(r.initialSync(id).GetPeers()); slices.Contains(ids, agentID("node-3")) {
			t.Errorf("%s lists the address-less lost pod: %v", id, ids)
		}
	}
	plan := r.c.ProbePlan()
	if _, ok := plan[agentID("node-3")]; ok {
		t.Errorf("plan %v has a row for the address-less lost pod", plan)
	}
	for src, dsts := range plan {
		if slices.Contains(dsts, agentID("node-3")) {
			t.Errorf("plan has %s probe the address-less lost pod", src)
		}
	}
}

// A planned departure takes the node out of every list: departed is not lost.
func TestADepartedNodeLeavesThePeerLists(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.lead()
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))

	if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: agentID("node-2"), PodUid: podUID("node-2"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}

	if ids := peerIDs(r.lastSync(stream).GetPeers()); len(ids) != 0 {
		t.Errorf("FULL_SYNC after the departure lists %v, want nobody", ids)
	}
	if ids := peerIDs(r.initialSync(agentID("node-1")).GetPeers()); len(ids) != 0 {
		t.Errorf("initial FULL_SYNC after the departure lists %v, want nobody", ids)
	}
}

/*
Without presence (degraded, or the sources gone) the lists are 2.5's, the registry as it is (two
registrations of one node side by side included) with the plan built over it, plus the node the
presence view held lost when presence went, still flagged.
*/
func TestWithoutPresenceThePeerListsAreTheRegistryAndTheKeptNodes(t *testing.T) {
	setup := func(t *testing.T) *lostRig {
		r := newLostRig(t, sparse(2), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a")
		r.pod("node-1", "10.0.0.1")
		r.pod("node-2", "10.0.0.2")
		r.pod("node-3", "10.0.0.3") // never registers: lost with presence
		r.lead()
		r.register("node-1", "10.0.0.1")
		r.register("node-2", "10.0.0.2")
		// A 2.x agent sends no pod UID and sits beside the node's 3.0 registration.
		r.register("node-1", "10.0.0.11", func(m *pb.AgentMeta) {
			m.Id, m.PodName, m.PodUid = "node-1-agent-old", "agent-old", ""
		})
		return r
	}
	r := setup(t)
	view := r.c.grpcServer.view.Load()
	withPresence := make([]string, 0, len(view.peers))
	for _, p := range view.peers {
		withPresence = append(withPresence, fmt.Sprintf("%s lost=%v", p.ID, p.Lost))
	}
	if want := []string{agentID("node-1") + " lost=false", agentID("node-2") + " lost=false",
		agentID("node-3") + " lost=true"}; !slices.Equal(withPresence, want) {
		t.Fatalf("precondition, with presence: peers = %v, want %v (one entry per node, node-3 lost)", withPresence, want)
	}

	for _, mode := range []struct {
		name string
		off  func(*lostRig)
		kept []string
	}{
		{"degraded", func(r *lostRig) { r.c.grpcServer.SetDegraded(true) }, []string{"node-3"}},
		{"no presence sources", func(r *lostRig) { r.c.grpcServer.SetPresenceSources(nil, nil) }, []string{"node-3"}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			r := setup(t)
			mode.off(r)
			r.c.refreshPeers()

			registry := r.c.registry.GetAll()
			input := slices.Clone(registry)
			var keptIDs []string
			for _, node := range mode.kept {
				input = append(input, model.AgentInfo{ID: agentID(node), NodeName: node})
				keptIDs = append(keptIDs, agentID(node))
			}
			if got, want := r.c.ProbePlan(), meshplan.Build(input, *r.c.topology.Load()); !maps.EqualFunc(got, want, slices.Equal) {
				t.Errorf("plan = %v, want the registry's with %v: %v", got, mode.kept, want)
			}
			for _, a := range registry {
				want := r.c.ProbePlan()[a.ID]
				u := r.initialSync(a.ID)
				if got := peerIDs(u.GetPeers()); !slices.Equal(got, want) {
					t.Errorf("%s: list = %v, want the plan's %v", a.ID, got, want)
				}
				for _, p := range u.GetPeers() {
					if p.GetLost() != slices.Contains(keptIDs, p.GetId()) {
						t.Errorf("%s: peer %s lost = %v", a.ID, p.GetId(), p.GetLost())
					}
				}
				if got, want := len(u.GetFleetEchoes()), len(registry)+len(mode.kept); got != want {
					t.Errorf("%s: %d echoes, want %d", a.ID, got, want)
				}
			}
		})
	}
}

/*
A grace that runs out changes presence while no object changes, so the ticker is what turns the pod
lost: one coalesced FULL_SYNC carries it, and the ticks after it, with nothing changed, send nothing.
*/
func TestTheTickerPublishesAGraceThatRanOutOnce(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.clock.set(presenceNow)
	r.c.grpcServer.SetPresenceSources(r.store, r.pods) // a new leader: every pod's grace runs from now
	r.register("node-1", "10.0.0.1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	drainPeerUpdates(stream, 10*r.c.grpcServer.peerBroadcastWindow)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.c.runPeerRefresh(ctx, 5*time.Millisecond)

	if got := collectFor(stream, 100*time.Millisecond); len(got) != 0 {
		t.Fatalf("%d FULL_SYNCs inside the grace, want none", len(got))
	}
	r.clock.set(at(PresenceGrace + time.Second))
	got := collectFor(stream, 300*time.Millisecond)
	if len(got) != 1 {
		t.Fatalf("%d FULL_SYNCs after the grace ran out, want exactly one", len(got))
	}
	wantLostPeer(t, "FULL_SYNC", got[0].GetPeers(), agentID("node-2"), "10.0.0.2", "zone-a", 8080, 9090)
}

// collectFor is every update the stream gets within d.
func collectFor(stream *fakePeerStream, d time.Duration) []*pb.PeerUpdate {
	var got []*pb.PeerUpdate
	deadline := time.After(d)
	for {
		select {
		case u := <-stream.sent:
			got = append(got, u)
		case <-deadline:
			return got
		}
	}
}

// planLists is every watcher's newest list as id -> lost.
func planLists(r *lostRig, streams map[string]*fakePeerStream) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for id, s := range streams {
		lists := map[string]bool{}
		for _, p := range r.lastSync(s).GetPeers() {
			lists[p.GetId()] = p.GetLost()
		}
		out[id] = lists
	}
	return out
}

/*
A node turning lost keeps the plan: the same edges, only the flag changes, and its agent coming back
restores the lists exactly. A plan that moved would reshuffle who probes whom exactly when the
evidence about that node matters.
*/
func TestThePlanIsStableAcrossRegisteredLostRegistered(t *testing.T) {
	nodes := []string{"node-1/zone-a", "node-2/zone-a", "node-3/zone-a", "node-4/zone-b", "node-5/zone-b", "node-6/zone-b"}
	r := newLostRig(t, sparse(4), nodes...)
	for i := 1; i <= 6; i++ {
		r.pod(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	r.lead()
	for i := 1; i <= 6; i++ {
		r.register(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i))
	}
	streams := map[string]*fakePeerStream{}
	for i := 1; i <= 6; i++ {
		if i != 3 {
			id := agentID(fmt.Sprintf("node-%d", i))
			streams[id] = subscribePeers(t, r.c.grpcServer, id)
		}
	}
	registered := r.c.ProbePlan()
	if registered == nil {
		t.Fatal("precondition: no sparse plan")
	}
	lost := agentID("node-3")
	probers := 0
	for _, dsts := range registered {
		if slices.Contains(dsts, lost) {
			probers++
		}
	}
	if probers == 0 {
		t.Fatal("precondition: nobody probes node-3")
	}

	r.expire(lost)
	if got := r.c.ProbePlan(); !maps.EqualFunc(got, registered, slices.Equal) {
		t.Fatalf("plan moved when node-3 turned lost:\n before %v\n after  %v", registered, got)
	}
	whileLost := planLists(r, streams)
	for id, list := range whileLost {
		for peer, isLost := range list {
			if isLost != (peer == lost) {
				t.Errorf("%s: %s lost=%v while node-3 is lost", id, peer, isLost)
			}
		}
		want := registered[id]
		if got := slices.Sorted(maps.Keys(list)); !slices.Equal(got, want) {
			t.Errorf("%s: list %v while node-3 is lost, want the plan's %v", id, got, want)
		}
	}

	r.register("node-3", "10.0.0.3")
	if got := r.c.ProbePlan(); !maps.EqualFunc(got, registered, slices.Equal) {
		t.Fatalf("plan moved when node-3 came back:\n before %v\n after  %v", registered, got)
	}
	for id, list := range planLists(r, streams) {
		for peer, isLost := range list {
			if isLost {
				t.Errorf("%s: %s still lost after node-3 registered", id, peer)
			}
		}
		if got := slices.Sorted(maps.Keys(list)); !slices.Equal(got, slices.Sorted(maps.Keys(whileLost[id]))) {
			t.Errorf("%s: list %v after node-3 came back, want %v", id, got, slices.Sorted(maps.Keys(whileLost[id])))
		}
	}
}

// A registration speaks for its own pod only: a replacement pod that never registers is published
// from the pod watcher, and the registration is forgotten with its pod and with its node.
func TestTheRegistrationCacheFollowsThePodAndTheNode(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	old := r.pod("node-2", "10.0.0.2")
	r.lead()
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")

	r.pods.onPodDelete(old)
	replacement := agentPodObject("agent-node-2-new", "uid-node-2-new", "node-2", 0)
	replacement.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.22"}}
	r.pods.onPodEvent(replacement)
	r.expire(agentID("node-2"))

	newID := model.AgentID("node-2", "agent-node-2-new")
	wantLostPeer(t, "replacement pod", r.initialSync(agentID("node-1")).GetPeers(), newID, "10.0.0.22", "zone-a", 8080, 9090)
	if _, ok := r.c.registrations.get("node-2"); ok {
		t.Error("the registration of the deleted pod is still cached")
	}

	if _, ok := r.c.registrations.get("node-1"); !ok {
		t.Fatal("precondition: node-1's registration is cached")
	}
	r.nodes.onNodeDelete(readyNode("node-1", "zone-a"))
	r.c.refreshPeers()
	if _, ok := r.c.registrations.get("node-1"); ok {
		t.Error("the registration of a deleted node is still cached")
	}
}

/*
The registration's address stands unless it was the pod's own and the pod has another one now (its
sandbox was recreated, the old address is nobody's or someone else's); an address the agent was told
to advertise stays.
*/
func TestALostPeersAddressFollowsItsPod(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a")
	r.pod("node-1", "10.0.0.1")
	two := r.pod("node-2", "10.0.0.2")
	three := r.pod("node-3", "10.0.0.3")
	r.lead()
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")
	r.register("node-3", "192.0.2.3") // agent.advertiseAddress

	two.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.20"}}
	r.pods.onPodEvent(two)
	three.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.30"}}
	r.pods.onPodEvent(three)
	r.c.refreshPeers() // the pods' change, seen while both agents are still registered
	r.expire(agentID("node-2"))
	r.expire(agentID("node-3"))

	peers := r.initialSync(agentID("node-1")).GetPeers()
	wantLostPeer(t, "pod address", peers, agentID("node-2"), "10.0.0.20", "zone-a", 18080, 19090)
	wantLostPeer(t, "advertised address", peers, agentID("node-3"), "192.0.2.3", "zone-a", 18080, 19090)
}

// Presence follows the pods, the nodes and the facts as they change, not only on the ticker.
func TestPodNodeAndFactChangesRefreshThePeerLists(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a", "node-3/zone-a", "node-4/zone-a")
	r.pod("node-1", "10.0.0.1")
	two := r.pod("node-2", "10.0.0.2")
	r.pod("node-3", "10.0.0.3")
	r.pod("node-4", "10.0.0.4")
	r.lead()
	r.register("node-1", "10.0.0.1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	r.refreshOnlyOnKicks()

	want := func(what string, ids ...string) {
		t.Helper()
		if got := peerIDs(r.lastSync(stream).GetPeers()); !slices.Equal(got, ids) {
			t.Fatalf("after %s: list = %v, want %v", what, got, ids)
		}
	}

	r.pods.onPodDelete(two)
	want("the pod's deletion", agentID("node-3"), agentID("node-4"))

	r.nodes.onNodeDelete(readyNode("node-3", "zone-a"))
	want("the node's deletion", agentID("node-4"))

	// After a failover the agent deregisters under an id this leader never saw: only the fact changes.
	if _, err := r.c.grpcServer.Deregister(context.Background(), &pb.DeregisterRequest{
		AgentId: "unknown-id", PodUid: podUID("node-4"),
	}); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	want("the departure")
}

// Presence turning on or off (the leader's sync, a degradation) refreshes the lists at once.
func TestPresenceSwitchesRefreshThePeerLists(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.register("node-1", "10.0.0.1")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	r.refreshOnlyOnKicks()

	r.c.grpcServer.SetPresenceSources(r.store, r.pods)
	r.clock.set(presenceNow)
	r.c.kickPeers() // the clock moved past the grace
	if got := peerIDs(r.lastSync(stream).GetPeers()); !slices.Equal(got, []string{agentID("node-2")}) {
		t.Fatalf("with presence: list = %v, want node-2 lost", got)
	}
	// Degraded the lists stay (node-2 is kept); the refresh shows in the presence gauges going.
	r.c.grpcServer.SetDegraded(true)
	deadline := time.Now().Add(3 * time.Second)
	for testutil.CollectAndCount(r.c.metrics.NodeAgent) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("degraded: node_agent still exported, no refresh")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := peerIDs(r.initialSync(agentID("node-1")).GetPeers()); !slices.Equal(got, []string{agentID("node-2")}) {
		t.Fatalf("degraded: list = %v, want node-2 kept", got)
	}
}

/*
BenchmarkPeerRefresh150 is the 5s recompute at N=150 with nothing changed (refresh: presence over 150
nodes and pods, the plan, the comparison with the view in force; 140 registered, 10 lost), and the
view a registration builds (build).
*/
func BenchmarkPeerRefresh150(b *testing.B) {
	for _, topo := range []struct {
		name string
		cfg  config.TopologyConfig
	}{{"full", fullMesh()}, {"sparse", sparse(config.DefaultProbersPerNode)}} {
		b.Run(topo.name, func(b *testing.B) {
			nodes := make([]string, 0, 150)
			for i := range 150 {
				nodes = append(nodes, fmt.Sprintf("node-%03d/zone-%d", i, i%3))
			}
			r := newLostRig(b, topo.cfg, nodes...)
			for i := range 150 {
				r.pod(fmt.Sprintf("node-%03d", i), fmt.Sprintf("10.0.%d.%d", i/250, i%250+1))
			}
			r.lead()
			for i := range 140 {
				r.register(fmt.Sprintf("node-%03d", i), fmt.Sprintf("10.0.%d.%d", i/250, i%250+1))
			}
			b.Run("refresh", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					r.c.refreshPeers()
				}
			})
			// What a registration pays on top of 2.5: the view without the comparison.
			b.Run("build", func(b *testing.B) {
				agents := r.c.registry.GetAll()
				b.ReportAllocs()
				for range b.N {
					r.c.buildPeerView(agents)
				}
			})
		})
	}
}

// A demoted replica keeps no view: no plan, no lost peer, whatever presence sources it still holds.
func TestAStandbyKeepsNoPeerView(t *testing.T) {
	r := newLostRig(t, sparse(2), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.lead()
	r.register("node-1", "10.0.0.1")
	if r.c.ProbePlan() == nil {
		t.Fatal("precondition: no plan while leading")
	}

	r.c.SetLeader(false)
	r.c.refreshPeers()
	if p := r.c.ProbePlan(); p != nil {
		t.Errorf("standby plan = %v, want nil", p)
	}
	if _, ok := r.c.registrations.get("node-1"); ok {
		t.Error("a standby still caches the leader's registrations")
	}

	// A registration that passed the leader check just before the demotion lands on the standby.
	r.c.registry.Register(model.AgentInfo{ID: agentID("node-1"), NodeName: "node-1", PodIP: "10.0.0.1", PodUID: podUID("node-1")})
	for _, p := range r.c.grpcServer.view.Load().peers {
		if p.Lost {
			t.Errorf("a standby lists %s lost", p.ID)
		}
	}
}

// A registry change fans out as in 2.5, without a comparison on the registration's path; only the
// refreshes in between are held to "changed lists only".
func TestARegistryChangeAlwaysFansOut(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
	r.pod("node-1", "10.0.0.1")
	r.pod("node-2", "10.0.0.2")
	r.lead()
	r.register("node-1", "10.0.0.1")
	r.register("node-2", "10.0.0.2")
	stream := subscribePeers(t, r.c.grpcServer, agentID("node-1"))
	drainPeerUpdates(stream, 10*r.c.grpcServer.peerBroadcastWindow)

	r.register("node-2", "10.0.0.2") // the same registration again, as after a reconnect
	if got := collectFor(stream, 10*r.c.grpcServer.peerBroadcastWindow); len(got) != 1 {
		t.Errorf("%d FULL_SYNCs after a re-registration, want one", len(got))
	}
	r.c.refreshPeers()
	if got := collectFor(stream, 10*r.c.grpcServer.peerBroadcastWindow); len(got) != 0 {
		t.Errorf("%d FULL_SYNCs after a refresh that changed nothing, want none", len(got))
	}
}
