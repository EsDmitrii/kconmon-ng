package controller

import (
	"maps"
	"testing"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
)

/*
Fable review g3b, B1. kube-controller-manager gives every Node a spec.podCIDR whatever the IPAM. With
Calico IPAM over a kubeadm podSubnet pods are placed by Calico's own blocks, so a pod on node-b may
hold an address inside node-a's podCIDR. Taken by the podCIDR alone, a Register such a pod sent for
hung node-a passed without a pod UID and without a count, and hid the node's NodeLost. The podCIDRs
count only for a pod whose own IP lies in them (host-local IPAM); elsewhere the call is the pod's
first use: refused without the UID, counted with it.
*/
func TestAPodCIDRIsTakenOnlyWhereItHoldsTheNodesPods(t *testing.T) {
	const tunnelA, forger = "192.168.77.0:40000", "192.168.0.130:40000"
	calico := func(t *testing.T, mods ...func(*corev1.Pod)) *lostRig {
		r := newLostRig(t, fullMesh(), "node-a/zone-a", "node-b/zone-a")
		r.nodes.onNodeEvent(podCIDRNode("node-a", "10.0.0.10", "192.168.0.0/24"))
		r.nodes.onNodeEvent(podCIDRNode("node-b", "10.0.0.11", "192.168.1.0/24"))
		// Calico blocks: node-a 192.168.77.0/26; node-b 192.168.140.0/26 and 192.168.0.128/26.
		r.pod("node-a", "192.168.77.5", mods...)
		r.pod("node-b", "192.168.140.9", mods...)
		r.lead()
		return r
	}
	forge := func(r *lostRig, uid string) error {
		_, err := r.c.grpcServer.Register(from(forger), &pb.RegisterRequest{Agent: &pb.AgentMeta{
			Id: agentID("node-a"), NodeName: "node-a", PodName: podName("node-a"), PodIp: "192.168.77.5", PodUid: uid,
		}})
		return err
	}

	t.Run("a pod of another node inside the hung node's podCIDR", func(t *testing.T) {
		r := calico(t)
		if err := r.registerFrom("192.168.77.5:40000", "node-a", "192.168.77.5", podUID("node-a")); err != nil {
			t.Fatal(err)
		}
		r.nodes.onNodeEvent(withReady(podCIDRNode("node-a", "10.0.0.10", "192.168.0.0/24"), corev1.ConditionUnknown, "NodeStatusUnknown"))
		r.expire(agentID("node-a"))
		lost := wantAgentSeries("node-a", "zone-a", PresenceLost)
		if got := r.agentSeries(t, "node-a"); !maps.Equal(got, lost) {
			t.Fatalf("setup: node-a %v, want lost", got)
		}

		if err := forge(r, ""); codeOf(err) != codes.PermissionDenied {
			t.Errorf("no pod UID: %v, want PermissionDenied", err)
		}
		if got := r.agentSeries(t, "node-a"); !maps.Equal(got, lost) {
			t.Errorf("node-a after the Register without a UID: %v, want lost", got)
		}
		if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
			t.Errorf("a refusal counted: %v", got)
		}
		// With the pod's UID it is the first use the ruling takes, and it shows in the counter.
		if err := forge(r, podUID("node-a")); err != nil {
			t.Errorf("the hung node's pod UID: %v, want the counted first use", err)
		}
		want := map[string]float64{"call=register,reason=first_use_pod": 1}
		if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
			t.Errorf("counted %v, want %v", got, want)
		}
	})

	t.Run("masqueradeAll there still registers, as a first use or as legacy", func(t *testing.T) {
		r := calico(t)
		if err := r.registerFrom(tunnelA, "node-a", "192.168.77.5", podUID("node-a")); err != nil {
			t.Errorf("a 3.0 agent from its tunnel: %v", err)
		}
		old := calico(t, func(p *corev1.Pod) { p.Spec.Containers[0].Env = nil })
		if err := old.registerFrom(tunnelA, "node-a", "192.168.77.5", ""); err != nil {
			t.Errorf("a 2.5 agent from its tunnel: %v", err)
		}
		for name, c := range map[string]struct {
			r    *lostRig
			want string
		}{"3.0": {r, "call=register,reason=first_use_pod"}, "2.5": {old, "call=register,reason=legacy"}} {
			if got := exportedSeries(t, c.r.c, unboundFamily); !maps.Equal(got, map[string]float64{c.want: 1}) {
				t.Errorf("%s: counted %v, want one %s", name, got, c.want)
			}
		}
	})

	t.Run("host-local IPAM: the tunnel address is taken uncounted", func(t *testing.T) {
		r := newLostRig(t, fullMesh(), "node-a/zone-a")
		r.nodes.onNodeEvent(podCIDRNode("node-a", "10.0.0.10", "10.244.1.0/24"))
		r.pod("node-a", "10.244.1.5")
		r.lead()
		for _, uid := range []string{podUID("node-a"), ""} {
			if err := r.registerFrom("10.244.1.0:40000", "node-a", "10.244.1.5", uid); err != nil {
				t.Errorf("flannel.1, pod UID %q: %v", uid, err)
			}
		}
		if got := exportedSeries(t, r.c, unboundFamily); len(got) > 0 {
			t.Errorf("counted %v", got)
		}
	})

	t.Run("a hostNetwork pod has its node's addresses, none inside: first use", func(t *testing.T) {
		r := newLostRig(t, fullMesh(), "node-a/zone-a")
		r.nodes.onNodeEvent(podCIDRNode("node-a", "10.0.0.10", "10.244.1.0/24"))
		r.pod("node-a", "10.0.0.10", func(p *corev1.Pod) { p.Spec.HostNetwork = true })
		r.lead()
		for range 2 {
			if err := r.registerFrom("10.244.1.0:40000", "node-a", "10.0.0.10", podUID("node-a")); err != nil {
				t.Errorf("flannel.1: %v", err)
			}
		}
		want := map[string]float64{"call=register,reason=first_use": 1}
		if got := exportedSeries(t, r.c, unboundFamily); !maps.Equal(got, want) {
			t.Errorf("counted %v, want %v", got, want)
		}
	})
}
