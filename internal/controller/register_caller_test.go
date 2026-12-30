package controller

import (
	"context"
	"maps"
	"net"
	"strings"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const unboundFamily = "test_controller_callers_unbound_total"

// registerFrom is node's agent registering from caller, with its own pod UID unless uid says
// otherwise ("" for an agent older than 3.0).
func (r *lostRig) registerFrom(caller, node, ip, uid string) error {
	_, err := r.c.grpcServer.Register(from(caller), &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: agentID(node), NodeName: node, PodName: podName(node), PodIp: ip, PodUid: uid,
		HttpPort: 18080, UdpPort: 19090, MetricsPort: 19091,
	}})
	return err
}

func (r *lostRig) agentSeries(t *testing.T, node string) map[string]float64 {
	t.Helper()
	r.c.refreshPeers()
	return seriesOfNode(exportedSeries(t, r.c, "test_node_agent"), node)
}

/*
Fable review g1, R2: one Register naming a hung node, from anywhere, turned its lost agent into
registered and hid its NodeLost. Bound to the caller, every form of it is refused and the node stays
lost: its own pod UID, no UID (as an agent older than 3.0), a UID nobody lists, and the forger's own
pod naming the hung node. The node's own agent still registers from its pod IP.
*/
func TestAForgedRegisterForAHungNodeIsRefused(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
	r.pod("node-a", "10.244.1.5")
	r.pod("node-b", "10.244.2.7")
	r.lead()
	r.register("node-a", "10.244.1.5")
	r.register("node-b", "10.244.2.7")
	r.nodes.onNodeEvent(withReady(zonedNode("node-a", "zone-a"), corev1.ConditionUnknown, "NodeStatusUnknown"))
	r.expire(agentID("node-a"))
	lost := wantAgentSeries("node-a", "zone-a", PresenceLost)
	if got := r.agentSeries(t, "node-a"); !maps.Equal(got, lost) {
		t.Fatalf("setup: node-a %v, want lost", got)
	}

	const forger = "10.244.2.7:40000"
	for _, tc := range []struct {
		name string
		uid  string
		id   string
		want codes.Code
	}{
		{"the hung node's pod UID", podUID("node-a"), agentID("node-a"), codes.PermissionDenied},
		{"no pod UID", "", agentID("node-a"), codes.PermissionDenied},
		{"a pod UID no informer lists", "uid-forged", agentID("node-a"), codes.Unavailable},
		{"the forger's own pod UID", podUID("node-b"), "node-a-forged", codes.PermissionDenied},
	} {
		_, err := r.c.grpcServer.Register(from(forger), &pb.RegisterRequest{Agent: &pb.AgentMeta{
			Id: tc.id, NodeName: "node-a", PodName: podName("node-a"), PodIp: "10.244.1.5", PodUid: tc.uid,
		}})
		if got := codeOf(err); got != tc.want {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
		if got := r.agentSeries(t, "node-a"); !maps.Equal(got, lost) {
			t.Errorf("%s: node-a %v, want lost", tc.name, got)
		}
		if _, ok := r.c.registry.GetByNodeName("node-a"); ok {
			t.Errorf("%s: node-a has a registration", tc.name)
		}
	}
	if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
		t.Errorf("a refusal counted as an unbound registration: %v", got)
	}

	if err := r.registerFrom("10.244.1.5:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatalf("node-a's agent from its pod IP: %v", err)
	}
	if got := r.agentSeries(t, "node-a"); !maps.Equal(got, wantAgentSeries("node-a", "zone-a", PresenceRegistered)) {
		t.Errorf("node-a after its own agent registered: %v", got)
	}
}

/*
A pod-network agent registers from any of its pod IPs, every family, and under callerBinding node
(the default) from its node's addresses, where kube-proxy masqueradeAll sends it from; strict takes
its pod IPs only, and refuses another pod's address or the other family's neighbour, which node
takes as a first use (TestAPodNetworkFirstUseUnderNode). Another node's address is refused in both.
*/
func TestARegisterIsAcceptedOnlyFromThePodsIPs(t *testing.T) {
	cases := []struct {
		name   string
		podIPs []string
		caller string
		uid    string
		want   codes.Code
	}{
		{"single stack, its pod IP", []string{"10.244.1.5"}, "10.244.1.5:40000", podUID("node-a"), codes.OK},
		{"strict: single stack, another pod", []string{"10.244.1.5"}, "10.244.1.6:40000", podUID("node-a"), codes.PermissionDenied},
		{"its node's InternalIP (masqueradeAll)", []string{"10.244.1.5"}, "10.0.0.10:40000", podUID("node-a"), codes.OK},
		{"its node's IPv6 InternalIP", []string{"10.244.1.5"}, "[2001:db8::10]:40000", podUID("node-a"), codes.OK},
		{"strict: its node's InternalIP", []string{"10.244.1.5"}, "10.0.0.10:40000", podUID("node-a"), codes.PermissionDenied},
		{"strict: its pod IP", []string{"10.244.1.5"}, "10.244.1.5:40000", podUID("node-a"), codes.OK},
		{"another node's InternalIP", []string{"10.244.1.5"}, "10.0.0.11:40000", podUID("node-a"), codes.PermissionDenied},
		{"no UID, its node's InternalIP", []string{"10.244.1.5"}, "10.0.0.10:40000", "", codes.OK},
		{"dual stack over IPv6", []string{"10.244.1.5", "fd00:10:244:1::5"}, "[fd00:10:244:1::5]:40000", podUID("node-a"), codes.OK},
		{"dual stack over IPv4", []string{"10.244.1.5", "fd00:10:244:1::5"}, "10.244.1.5:40000", podUID("node-a"), codes.OK},
		{"dual stack, IPv4-mapped", []string{"10.244.1.5", "fd00:10:244:1::5"}, "[::ffff:10.244.1.5]:40000", podUID("node-a"), codes.OK},
		{"strict: dual stack, a foreign IPv6 caller", []string{"10.244.1.5", "fd00:10:244:1::5"}, "[fd00:10:244:1::6]:40000", podUID("node-a"), codes.PermissionDenied},
		{"IPv6 single stack", []string{"fd00:10:244:1::5"}, "[fd00:10:244:1::5]:40000", podUID("node-a"), codes.OK},
		{"a peer address that does not parse", []string{"10.244.1.5"}, "@", podUID("node-a"), codes.PermissionDenied},
		{"an agent older than 3.0 (no UID), its pod IP", []string{"10.244.1.5"}, "10.244.1.5:40000", "", codes.OK},
		{"an agent older than 3.0 (no UID), another address", []string{"10.244.1.5"}, "10.244.1.6:40000", "", codes.PermissionDenied},
		{"pod listed without an IP yet", nil, "10.244.1.5:40000", podUID("node-a"), codes.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLostRig(t, fullMesh(), "node-a/zone-a")
			r.nodes.onNodeEvent(nodeWithAddresses("node-a",
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.10"},
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "2001:db8::10"}))
			r.nodes.onNodeEvent(nodeWithAddresses("node-b", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}))
			if strings.HasPrefix(tc.name, "strict:") {
				r.c.grpcServer.binding = config.CallerBindingStrict
			}
			p := r.pod("node-a", "10.244.1.5")
			p.Status.PodIPs = nil
			for _, ip := range tc.podIPs {
				p.Status.PodIPs = append(p.Status.PodIPs, corev1.PodIP{IP: ip})
			}
			r.pods.onPodEvent(p)
			r.lead()
			err := r.registerFrom(tc.caller, "node-a", "10.244.1.5", tc.uid)
			if got := codeOf(err); got != tc.want {
				t.Fatalf("Register from %s: %v, want %s", tc.caller, err, tc.want)
			}
			if _, ok := r.c.registry.GetByNodeName("node-a"); ok != (tc.want == codes.OK) {
				t.Errorf("registered = %v, want %v", ok, tc.want == codes.OK)
			}
		})
	}
}

/*
A hostNetwork agent registers from any address in its Node's status.addresses, IPv6 included,
uncounted. Behind kube-proxy on an overlay its calls come from the node's tunnel address, which
nothing lists (Fable review g1, B1): the first registration from it is taken, logged and counted,
the next ones from it pass uncounted, and while that registration lives another unlisted address is
refused. Once it is gone, the next unlisted address is a first use again.
*/
func TestAHostNetworkRegisterIsBoundToItsNode(t *testing.T) {
	rig := func(t *testing.T) *lostRig {
		r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
		r.nodes.onNodeEvent(nodeWithAddresses("node-a",
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.10"},
			corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "203.0.113.10"},
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "2001:db8::10"},
			corev1.NodeAddress{Type: corev1.NodeHostName, Address: "node-a"}))
		r.nodes.onNodeEvent(nodeWithAddresses("node-b", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}))
		r.pod("node-a", "10.0.0.10", func(p *corev1.Pod) { p.Spec.HostNetwork = true })
		r.pod("node-b", "10.0.0.11", func(p *corev1.Pod) { p.Spec.HostNetwork = true })
		r.lead()
		// node-b's live agent: its registration pins no address of node-a's.
		if err := r.registerFrom("10.0.0.11:40000", "node-b", "10.0.0.11", podUID("node-b")); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, caller := range []string{"10.0.0.10:51000", "203.0.113.10:51000", "[2001:db8::10]:51000"} {
		r := rig(t)
		if err := r.registerFrom(caller, "node-a", "10.0.0.10", podUID("node-a")); err != nil {
			t.Errorf("from its node's address %s: %v", caller, err)
		}
		if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
			t.Errorf("from its node's address %s: counted %v", caller, got)
		}
	}

	// An agent older than 3.0 sends no UID: the hostNetwork pod the informer lists on its node decides.
	if err := rig(t).registerFrom("10.0.0.10:51000", "node-a", "10.0.0.10", ""); err != nil {
		t.Errorf("no UID, from its node's address: %v", err)
	}

	r := rig(t)
	const tunnel = "10.244.1.0"
	firstUse := map[string]float64{"call=register,reason=first_use": 1}
	if err := r.registerFrom(tunnel+":40000", "node-a", "10.0.0.10", podUID("node-a")); err != nil {
		t.Fatalf("the tunnel address, first use: %v", err)
	}
	if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, firstUse) {
		t.Errorf("the tunnel address, first use: counted %v, want %v", got, firstUse)
	}
	if err := r.registerFrom(tunnel+":40001", "node-a", "10.0.0.10", podUID("node-a")); err != nil {
		t.Errorf("the tunnel address again: %v", err)
	}
	if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, firstUse) {
		t.Errorf("the tunnel address again: counted %v, want %v", got, firstUse)
	}
	if err := r.registerFrom("10.244.3.9:40000", "node-a", "10.0.0.10", podUID("node-a")); codeOf(err) != codes.PermissionDenied {
		t.Errorf("another unlisted address while the tunnel's registration lives: %v, want PermissionDenied", err)
	}
	if a, ok := r.c.registry.Get(agentID("node-a")); !ok || a.Caller != tunnel {
		t.Errorf("node-a's registration: %+v, want the tunnel's", a)
	}
	// The registration gone (TTL, failover), the next unlisted address is a first use again.
	r.expire(agentID("node-a"))
	if err := r.registerFrom("10.244.3.9:40000", "node-a", "10.0.0.10", podUID("node-a")); err != nil {
		t.Errorf("an unlisted address after the registration ran out: %v", err)
	}
	if got := exportedSeries(t, r.c, unboundFamily); got["call=register,reason=first_use"] != 2 {
		t.Errorf("after the second first use: counted %v", got)
	}
}

/*
Without the pod informer (degraded, or a leader before its sync) a Register is taken from anywhere,
as in 2.5. A caller that is neither the address the registration advertises nor one of its node's is
logged and counted as unverified.
*/
func TestADegradedRegisterIsTakenAndCountedWhenUnverified(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-a/zone-a")
	r.nodes.onNodeEvent(nodeWithAddresses("node-a", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}))
	r.c.grpcServer.SetDegraded(true)
	for _, caller := range []string{"10.244.1.5:40000", "10.0.0.10:40000"} {
		if err := r.registerFrom(caller, "node-a", "10.244.1.5", podUID("node-a")); err != nil {
			t.Fatalf("degraded, from %s: %v", caller, err)
		}
	}
	if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
		t.Errorf("degraded, from the advertised and the node's address: counted %v", got)
	}
	if err := r.registerFrom("10.9.9.9:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatalf("degraded, from a foreign address: %v", err)
	}
	if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, map[string]float64{"call=register,reason=unverified": 1}) {
		t.Errorf("degraded, from a foreign address: counted %v", got)
	}
}

// Over a real connection the caller is the socket's peer: the in-process exemption is not reachable
// from the network.
func TestRegisterOverTheNetworkIsCheckedAgainstTheCaller(t *testing.T) {
	// strict: under node 127.0.0.1 would be the pod's first use.
	for _, tc := range []struct {
		podIP string
		want  codes.Code
	}{
		{"127.0.0.1", codes.OK},
		{"192.0.2.7", codes.PermissionDenied},
	} {
		reg := NewRegistry(30 * time.Second)
		srv := NewGRPCServer(reg, metrics.NewPrometheusMetrics("test_caller", prometheus.NewRegistry()), false, nil, false)
		srv.binding = config.CallerBindingStrict
		a := agentOn("node-a", "uid-a")
		srv.SetPresenceSources(newFakeDepartures(), lookupOf(AgentPod{UID: "uid-a", NodeName: a.NodeName, PodIPs: []string{tc.podIP}}))
		var lc net.ListenConfig
		lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		gs := grpc.NewServer()
		srv.RegisterService(gs)
		go func() { _ = gs.Serve(lis) }()
		conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		_, err = pb.NewAgentRegistryClient(conn).Register(t.Context(), presenceRegisterReq("uid-a"))
		_ = conn.Close()
		gs.Stop()
		if got := codeOf(err); got != tc.want {
			t.Errorf("pod IP %s, caller 127.0.0.1: %v, want %s", tc.podIP, err, tc.want)
		}
		if _, ok := reg.GetByNodeName(a.NodeName); ok != (tc.want == codes.OK) {
			t.Errorf("pod IP %s: registered = %v, want %v", tc.podIP, ok, tc.want == codes.OK)
		}
	}
}

/*
callerBinding off, for a mesh sidecar on the controller that hands every call over from loopback:
a Register or a Deregister the binding would refuse passes, logged and counted by call.
*/
func TestCallerBindingOffTakesAnyCallerAndCountsIt(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-a/zone-a")
	r.pod("node-a", "10.244.1.5")
	r.c.grpcServer.binding = config.CallerBindingOff
	r.lead()
	const sidecar = "127.0.0.6:40000"
	if err := r.registerFrom(sidecar, "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatalf("Register through the sidecar: %v", err)
	}
	if err := r.registerFrom("10.244.1.5:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatalf("Register from the pod IP: %v", err)
	}
	if _, err := r.c.grpcServer.Deregister(from(sidecar),
		&pb.DeregisterRequest{AgentId: agentID("node-a"), PodUid: podUID("node-a")}); err != nil {
		t.Fatalf("Deregister through the sidecar: %v", err)
	}
	if facts, _, _ := r.store.snapshot(); len(facts) != 1 {
		t.Errorf("departures %v, want node-a's", facts)
	}
	want := map[string]float64{"call=register,reason=binding_off": 1, "call=deregister,reason=binding_off": 1}
	if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
		t.Errorf("counted %v, want %v", got, want)
	}
}

/*
The first use is for an address no Node lists. Another node's address is that node's: a hostNetwork
agent's Register from it is refused even while its node has no registration, and nothing is
counted; the tunnel address still passes.
*/
func TestAFirstUseIsNeverAnotherNodesAddress(t *testing.T) {
	r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
	r.nodes.onNodeEvent(nodeWithAddresses("node-a", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}))
	r.nodes.onNodeEvent(nodeWithAddresses("node-b",
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.11"},
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "2001:db8::11"}))
	r.pod("node-a", "10.0.0.10", func(p *corev1.Pod) { p.Spec.HostNetwork = true })
	r.lead()
	for _, caller := range []string{"10.0.0.11:40000", "[2001:db8::11]:40000"} {
		if err := r.registerFrom(caller, "node-a", "10.0.0.10", podUID("node-a")); codeOf(err) != codes.PermissionDenied {
			t.Errorf("node-a's agent from node-b's %s: %v, want PermissionDenied", caller, err)
		}
	}
	if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
		t.Errorf("a refusal counted: %v", got)
	}
	if err := r.registerFrom("10.244.1.0:40000", "node-a", "10.0.0.10", podUID("node-a")); err != nil {
		t.Errorf("node-a's agent from its tunnel address: %v", err)
	}
}

/*
Fable review g3, B1: a heartbeat keeps a registration, and nothing bound it to a caller. Sent for a
hung node's registration from anywhere (the id is node name plus pod name), it kept the node
registered and hid its NodeLost, with Register bound or not. A heartbeat must come from where its
registration came: the forger's is answered NotFound and the registration runs out, the agent's own
passes, from its tunnel address too. Without a caller on the registration, or with callerBinding
off, nothing is checked.
*/
func TestAForgedHeartbeatDoesNotKeepAHungNodeRegistered(t *testing.T) {
	const forger = "10.244.2.99:40000"
	beat := func(r *lostRig, caller, node string) (codes.Code, bool) {
		before, _ := r.c.registry.Get(agentID(node))
		time.Sleep(2 * time.Millisecond)
		_, err := r.c.grpcServer.Heartbeat(from(caller), &pb.HeartbeatRequest{AgentId: agentID(node)})
		after, _ := r.c.registry.Get(agentID(node))
		return codeOf(err), after.LastSeen.After(before.LastSeen)
	}

	r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
	r.nodes.onNodeEvent(nodeWithAddresses("node-b", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}))
	r.pod("node-a", "10.244.1.5")
	r.pod("node-b", "10.0.0.11", func(p *corev1.Pod) { p.Spec.HostNetwork = true })
	r.lead()
	if err := r.registerFrom("10.244.1.5:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatal(err)
	}
	if err := r.registerFrom("10.244.2.0:40000", "node-b", "10.0.0.11", podUID("node-b")); err != nil {
		t.Fatal(err)
	}

	if code, kept := beat(r, forger, "node-a"); code != codes.NotFound || kept {
		t.Errorf("a heartbeat for node-a from %s: %s, kept alive %v, want NotFound and not kept", forger, code, kept)
	}
	if code, kept := beat(r, "10.244.1.5:40001", "node-a"); code != codes.OK || !kept {
		t.Errorf("node-a's own heartbeat: %s, kept alive %v", code, kept)
	}
	if code, kept := beat(r, "[::ffff:10.244.1.5]:40001", "node-a"); code != codes.OK || !kept {
		t.Errorf("node-a's own heartbeat, IPv4-mapped: %s, kept alive %v", code, kept)
	}
	if code, kept := beat(r, "10.244.2.0:40001", "node-b"); code != codes.OK || !kept {
		t.Errorf("node-b's heartbeat from its tunnel address: %s, kept alive %v", code, kept)
	}
	if code, kept := beat(r, forger, "node-b"); code != codes.NotFound || kept {
		t.Errorf("a heartbeat for node-b from %s: %s, kept alive %v, want NotFound and not kept", forger, code, kept)
	}

	// The hung node: only the forger beats, the registration runs out and the node reads lost.
	r.nodes.onNodeEvent(withReady(zonedNode("node-a", "zone-a"), corev1.ConditionUnknown, "NodeStatusUnknown"))
	if code, _ := beat(r, forger, "node-a"); code != codes.NotFound {
		t.Errorf("the forger's heartbeat for the hung node-a: %s, want NotFound", code)
	}
	r.expire(agentID("node-a"))
	if got := r.agentSeries(t, "node-a"); !maps.Equal(got, wantAgentSeries("node-a", "zone-a", PresenceLost)) {
		t.Errorf("node-a after its registration ran out: %v, want lost", got)
	}
	if got := r.agentSeries(t, "node-b"); !maps.Equal(got, wantAgentSeries("node-b", "zone-a", PresenceRegistered)) {
		t.Errorf("node-b, whose own heartbeats came through: %v, want registered", got)
	}

	// A registration made in process carries no caller: nothing to check against.
	r.register("node-a", "10.244.1.5")
	if code, kept := beat(r, forger, "node-a"); code != codes.OK || !kept {
		t.Errorf("a registration without a caller: %s, kept alive %v", code, kept)
	}

	off := newLostRig(t, fullMesh(), "node-a/zone-a")
	off.pod("node-a", "10.244.1.5")
	off.c.grpcServer.binding = config.CallerBindingOff
	off.lead()
	if err := off.registerFrom("127.0.0.6:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
		t.Fatal(err)
	}
	if code, kept := beat(off, "127.0.0.6:40001", "node-a"); code != codes.OK || !kept {
		t.Errorf("callerBinding off, through the sidecar: %s, kept alive %v", code, kept)
	}
	if code, kept := beat(off, forger, "node-a"); code != codes.OK || !kept {
		t.Errorf("callerBinding off, any caller: %s, kept alive %v", code, kept)
	}
}

// podCIDRNode is a Ready node with an InternalIP and spec.podCIDRs.
func podCIDRNode(name, internalIP string, podCIDRs ...string) *corev1.Node {
	n := nodeWithAddresses(name, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: internalIP})
	n.Spec.PodCIDRs = podCIDRs
	if len(podCIDRs) > 0 {
		n.Spec.PodCIDR = podCIDRs[0]
	}
	return n
}

/*
kube-proxy masqueradeAll on an overlay sends a pod's call to the controller from its node's tunnel
address. flannel VXLAN (host-local IPAM): flannel.1 is the first address of the node's podCIDR,
taken under node without a count. Calico IPIP (Calico IPAM): tunl0 has an address from the node's
Calico block, outside spec.podCIDRs, taken under node as the pod's first use, counted, and then the
address the registration's heartbeats and Deregister must come from. strict takes neither. A first
use needs the UID of an agent pod listed on that node: no UID, an unknown UID, another node's agent
pod's address and a second address while the registration lives are refused.
*/
func TestAPodNetworkFirstUseUnderNode(t *testing.T) {
	rig := func(t *testing.T, binding string) *lostRig {
		r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
		r.c.grpcServer.binding = binding
		r.nodes.onNodeEvent(podCIDRNode("node-a", "10.0.0.10", "10.244.1.0/24", "fd00:10:244:1::/64"))
		r.nodes.onNodeEvent(podCIDRNode("node-b", "10.0.0.11", "10.244.2.0/24"))
		r.pod("node-a", "10.244.1.5")
		r.pod("node-b", "10.244.2.7")
		r.lead()
		return r
	}
	const flannel, calicoTunl0 = "10.244.1.0", "192.168.77.192"
	beat := func(r *lostRig, caller string) codes.Code {
		_, err := r.c.grpcServer.Heartbeat(from(caller), &pb.HeartbeatRequest{AgentId: agentID("node-a")})
		return codeOf(err)
	}

	t.Run("flannel VXLAN: inside the node's podCIDR", func(t *testing.T) {
		r := rig(t, config.CallerBindingNode)
		for _, caller := range []string{flannel + ":40000", "[fd00:10:244:1::]:40000"} {
			if err := r.registerFrom(caller, "node-a", "10.244.1.5", podUID("node-a")); err != nil {
				t.Errorf("from %s: %v", caller, err)
			}
		}
		if err := r.registerFrom(flannel+":40000", "node-a", "10.244.1.5", ""); err != nil {
			t.Errorf("an agent older than 3.0 (no UID) from %s: %v", flannel, err)
		}
		if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
			t.Errorf("counted %v", got)
		}
	})

	t.Run("Calico IPIP: first use bound to the pod", func(t *testing.T) {
		r := rig(t, config.CallerBindingNode)
		if err := r.registerFrom(calicoTunl0+":40000", "node-a", "10.244.1.5", ""); codeOf(err) != codes.PermissionDenied {
			t.Errorf("no UID from the tunnel: %v, want PermissionDenied", err)
		}
		if err := r.registerFrom(calicoTunl0+":40000", "node-a", "10.244.1.5", "uid-unknown"); codeOf(err) != codes.Unavailable {
			t.Errorf("an unknown UID from the tunnel: %v, want Unavailable", err)
		}
		if err := r.registerFrom("10.244.2.7:40000", "node-a", "10.244.1.5", podUID("node-a")); codeOf(err) != codes.PermissionDenied {
			t.Errorf("node-a's UID from node-b's agent pod: %v, want PermissionDenied", err)
		}
		if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
			t.Fatalf("refusals counted: %v", got)
		}
		if err := r.registerFrom(calicoTunl0+":40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
			t.Fatalf("node-a's UID from its tunnel: %v", err)
		}
		want := map[string]float64{"call=register,reason=first_use_pod": 1}
		if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
			t.Errorf("first use: counted %v, want %v", got, want)
		}
		if err := r.registerFrom(calicoTunl0+":40001", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
			t.Errorf("again from the tunnel: %v", err)
		}
		if got := beat(r, calicoTunl0+":40002"); got != codes.OK {
			t.Errorf("heartbeat from the tunnel: %s", got)
		}
		if got := beat(r, "10.9.9.9:40000"); got != codes.NotFound {
			t.Errorf("heartbeat from elsewhere: %s, want NotFound", got)
		}
		if err := r.registerFrom("10.9.9.9:40000", "node-a", "10.244.1.5", podUID("node-a")); codeOf(err) != codes.PermissionDenied {
			t.Errorf("another unlisted address while the tunnel's registration lives: %v, want PermissionDenied", err)
		}
		if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
			t.Errorf("after the repeats: counted %v, want %v", got, want)
		}
		if _, err := r.c.grpcServer.Deregister(from(calicoTunl0+":40003"),
			&pb.DeregisterRequest{AgentId: agentID("node-a"), PodUid: podUID("node-a")}); err != nil {
			t.Errorf("Deregister from the tunnel: %v", err)
		}
		if facts, _, _ := r.store.snapshot(); len(facts) != 1 {
			t.Errorf("departures %v, want node-a's", facts)
		}
	})

	t.Run("strict takes neither", func(t *testing.T) {
		r := rig(t, config.CallerBindingStrict)
		for _, caller := range []string{flannel + ":40000", calicoTunl0 + ":40000"} {
			if err := r.registerFrom(caller, "node-a", "10.244.1.5", podUID("node-a")); codeOf(err) != codes.PermissionDenied {
				t.Errorf("from %s: %v, want PermissionDenied", caller, err)
			}
		}
	})
}

/*
Fable review g3, R1: until the pod informer is there (the leader's sync, a degraded spell) a Register
is taken from anyone, and a forged one for a hung node used to stay. When presence comes on every
registration is checked again and the forged ones are dropped; the node reads lost. A real agent's
registration from its pod IP stays.
*/
func TestRegistrationsTakenWithoutTheInformerAreCheckedWhenItComes(t *testing.T) {
	forge := func(t *testing.T, r *lostRig) {
		t.Helper()
		// node-b's real agent; node-a hung, its own registration gone.
		if err := r.registerFrom("10.244.2.7:40000", "node-b", "10.244.2.7", podUID("node-b")); err != nil {
			t.Fatal(err)
		}
		for _, f := range []struct{ caller, uid, id string }{
			{"10.9.9.9:40000", "", agentID("node-a")},                    // no UID
			{"10.9.9.9:40000", "uid-forged", "node-a-forged"},            // a UID nobody lists
			{"10.244.2.7:40001", podUID("node-a"), "node-a-from-node-b"}, // another node's agent pod
		} {
			if _, err := r.c.grpcServer.Register(from(f.caller), &pb.RegisterRequest{Agent: &pb.AgentMeta{
				Id: f.id, NodeName: "node-a", PodName: podName("node-a"), PodIp: "10.9.9.9", PodUid: f.uid,
			}}); err != nil {
				t.Fatalf("forged Register without the informer (%s): %v", f.id, err)
			}
		}
	}
	check := func(t *testing.T, r *lostRig, nodeB bool) {
		t.Helper()
		if _, ok := r.c.registry.GetByNodeName("node-a"); ok {
			t.Errorf("node-a still has a registration: %v", r.c.registry.NodeCallers("node-a"))
		}
		if got := r.agentSeries(t, "node-a"); !maps.Equal(got, wantAgentSeries("node-a", "zone-a", PresenceLost)) {
			t.Errorf("node-a %v, want lost", got)
		}
		if _, ok := r.c.registry.Get(agentID("node-b")); ok != nodeB {
			t.Errorf("node-b's own registration kept = %v, want %v", ok, nodeB)
		}
	}
	setup := func(t *testing.T) *lostRig {
		r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
		r.nodes.onNodeEvent(withReady(zonedNode("node-a", "zone-a"), corev1.ConditionUnknown, "NodeStatusUnknown"))
		r.pod("node-a", "10.244.1.5")
		r.pod("node-b", "10.244.2.7")
		return r
	}

	t.Run("before the leader's sync", func(t *testing.T) {
		r := setup(t)
		forge(t, r)
		r.lead()
		check(t, r, true)
	})
	t.Run("on a degraded leader", func(t *testing.T) {
		r := setup(t)
		r.lead()
		r.c.grpcServer.SetPresenceSources(nil, nil)
		r.c.grpcServer.SetDegraded(true)
		forge(t, r)
		r.c.grpcServer.SetPresenceSources(r.store, r.pods)
		r.c.grpcServer.SetDegraded(false)
		// Past the sync grace the presence that comes back opens with.
		r.clock.set(at(10 * time.Minute))
		check(t, r, true)
	})
	t.Run("node: a first use taken before the sync stays, counted when checked", func(t *testing.T) {
		r := setup(t)
		if err := r.registerFrom("192.168.77.192:40000", "node-b", "10.244.2.7", podUID("node-b")); err != nil {
			t.Fatal(err)
		}
		r.lead()
		if a, ok := r.c.registry.Get(agentID("node-b")); !ok || a.Caller != "192.168.77.192" {
			t.Errorf("node-b's registration from its tunnel: %+v, %v", a, ok)
		}
		want := map[string]float64{"call=register,reason=first_use_pod": 1}
		if got := exportedSeries(t, r.c, unboundFamily); got["call=register,reason=first_use_pod"] != 1 {
			t.Errorf("counted %v, want %v among them", got, want)
		}
	})
	t.Run("strict: node-a's own UID from an address nothing lists", func(t *testing.T) {
		r := setup(t)
		r.c.grpcServer.binding = config.CallerBindingStrict
		if err := r.registerFrom("10.9.9.9:40000", "node-a", "10.244.1.5", podUID("node-a")); err != nil {
			t.Fatal(err)
		}
		r.lead()
		check(t, r, false)
	})
}

// A registration replaced between the check and the drop is the agent's own new one: kept.
func TestDropRegistrationsKeepsOneReplacedSince(t *testing.T) {
	reg := NewRegistry(time.Minute)
	first, err := reg.RegisterAgent(agentOn("node-a", "uid-a"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if _, err := reg.RegisterAgent(agentOn("node-a", "uid-a")); err != nil {
		t.Fatal(err)
	}
	if n := reg.DropRegistrations(map[string]time.Time{first.ID: first.JoinedAt}); n != 0 {
		t.Errorf("dropped %d, want the replaced registration kept", n)
	}
	now, _ := reg.Get(first.ID)
	if n := reg.DropRegistrations(map[string]time.Time{first.ID: now.JoinedAt}); n != 1 {
		t.Errorf("dropped %d of the current registration, want 1", n)
	}
}

/*
Spec 2.2, the DaemonSet rollout from 2.5.x on an overlay with masqueradeAll (Calico IPIP: the tunnel
address is in no Node, podCIDR or agent pod): a 2.5 agent sends no pod UID, so it has nothing to be
bound by. Under node its Register, heartbeats and Deregister are taken while the informer lists an
agent pod older than 3.0 on its node, counted as legacy; the 3.0 pod that replaces it registers
with its UID as a first use. No node reads lost at any step. Once the node runs a 3.0 pod a
Register without a UID is refused again; strict refuses it throughout.
*/
func TestARolloutFrom25BehindMasqueradeAllOnATunnelPagesNothing(t *testing.T) {
	legacy := func(p *corev1.Pod) { p.Spec.Containers[0].Env = nil }
	tunnel := map[string]string{"node-a": "192.168.77.192", "node-b": "192.168.88.64"}
	podIP := map[string]string{"node-a": "10.244.1.5", "node-b": "10.244.2.7"}
	notLost := func(t *testing.T, r *lostRig, phase string) {
		t.Helper()
		for _, node := range []string{"node-a", "node-b"} {
			for k, v := range r.agentSeries(t, node) {
				if strings.Contains(k, "state=lost") && v == 1 {
					t.Errorf("%s: %s reads lost", phase, node)
				}
			}
		}
	}
	setup := func(t *testing.T, binding string) *lostRig {
		r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
		r.c.grpcServer.binding = binding
		for node, ip := range podIP {
			r.pod(node, ip, legacy)
		}
		r.lead()
		return r
	}
	beat := func(r *lostRig, id, caller string) codes.Code {
		_, err := r.c.grpcServer.Heartbeat(from(caller), &pb.HeartbeatRequest{AgentId: id})
		return codeOf(err)
	}

	t.Run("node", func(t *testing.T) {
		r := setup(t, config.CallerBindingNode)
		for node := range tunnel {
			if err := r.registerFrom(tunnel[node]+":40000", node, podIP[node], ""); err != nil {
				t.Fatalf("2.5 agent on %s from its tunnel: %v", node, err)
			}
			if got := beat(r, agentID(node), tunnel[node]+":40001"); got != codes.OK {
				t.Errorf("2.5 agent on %s, heartbeat from its tunnel: %s", node, got)
			}
		}
		if got := exportedSeries(t, r.c, unboundFamily); got["call=register,reason=legacy"] != 2 {
			t.Errorf("counted %v, want two legacy registrations", got)
		}
		notLost(t, r, "2.5 fleet registered")

		for _, node := range []string{"node-a", "node-b"} {
			old, _ := r.pods.PodByUID(podUID(node))
			terminating := agentPodObject(podName(node), podUID(node), node, 0)
			legacy(terminating)
			terminating.Status.PodIPs = []corev1.PodIP{{IP: old.PodIPs[0]}}
			terminating.DeletionTimestamp = &metav1.Time{Time: r.clock.now()}
			r.pods.onPodEvent(terminating)
			if _, err := r.c.grpcServer.Deregister(from(tunnel[node]+":40002"),
				&pb.DeregisterRequest{AgentId: agentID(node)}); err != nil {
				t.Errorf("2.5 agent on %s deregisters from its tunnel: %v", node, err)
			}
			notLost(t, r, node+": old pod terminating")
			r.pods.onPodDelete(terminating)
			notLost(t, r, node+": old pod gone")

			name, uid := podName(node)+"-new", podUID(node)+"-new"
			fresh := agentPodObject(name, uid, node, 0)
			fresh.Status.PodIPs = []corev1.PodIP{{IP: podIP[node] + "0"}}
			// Created and started just now: the agent registers inside its first-start grace.
			fresh.CreationTimestamp = metav1.NewTime(r.clock.now().Add(-5 * time.Second))
			fresh.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(r.clock.now())
			r.pods.onPodEvent(fresh)
			notLost(t, r, node+": 3.0 pod started")
			id := model.AgentID(node, name)
			if _, err := r.c.grpcServer.Register(from(tunnel[node]+":40003"), &pb.RegisterRequest{Agent: &pb.AgentMeta{
				Id: id, NodeName: node, PodName: name, PodIp: podIP[node] + "0", PodUid: uid,
			}}); err != nil {
				t.Fatalf("3.0 agent on %s from its tunnel: %v", node, err)
			}
			if got := beat(r, id, tunnel[node]+":40004"); got != codes.OK {
				t.Errorf("3.0 agent on %s, heartbeat from its tunnel: %s", node, got)
			}
			if got := r.agentSeries(t, node); !maps.Equal(got, wantAgentSeries(node, "zone-a", PresenceRegistered)) {
				t.Errorf("%s after its 3.0 agent registered: %v", node, got)
			}
			notLost(t, r, node+": 3.0 agent registered")
		}
		// Rolled: a Register without a UID has no 2.5 pod to lean on.
		if err := r.registerFrom(tunnel["node-a"]+":40005", "node-a", podIP["node-a"], ""); codeOf(err) != codes.PermissionDenied {
			t.Errorf("no UID after the rollout: %v, want PermissionDenied", err)
		}
		want := map[string]float64{"call=register,reason=legacy": 2, "call=register,reason=first_use_pod": 2}
		if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
			t.Errorf("counted %v, want %v", got, want)
		}
	})

	t.Run("strict", func(t *testing.T) {
		r := setup(t, config.CallerBindingStrict)
		if err := r.registerFrom(tunnel["node-a"]+":40000", "node-a", podIP["node-a"], ""); codeOf(err) != codes.PermissionDenied {
			t.Errorf("2.5 agent from its tunnel under strict: %v, want PermissionDenied", err)
		}
		if err := r.registerFrom(podIP["node-a"]+":40000", "node-a", podIP["node-a"], ""); err != nil {
			t.Errorf("2.5 agent from its pod IP under strict: %v", err)
		}
	})
}
