package uplink

import (
	"maps"
	"net/netip"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

var (
	extWeb   = netip.MustParseAddr("203.0.113.10")
	extVSw   = netip.MustParseAddr("10.10.0.20") // another node's private address, on the node's link
	extOther = netip.MustParseAddr("198.51.100.7")
)

// A8, agent side: under hostNetwork the route lookup tells a target behind the gateway (t1) from one
// the node reaches on its own link (t2) or through another router.
func TestExternalViaRoute(t *testing.T) {
	s := newStand(baseConfig(), Env{HostNetwork: true, HostIPs: []netip.Addr{node10}})
	s.route = gwA
	s.routeBy = map[netip.Addr]netip.Addr{extVSw: {}, extOther: netip.MustParseAddr("10.10.0.1")}
	s.round(t) // the gateway first
	s.c.ObserveExternal("t1", extWeb)
	s.c.ObserveExternal("t2", extVSw)
	s.c.ObserveExternal("t3", extOther)
	_, via := s.roundVia(t)
	want := map[string]string{"t1": model.UplinkViaGateway, "t2": model.UplinkViaLocal, "t3": model.UplinkViaLocal}
	if !maps.Equal(via, want) {
		t.Fatalf("via %v, want %v", via, want)
	}
}

func TestExternalViaWalkOnePerRound(t *testing.T) {
	s := newStand(baseConfig(), Env{HostIPs: []netip.Addr{node10}})
	s.hops = addrs("138.199.240.10", "213.133.96.127")
	s.hopsBy = map[netip.Addr][]netip.Addr{
		extVSw: addrs("138.199.240.10", "10.10.0.20"),
	}
	s.round(t)
	s.c.ObserveExternal("t1", extWeb)
	s.c.ObserveExternal("t2", extVSw)
	walks := s.walks
	_, via := s.roundVia(t)
	if len(via) != 1 || via["t1"] != model.UplinkViaGateway || s.walks != walks+1 {
		t.Fatalf("first round via %v after %d walks", via, s.walks-walks)
	}
	s.clk.add(5 * time.Second)
	_, via = s.roundVia(t)
	if via["t2"] != model.UplinkViaLocal || via["t1"] != model.UplinkViaGateway || s.walks != walks+2 {
		t.Fatalf("second round via %v after %d walks", via, s.walks-walks)
	}
	// Known paths are not walked again before a rediscovery period.
	s.clk.add(5 * time.Second)
	if s.round(t); s.walks != walks+2 {
		t.Fatalf("%d walks for known paths", s.walks-walks)
	}
}

func TestExternalViaUnknownAndForgotten(t *testing.T) {
	s := newStand(baseConfig(), Env{HostIPs: []netip.Addr{node10}})
	// No gateway yet: no path is known, nothing is walked for the targets.
	s.hops = addrs("", "", "", "")
	s.c.ObserveExternal("t1", extWeb)
	if _, via := s.roundVia(t); len(via) != 0 || len(s.walked) != 1 {
		t.Fatalf("undiscovered: via %v, walked %v", via, s.walked)
	}
	s.hops = addrs("", "213.133.96.127")
	s.hopsBy = map[netip.Addr][]netip.Addr{extWeb: addrs("", "", "", "")} // the target's walk is silent
	s.clk.add(retryEvery)
	if _, via := s.roundVia(t); len(via) != 0 {
		t.Fatalf("a silent walk gave a path: %v", via)
	}
	walks := s.walks
	s.clk.add(5 * time.Second)
	if s.round(t); s.walks != walks {
		t.Fatal("an unknown path is walked again before retryEvery")
	}
	s.hopsBy = nil
	s.clk.add(retryEvery)
	if _, via := s.roundVia(t); via["t1"] != model.UplinkViaGateway {
		t.Fatalf("after the retry: %v", via)
	}
	s.clk.add(viaForget + time.Second)
	if _, via := s.roundVia(t); len(via) != 0 {
		t.Fatalf("a target nobody probed for %v is still listed: %v", viaForget, via)
	}
}

// The gateway changes: every path is worked out again against the new one.
func TestExternalViaFollowsTheGateway(t *testing.T) {
	s := newStand(baseConfig(), Env{HostNetwork: true})
	s.route = gwA
	s.round(t)
	s.c.ObserveExternal("t1", extWeb)
	if _, via := s.roundVia(t); via["t1"] != model.UplinkViaGateway {
		t.Fatalf("via %v", via)
	}
	s.route = gwB
	s.clk.add(rediscoverEvery)
	s.round(t) // first sight of B
	s.clk.add(retryEvery)
	_, via := s.roundVia(t) // B confirmed, t1 classified against it
	if s.c.Gateway() != gwB.String() || via["t1"] != model.UplinkViaGateway {
		t.Fatalf("gateway %s, via %v", s.c.Gateway(), via)
	}
}
