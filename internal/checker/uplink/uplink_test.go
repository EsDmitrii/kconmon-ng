package uplink

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// stand is a checker whose network is scripted per address.
type stand struct {
	c      *Checker
	clk    *fakeClock
	mu     sync.Mutex
	bursts map[netip.Addr]int
	answer map[netip.Addr]burstResult
	err    map[netip.Addr]error
	route  netip.Addr
	rerr   error
	hops   []netip.Addr
	walks  int
	// Per destination, over route and hops; walked lists the walks' destinations.
	routeBy map[netip.Addr]netip.Addr
	hopsBy  map[netip.Addr][]netip.Addr
	walked  []netip.Addr
}

func newStand(cfg Config, env Env) *stand { //nolint:gocritic // test helper
	s := &stand{
		clk:    newFakeClock(),
		bursts: map[netip.Addr]int{},
		answer: map[netip.Addr]burstResult{},
		err:    map[netip.Addr]error{},
	}
	c := New(cfg, env)
	c.clk = s.clk
	c.burst = func(_ context.Context, dst netip.Addr) (burstResult, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.bursts[dst]++
		if err := s.err[dst]; err != nil {
			return burstResult{}, err
		}
		return s.answer[dst], nil
	}
	c.route = func(dst netip.Addr) (netip.Addr, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if gw, ok := s.routeBy[dst]; ok {
			return gw, nil
		}
		return s.route, s.rerr
	}
	c.walk = func(_ context.Context, dst netip.Addr) ([]netip.Addr, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.walks++
		s.walked = append(s.walked, dst)
		if h, ok := s.hopsBy[dst]; ok {
			return h, nil
		}
		return s.hops, nil
	}
	s.c = c
	return s
}

func (s *stand) round(t *testing.T) map[string]model.UplinkTarget {
	t.Helper()
	targets, _ := s.roundVia(t)
	return targets
}

func (s *stand) roundVia(t *testing.T) (map[string]model.UplinkTarget, map[string]string) {
	t.Helper()
	r := s.c.Check(context.Background(), checker.Target{})
	if !r.Success || r.Type != model.CheckUplink {
		t.Fatalf("round: %+v", r)
	}
	d, ok := r.Details.(*model.UplinkDetails)
	if !ok {
		t.Fatalf("details %T", r.Details)
	}
	out := map[string]model.UplinkTarget{}
	for _, tg := range d.Targets {
		out[tg.Name] = tg
	}
	via := map[string]string{}
	for _, v := range d.Via {
		via[v.Target] = v.Via
	}
	return out, via
}

var (
	gwA     = netip.MustParseAddr("213.133.96.127")
	gwB     = netip.MustParseAddr("213.133.96.200")
	anchor1 = netip.MustParseAddr("1.1.1.1")
	anchor2 = netip.MustParseAddr("185.12.64.1")
	node10  = netip.MustParseAddr("138.199.240.10")
)

func baseConfig(anchors ...Anchor) Config {
	return Config{Interval: 5 * time.Second, Packets: 10, PacketGap: 20 * time.Millisecond, ProbeTimeout: time.Second,
		Discovery: DiscoveryAuto, Anchors: anchors}
}

// U10, Go side: the route changes in the middle of an episode. The gateway series never loses its
// address: a failed lookup keeps the old gateway, and the new one takes over after two agreeing
// lookups.
func TestGatewayFollowsARouteChangeWithoutAGap(t *testing.T) {
	s := newStand(baseConfig(), Env{HostNetwork: true, HostIPs: []netip.Addr{node10}})
	s.route = gwA
	s.answer[gwA] = burstResult{sent: 10, received: 9}
	s.answer[gwB] = burstResult{sent: 10, received: 9}

	steps := []struct {
		after   time.Duration
		route   netip.Addr
		rerr    error
		address string
	}{
		{0, gwA, nil, gwA.String()},
		{rediscoverEvery, netip.Addr{}, syscall.ENETUNREACH, gwA.String()}, // outage: the lookup fails
		{rediscoverEvery, gwB, nil, gwA.String()},                          // first sight of B
		{retryEvery, gwB, nil, gwB.String()},                               // second agreeing lookup
		{rediscoverEvery, gwB, nil, gwB.String()},
	}
	for i, st := range steps {
		s.clk.add(st.after)
		s.mu.Lock()
		s.route, s.rerr = st.route, st.rerr
		s.mu.Unlock()
		got := s.round(t)[model.UplinkGatewayTarget]
		if got.Address != st.address || got.State != model.UplinkStateOK || !got.Counted || got.Discovery != DiscoveryRoute {
			t.Fatalf("step %d: %+v, want address %s counted", i, got, st.address)
		}
		if s.c.Gateway() != st.address {
			t.Fatalf("step %d: reported gateway %q, want %s", i, s.c.Gateway(), st.address)
		}
		// Between walks the gateway is not looked up again.
		s.clk.add(5 * time.Second)
		if got := s.round(t)[model.UplinkGatewayTarget]; got.Address != st.address {
			t.Fatalf("step %d: between walks %+v", i, got)
		}
	}
}

func TestPodNetworkWalkSkipsSelfHops(t *testing.T) {
	s := newStand(baseConfig(Anchor{Name: "cloudflare", Address: anchor1}), Env{HostIPs: []netip.Addr{node10}})
	// The pod's route names 169.254.1.1 (Calico): self, as the node's own address.
	s.route = netip.MustParseAddr("169.254.1.1")
	s.hops = addrs("169.254.1.1", "138.199.240.10", "213.133.96.127", "213.239.245.1")
	got := s.round(t)[model.UplinkGatewayTarget]
	if got.Address != "213.133.96.127" || got.Discovery != DiscoveryTrace {
		t.Fatalf("gateway %+v", got)
	}
	if s.walks != 1 {
		t.Fatalf("%d walks, want 1", s.walks)
	}
}

func TestUndiscoveredGatewayIsNotProbed(t *testing.T) {
	s := newStand(baseConfig(), Env{})
	s.hops = addrs("", "", "", "") // nothing answers the walk
	got := s.round(t)[model.UplinkGatewayTarget]
	if got.State != model.UplinkStateUndiscovered || got.Counted || got.Address != "" {
		t.Fatalf("gateway %+v", got)
	}
	if len(s.bursts) != 0 {
		t.Fatalf("bursts %v toward an undiscovered gateway", s.bursts)
	}
	if s.c.Gateway() != "" {
		t.Fatalf("reported %q", s.c.Gateway())
	}
	// Retried a minute later, not ten.
	s.hops = addrs("", "213.133.96.127")
	s.clk.add(retryEvery)
	if got := s.round(t)[model.UplinkGatewayTarget]; got.Address != "213.133.96.127" || !got.Counted {
		t.Fatalf("after the retry %+v", got)
	}
}

func TestDiscoveryOff(t *testing.T) {
	s := newStand(Config{Interval: 5 * time.Second, Packets: 10, PacketGap: 20 * time.Millisecond,
		ProbeTimeout: time.Second, Discovery: DiscoveryOff}, Env{HostNetwork: true})
	s.route = gwA
	got := s.round(t)[model.UplinkGatewayTarget]
	if got.State != model.UplinkStateUndiscovered || got.Discovery != DiscoveryOff || s.walks != 0 || len(s.bursts) != 0 {
		t.Fatalf("gateway %+v, walks %d, bursts %v", got, s.walks, s.bursts)
	}
}

// A19, agent side: an anchor that never answered is not used; one that answered once is, also when
// it stops answering later.
func TestAnchorNeverAnswered(t *testing.T) {
	s := newStand(baseConfig(Anchor{Name: "cloudflare", Address: anchor1}, Anchor{Name: "hetzner", Address: anchor2}),
		Env{HostNetwork: true})
	s.route = gwA
	s.answer[gwA] = burstResult{sent: 10, received: 10}
	s.answer[anchor1] = burstResult{sent: 10, received: 0}
	s.answer[anchor2] = burstResult{sent: 10, received: 10}
	r := s.round(t)
	if a := r["cloudflare"]; a.State != model.UplinkStateNeverAnswered || a.Counted || a.Kind != model.UplinkKindAnchor || a.Discovery != DiscoveryStatic {
		t.Fatalf("silent anchor %+v", a)
	}
	if a := r["hetzner"]; a.State != model.UplinkStateOK || !a.Counted || a.Received != 10 {
		t.Fatalf("answering anchor %+v", a)
	}
	s.answer[anchor1] = burstResult{sent: 10, received: 3}
	if a := s.round(t)["cloudflare"]; a.State != model.UplinkStateOK || !a.Counted || a.Received != 3 {
		t.Fatalf("anchor after its first answer %+v", a)
	}
	s.answer[anchor1] = burstResult{sent: 10, received: 0}
	if a := s.round(t)["cloudflare"]; a.State != model.UplinkStateOK || !a.Counted || a.Sent != 10 || a.Received != 0 {
		t.Fatalf("an egress that worked and stops must count: %+v", a)
	}
}

// A12, agent side: a burst the agent could not run on time is dropped whole, never counted.
func TestLateBurstIsDropped(t *testing.T) {
	s := newStand(baseConfig(), Env{HostNetwork: true})
	s.route = gwA
	s.answer[gwA] = burstResult{sent: 10, received: 2, late: true}
	got := s.round(t)[model.UplinkGatewayTarget]
	if got.Counted || got.Dropped != model.UplinkDropLate || got.State != model.UplinkStateOK {
		t.Fatalf("late burst %+v", got)
	}
}

func TestSocketDenied(t *testing.T) {
	s := newStand(baseConfig(Anchor{Name: "cloudflare", Address: anchor1}), Env{HostNetwork: true})
	s.route = gwA
	s.err[gwA] = syscall.EACCES
	s.err[anchor1] = syscall.EACCES
	r := s.round(t)
	for name, tg := range r {
		if tg.State != model.UplinkStateSocketDenied || tg.Counted {
			t.Fatalf("%s: %+v", name, tg)
		}
	}
	// The gateway is still discovered: the near and far buckets need it.
	if s.c.Gateway() != gwA.String() {
		t.Fatalf("gateway %q", s.c.Gateway())
	}
	before := s.bursts[gwA] + s.bursts[anchor1]
	s.clk.add(5 * time.Second)
	if tg := s.round(t)[model.UplinkGatewayTarget]; tg.State != model.UplinkStateSocketDenied {
		t.Fatalf("second round %+v", tg)
	}
	if after := s.bursts[gwA] + s.bursts[anchor1]; after != before {
		t.Fatalf("denied socket probed again: %d -> %d", before, after)
	}
	// Tried again after a rediscovery period, and counted once the sysctl allows it.
	delete(s.err, gwA)
	delete(s.err, anchor1)
	s.answer[gwA] = burstResult{sent: 10, received: 10}
	s.clk.add(rediscoverEvery)
	if tg := s.round(t)[model.UplinkGatewayTarget]; !tg.Counted {
		t.Fatalf("after the period %+v", tg)
	}
}

func TestOtherBurstErrorsCountNothing(t *testing.T) {
	s := newStand(baseConfig(), Env{HostNetwork: true})
	s.route = gwA
	s.err[gwA] = errors.New("boom")
	if tg := s.round(t)[model.UplinkGatewayTarget]; tg.Counted || tg.State != model.UplinkStateOK {
		t.Fatalf("%+v", tg)
	}
}

func TestWalkDestination(t *testing.T) {
	c := New(baseConfig(Anchor{Name: "hetzner", Address: anchor2}), Env{})
	if got := c.walkDestination(); got != anchor2 {
		t.Fatalf("with an anchor %v", got)
	}
	c = New(baseConfig(), Env{HostIPs: addrs("2a01:4f8::10")})
	if got := c.walkDestination(); got != walkDst6 {
		t.Fatalf("v6 node %v", got)
	}
	v6 := netip.MustParseAddr("2606:4700:4700::1111")
	c = New(baseConfig(Anchor{Name: "cf6", Address: v6}, Anchor{Name: "hetzner", Address: anchor2}), Env{HostIPs: []netip.Addr{node10}})
	if got := c.walkDestination(); got != anchor2 {
		t.Fatalf("v4 node with a v6 first anchor: %v", got)
	}
	c = New(baseConfig(), Env{})
	if got := c.walkDestination(); got != walkDst4 {
		t.Fatalf("default %v", got)
	}
}
