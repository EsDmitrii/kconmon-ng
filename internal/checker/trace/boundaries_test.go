package trace

import (
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestMinimumReplyLengths(t *testing.T) {
	for _, tc := range []struct {
		ip string
		n  int
	}{{"192.0.2.1", 8}, {"2001:db8::1", 24}} {
		ip := addr(tc.ip)
		data := extErrBytes(originICMP, icmp4TimeExceed, 0, ip)
		end := sizeofExtendedErr + tc.n
		if e, ok := parseExtendedErr(solIP, ipRecvErr, data[:end]); !ok || e.offender != ip {
			t.Fatalf("minimal sockaddr for %v: %+v", ip, e)
		}
		if _, ok := parseExtendedErr(solIP, ipRecvErr, data[:end-1]); ok {
			t.Fatal("accepted truncated address")
		}
	}
	dst := addr("192.0.2.1")
	e := extendedErr{origin: originICMP, icmpType: icmp4TimeExceed}
	if r, ok := decodeErrQueue(model.TraceModeUDP, dst, e, nil, udpBasePort, t0); !ok || r.id != 0 {
		t.Fatal("first UDP port rejected")
	}
	if r, ok := decodeEchoReply(dst, dst, echoQuote(icmp4EchoReply, 42, 8), t0); !ok || r.id != 42 {
		t.Fatal("header-only echo reply rejected")
	}
}

func TestExactReportWidth(t *testing.T) {
	for _, n := range []int{1, 27} {
		lines := mtrReport(strings.Repeat("h", n), []model.TraceHop{{Number: 1, Address: strings.Repeat("a", 25)}})
		if strings.Index(lines[0], "Loss%") != 34 || len(lines[1]) != 76 {
			t.Fatalf("unexpected fixed columns: %q", lines)
		}
	}
}

func TestHopStatsLimits(t *testing.T) {
	var h hopStats
	if h.traceHop(1).LossRatio != 0 {
		t.Fatal("loss without probes")
	}
	for i := range maxPaths + 1 {
		h.xmit++
		h.record(netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}), time.Millisecond)
		if i == 0 && h.stdev() != 0 {
			t.Fatal("single reply has dispersion")
		}
	}
	if len(h.addrs) != maxPaths {
		t.Fatalf("retained %d paths", len(h.addrs))
	}
}

func TestSingleCycleProbeSlots(t *testing.T) {
	f := newFakeNet(nil)
	cfg := Config{MaxHops: MaxHops, Cycles: 1, Interval: time.Second, Timeout: time.Second}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	var times []time.Duration
	f.onSend = func(int) { times = append(times, f.now.Sub(t0)) }
	f.destSilent = true
	cfg.MaxHops = 2
	if _, err := f.tracer().Run(t.Context(), f.dst, cfg); err != nil {
		t.Fatal(err)
	}
	if len(times) != 2 || times[0] != 0 || times[1] != 500*time.Millisecond {
		t.Fatalf("probe offsets %v", times)
	}
	if !hopsPastNodeSilent(make([]model.TraceHop, 3), true) {
		t.Fatal("one silent intermediate hop")
	}
}

func TestProbeLifecycleAtTimeout(t *testing.T) {
	f := newFakeNet(nil)
	r := run{cfg: Config{Timeout: time.Second}, sock: f, now: f.clock, space: 4, hops: make([]hopStats, 3), out: map[int]probe{}, dst: f.dst}
	r.send(0, 3)
	r.send(1, 3)
	if f.sends[1].id != 0 || r.hops[2].transit != 2 {
		t.Fatalf("wrap: %v %+v", f.sends, r.hops)
	}
	f.now = f.now.Add(time.Second)
	r.expire()
	if len(r.out) != 2 {
		t.Fatal("expired at deadline")
	}
	r.handle(reply{id: 0, kind: replyDest, from: f.dst, at: f.now})
	if r.hops[2].transit != 1 || r.endTTL != 3 {
		t.Fatal("reply accounting")
	}
	f.now = f.now.Add(time.Nanosecond)
	r.expire()
	if r.hops[2].transit != 0 || len(r.out) != 0 {
		t.Fatal("expiration accounting")
	}
	for _, ttl := range []int{2, 3} {
		r.send(0, ttl)
		r.handle(reply{id: ttl, kind: replyDest, from: f.dst, at: f.now})
	}
	if r.endTTL != 2 {
		t.Fatalf("nearest destination TTL %d", r.endTTL)
	}
	r.send(0, 1)
	r.dropInFlight()
	if r.hops[0].transit != 0 || r.hops[0].xmit != 0 {
		t.Fatal("cancelled probe counted")
	}
}

// Multiplying this duration by a billion would wrap to zero. It still
// has fractional seconds, which the header must retain.
func TestLongFractionalInterval(t *testing.T) {
	if got := seconds(1 << 55); !strings.HasPrefix(got, "36028797.01896") {
		t.Fatal(got)
	}
}
