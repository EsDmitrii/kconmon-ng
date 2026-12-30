package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// The agent's ring of episode traces (uplink card 4.4 point 1): the last 32 reports, none older
// than a day.
const (
	traceRingSize   = 32
	traceRingMaxAge = 24 * time.Hour
)

// Delivery backoff: a cut node retries quickly at first, then every half minute until it is back.
const (
	traceDeliverMinWait = time.Second
	traceDeliverMaxWait = 30 * time.Second
)

// traceSender delivers one report to the controller; nil error is the ACK.
type traceSender interface {
	ReportTrace(ctx context.Context, rep *model.TraceReport) error
}

type ringEntry struct {
	rep model.TraceReport
	// done is set by the controller's ACK, or by an answer that retrying cannot change (an older
	// controller without ReportTrace); a reconnect clears it so a new leader gets the ring again.
	done bool
}

// traceRing holds the agent's recent reports and delivers each until the controller ACKs it.
type traceRing struct {
	mu         sync.Mutex
	now        func() time.Time
	entries    []ringEntry // oldest first
	kick       chan struct{}
	generation uint64 // a reconnect invalidates outstanding ACKs
}

func newTraceRing() *traceRing {
	return &traceRing{now: time.Now, kick: make(chan struct{}, 1)}
}

func (r *traceRing) wake() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// add keeps rep and wakes the delivery.
func (r *traceRing) add(rep *model.TraceReport) {
	r.mu.Lock()
	r.entries = append(r.entries, ringEntry{rep: *rep})
	r.pruneLocked()
	r.mu.Unlock()
	r.wake()
}

func (r *traceRing) pruneLocked() {
	now := r.now()
	keep := r.entries[:0]
	for i := range r.entries {
		if now.Sub(r.entries[i].rep.End) < traceRingMaxAge {
			keep = append(keep, r.entries[i])
		}
	}
	if len(keep) > traceRingSize {
		keep = keep[len(keep)-traceRingSize:]
	}
	r.entries = keep
}

// resendAll marks every report undelivered: after a reconnect the leader may be another replica
// that has never seen them. The controller stores reports by id, so a repeat is harmless.
func (r *traceRing) resendAll() {
	r.mu.Lock()
	r.generation++
	for i := range r.entries {
		r.entries[i].done = false
	}
	r.mu.Unlock()
	r.wake()
}

// reports returns a copy of the ring, oldest first.
func (r *traceRing) reports() []model.TraceReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	out := make([]model.TraceReport, len(r.entries))
	for i := range r.entries {
		out[i] = r.entries[i].rep
	}
	return out
}

// deliver sends every undelivered report, oldest first, and stops at the first failure that a retry
// can fix. It reports whether nothing is left to send.
func (r *traceRing) deliver(ctx context.Context, s traceSender) bool {
	for {
		r.mu.Lock()
		r.pruneLocked()
		idx := -1
		for i := range r.entries {
			if !r.entries[i].done {
				idx = i
				break
			}
		}
		if idx < 0 {
			r.mu.Unlock()
			return true
		}
		generation := r.generation
		rep := r.entries[idx].rep
		r.mu.Unlock()

		err := s.ReportTrace(ctx, &rep)
		if err != nil {
			if code := status.Code(err); code != codes.Unimplemented && code != codes.InvalidArgument &&
				code != codes.PermissionDenied {
				slog.Debug("episode trace delivery failed, retrying", "id", rep.ID, "error", err)
				return false
			}
			// An older controller, or one that will never take this report: it stays in the ring and
			// the log, and the next reconnect offers it again.
			slog.Warn("controller did not take an episode trace", "id", rep.ID, "error", err)
		}
		r.markDone(rep.ID, generation)
	}
}

func (r *traceRing) markDone(id string, generation uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if generation != r.generation {
		return
	}
	for i := range r.entries {
		if r.entries[i].rep.ID == id {
			r.entries[i].done = true
		}
	}
}

// run delivers until ctx ends: at once on a new report or a reconnect, with a doubling wait while
// the controller cannot be reached.
func (r *traceRing) run(ctx context.Context, s traceSender) {
	wait := traceDeliverMinWait
	for {
		var timer *time.Timer
		var after <-chan time.Time
		if r.deliver(ctx, s) {
			wait = traceDeliverMinWait
		} else {
			timer = time.NewTimer(wait)
			after = timer.C
			wait = min(wait*2, traceDeliverMaxWait)
		}
		select {
		case <-ctx.Done():
		case <-r.kick:
		case <-after:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}
