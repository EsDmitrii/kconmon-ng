package uplink

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestBurstStraySequenceAndReadSlip(t *testing.T) {
	clk := newFakeClock()
	clk.readLag = 5 * shape.gap
	path := &fakePath{clk: clk, rtt: allAnswer(time.Millisecond)}
	open := func(netip.Addr) (pingConn, error) {
		return &fakeConn{path: path, pending: []arrival{{seq: shape.packets, at: t0}}}, nil
	}
	got, err := runBurst(t.Context(), open, clk, gwA, shape)
	if err != nil || got.late || got.received != shape.packets {
		t.Fatalf("burst %+v: %v", got, err)
	}
	if _, ok := pickGateway(nil, &selfSet{firstHopIsNode: true}); ok {
		t.Fatal("empty walk returned a gateway")
	}
}

func TestViaCacheBoundaries(t *testing.T) {
	s := newStand(baseConfig(), Env{HostNetwork: true})
	s.route = gwA
	s.round(t)
	for _, name := range []string{"b", "a"} {
		s.c.ObserveExternal(name, extWeb)
	}
	check := func() {
		t.Helper()
		got := s.c.classifyVia(t.Context())
		if len(got) != 2 || got[0].Target != "a" || got[1].Target != "b" {
			t.Fatalf("via order: %v", got)
		}
	}
	check()
	old := s.c.via["a"]
	s.clk.add(retryEvery)
	s.c.ObserveExternal("a", extWeb)
	check()
	if s.c.via["a"] != old || !old.checked.Before(s.clk.now()) {
		t.Fatal("fresh path was reclassified")
	}
	s.clk.advanceTo(old.checked.Add(rediscoverEvery))
	check()
	if !old.checked.Equal(s.clk.now()) {
		t.Fatal("missed rediscovery boundary")
	}
	s.c.ObserveExternal("a", extOther)
	if s.c.via["a"].addr != extOther || s.c.via["a"].via != "" {
		t.Fatal("changed address reused old route")
	}
	s.clk.advanceTo(s.c.via["b"].seen.Add(viaForget))
	check()
	s.clk.add(time.Nanosecond)
	if got := s.c.classifyVia(t.Context()); len(got) != 1 || got[0].Target != "a" {
		t.Fatalf("expired paths: %v", got)
	}
}

func TestPingReplySource(t *testing.T) {
	p := datagramPing{dst: extWeb}
	if !p.fromDst(&net.UDPAddr{IP: net.ParseIP(extWeb.String())}) || !p.fromDst(&net.IPAddr{IP: extWeb.AsSlice()}) {
		t.Fatal("rejected destination reply")
	}
	if p.fromDst(&net.IPAddr{IP: extOther.AsSlice()}) || p.fromDst(nil) {
		t.Fatal("accepted unrelated source")
	}
}
