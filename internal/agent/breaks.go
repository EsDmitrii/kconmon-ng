package agent

import (
	"sync"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
)

/*
breakTracker measures, at the source, how long this agent loses most of its peers at once. The rules
see a break only through scrapes, where a 20s CNI restart and a 30s stall shifted by one scrape look
the same; the agent sees every round.

A round of the deciding checker (tcp, or icmp while tcp is off) is broken when more than half of the
peers it probed failed it and, while both are on, also failed their latest icmp probe: the pair
verdict's rule (tcp and icmp both fail), taken at the source. The icmp result is the latest one, so a
break that starts between a tcp and an icmp round loses at most its first round. Rounds the scheduler
could not run are broken too: a gap of more than two intervals between two completed rounds holds
gap/interval - 1 of them, which is how a process stall becomes a break.

A break is a run of broken rounds. Both counters rise when it ends, long only for a run of minRounds
or more: a rule reads the two over one window around the end of the break, and a count taken at the
fifth round of a ten-minute break would be out of that window by then.
*/
type breakTracker struct {
	mu        sync.Mutex
	minRounds int
	breaks    prometheus.Counter
	long      prometheus.Counter
	// icmpFailed is the latest icmp round's failed peers, read while tcp decides.
	icmpFailed map[string]bool
	// last is when the deciding checker last completed a round, zero before the first; lastCheck and
	// lastInterval are that round's checker and interval.
	last         time.Time
	lastCheck    model.CheckType
	lastInterval time.Duration
	// run is the length in rounds of the break in progress, 0 outside one.
	run int
	// onBroken hears every broken round (the episode trace trigger); nil hears nothing. Called with
	// the tracker's lock held, so it must not call back into the tracker.
	onBroken func()
}

// peerRound is one completed round of a peer checker: ok holds, for every peer the round delivered a
// result for, whether the probe succeeded. tcpOn and icmpOn are the checkers scheduled at the time.
type peerRound struct {
	check         model.CheckType
	interval      time.Duration
	done          time.Time
	ok            map[string]bool
	tcpOn, icmpOn bool
}

// newBreakTracker creates both counters of node at zero, so increase() sees the first break.
func newBreakTracker(m *metrics.PrometheusMetrics, node string, minRounds int) *breakTracker {
	return &breakTracker{
		minRounds: max(minRounds, 1),
		breaks:    m.AgentPeerBreaks.WithLabelValues(node),
		long:      m.AgentPeerBreaksLong.WithLabelValues(node),
	}
}

func (b *breakTracker) round(r *peerRound) {
	b.mu.Lock()
	defer b.mu.Unlock()

	decider := model.CheckTCP
	if !r.tcpOn {
		decider = model.CheckICMP
	}
	if r.check == model.CheckICMP && decider == model.CheckTCP {
		b.icmpFailed = make(map[string]bool, len(r.ok))
		for peer, ok := range r.ok {
			if !ok {
				b.icmpFailed[peer] = true
			}
		}
		return
	}
	if r.check != decider || (!r.tcpOn && !r.icmpOn) {
		return
	}

	// A reload that changed the deciding checker or its interval starts the gap over: the gap since the
	// old cadence's last round is no count of rounds missed on the new one.
	if !b.last.IsZero() && r.interval > 0 && r.check == b.lastCheck && r.interval == b.lastInterval {
		if gap := r.done.Sub(b.last); gap > 2*r.interval {
			b.run += int(gap/r.interval) - 1
		}
	}
	b.last, b.lastCheck, b.lastInterval = r.done, r.check, r.interval

	failed := 0
	for peer, ok := range r.ok {
		if !ok && (decider == model.CheckICMP || !r.icmpOn || b.icmpFailed[peer]) {
			failed++
		}
	}
	if 2*failed > len(r.ok) {
		b.run++
		if b.onBroken != nil {
			b.onBroken()
		}
		return
	}
	if b.run > 0 {
		b.breaks.Inc()
		if b.run >= b.minRounds {
			b.long.Inc()
		}
		b.run = 0
	}
}
