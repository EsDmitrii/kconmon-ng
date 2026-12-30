package trace

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// fakeNet is a path on a fake clock: routers at TTL 1..len(path), the destination one past them.
// A probe with TTL t crosses links 1..min(t, len(path)+1); link l drops with linkLoss[l].
type fakeNet struct {
	now        time.Time
	dst        netip.Addr
	path       []fakeHop
	destRTT    time.Duration
	destSilent bool
	linkLoss   map[int]float64
	rng        *rand.Rand
	space      int
	sendErr    error
	onSend     func(n int)

	pending []reply
	sends   []sentProbe
	drops   map[int]int // by TTL
}

type fakeHop struct {
	addr    netip.Addr // invalid: a router that never answers
	alt     netip.Addr // answers every other probe when valid (ECMP)
	rtt     time.Duration
	unreach bool
}

type sentProbe struct{ id, ttl int }

var t0 = time.Date(2026, 11, 30, 11, 11, 42, 0, time.UTC)

func newFakeNet(path []fakeHop) *fakeNet {
	return &fakeNet{
		now:     t0,
		dst:     netip.MustParseAddr("10.3.0.2"),
		path:    path,
		destRTT: 3 * time.Millisecond,
		rng:     rand.New(rand.NewPCG(1, 2)), //nolint:gosec // a seeded test path
		space:   icmpIDSpace,
		drops:   map[int]int{},
	}
}

func (f *fakeNet) clock() time.Time { return f.now }
func (f *fakeNet) idSpace() int     { return f.space }
func (f *fakeNet) close() error     { return nil }

func (f *fakeNet) send(id, ttl int) error {
	f.sends = append(f.sends, sentProbe{id, ttl})
	if f.onSend != nil {
		f.onSend(len(f.sends))
	}
	if f.sendErr != nil {
		return f.sendErr
	}
	destTTL := len(f.path) + 1
	for l := 1; l <= min(ttl, destTTL); l++ {
		if f.rng.Float64() < f.linkLoss[l] {
			f.drops[ttl]++
			return nil
		}
	}
	if ttl >= destTTL {
		if !f.destSilent {
			f.schedule(reply{id: id, from: f.dst, kind: replyDest, at: f.now.Add(f.destRTT)})
		}
		return nil
	}
	h := f.path[ttl-1]
	if !h.addr.IsValid() {
		return nil
	}
	from := h.addr
	if h.alt.IsValid() && len(f.sends)%2 == 0 {
		from = h.alt
	}
	kind := replyHop
	if h.unreach {
		kind = replyUnreach
	}
	f.schedule(reply{id: id, from: from, kind: kind, at: f.now.Add(h.rtt)})
	return nil
}

func (f *fakeNet) schedule(r reply) {
	i, _ := slices.BinarySearchFunc(f.pending, r, func(a, b reply) int { return a.at.Compare(b.at) })
	f.pending = slices.Insert(f.pending, i, r)
}

func (f *fakeNet) recv(deadline time.Time) (reply, bool, error) {
	if len(f.pending) > 0 && !f.pending[0].at.After(deadline) {
		r := f.pending[0]
		f.pending = f.pending[1:]
		if r.at.After(f.now) {
			f.now = r.at
		}
		return r, true, nil
	}
	if deadline.After(f.now) {
		f.now = deadline
	}
	return reply{}, false, nil
}

func (f *fakeNet) tracer() *Tracer {
	return &Tracer{
		open: func(netip.Addr, string, int) (socket, error) { return f, nil },
		now:  f.clock,
	}
}

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

func testConfig(cycles int) Config {
	c := DefaultConfig()
	c.Cycles = cycles
	c.Mode = model.TraceModeICMP
	return c
}

func threeHops() []fakeHop {
	return []fakeHop{
		{addr: addr("10.1.0.1"), rtt: time.Millisecond},
		{addr: addr("10.2.0.2"), rtt: 2 * time.Millisecond},
	}
}

func TestRunCleanPathStopsAtTheDestination(t *testing.T) {
	f := newFakeNet(threeHops())
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(10))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Reached || res.Cycles != 10 || res.Mode != model.TraceModeICMP {
		t.Fatalf("reached %v cycles %d mode %q, want true 10 icmp", res.Reached, res.Cycles, res.Mode)
	}
	want := []string{"10.1.0.1", "10.2.0.2", "10.3.0.2"}
	if len(res.Hops) != len(want) {
		t.Fatalf("hops %+v, want %v", res.Hops, want)
	}
	for i, h := range res.Hops {
		if h.Number != i+1 || h.Address != want[i] || h.Sent != 10 || h.Received != 10 || h.LossRatio != 0 {
			t.Errorf("hop %d = %+v, want %s 10/10", i+1, h, want[i])
		}
	}
	if got := res.Hops[1].Avg; got != 2*time.Millisecond {
		t.Errorf("hop 2 avg %s, want 2ms", got)
	}
	// The destination answers TTL 3 before TTL 4 is due, so no cycle sends past it.
	if len(f.sends) != 30 {
		t.Errorf("%d probes sent, want 30 (3 per cycle)", len(f.sends))
	}
	if res.End.Sub(res.Start) < 9*time.Second {
		t.Errorf("trace took %s on the fake clock, want the cycles spread over 10 intervals", res.End.Sub(res.Start))
	}
}

func TestRunSequenceIsCycleTimes64PlusTTL(t *testing.T) {
	f := newFakeNet(threeHops())
	if _, err := f.tracer().Run(t.Context(), f.dst, testConfig(3)); err != nil {
		t.Fatal(err)
	}
	got := make([]int, 0, len(f.sends))
	for _, s := range f.sends {
		got = append(got, s.id)
	}
	want := []int{1, 2, 3, 65, 66, 67, 129, 130, 131}
	if !slices.Equal(got, want) {
		t.Errorf("ids %v, want %v", got, want)
	}
}

func TestRunIDSpaceWrapKeepsHopsApart(t *testing.T) {
	f := newFakeNet(threeHops())
	f.space = udpIDSpace // 128 cycles before an id comes back
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(200))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hops {
		if h.Sent != 200 || h.Received != 200 {
			t.Errorf("hop %d %d/%d, want 200/200 across the wrap", h.Number, h.Received, h.Sent)
		}
	}
	if f.sends[128*3].id != 1 {
		t.Errorf("cycle 128 TTL 1 has id %d, want the wrap to 1", f.sends[128*3].id)
	}
}

func TestRunSilentRouterIsALineOfItsOwn(t *testing.T) {
	path := threeHops()
	path[0] = fakeHop{} // hop 1 never answers
	f := newFakeNet(path)
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(5))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hops) != 3 || res.Hops[0].Address != "" || res.Hops[0].LossRatio != 1 || res.Hops[0].Sent != 5 {
		t.Fatalf("hops %+v, want a silent hop 1 sent 5 times", res.Hops)
	}
	if !res.Reached {
		t.Error("the destination answered; Reached false")
	}
}

func TestRunSilentDestinationShowsOneLinePastTheLastAnswer(t *testing.T) {
	f := newFakeNet(threeHops())
	f.destSilent = true
	cfg := testConfig(4)
	cfg.MaxHops = 8
	res, err := f.tracer().Run(t.Context(), f.dst, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reached {
		t.Error("Reached true for a destination that never answered")
	}
	// mtr's net_max: through the last hop that answered, plus one.
	if len(res.Hops) != 3 || res.Hops[2].Address != "" || res.Hops[2].Sent != 4 {
		t.Fatalf("hops %+v, want 2 routers and one silent line", res.Hops)
	}
	if len(f.sends) != 4*8 {
		t.Errorf("%d probes, want every TTL up to maxHops each cycle (32)", len(f.sends))
	}
}

func TestRunLossIsCountedAtTheHopsPastTheLink(t *testing.T) {
	f := newFakeNet(threeHops())
	f.linkLoss = map[int]float64{2: 0.10} // r1 -> r2
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(200))
	if err != nil {
		t.Fatal(err)
	}
	if res.Hops[0].Received != 200 {
		t.Errorf("hop 1 %d/200, want no loss before the link", res.Hops[0].Received)
	}
	for _, h := range res.Hops[1:] {
		if lost := h.Sent - h.Received; lost != f.drops[h.Number] || lost == 0 {
			t.Errorf("hop %d lost %d, the path dropped %d", h.Number, lost, f.drops[h.Number])
		}
		if h.LossRatio < 0.05 || h.LossRatio > 0.15 {
			t.Errorf("hop %d loss %.3f, want 10%% +- 5", h.Number, h.LossRatio)
		}
	}
}

func TestRunReplyAfterTheTimeoutIsLost(t *testing.T) {
	path := threeHops()
	path[1].rtt = 2*time.Second + time.Millisecond
	path[0].rtt = 2 * time.Second // exactly the timeout: still an answer
	f := newFakeNet(path)
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(5))
	if err != nil {
		t.Fatal(err)
	}
	if h := res.Hops[0]; h.Received != 5 || h.Best != 2*time.Second {
		t.Errorf("hop 1 %+v, want 5 answers at 2s", h)
	}
	if h := res.Hops[1]; h.Received != 0 || h.Sent != 5 {
		t.Errorf("hop 2 %+v, want all 5 lost past the timeout", h)
	}
}

func TestRunECMPKeepsEveryAddress(t *testing.T) {
	path := threeHops()
	path[1].alt = addr("10.2.0.3")
	f := newFakeNet(path)
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(6))
	if err != nil {
		t.Fatal(err)
	}
	h := res.Hops[1]
	if h.Address == "" || len(h.Others) != 1 || h.Address == h.Others[0] || h.Received != 6 {
		t.Errorf("hop 2 %+v, want one address and one other, 6 answers", h)
	}
}

func TestRunUnreachableEndsThePath(t *testing.T) {
	path := threeHops()
	path[1].unreach = true
	f := newFakeNet(path)
	res, err := f.tracer().Run(t.Context(), f.dst, testConfig(5))
	if err != nil {
		t.Fatal(err)
	}
	if res.Reached || len(res.Hops) != 2 {
		t.Fatalf("reached %v hops %+v, want the path to end unreached at hop 2", res.Reached, res.Hops)
	}
	if len(f.sends) != 10 {
		t.Errorf("%d probes, want 2 per cycle", len(f.sends))
	}
}

func TestRunCancelledKeepsWhatWasMeasured(t *testing.T) {
	f := newFakeNet(threeHops())
	ctx, cancel := context.WithCancel(t.Context())
	f.onSend = func(n int) {
		if n == 3*7+1 { // TTL 1 of cycle 8
			cancel()
		}
	}
	res, err := f.tracer().Run(ctx, f.dst, testConfig(200))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context.Canceled", err)
	}
	if res.Cycles != 7 {
		t.Errorf("cycles %d, want the 7 completed", res.Cycles)
	}
	for _, h := range res.Hops {
		// The probe in flight at the cut is not counted: no loss is invented.
		if h.Sent != h.Received || h.Sent < 7 {
			t.Errorf("hop %d %d/%d, want every counted probe answered", h.Number, h.Received, h.Sent)
		}
	}
}

func TestRunNoProbeSentIsAnError(t *testing.T) {
	f := newFakeNet(threeHops())
	f.sendErr = syscall.ENETUNREACH
	cfg := testConfig(2)
	cfg.MaxHops = 3
	_, err := f.tracer().Run(t.Context(), f.dst, cfg)
	if !errors.Is(err, syscall.ENETUNREACH) {
		t.Errorf("err %v, want the send error", err)
	}
}

func TestOpenFallsBackToUDPOnlyOnEACCES(t *testing.T) {
	var asked []string
	open := func(failICMP error) opener {
		return func(_ netip.Addr, mode string, _ int) (socket, error) {
			asked = append(asked, mode)
			if mode == model.TraceModeICMP && failICMP != nil {
				return nil, failICMP
			}
			return newFakeNet(nil), nil
		}
	}
	cases := []struct {
		name      string
		mode      string
		icmpErr   error
		wantMode  string
		wantErr   bool
		wantAsked []string
	}{
		{"icmp allowed", "", nil, "icmp", false, []string{"icmp"}},
		{"ping_group_range excludes the gid", "", syscall.EACCES, "udp", false, []string{"icmp", "udp"}},
		{"another error is not a fallback", "", syscall.EPROTONOSUPPORT, "", true, []string{"icmp"}},
		{"forced icmp does not fall back", "icmp", syscall.EACCES, "icmp", true, []string{"icmp"}},
		{"forced udp", "udp", nil, "udp", false, []string{"udp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asked = nil
			_, mode, err := openWithFallback(open(tc.icmpErr), addr("10.3.0.2"), tc.mode, 1000)
			if (err != nil) != tc.wantErr || (err == nil && mode != tc.wantMode) || !slices.Equal(asked, tc.wantAsked) {
				t.Errorf("mode %q err %v asked %v, want %q err %v asked %v", mode, err, asked, tc.wantMode, tc.wantErr, tc.wantAsked)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	bad := []func(*Config){
		func(c *Config) { c.MaxHops = 65 },
		func(c *Config) { c.MaxHops = 0 },
		func(c *Config) { c.Cycles = 0 },
		func(c *Config) { c.Interval = 0 },
		func(c *Config) { c.Timeout = 0 },
		func(c *Config) { c.Size = -1 },
		func(c *Config) { c.Mode = "tcp" },
	}
	for i, mutate := range bad {
		c := DefaultConfig()
		mutate(&c)
		if c.validate() == nil {
			t.Errorf("case %d: %+v validated", i, c)
		}
	}
	c := DefaultConfig()
	if err := c.validate(); err != nil {
		t.Errorf("defaults: %v", err)
	}
}

func TestReportMarksSilentHopsPastANodeOnlyOnThePodNetwork(t *testing.T) {
	hops := []model.TraceHop{
		{Number: 1, Address: "10.0.0.5", Sent: 10, Received: 10},
		{Number: 2, Sent: 10},
		{Number: 3, Sent: 10},
		{Number: 4, Address: "10.0.1.7", Sent: 10, Received: 10},
	}
	res := Result{Destination: addr("10.0.1.7"), Mode: "icmp", Reached: true, Hops: hops}
	pod := res.Report(model.TraceReport{NetworkMode: model.TraceNetworkPod})
	host := res.Report(model.TraceReport{NetworkMode: model.TraceNetworkHost})
	if !pod.HopsPastNodeSilent || host.HopsPastNodeSilent {
		t.Errorf("pod %v host %v, want true false", pod.HopsPastNodeSilent, host.HopsPastNodeSilent)
	}
	if pod.Destination.Address != "10.0.1.7" {
		t.Errorf("destination address %q", pod.Destination.Address)
	}
	hops[0].Received = 0 // an eBPF datapath that drops TTL 1 silently: still the routers past it
	if !res.Report(model.TraceReport{NetworkMode: model.TraceNetworkPod}).HopsPastNodeSilent {
		t.Error("hop 1 silent too, not marked")
	}
	hops[2].Received = 1 // one router answered: the hops are lossy, not unreachable from a pod
	if res.Report(model.TraceReport{NetworkMode: model.TraceNetworkPod}).HopsPastNodeSilent {
		t.Error("a router past the node answered, still marked silent")
	}
	res.Hops = hops[2:] // the destination one hop past the node: nothing between to be silent
	if res.Report(model.TraceReport{NetworkMode: model.TraceNetworkPod}).HopsPastNodeSilent {
		t.Error("marked with no hop between the node and the destination")
	}
}

func TestHopStatsFollowMtrArithmetic(t *testing.T) {
	var h hopStats
	for _, ms := range []int{10, 20, 30} {
		h.record(addr("10.0.0.1"), time.Duration(ms)*time.Millisecond)
	}
	if h.avg != 20000 || h.best != 10000 || h.worst != 30000 || h.last != 30000 || h.stdev() != 10000 {
		t.Errorf("avg %d best %d worst %d last %d stdev %d, want 20000 10000 30000 30000 10000",
			h.avg, h.best, h.worst, h.last, h.stdev())
	}
	// avg is an int: 1us then 2us averages to 1 (1.5 truncated), as mtr's does.
	var g hopStats
	g.record(addr("10.0.0.1"), time.Microsecond)
	g.record(addr("10.0.0.1"), 2*time.Microsecond)
	if g.avg != 1 {
		t.Errorf("avg %d, want mtr's truncated 1", g.avg)
	}
	for _, c := range []struct{ sent, recv, want int }{
		{60, 59, 1666}, {200, 197, 1500}, {3, 0, 100000}, {0, 0, 0}, {80, 79, 1250},
	} {
		if got := lossMilliPercent(c.sent, c.recv); got != c.want {
			t.Errorf("lossMilliPercent(%d, %d) = %d, want %d", c.sent, c.recv, got, c.want)
		}
	}
}

func TestCancelledTraceSendsNothing(t *testing.T) {
	f := newFakeNet(threeHops())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.tracer().Run(ctx, f.dst, testConfig(2))
	if len(f.sends) != 0 {
		t.Errorf("sent %d probes after cancellation, returned %v", len(f.sends), err)
	}
}

func TestUDPDelayedRepliesAcrossWrap(t *testing.T) {
	f := newFakeNet(nil)
	f.space = udpIDSpace
	f.destRTT = 150 * time.Millisecond
	cfg := testConfig(200)
	cfg.Mode = "udp"
	cfg.MaxHops = 1
	cfg.Interval = time.Millisecond
	res, err := f.tracer().Run(t.Context(), f.dst, cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := res.Hops[0]
	if h.Received != 200 || h.Avg != f.destRTT {
		t.Errorf("all 200 replies at %v within timeout, got %d at avg %v", f.destRTT, h.Received, h.Avg)
	}
}
