package uplink

import (
	"net/netip"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, len(ss))
	for i, s := range ss {
		if s != "" {
			out[i] = netip.MustParseAddr(s)
		}
	}
	return out
}

func TestPickGateway(t *testing.T) {
	node := netip.MustParseAddr("138.199.240.10")
	node6 := netip.MustParseAddr("2a01:4f8::10")
	for _, tc := range []struct {
		name       string
		hops       []netip.Addr
		podGateway string
		podNet     bool
		want       string
	}{
		// Hetzner, pod network: hop 1 is the node answering for the pod, the router answers from
		// its loopback (213.133.96.127), not from the on-link 138.199.240.1.
		{name: "node then router", hops: addrs("138.199.240.10", "213.133.96.127", "213.239.245.1"), want: "213.133.96.127"},
		{name: "calico link-local gateway", hops: addrs("169.254.1.1", "138.199.240.10", "213.133.96.127"),
			podGateway: "169.254.1.1", want: "213.133.96.127"},
		{name: "cilium_host is the pod's gateway", hops: addrs("10.0.1.7", "213.133.96.127"),
			podGateway: "10.0.1.7", want: "213.133.96.127"},
		{name: "silent hop 1", hops: addrs("", "213.133.96.127", "213.239.245.1"), want: "213.133.96.127"},
		{name: "silent hop 1 and the node", hops: addrs("", "138.199.240.10", "", "88.198.126.65"), want: "88.198.126.65"},
		{name: "host network: hop 1 is the router", hops: addrs("138.199.240.1", "213.239.245.1"), want: "138.199.240.1"},
		{name: "v4-mapped node address is self", hops: addrs("::ffff:138.199.240.10", "213.133.96.127"), want: "213.133.96.127"},
		{name: "ipv6 node address", hops: addrs("2a01:4f8::10", "fe80::1", "2a01:4f8:0:a::1"), want: "2a01:4f8:0:a::1"},
		{name: "all silent", hops: addrs("", "", "", ""), want: ""},
		{name: "only self answers", hops: addrs("169.254.1.1", "138.199.240.10", "", ""), want: ""},
		{name: "no hops", hops: nil, want: ""},
		// From a pod, hop 1 is the node whatever it answers from: a tunnel or overlay address is
		// neither a host IP nor the pod's gateway.
		{name: "pod: cilium_host answers hop 1", hops: addrs("10.0.1.7", "213.133.96.127"),
			podGateway: "10.0.1.1", podNet: true, want: "213.133.96.127"},
		{name: "pod: flannel.1 answers hop 1", hops: addrs("10.244.3.0", "213.133.96.127"), podNet: true, want: "213.133.96.127"},
		{name: "pod: tunl0 again at hop 2", hops: addrs("10.250.0.1", "10.250.0.1", "213.133.96.127"),
			podGateway: "169.254.1.1", podNet: true, want: "213.133.96.127"},
		{name: "pod: silent hop 1", hops: addrs("", "213.133.96.127"), podNet: true, want: "213.133.96.127"},
		{name: "pod: only the node answers", hops: addrs("10.250.0.1", "", "", ""), podNet: true, want: ""},
		{name: "host: hop 1 is the router", hops: addrs("138.199.240.1", "213.239.245.1"), podNet: false, want: "138.199.240.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			self := &selfSet{hostIPs: []netip.Addr{node, node6}, firstHopIsNode: tc.podNet}
			if tc.podGateway != "" {
				self.podGateway = netip.MustParseAddr(tc.podGateway)
			}
			got, ok := pickGateway(tc.hops, self)
			if tc.want == "" {
				if ok {
					t.Fatalf("got %v, want nothing", got)
				}
				return
			}
			if !ok || got != netip.MustParseAddr(tc.want) {
				t.Fatalf("got %v %v, want %s", got, ok, tc.want)
			}
		})
	}
}

func TestGatewayRediscovery(t *testing.T) {
	a, b, c := netip.MustParseAddr("213.133.96.127"), netip.MustParseAddr("213.133.96.200"), netip.MustParseAddr("88.198.126.65")
	type walk struct {
		found netip.Addr
		ok    bool
		want  netip.Addr
		every time.Duration
	}
	for _, tc := range []struct {
		name  string
		walks []walk
	}{
		{name: "first answer is taken", walks: []walk{
			{ok: false, want: netip.Addr{}, every: retryEvery},
			{found: a, ok: true, want: a, every: rediscoverEvery},
		}},
		{name: "a silent walk keeps the gateway", walks: []walk{
			{found: a, ok: true, want: a, every: rediscoverEvery},
			{ok: false, want: a, every: rediscoverEvery},
			{ok: false, want: a, every: rediscoverEvery},
		}},
		{name: "a new address needs two agreeing walks", walks: []walk{
			{found: a, ok: true, want: a, every: rediscoverEvery},
			{found: b, ok: true, want: a, every: retryEvery},
			{found: b, ok: true, want: b, every: rediscoverEvery},
		}},
		{name: "disagreeing walks keep the old one", walks: []walk{
			{found: a, ok: true, want: a, every: rediscoverEvery},
			{found: b, ok: true, want: a, every: retryEvery},
			{found: c, ok: true, want: a, every: retryEvery},
			{found: a, ok: true, want: a, every: rediscoverEvery},
			{found: c, ok: true, want: a, every: retryEvery},
		}},
		{name: "silence between two agreeing walks", walks: []walk{
			{found: a, ok: true, want: a, every: rediscoverEvery},
			{found: b, ok: true, want: a, every: retryEvery},
			{ok: false, want: a, every: retryEvery},
			{found: b, ok: true, want: b, every: rediscoverEvery},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var g gatewayState
			now := t0
			for i, w := range tc.walks {
				if !g.due(now) {
					t.Fatalf("walk %d not due", i)
				}
				g.observe(now, w.found, w.ok)
				if g.current != w.want {
					t.Fatalf("walk %d: gateway %v, want %v", i, g.current, w.want)
				}
				if got := g.next.Sub(now); got != w.every {
					t.Fatalf("walk %d: next walk in %v, want %v", i, got, w.every)
				}
				if g.due(now.Add(w.every - time.Second)) {
					t.Fatalf("walk %d: due early", i)
				}
				now = now.Add(w.every)
			}
		})
	}
}

func TestPeerScope(t *testing.T) {
	for _, tc := range []struct{ own, peer, want string }{
		{"213.133.96.127", "213.133.96.127", model.PeerScopeNear},
		{"213.133.96.127", "88.198.126.65", model.PeerScopeFar},
		// An older controller relays no gateway: no near bucket at all (codes 3 and 4 become 5).
		{"213.133.96.127", "", model.PeerScopeFar},
		{"", "", model.PeerScopeFar},
		{"", "213.133.96.127", model.PeerScopeFar},
	} {
		if got := PeerScope(tc.own, tc.peer); got != tc.want {
			t.Errorf("PeerScope(%q, %q) = %s, want %s", tc.own, tc.peer, got, tc.want)
		}
	}
}

func TestEffectiveDiscovery(t *testing.T) {
	for _, tc := range []struct {
		mode string
		host bool
		want string
	}{
		{DiscoveryAuto, true, DiscoveryRoute},
		{DiscoveryAuto, false, DiscoveryTrace},
		{"", false, DiscoveryTrace},
		{DiscoveryTrace, true, DiscoveryTrace},
		{DiscoveryRoute, false, DiscoveryRoute},
		{DiscoveryOff, true, DiscoveryOff},
	} {
		if got := effectiveDiscovery(tc.mode, tc.host); got != tc.want {
			t.Errorf("effectiveDiscovery(%q, %v) = %s, want %s", tc.mode, tc.host, got, tc.want)
		}
	}
}

func TestParseHostIPs(t *testing.T) {
	got := ParseHostIPs("138.199.240.10, 2a01:4f8::10,bogus,")
	if len(got) != 2 || got[0].String() != "138.199.240.10" || got[1].String() != "2a01:4f8::10" {
		t.Fatalf("got %v", got)
	}
	if ParseHostIPs("") != nil {
		t.Fatal("empty env parsed into addresses")
	}
}

func TestDestinationIsNotRouter(t *testing.T) {
	s := newStand(baseConfig(Anchor{Name: "anchor", Address: anchor1}), Env{})
	s.hops = addrs("192.0.2.1", "", anchor1.String(), "")
	if got := s.round(t)[model.UplinkGatewayTarget]; got.Address == anchor1.String() {
		t.Errorf("silent router, destination classified as gateway: %+v", got)
	}
}
