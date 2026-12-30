package checker

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Every peer checker on the scheduler's fan-out says how long its probe can run.
var (
	_ PeerChecker = (*TCPChecker)(nil)
	_ PeerChecker = (*UDPChecker)(nil)
	_ PeerChecker = (*ICMPChecker)(nil)
	_ PeerChecker = (*PMTUChecker)(nil)
)

func TestMaxProbeDuration(t *testing.T) {
	tests := []struct {
		name string
		c    PeerChecker
		want time.Duration
	}{
		// One deadline for the connect and /readyz together.
		{"tcp", NewTCPChecker(3 * time.Second), 3 * time.Second},
		// 4 gaps of pacing before the last packet, then the burst's deadline.
		{"udp defaults", NewUDPChecker(time.Second, 20*time.Millisecond, 5, 0), 1080 * time.Millisecond},
		{"udp single packet", NewUDPChecker(500*time.Millisecond, 20*time.Millisecond, 1, 0), 500 * time.Millisecond},
		{"icmp", NewICMPChecker(time.Second), time.Second},
		// A black-holed path searches until half the interval.
		{"pmtu defaults", NewPMTUChecker(500*time.Millisecond, time.Minute, 0, 0), 30 * time.Second},
		// The base and full-size attempts go out before the budget is looked at.
		{"pmtu budget under the first attempts", NewPMTUChecker(time.Second, 6*time.Second, 0, 0), 4 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.c.MaxProbeDuration(); got != tt.want {
				t.Fatalf("MaxProbeDuration() = %v, want %v", got, tt.want)
			}
		})
	}
}

// echoCostPath charges the search's clock a full timeout for a datagram that did not come back and
// rtt for one that did, as a real socket does.
type echoCostPath struct {
	pmtuPath
	clock *time.Duration
	rtt   time.Duration
}

func (p *echoCostPath) Send(size int, timeout time.Duration) error {
	err := p.pmtuPath.Send(size, timeout)
	if errors.Is(err, errPMTULost) {
		*p.clock += timeout
	} else {
		*p.clock += p.rtt
	}
	return err
}

// The pmtu ceiling is a bound, not an estimate: whatever the path does and however the interval
// compares with the timeout, a search ends by what MaxProbeDuration reports.
func TestPMTUSearchEndsByItsReportedCeiling(t *testing.T) {
	const timeout = 100 * time.Millisecond
	paths := map[string]func() pmtuPath{
		"black hole":           func() pmtuPath { return &fakePMTUPath{passUpTo: 1400} },
		"down":                 func() pmtuPath { return &fakePMTUPath{down: true} },
		"base lost once":       func() pmtuPath { return &fakePMTUPath{passUpTo: 1400, drops: map[int]int{pmtuBaseSize: 1}} },
		"lossy healthy":        func() pmtuPath { return &fakePMTUPath{passUpTo: 1500, drops: map[int]int{1500: 2, 1141: 1}} },
		"black hole near base": func() pmtuPath { return &fakePMTUPath{passUpTo: 80} },
	}
	for name, mk := range paths {
		for _, rtt := range []time.Duration{0, timeout - time.Millisecond} {
			for budget := 50 * time.Millisecond; budget <= 2*time.Second; budget += 50 * time.Millisecond {
				c := NewPMTUChecker(timeout, 2*budget, 0, 0)
				var clock time.Duration
				start := time.Unix(0, 0)
				s := pmtuSearch{
					ctx: context.Background(), path: &echoCostPath{pmtuPath: mk(), clock: &clock, rtt: rtt}, probeMTU: 1500,
					timeout: timeout, deadline: start.Add(pmtuSearchBudget(c.interval)), now: func() time.Time { return start.Add(clock) },
				}
				d := s.run()
				if ceiling := c.MaxProbeDuration(); clock > ceiling {
					t.Errorf("%s, rtt %v, budget %v: the search ran %v, past the reported ceiling %v (%+v)",
						name, rtt, budget, clock, ceiling, d)
				}
			}
		}
	}
}
