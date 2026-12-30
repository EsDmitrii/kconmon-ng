package controller

import (
	"context"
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
	"google.golang.org/grpc/peer"
	grpcstatus "google.golang.org/grpc/status"
)

// rawAddr is a peer address as the transport prints it.
type rawAddr string

func (a rawAddr) Network() string { return "tcp" }
func (a rawAddr) String() string  { return string(a) }

// from is a call that arrived from hostport.
func from(hostport string) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: rawAddr(hostport)})
}

func codeOf(err error) codes.Code {
	st, _ := grpcstatus.FromError(err)
	return st.Code()
}

/*
A Deregister that names a pod is accepted only from that pod's address, or from where its
registration came: for a pod the watcher no longer lists, and under callerBinding node, where a
registration from an address nothing lists was a first use. strict keeps a listed pod-network pod on
its pod IPs.
*/
func TestDeregisterIsAcceptedOnlyFromThePodItNames(t *testing.T) {
	cases := []struct {
		name     string
		podIPs   []string // what the pod watcher lists for uid-a; nil: it does not list the pod
		register string   // where the registration of uid-a came from; "" for none
		caller   string
		want     codes.Code
	}{
		{name: "the pod itself", podIPs: []string{"10.1.0.5"}, caller: "10.1.0.5:40000", want: codes.OK},
		{name: "a foreign caller", podIPs: []string{"10.1.0.5"}, register: "10.1.0.5:39000",
			caller: "10.2.0.9:40000", want: codes.PermissionDenied},
		{name: "another pod on the same node", podIPs: []string{"10.1.0.5"}, register: "10.1.0.5:39000",
			caller: "10.1.0.6:40000", want: codes.PermissionDenied},
		{name: "strict: a registration from elsewhere does not beat the watcher", podIPs: []string{"10.1.0.5"},
			register: "10.9.9.9:39000", caller: "10.9.9.9:40000", want: codes.PermissionDenied},
		{name: "node: where the registration's first use came from", podIPs: []string{"10.1.0.5"},
			register: "10.9.9.9:39000", caller: "10.9.9.9:40000", want: codes.OK},
		{name: "hostNetwork agent from its node", podIPs: []string{"192.168.1.10"}, caller: "192.168.1.10:51000", want: codes.OK},
		{name: "hostNetwork: another process on that node is indistinguishable", podIPs: []string{"192.168.1.10"},
			caller: "192.168.1.10:52000", want: codes.OK},
		{name: "hostNetwork agent's pod named from another node", podIPs: []string{"192.168.1.10"},
			caller: "192.168.1.11:51000", want: codes.PermissionDenied},
		{name: "dual-stack pod over IPv6", podIPs: []string{"10.1.0.5", "fd00:10:1::5"}, caller: "[fd00:10:1::5]:40000", want: codes.OK},
		{name: "dual-stack pod over IPv4", podIPs: []string{"10.1.0.5", "fd00:10:1::5"}, caller: "10.1.0.5:40000", want: codes.OK},
		{name: "IPv4 through a dual-stack listener (IPv4-mapped)", podIPs: []string{"10.1.0.5", "fd00:10:1::5"},
			caller: "[::ffff:10.1.0.5]:40000", want: codes.OK},
		{name: "dual-stack pod, foreign IPv6 caller", podIPs: []string{"10.1.0.5", "fd00:10:1::5"},
			caller: "[fd00:10:1::6]:40000", want: codes.PermissionDenied},
		{name: "IPv6 single-stack pod", podIPs: []string{"fd00:10:1::5"}, caller: "[fd00:10:1::5]:40000", want: codes.OK},
		{name: "a peer address that does not parse", podIPs: []string{"10.1.0.5"}, caller: "@", want: codes.PermissionDenied},
		{name: "pod gone from the watcher: where its registration came from", register: "10.1.0.5:39000",
			caller: "10.1.0.5:40000", want: codes.OK},
		{name: "pod gone from the watcher: a foreign caller", register: "10.1.0.5:39000",
			caller: "10.2.0.9:40000", want: codes.PermissionDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, reg, _ := newPresenceServer(t, true)
			lookup := lookupOf()
			if tc.podIPs != nil {
				lookup = lookupOf(AgentPod{UID: "uid-a", NodeName: "node-a", Name: "agent-uid-a", PodIPs: tc.podIPs})
			}
			if strings.HasPrefix(tc.name, "strict:") {
				srv.binding = config.CallerBindingStrict
			}
			store := newFakeDepartures()
			srv.SetPresenceSources(store, lookup)
			// Straight into the registry: the registration a Deregister is checked against, whatever
			// let it in (a first use, a pod the watcher has dropped since).
			if tc.register != "" {
				a := agentOn("node-a", "uid-a")
				a.Caller = strings.Split(tc.register, ":")[0]
				if _, err := reg.RegisterAgent(a); err != nil {
					t.Fatal(err)
				}
			}
			_, err := srv.Deregister(from(tc.caller), presenceDeregisterReq("uid-a"))
			if got := codeOf(err); got != tc.want {
				t.Fatalf("Deregister from %s: %v, want %s", tc.caller, err, tc.want)
			}
			facts, _, _ := store.snapshot()
			if _, ok := facts["uid-a"]; ok != (tc.want == codes.OK) {
				t.Errorf("departure recorded = %v, want %v", ok, tc.want == codes.OK)
			}
			if tc.want != codes.OK && tc.register != "" && !reg.HasPod("uid-a") {
				t.Error("a refused Deregister took the registration away")
			}
		})
	}
}

// Degraded, the pod watcher is gone: the registry's recorded caller decides, else the address the
// kept registration advertised.
func TestADegradedDeregisterIsAcceptedOnlyFromThePodItNames(t *testing.T) {
	cases := []struct {
		name     string
		register string // where node-2's registration came from; "" for none
		seed     bool   // the previous leader's Lease keeps node-2's registration (address 10.0.0.2)
		caller   string
		want     codes.Code
	}{
		{name: "from where it registered", register: "10.0.0.2:39000", caller: "10.0.0.2:40000", want: codes.OK},
		{name: "registered, a foreign caller", register: "10.0.0.2:39000", caller: "10.0.0.9:40000", want: codes.PermissionDenied},
		{name: "kept from the Lease, from its address", seed: true, caller: "10.0.0.2:40000", want: codes.OK},
		{name: "kept from the Lease, a foreign caller", seed: true, caller: "10.0.0.9:40000", want: codes.PermissionDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLostRig(t, fullMesh(), "node-1/zone-a", "node-2/zone-a")
			r.c.grpcServer.SetDegraded(true)
			r.register("node-1", "10.0.0.1")
			if tc.register != "" {
				if _, err := r.c.grpcServer.Register(from(tc.register), &pb.RegisterRequest{Agent: &pb.AgentMeta{
					Id: agentID("node-2"), NodeName: "node-2", PodName: podName("node-2"), PodIp: "10.0.0.2", PodUid: podUID("node-2"),
				}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.seed {
				r.c.kept.seed([]model.AgentInfo{{ID: agentID("node-2"), NodeName: "node-2", PodName: podName("node-2"),
					PodUID: podUID("node-2"), PodIP: "10.0.0.2"}}, nil)
			}
			_, err := r.c.grpcServer.Deregister(from(tc.caller), &pb.DeregisterRequest{AgentId: agentID("node-2"), PodUid: podUID("node-2")})
			if got := codeOf(err); got != tc.want {
				t.Fatalf("Deregister from %s: %v, want %s", tc.caller, err, tc.want)
			}
			if _, kept := r.c.kept.pendingDepartures()[podUID("node-2")]; kept != (tc.want == codes.OK) {
				t.Errorf("departure kept = %v, want %v", kept, tc.want == codes.OK)
			}
			if tc.want != codes.OK && tc.register != "" && !r.c.registry.HasPod(podUID("node-2")) {
				t.Error("a refused Deregister took the registration away")
			}
		})
	}
}

// Over a real connection the server sees the caller, so the in-process exemption is never reached
// from the network: the same Deregister passes from the pod's address and is refused from another.
func TestDeregisterOverTheNetworkIsCheckedAgainstTheCaller(t *testing.T) {
	for _, tc := range []struct {
		podIP string
		want  codes.Code
	}{
		{"127.0.0.1", codes.OK},
		{"192.0.2.7", codes.PermissionDenied},
	} {
		reg := NewRegistry(30 * time.Second)
		srv := NewGRPCServer(reg, metrics.NewPrometheusMetrics("test_caller", prometheus.NewRegistry()), false, nil, false)
		store := newFakeDepartures()
		srv.SetPresenceSources(store, lookupOf(AgentPod{UID: "uid-a", NodeName: "node-a", PodIPs: []string{tc.podIP}}))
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
		_, err = pb.NewAgentRegistryClient(conn).Deregister(t.Context(), presenceDeregisterReq("uid-a"))
		_ = conn.Close()
		gs.Stop()
		if got := codeOf(err); got != tc.want {
			t.Errorf("pod IP %s, caller 127.0.0.1: %v, want %s", tc.podIP, err, tc.want)
		}
	}
}
