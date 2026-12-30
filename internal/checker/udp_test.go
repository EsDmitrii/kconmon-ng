package checker

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func startUDPEchoServer(t *testing.T) (port int, cleanup func()) {
	t.Helper()

	lc := net.ListenConfig{}
	conn, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	port = conn.LocalAddr().(*net.UDPAddr).Port

	done := make(chan struct{})
	go func() {
		buf := make([]byte, 1024)
		for {
			select {
			case <-done:
				return
			default:
			}
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				continue
			}
			if n >= 4 {
				resp := make([]byte, 4)
				copy(resp, buf[:4])
				_, _ = conn.WriteTo(resp, addr)
			}
		}
	}()

	return port, func() {
		close(done)
		_ = conn.Close()
	}
}

func TestUDPCheckerSuccess(t *testing.T) {
	port, cleanup := startUDPEchoServer(t)
	defer cleanup()

	c := NewUDPChecker(1*time.Second, 0, 5, port)
	result := c.Check(context.Background(), Target{
		PodIP: "127.0.0.1",
	})

	if !result.Success {
		t.Errorf("expected success, got error: %s", result.Error)
	}
	if result.Type != model.CheckUDP {
		t.Errorf("expected type UDP, got %s", result.Type)
	}

	details, ok := result.Details.(*model.UDPDetails)
	if !ok {
		t.Fatal("expected UDPDetails")
	}
	if details.PacketsSent != 5 {
		t.Errorf("expected 5 packets sent, got %d", details.PacketsSent)
	}
	if details.PacketsRecv < 1 {
		t.Error("expected at least 1 packet received")
	}
	if details.MeanRTT <= 0 {
		t.Error("expected positive mean RTT")
	}
}

func TestUDPCheckerNoServer(t *testing.T) {
	c := NewUDPChecker(200*time.Millisecond, 0, 3, 19999)
	result := c.Check(context.Background(), Target{
		PodIP: "127.0.0.1",
	})

	details, ok := result.Details.(*model.UDPDetails)
	if !ok {
		t.Fatal("expected UDPDetails")
	}
	if details.LossRatio != 1.0 {
		t.Errorf("expected 100%% loss, got %.2f", details.LossRatio)
	}
}

/*
An external target with no port is an error, not a probe against the agent's own echo port.

c.port is where a PEER agent listens; on an external host it is whatever happens to be on 9090 —
someone else's service, or nothing. The check reported a clean 100% loss naming the operator's
destination while the packets went somewhere nobody asked about, which is worse than no answer: it
reads as a real network fault. The agent refuses this earlier (internal/agent/tasks.go), so nothing
in-tree gets here; the checker refuses too, because it is the layer that owns the port decision.
*/
func TestUDPCheckerRefusesAnExternalTargetWithNoPort(t *testing.T) {
	// A live echo server on the checker's OWN port: if the fallback came back, the probe would
	// succeed against it and the loss ratio would look healthy.
	port, cleanup := startUDPEchoServer(t)
	defer cleanup()

	c := NewUDPChecker(200*time.Millisecond, 0, 3, port)
	result := c.Check(context.Background(), Target{PodIP: "127.0.0.1", External: true})

	if result.Success {
		t.Fatal("a portless external UDP target probed something: the checker fell back to its own echo port")
	}
	if !strings.Contains(result.Error, "port") {
		t.Errorf("error does not name the missing port: %q", result.Error)
	}
}

func TestUDPCheckerContextCancel(t *testing.T) {
	port, cleanup := startUDPEchoServer(t)
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := NewUDPChecker(1*time.Second, 0, 5, port)
	result := c.Check(ctx, Target{
		PodIP: "127.0.0.1",
	})

	if result.Success {
		t.Error("expected failure on cancelled context")
	}
}

func TestMeanDuration(t *testing.T) {
	tests := []struct {
		name string
		ds   []time.Duration
		want time.Duration
	}{
		{"empty", nil, 0},
		{"single", []time.Duration{100 * time.Millisecond}, 100 * time.Millisecond},
		{"two", []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}, 150 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := meanDuration(tt.ds)
			if got != tt.want {
				t.Errorf("meanDuration() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestJitterDuration(t *testing.T) {
	ds := []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		15 * time.Millisecond,
	}

	j := jitterDuration(ds)
	if j <= 0 {
		t.Error("expected positive jitter")
	}

	if jitterDuration(nil) != 0 {
		t.Error("expected 0 jitter for empty slice")
	}
	if jitterDuration([]time.Duration{10 * time.Millisecond}) != 0 {
		t.Error("expected 0 jitter for single element")
	}
}

func TestParseUDPPacket(t *testing.T) {
	tests := []struct {
		name    string
		data    []byte
		wantSeq uint32
		wantOk  bool
	}{
		{"valid", func() []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, 42); return b }(), 42, true},
		{"too short", []byte{0x01, 0x02}, 0, false},
		{"empty", nil, 0, false},
		{"zero seq", make([]byte, 4), 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seq, ok := ParseUDPPacket(tt.data)
			if ok != tt.wantOk {
				t.Errorf("ParseUDPPacket() ok = %v, want %v", ok, tt.wantOk)
			}
			if seq != tt.wantSeq {
				t.Errorf("ParseUDPPacket() seq = %d, want %d", seq, tt.wantSeq)
			}
		})
	}
}

/* ── one late reply used to cost the whole probe ─────────────────────────── */

// scriptedEcho answers probe datagrams as its plan says and records when each sequence arrived.
// Every reply goes out on its own timer, so a held reply never holds the ones behind it the way a
// sleeping read loop would.
type scriptedEcho struct {
	port    int
	mu      sync.Mutex
	arrived map[uint32]time.Time
}

// startScriptedEcho serves plan(seq): one reply per returned delay, so nil drops the datagram and
// two delays duplicate the echo.
func startScriptedEcho(t *testing.T, plan func(seq uint32) []time.Duration) *scriptedEcho {
	t.Helper()
	lc := net.ListenConfig{}
	conn, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := &scriptedEcho{port: conn.LocalAddr().(*net.UDPAddr).Port, arrived: map[uint32]time.Time{}}
	var timers sync.WaitGroup
	served := make(chan struct{})
	go func() {
		defer close(served)
		buf := make([]byte, 1024)
		for {
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			seq, ok := ParseUDPPacket(buf[:n])
			if !ok {
				continue
			}
			e.mu.Lock()
			e.arrived[seq] = time.Now()
			e.mu.Unlock()
			for _, d := range plan(seq) {
				resp := binary.BigEndian.AppendUint32(nil, seq)
				timers.Add(1)
				time.AfterFunc(d, func() {
					defer timers.Done()
					_, _ = conn.WriteTo(resp, addr)
				})
			}
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-served // no timer is added after this
		timers.Wait()
	})
	return e
}

// arrivals returns when sequences 0..n-1 reached the echo; a zero time is a datagram that never did.
func (e *scriptedEcho) arrivals(n int) []time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]time.Time, n)
	for i := range out {
		out[i] = e.arrived[uint32(i)] //nolint:gosec // i < n, a handful of packets
	}
	return out
}

func udpDetails(t *testing.T, result model.CheckResult) *model.UDPDetails {
	t.Helper()
	d, ok := result.Details.(*model.UDPDetails)
	if !ok {
		t.Fatalf("details = %T, want *model.UDPDetails (error %q)", result.Details, result.Error)
	}
	return d
}

/*
 * A reply that misses the deadline is one lost packet, never more. The per-packet reader once let a
 * late reply desynchronise every read after it, so a pair where every datagram was delivered reported
 * 100% loss; the burst reads every sequence against one deadline, so the late one is all it costs.
 */
func TestUDPCheckerSurvivesOneLateReply(t *testing.T) {
	const probeTimeout, gap = 150 * time.Millisecond, 10 * time.Millisecond
	echo := startScriptedEcho(t, func(seq uint32) []time.Duration {
		if seq == 0 {
			return []time.Duration{probeTimeout + 5*gap + 100*time.Millisecond}
		}
		return []time.Duration{0}
	})

	d := udpDetails(t, NewUDPChecker(probeTimeout, gap, 5, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"}))
	if d.PacketsSent != 5 || d.PacketsRecv != 4 {
		t.Errorf("sent/received = %d/%d after ONE late reply, want 5/4 (loss %.2f)", d.PacketsSent, d.PacketsRecv, d.LossRatio)
	}
}

/* ── the burst: packetGap apart, one deadline ────────────────────────────── */

/*
 * Packets go out packetGap apart whatever the replies do. Waiting for each reply before the next send
 * made a slow path stretch the probe to packets x RTT, and a lossy one to packets x timeout, which at
 * a 1s deadline is the whole 5s interval. Each RTT is still measured against its own send time.
 *
 * The bounds are on the whole probe, not on single gaps, so a slot the scheduler delays cannot fail
 * the test: a paced burst cannot finish before its last slot plus the held echo, and a probe that
 * waits for every reply cannot finish before packets x RTT.
 */
func TestUDPCheckerSendsTheBurstWithoutWaitingForReplies(t *testing.T) {
	const rtt, gap, packets = 150 * time.Millisecond, 50 * time.Millisecond, 5
	echo := startScriptedEcho(t, func(uint32) []time.Duration { return []time.Duration{rtt} })

	start := time.Now()
	result := NewUDPChecker(time.Second, gap, packets, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"})
	elapsed := time.Since(start)
	d := udpDetails(t, result)
	if !result.Success || d.PacketsSent != packets || d.PacketsRecv != packets {
		t.Fatalf("sent/received = %d/%d (%s), want every packet answered", d.PacketsSent, d.PacketsRecv, result.Error)
	}

	if paced := (packets-1)*gap + rtt; elapsed < paced {
		t.Errorf("the probe ended after %v, before its last slot plus the held echo (%v): the burst was not paced", elapsed, paced)
	}
	if serial := packets * rtt; elapsed >= serial {
		t.Errorf("the probe ran %v, as long as waiting for each of %d replies in turn (%v)", elapsed, packets, serial)
	}
	at := echo.arrivals(packets)
	if span, serial := at[packets-1].Sub(at[0]), (packets-1)*rtt; span >= serial {
		t.Errorf("the burst took %v to reach the echo, as long as sending after each reply (%v)", span, serial)
	}
	// Timed from the burst's start instead, the mean would be rtt + 2 x gap.
	if d.MeanRTT < rtt || d.MeanRTT >= rtt+gap {
		t.Errorf("mean RTT = %v for echoes held %v, want each packet timed from its own send", d.MeanRTT, rtt)
	}
}

/*
 * Every probe dials its own socket and closes it, so an echo that misses one probe's deadline can
 * never be counted by the next probe of the pair, which reuses the same sequence numbers. A socket
 * kept across probes, or a local port pinned, would let probe 1's late echoes fill probe 2's burst
 * and report delivery on a pair that answers nothing in time.
 */
func TestUDPCheckerLateEchoesNeverReachTheNextProbe(t *testing.T) {
	const probeTimeout, gap, packets = 100 * time.Millisecond, 10 * time.Millisecond, 5
	// Probe 1 lasts about (packets-1) x gap + probeTimeout = 140ms; its echoes, held 200ms, come back
	// while probe 2 is running and after probe 2 sent the same sequences. Probe 2 gets no echo at all.
	const hold = 200 * time.Millisecond
	seen := 0 // only the echo's reader goroutine touches it
	echo := startScriptedEcho(t, func(uint32) []time.Duration {
		seen++
		if seen <= packets {
			return []time.Duration{hold}
		}
		return nil
	})
	c := NewUDPChecker(probeTimeout, gap, packets, echo.port)

	first := udpDetails(t, c.Check(context.Background(), Target{PodIP: "127.0.0.1"}))
	firstArrivals := echo.arrivals(packets)
	secondStart := time.Now()
	second := udpDetails(t, c.Check(context.Background(), Target{PodIP: "127.0.0.1"}))
	secondEnd := time.Now()

	if first.PacketsRecv != 0 {
		t.Errorf("probe 1 counted %d echoes held past its deadline", first.PacketsRecv)
	}
	if second.PacketsSent != packets || second.PacketsRecv != 0 {
		t.Errorf("probe 2 sent/received = %d/%d, want %d/0: it counted probe 1's late echoes", second.PacketsSent, second.PacketsRecv, packets)
	}
	// The scenario itself: probe 1's echoes went out while probe 2 was listening.
	for i, at := range firstArrivals {
		if back := at.Add(hold); back.Before(secondStart) || back.After(secondEnd) {
			t.Errorf("probe 1's echo %d went out at +%v of probe 2's [0, %v]: the test did not overlap the probes",
				i, back.Sub(secondStart), secondEnd.Sub(secondStart))
		}
	}
}

/*
 * A cancelled context ends the probe at once, wherever it is: a shutdown or a reload stopping the
 * loop must not wait out the burst's deadline, which with the defaults is longer than a second. The
 * result is "context cancelled" with no details, as before, so nothing counts it as a measurement.
 */
func TestUDPCheckerCancelEndsTheProbePromptly(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		probeTimeout, gap     time.Duration
		cancelAfter, wouldRun time.Duration
	}{
		// The burst is out and the probe waits for echoes that never come.
		{"waiting for echoes", 2 * time.Second, 10 * time.Millisecond, 150 * time.Millisecond, 2040 * time.Millisecond},
		// Between two send slots.
		{"between sends", 100 * time.Millisecond, time.Second, 150 * time.Millisecond, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			echo := startScriptedEcho(t, func(uint32) []time.Duration { return nil })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timer := time.AfterFunc(tc.cancelAfter, cancel)
			defer timer.Stop()

			start := time.Now()
			result := NewUDPChecker(tc.probeTimeout, tc.gap, 5, echo.port).Check(ctx, Target{PodIP: "127.0.0.1"})
			elapsed := time.Since(start)

			if limit := tc.cancelAfter + 200*time.Millisecond; elapsed > limit {
				t.Errorf("the probe returned %v after start, cancelled at %v: it ran on toward %v uncancelled",
					elapsed, tc.cancelAfter, tc.wouldRun)
			}
			if result.Error != "context cancelled" || result.Details != nil || result.Success {
				t.Errorf("result = success %v, error %q, details %v; want a cancelled probe with no details",
					result.Success, result.Error, result.Details)
			}
		})
	}
}

/*
 * The deadline runs from the last send slot, so every packet of the burst has at least probeTimeout
 * to come back. Counted from the first send, the last packets would get probeTimeout minus their
 * place in the burst, and a long burst would read as loss on a path that delivers everything.
 */
func TestUDPCheckerEveryPacketGetsTheFullDeadline(t *testing.T) {
	const probeTimeout, gap, packets = 150 * time.Millisecond, 50 * time.Millisecond, 5
	// Each echo is held 100ms: inside its own probeTimeout, but past probeTimeout from the first send
	// for every packet after the first.
	echo := startScriptedEcho(t, func(uint32) []time.Duration { return []time.Duration{100 * time.Millisecond} })

	d := udpDetails(t, NewUDPChecker(probeTimeout, gap, packets, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"}))
	if d.PacketsSent != packets || d.PacketsRecv != packets {
		t.Errorf("sent/received = %d/%d with every echo %v inside its probeTimeout %v, want %d/%d",
			d.PacketsSent, d.PacketsRecv, 100*time.Millisecond, probeTimeout, packets, packets)
	}
}

/*
 * A peer that answers nothing costs one deadline, not one per packet: the probe is over by
 * probeTimeout + packets x packetGap at the latest, which is what config validation budgets against
 * the interval.
 */
func TestUDPCheckerBurstHasOneDeadline(t *testing.T) {
	const probeTimeout, gap, packets = 200 * time.Millisecond, 20 * time.Millisecond, 5
	echo := startScriptedEcho(t, func(uint32) []time.Duration { return nil })

	start := time.Now()
	result := NewUDPChecker(probeTimeout, gap, packets, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"})
	elapsed := time.Since(start)

	d := udpDetails(t, result)
	if result.Success || d.PacketsSent != packets || d.PacketsRecv != 0 || d.LossRatio != 1 {
		t.Errorf("sent/received/loss = %d/%d/%.2f success=%v, want %d/0/1.00 and a failure",
			d.PacketsSent, d.PacketsRecv, d.LossRatio, result.Success, packets)
	}
	if limit := probeTimeout + packets*gap + 150*time.Millisecond; elapsed > limit {
		t.Errorf("a silent peer held the probe %v, want at most probeTimeout + packets x gap (%v, with slack %v)",
			elapsed, probeTimeout+packets*gap, limit)
	}
	if elapsed < probeTimeout {
		t.Errorf("the probe gave up after %v, before its %v deadline", elapsed, probeTimeout)
	}
}

// An echo that comes back after the deadline is a loss, and the probe does not wait for it.
func TestUDPCheckerRepliesAfterTheDeadlineAreLost(t *testing.T) {
	const probeTimeout, gap, packets = 150 * time.Millisecond, 20 * time.Millisecond, 5
	late := probeTimeout + packets*gap + 200*time.Millisecond
	echo := startScriptedEcho(t, func(seq uint32) []time.Duration {
		if seq >= 3 {
			return []time.Duration{late}
		}
		return []time.Duration{0}
	})

	start := time.Now()
	result := NewUDPChecker(probeTimeout, gap, packets, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"})
	elapsed := time.Since(start)

	d := udpDetails(t, result)
	if d.PacketsSent != packets || d.PacketsRecv != 3 {
		t.Errorf("sent/received = %d/%d, want %d/3: the two echoes after the deadline are losses", d.PacketsSent, d.PacketsRecv, packets)
	}
	if d.LossRatio < 0.39 || d.LossRatio > 0.41 {
		t.Errorf("loss = %.2f, want 0.40", d.LossRatio)
	}
	if elapsed >= late {
		t.Errorf("the probe ran %v, waiting for echoes due after its deadline", elapsed)
	}
}

// Echoes that come back out of order are all counted: the burst has no "current" packet to match.
func TestUDPCheckerCountsAReorderedBurst(t *testing.T) {
	const gap, packets = 10 * time.Millisecond, 5
	// Later sequences answer sooner, so the echoes arrive in reverse order.
	echo := startScriptedEcho(t, func(seq uint32) []time.Duration {
		return []time.Duration{time.Duration(packets-int(seq)) * 40 * time.Millisecond}
	})

	result := NewUDPChecker(500*time.Millisecond, gap, packets, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"})
	d := udpDetails(t, result)
	if d.PacketsRecv != packets || d.LossRatio != 0 {
		t.Errorf("received %d of %d reordered echoes (loss %.2f), want all of them", d.PacketsRecv, d.PacketsSent, d.LossRatio)
	}
}

// A duplicated echo is one delivery: counting it twice would read more than 100% delivered and hide
// a real loss elsewhere in the burst.
func TestUDPCheckerCountsADuplicatedEchoOnce(t *testing.T) {
	echo := startScriptedEcho(t, func(seq uint32) []time.Duration {
		switch seq {
		case 4:
			return nil
		case 0:
			return []time.Duration{0, time.Millisecond, 2 * time.Millisecond}
		default:
			return []time.Duration{0}
		}
	})

	d := udpDetails(t, NewUDPChecker(300*time.Millisecond, 5*time.Millisecond, 5, echo.port).Check(context.Background(), Target{PodIP: "127.0.0.1"}))
	if d.PacketsSent != 5 || d.PacketsRecv != 4 {
		t.Errorf("sent/received = %d/%d with packet 0 echoed three times and packet 4 lost, want 5/4", d.PacketsSent, d.PacketsRecv)
	}
}

/* ── a peer is probed on the port IT reported, not on ours ───────────────── */

// deadUDPPort reserves a loopback UDP port and releases it, so nothing answers there.
func deadUDPPort(t *testing.T) int {
	t.Helper()
	lc := net.ListenConfig{}
	conn, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

/*
Per-agent ports (2.4.0): Target.UDPPort is the echo port the PEER reported at registration, and it
wins over the checker's own configured port. Before this every agent dialled its OWN grpcPort on
every peer, which is why the whole fleet had to share one port set. A peer that reported nothing
(older than 2.4.0) still gets the checker's own port: that is the contract it assumes.
*/
func TestUDPCheckerDialsThePeerReportedPort(t *testing.T) {
	echoPort, cleanup := startUDPEchoServer(t)
	defer cleanup()
	dead := deadUDPPort(t)

	tests := []struct {
		name        string
		ownPort     int
		targetPort  int
		wantSuccess bool
	}{
		{"reported port wins over a dead own port", dead, echoPort, true},
		{"zero falls back to the own port", echoPort, 0, true},
		{"reported dead port loses even though the own port answers", echoPort, dead, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := NewUDPChecker(200*time.Millisecond, 0, 3, tc.ownPort)
			result := c.Check(context.Background(), Target{PodIP: "127.0.0.1", UDPPort: tc.targetPort})
			if result.Success != tc.wantSuccess {
				t.Fatalf("success = %v, want %v (own port %d, target UDPPort %d, echo on %d): %s",
					result.Success, tc.wantSuccess, tc.ownPort, tc.targetPort, echoPort, result.Error)
			}
		})
	}
}
