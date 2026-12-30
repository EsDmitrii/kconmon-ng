package checker

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestMTRCheckerTryAcquire(t *testing.T) {
	c := NewMTRChecker(30, 1*time.Second, 5*time.Second)

	// First call: should succeed and record the time.
	if !c.TryAcquire("node-1", "node-2") {
		t.Error("expected TryAcquire=true on first call")
	}

	// Immediate second call: cooldown not elapsed.
	if c.TryAcquire("node-1", "node-2") {
		t.Error("expected TryAcquire=false within cooldown")
	}

	// Different destination: independent cooldown, should succeed.
	if !c.TryAcquire("node-1", "node-3") {
		t.Error("expected TryAcquire=true for different pair")
	}
}

func TestMTRCheckerTryAcquireCooldownExpired(t *testing.T) {
	c := NewMTRChecker(30, 1*time.Second, 100*time.Millisecond)

	// Seed an old entry so the cooldown is already expired.
	c.mu.Lock()
	c.lastRun["node-1->node-2"] = time.Now().Add(-200 * time.Millisecond)
	c.mu.Unlock()

	if !c.TryAcquire("node-1", "node-2") {
		t.Error("expected TryAcquire=true after cooldown expired")
	}
}

func TestMTRCheckerTryAcquireAtomicRecord(t *testing.T) {
	c := NewMTRChecker(30, 1*time.Second, 1*time.Second)

	// TryAcquire must record the run so that a subsequent ShouldRun-like
	// check immediately blocks without a separate MarkRun step.
	if !c.TryAcquire("src", "dst") {
		t.Fatal("expected first TryAcquire=true")
	}

	c.mu.Lock()
	_, recorded := c.lastRun["src->dst"]
	c.mu.Unlock()

	if !recorded {
		t.Error("TryAcquire must record the key atomically")
	}
}

func TestMTRCheckerExpiredEntriesPurged(t *testing.T) {
	c := NewMTRChecker(30, 1*time.Second, 100*time.Millisecond)

	// Seed several expired entries directly.
	c.mu.Lock()
	for i := range 5 {
		key := fmt.Sprintf("node-%d->node-x", i)
		c.lastRun[key] = time.Now().Add(-200 * time.Millisecond)
	}
	c.mu.Unlock()

	// TryAcquire for a new pair triggers cleanup of the expired entries.
	if !c.TryAcquire("node-new", "node-x") {
		t.Fatal("expected TryAcquire=true for new pair")
	}

	c.mu.Lock()
	remaining := len(c.lastRun)
	c.mu.Unlock()

	// Only the newly recorded entry should remain.
	if remaining != 1 {
		t.Errorf("expected 1 entry after purge, got %d", remaining)
	}
}

// MTR was the ONE checker that never filled CheckResult.Duration, so every
// successful trace persisted durationNs 0 while a FAILED one showed 2-3ms --
// the console's own wall clock, filled in by the runner's error branch. A run
// where the failures are the only rows with a duration is backwards.
func TestMTRCheckerFillsDurationOnEveryPath(t *testing.T) {
	c := NewMTRChecker(30, 1*time.Second, 0)

	// The invalid-IP path returns before any packet is sent and is the one
	// failure this test can produce without a network.
	got := c.Check(t.Context(), Target{PodIP: "not-an-ip", NodeName: "node-b"})
	if got.Success {
		t.Fatalf("Check(invalid IP) succeeded, want a failure: %+v", got)
	}
	if got.Duration <= 0 {
		t.Errorf("Duration = %s, want the time actually spent (> 0)", got.Duration)
	}
}

// The engine's hops map onto the result's: a silent hop is "*" at loss 1 with no RTT, an answering
// one carries mtr's Avg as RTT and the rest of its columns.
func TestMTRHopsFromTheEngine(t *testing.T) {
	in := []model.TraceHop{
		{Number: 1, Address: "192.0.2.1", Others: []string{"192.0.2.2"}, Sent: 10, Received: 9, LossRatio: 0.1,
			Last: 3 * time.Millisecond, Avg: 2 * time.Millisecond, Best: time.Millisecond, Worst: 4 * time.Millisecond,
			StDev: time.Millisecond},
		{Number: 2, Sent: 10, LossRatio: 1},
	}
	got := mtrHops(t.Context(), in)
	want := []model.MTRHop{
		{Number: 1, IP: "192.0.2.1", RTT: 2 * time.Millisecond, LossRatio: 0.1, Sent: 10, Received: 9,
			Last: 3 * time.Millisecond, Best: time.Millisecond, Worst: 4 * time.Millisecond, StDev: time.Millisecond,
			Others: []string{"192.0.2.2"}},
		{Number: 2, IP: "*", LossRatio: 1, Sent: 10},
	}
	for i := range want {
		got[i].Hostname = "" // whatever this host's resolver says about a documentation address
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("hop %d = %+v, want %+v", i+1, got[i], want[i])
		}
	}
}

/* ── a trace against a real destination ──────────────────────────────────── */

/*
 * The end-to-end shape, on loopback, where the destination answers at TTL 1. It pins the three
 * things a rewrite of this function got wrong at once: the write must reach the socket at all (a raw
 * conn takes *net.IPAddr and returns EINVAL for a *net.UDPAddr, so every probe silently failed and
 * the trace came back empty AND successful), the destination must END the trace (a `break` inside
 * the switch left the loop running to maxHops, appending the same hop twice per TTL), and the reply
 * must be recognised on whichever socket the process could open.
 */
func TestTracerouteReachesLoopbackAndStops(t *testing.T) {
	c := NewMTRChecker(8, 2*time.Second, time.Minute)
	c.cycles, c.interval = 2, 100*time.Millisecond

	result := c.Check(context.Background(), Target{PodIP: "127.0.0.1", NodeName: "self"})
	details, ok := result.Details.(*model.MTRDetails)
	if !ok {
		// No error-queue socket here (not Linux): the trace cannot be exercised, and saying so is
		// better than a test that passes by accident.
		t.Skipf("no usable trace socket in this environment: %s", result.Error)
	}
	hops := details.Hops

	if len(hops) == 0 {
		t.Fatal("traceroute to loopback returned NO hops — every probe failed to send")
	}
	/* The destination ANSWERED, and the tracer has to say so: a trace that ran out of TTLs in
	   silence used to be indistinguishable from this one, and every caller called both a success. */
	if !details.Reached || !result.Success {
		t.Errorf("traceroute to loopback reports the destination was not reached: %s", result.Error)
	}
	if len(hops) > 4 {
		t.Errorf("traceroute to loopback returned %d hops, want it to stop at the destination", len(hops))
	}
	last := hops[len(hops)-1]
	if last.IP != "127.0.0.1" {
		t.Errorf("last hop = %q, want the destination 127.0.0.1 (hops: %+v)", last.IP, hops)
	}
	if last.LossRatio != 0 || last.RTT <= 0 || last.Sent != 2 {
		t.Errorf("the destination hop reads as silent or short of cycles: %+v", last)
	}
	if details.Mode == "" || details.Cycles != 2 {
		t.Errorf("mode %q cycles %d, want the socket's mode and 2 cycles", details.Mode, details.Cycles)
	}
	// No hop is repeated: that was the `break`-inside-the-switch defect.
	seen := map[int]bool{}
	for _, h := range hops {
		if seen[h.Number] {
			t.Fatalf("hop number %d appears twice: %+v", h.Number, hops)
		}
		seen[h.Number] = true
	}
}

/* ── QA round 5: a trace that reached nothing is not a measurement ────────── */

/*
 * The destination is what makes a trace a trace. Before this, traceroute returned (hops, nil) the
 * moment ONE probe had been written — no matter what came back — and Check set Success=true on that
 * alone. A trace into a black hole came back as maxHops silent entries, `success: true`, a run in
 * status `succeeded` with pairOk 1, and kconmon_ng_mtr_hops publishing 30 as the length of a
 * two-hop pod-to-pod path. MTR fires when a pair is ALREADY failing, so the one measurement taken
 * during an incident was the one that claimed everything was fine.
 */
func TestMTRUnreachedDestinationIsNotSuccess(t *testing.T) {
	// 3 TTLs, one cycle, 150 ms per probe: about a second; 192.0.2.1 is TEST-NET-1 (RFC 5737)
	// and answers nothing anywhere.
	c := NewMTRChecker(3, 150*time.Millisecond, time.Minute)
	c.cycles = 1

	// A VPN or lab route can answer TEST-NET-1; then this host cannot stage an unreached destination.
	if ping := NewICMPChecker(300*time.Millisecond).Check(context.Background(), Target{PodIP: "192.0.2.1"}); ping.Success {
		t.Skip("192.0.2.1 (TEST-NET-1) answers an echo request on this host; the unreached case cannot be staged here")
	}

	result := c.Check(context.Background(), Target{PodIP: "192.0.2.1", NodeName: "nowhere"})
	if result.Error != "" && result.Details == nil {
		t.Skipf("no usable trace socket in this environment: %s", result.Error)
	}

	if result.Success {
		t.Error("a trace whose destination never answered is reported as a successful measurement")
	}
	if result.Error == "" {
		t.Error("an unreached destination carries no error text, so nothing downstream can say why")
	}
	details, ok := result.Details.(*model.MTRDetails)
	if !ok {
		t.Fatalf("details are %T, want *model.MTRDetails", result.Details)
	}
	if details.Reached {
		t.Error("Reached is true for a destination that never answered")
	}
}

func TestLastAnsweringHop(t *testing.T) {
	if got := lastAnsweringHop(nil); got != "no hop answered" {
		t.Errorf("empty trace = %q", got)
	}
	if got := lastAnsweringHop([]model.MTRHop{{Number: 1, IP: "*"}, {Number: 2, IP: "*"}}); got != "no hop answered" {
		t.Errorf("all-silent trace = %q", got)
	}
	hops := []model.MTRHop{{Number: 1, IP: "10.0.0.1"}, {Number: 2, IP: "10.0.0.2"}, {Number: 3, IP: "*"}}
	if got := lastAnsweringHop(hops); got != "last reply from 10.0.0.2 at hop 2" {
		t.Errorf("last answering hop = %q", got)
	}
}
