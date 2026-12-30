package agent

import (
	"context"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
)

// Test entry points over the scheduler's live API: production swaps peers with ReplacePeers, runs
// rounds with runRound.

func (s *Scheduler) UpdatePeers(peers []checker.Target) {
	s.ReplacePeers(peers, nil)
}

func (s *Scheduler) runCheckerOnce(ctx context.Context, c checker.PeerChecker) {
	s.runRound(ctx, PeerSchedule(c, s.configFor(c.Name())), &fanoutWarning{})
}
