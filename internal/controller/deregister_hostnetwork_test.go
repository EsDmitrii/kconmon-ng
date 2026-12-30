package controller

import (
	"slices"
	"strings"
	"testing"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
)

func nodeWithAddresses(name string, addrs ...corev1.NodeAddress) *corev1.Node {
	n := readyNode(name, "zone-a")
	n.Status.Addresses = addrs
	return n
}

/*
A bare-metal node with several interfaces may send a hostNetwork agent's traffic from any of its
addresses, so such an agent's Deregister is accepted from every address in its Node's
status.addresses. A pod-network agent's is too under callerBinding node, the default (kube-proxy
masqueradeAll sends from there); strict keeps it on its pod IPs. Another node's address is refused.
Through the controller's wiring: the node watcher, the pod watcher's spec.hostNetwork, the server.
*/
func TestAHostNetworkDeregisterMayComeFromAnyOfItsNodesAddresses(t *testing.T) {
	cases := []struct {
		name        string
		hostNetwork bool
		podIPs      []string
		caller      string
		want        codes.Code
	}{
		{"hostNetwork, from the InternalIP", true, []string{"10.0.0.10"}, "10.0.0.10:51000", codes.OK},
		{"hostNetwork, from the ExternalIP", true, []string{"10.0.0.10"}, "203.0.113.10:51000", codes.OK},
		{"hostNetwork, from the node's IPv6 InternalIP", true, []string{"10.0.0.10"}, "[2001:db8::10]:51000", codes.OK},
		{"hostNetwork, from another node's InternalIP", true, []string{"10.0.0.10"}, "10.0.0.11:51000", codes.PermissionDenied},
		{"hostNetwork, from another node's ExternalIP", true, []string{"10.0.0.10"}, "203.0.113.11:51000", codes.PermissionDenied},
		{"pod network, from its pod IP", false, []string{"10.244.1.5"}, "10.244.1.5:40000", codes.OK},
		{"pod network, from its node's ExternalIP", false, []string{"10.244.1.5"}, "203.0.113.10:40000", codes.OK},
		{"pod network, from its node's InternalIP", false, []string{"10.244.1.5"}, "10.0.0.10:40000", codes.OK},
		{"pod network, from another node's InternalIP", false, []string{"10.244.1.5"}, "10.0.0.11:40000", codes.PermissionDenied},
		{"strict: pod network, from its node's InternalIP", false, []string{"10.244.1.5"}, "10.0.0.10:40000", codes.PermissionDenied},
		{"strict: pod network, from its pod IP", false, []string{"10.244.1.5"}, "10.244.1.5:40000", codes.OK},
		{"strict: hostNetwork, from the InternalIP", true, []string{"10.0.0.10"}, "10.0.0.10:51000", codes.OK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLostRig(t, fullMesh())
			if strings.HasPrefix(tc.name, "strict:") {
				r.c.grpcServer.binding = config.CallerBindingStrict
			}
			r.nodes.onNodeEvent(nodeWithAddresses("node-a",
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.10"},
				corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "203.0.113.10"},
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "2001:db8::10"},
				corev1.NodeAddress{Type: corev1.NodeHostName, Address: "node-a"}))
			r.nodes.onNodeEvent(nodeWithAddresses("node-b",
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.11"},
				corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "203.0.113.11"}))
			pod := corev1.Pod{Spec: corev1.PodSpec{NodeName: "node-a", HostNetwork: tc.hostNetwork}}
			pod.UID, pod.Name = "uid-a", "agent-a"
			for _, ip := range tc.podIPs {
				pod.Status.PodIPs = append(pod.Status.PodIPs, corev1.PodIP{IP: ip})
			}
			store := newFakeDepartures()
			r.c.grpcServer.SetPresenceSources(store, lookupOf(*r.pods.agentPod(&pod)))

			_, err := r.c.grpcServer.Deregister(from(tc.caller), &pb.DeregisterRequest{AgentId: "node-a-agent-a", PodUid: "uid-a"})
			if got := codeOf(err); got != tc.want {
				t.Fatalf("Deregister from %s: %v, want %s", tc.caller, err, tc.want)
			}
			facts, _, _ := store.snapshot()
			if _, ok := facts["uid-a"]; ok != (tc.want == codes.OK) {
				t.Errorf("departure recorded = %v, want %v", ok, tc.want == codes.OK)
			}
		})
	}
}

// A deleted node takes its addresses with it.
func TestNodeAddressesFollowTheNode(t *testing.T) {
	nw := newTestNodeWatcher()
	n := nodeWithAddresses("node-a", corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "203.0.113.10"})
	nw.onNodeEvent(n)
	if got := nw.NodeAddresses("node-a"); !slices.Equal(got, []string{"203.0.113.10"}) {
		t.Fatalf("addresses %v", got)
	}
	nw.onNodeDelete(n)
	if got := nw.NodeAddresses("node-a"); got != nil {
		t.Errorf("addresses after the delete: %v", got)
	}
}

/*
Behind kube-proxy on an overlay network a hostNetwork agent's calls reach the controller from the
node's tunnel address (flannel.1, tunl0, vxlan.calico, cilium_host), which is neither the pod's IP
nor in the Node's status.addresses. Register and Deregister arrive from that one address, so the
departure is taken from where the registration came. Someone who never registered the pod is still
refused, and under strict a pod-network pod stays on its pod IPs whatever address registered its UID.
*/
func TestAHostNetworkDeregisterMayComeFromWhereItsRegistrationCame(t *testing.T) {
	r := newLostRig(t, fullMesh())
	// strict: under node a pod-network registration from an address nothing lists is a first use
	// too (TestAPodNetworkFirstUseUnderNode).
	r.c.grpcServer.binding = config.CallerBindingStrict
	r.nodes.onNodeEvent(nodeWithAddresses("node-a",
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.10"},
		corev1.NodeAddress{Type: corev1.NodeHostName, Address: "node-a"}))
	r.nodes.onNodeEvent(nodeWithAddresses("node-b",
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}))
	r.pod("node-a", "10.0.0.10", func(p *corev1.Pod) { p.Spec.HostNetwork = true })
	r.pod("node-b", "10.244.2.7")

	register := func(node, ip, caller string) {
		t.Helper()
		m := &pb.AgentMeta{
			Id: agentID(node), NodeName: node, PodName: podName(node), PodIp: ip, PodUid: podUID(node),
			HttpPort: 18080, UdpPort: 19090, MetricsPort: 19091,
		}
		if _, err := r.c.grpcServer.Register(from(caller), &pb.RegisterRequest{Agent: m}); err != nil {
			t.Fatalf("Register(%s) from %s: %v", node, caller, err)
		}
	}
	deregister := func(node, caller string) codes.Code {
		_, err := r.c.grpcServer.Deregister(from(caller), &pb.DeregisterRequest{AgentId: agentID(node), PodUid: podUID(node)})
		return codeOf(err)
	}
	recorded := func(node string) bool {
		facts, _, _ := r.store.snapshot()
		_, ok := facts[podUID(node)]
		return ok
	}

	// Before the leader's sync, which takes a Register from anywhere; the sync drops it again.
	register("node-b", "10.244.2.7", "10.244.9.9:40000")
	r.lead()

	const tunnel = "10.244.1.0"
	register("node-a", "10.0.0.10", tunnel+":40000")
	if got := deregister("node-a", "10.244.3.9:51000"); got != codes.PermissionDenied || recorded("node-a") {
		t.Fatalf("hostNetwork, from an address that neither is the node's nor registered the pod: %s, recorded %v", got, recorded("node-a"))
	}

	if got := deregister("node-b", "10.244.9.9:40001"); got != codes.PermissionDenied || recorded("node-b") {
		t.Fatalf("pod network, from a registration's address that is not the pod's: %s, recorded %v", got, recorded("node-b"))
	}

	if got := deregister("node-a", tunnel+":40001"); got != codes.OK || !recorded("node-a") {
		t.Fatalf("hostNetwork, from the address its registration came from: %s, recorded %v", got, recorded("node-a"))
	}
	if _, ok := r.c.registry.Get(agentID("node-a")); ok {
		t.Error("the registration stayed after the departure was taken")
	}
}
