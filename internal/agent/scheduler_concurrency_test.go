package agent

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// slowChecker stands in for a probe waiting out its timeout against a dead
// peer: every Check blocks for delay before returning.
type slowChecker struct {
	name  model.CheckType
	delay time.Duration
	fail  bool
}

func (c *slowChecker) Name() model.CheckType { return c.name }

func (c *slowChecker) MaxProbeDuration() time.Duration { return c.delay }

func (c *slowChecker) Check(ctx context.Context, target checker.Target) model.CheckResult {
	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
	}
	return model.CheckResult{
		Type:        c.name,
		Success:     !c.fail,
		Destination: target.NodeName,
		Timestamp:   time.Now(),
	}
}

func makePeers(n int) []checker.Target {
	peers := make([]checker.Target, n)
	for i := range peers {
		peers[i] = checker.Target{
			AgentID:  fmt.Sprintf("peer-%d", i),
			NodeName: fmt.Sprintf("node-%d", i),
			PodIP:    fmt.Sprintf("10.0.%d.%d", i/250, i%250+2),
			Port:     8080,
		}
	}
	return peers
}

/*
M9-1 reproduction: a round must not pay each dead peer's timeout SERIALLY.

10 peers that each take 200ms (a scaled-down stand-in for a 1s probe timeout)
cost 2s when probed one after another — with the default 5s interval, a real
100-node partition costs 100s per round and the cadence collapses exactly when
the fleet must keep measuring. Concurrent probing keeps the round near one
probe's duration.
*/
func TestPeerRoundIsNotSerial(t *testing.T) {
	const peerCount = 10
	const probeDelay = 200 * time.Millisecond

	var results atomic.Int64
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, func(model.CheckResult) {
		results.Add(1)
	})
	sc := &slowChecker{name: model.CheckTCP, delay: probeDelay}
	s.AddChecker(sc, SchedulerConfig{Interval: 5 * time.Second})
	s.UpdatePeers(makePeers(peerCount))

	start := time.Now()
	s.runCheckerOnce(context.Background(), sc)
	elapsed := time.Since(start)

	if got := results.Load(); got != peerCount {
		t.Fatalf("expected %d results from one round, got %d", peerCount, got)
	}
	// Half of the serial wall clock is a generous bound: the concurrent round
	// takes ~one probeDelay, the serial one takes peerCount of them.
	serial := time.Duration(peerCount) * probeDelay
	if elapsed >= serial/2 {
		t.Fatalf("round over %d slow peers took %v — serial probing (serial would be %v); a dead-peer partition collapses the cadence", peerCount, elapsed, serial)
	}
}

// M9-1: the fan-out is bounded, not one goroutine per peer. 1000 lost peers at the 3s TCP timeout
// ask for 1000 workers; the round holds exactly maxPeerProbeWorkers in flight, wave after wave.
func TestPeerRoundConcurrencyIsBounded(t *testing.T) {
	const peerCount = 1000
	probeMax := checker.NewTCPChecker(3 * time.Second).MaxProbeDuration()

	v := newVirtualProbes(model.CheckTCP, probeMax, func(string) time.Duration { return probeMax })
	s := NewScheduler(checker.Target{AgentID: "self", NodeName: "self-node"}, func(model.CheckResult) {})
	cfg := SchedulerConfig{Interval: 5 * time.Second}
	s.AddChecker(v, cfg)
	s.UpdatePeers(makePeers(peerCount))

	round := runVirtualRound(t, s, v, cfg, maxPeerProbeWorkers)

	if got := v.peak(); got != maxPeerProbeWorkers {
		t.Fatalf("%d probes in flight at most, want the cap %d", got, maxPeerProbeWorkers)
	}
	if want := time.Duration((peerCount+maxPeerProbeWorkers-1)/maxPeerProbeWorkers) * probeMax; round != want {
		t.Fatalf("round took %v, want %v: whole waves of the timeout", round, want)
	}
}

func waitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
