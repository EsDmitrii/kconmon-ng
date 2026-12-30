package uplink

import (
	"context"
	"errors"
	"net/netip"
	"syscall"
	"testing"
	"time"
)

var shape = burstShape{packets: 10, gap: 20 * time.Millisecond, timeout: time.Second}

func TestBurstAccounting(t *testing.T) {
	dst := netip.MustParseAddr("213.133.96.127")
	for _, tc := range []struct {
		name     string
		rtt      func(int) (time.Duration, bool)
		dup      map[int]bool
		sendErr  map[int]error
		sendLag  map[int]time.Duration
		readLag  time.Duration
		sent     int
		received int
		late     bool
	}{
		{name: "all answered", rtt: allAnswer(10 * time.Millisecond), sent: 10, received: 10},
		{name: "three lost", rtt: lose(0, 4, 9), sent: 10, received: 7},
		// The last echo leaves at 180ms, the deadline is 1.18s: an answer at 1.2s is lost.
		{name: "reply past the deadline is lost", rtt: func(seq int) (time.Duration, bool) {
			if seq == 9 {
				return 1020 * time.Millisecond, true
			}
			return 10 * time.Millisecond, true
		}, sent: 10, received: 9},
		{name: "reply at the deadline counts", rtt: func(seq int) (time.Duration, bool) {
			if seq == 9 {
				return time.Second, true
			}
			return 10 * time.Millisecond, true
		}, sent: 10, received: 10},
		{name: "a duplicate counts once", rtt: lose(3), dup: map[int]bool{1: true, 2: true}, sent: 10, received: 9},
		{name: "a refused send is sent and lost", rtt: allAnswer(time.Millisecond),
			sendErr: map[int]error{5: syscall.ENETUNREACH}, sent: 10, received: 9},
		// 5 gaps is 100ms: a slip of exactly that still counts, more drops the burst.
		{name: "send slipped 100ms counts", rtt: allAnswer(time.Millisecond),
			sendLag: map[int]time.Duration{3: 100 * time.Millisecond}, sent: 10, received: 10},
		{name: "send slipped past 5 gaps is late", rtt: allAnswer(time.Millisecond),
			sendLag: map[int]time.Duration{3: 101 * time.Millisecond}, sent: 10, received: 10, late: true},
		{name: "reply wait slipped past 5 gaps is late", rtt: lose(9),
			readLag: 150 * time.Millisecond, sent: 10, received: 9, late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newFakeClock()
			clk.sendLag = tc.sendLag
			clk.readLag = tc.readLag
			p := &fakePath{clk: clk, rtt: tc.rtt, dup: tc.dup, sendErr: tc.sendErr}
			res, err := runBurst(context.Background(), p.open, clk, dst, shape)
			if err != nil {
				t.Fatal(err)
			}
			if res.sent != tc.sent || res.received != tc.received || res.late != tc.late {
				t.Fatalf("got sent %d received %d late %v, want %d %d %v",
					res.sent, res.received, res.late, tc.sent, tc.received, tc.late)
			}
			if p.opened != 1 {
				t.Fatalf("opened %d sockets, want one per burst", p.opened)
			}
		})
	}
}

func TestBurstOpensAFreshSocketEachTime(t *testing.T) {
	clk := newFakeClock()
	p := &fakePath{clk: clk, rtt: allAnswer(time.Millisecond)}
	dst := netip.MustParseAddr("192.0.2.10")
	for range 3 {
		if _, err := runBurst(context.Background(), p.open, clk, dst, shape); err != nil {
			t.Fatal(err)
		}
	}
	if p.opened != 3 {
		t.Fatalf("opened %d sockets for 3 bursts", p.opened)
	}
}

func TestBurstOpenErrorAndCancel(t *testing.T) {
	clk := newFakeClock()
	p := &fakePath{clk: clk, rtt: allAnswer(time.Millisecond), openErr: syscall.EACCES}
	if _, err := runBurst(context.Background(), p.open, clk, netip.MustParseAddr("192.0.2.1"), shape); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("got %v, want EACCES", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.openErr = nil
	if _, err := runBurst(ctx, p.open, clk, netip.MustParseAddr("192.0.2.1"), shape); !errors.Is(err, errBurstCancelled) {
		t.Fatalf("got %v, want a cancelled burst", err)
	}
}
