package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// capabilityTraces is what a controller that serves GET /api/v1/traces advertises.
const capabilityTraces = "traces"

// defaultTraceBackfill is how far back a reconnect reads the leader's ring when no retention is set:
// an agent keeps 24h of reports and re-sends them to a new leader, so nothing older can be missing.
const defaultTraceBackfill = 24 * time.Hour

// TraceSink stores one episode trace; inserted is false for a report already on file.
type TraceSink interface {
	RecordTrace(ctx context.Context, rep *model.TraceReport) (inserted bool, err error)
}

// WithTraceSink turns on the ingestion of trace.completed (uplink card 4.4 point 3): each report is
// stored as it is announced, and every established stream first reads back what the leader's ring
// holds from the last `backfill` (0: 24h), so a trace announced while this console was away still
// arrives. Storage is idempotent by report id, so the overlap costs nothing.
func WithTraceSink(sink TraceSink, backfill time.Duration) Option {
	return func(i *Ingester) {
		i.traces = sink
		i.traceBackfill = backfill
	}
}

// recordTrace stores the report a trace.completed event carries.
func (i *Ingester) recordTrace(ctx context.Context, tc *pb.TraceCompleted) {
	var rep model.TraceReport
	if err := json.Unmarshal(tc.GetReportJson(), &rep); err != nil {
		i.metrics.TracesPersisted.WithLabelValues("invalid").Inc()
		slog.Warn("dropping trace.completed with an unreadable report", "id", tc.GetId(), "error", err)
		return
	}
	i.storeTrace(ctx, &rep)
}

func (i *Ingester) storeTrace(ctx context.Context, rep *model.TraceReport) {
	sinkCtx, cancel := context.WithTimeout(ctx, sinkTimeout)
	defer cancel()
	inserted, err := i.traces.RecordTrace(sinkCtx, rep)
	switch {
	case err != nil:
		i.metrics.TracesPersisted.WithLabelValues("error").Inc()
		slog.Warn("failed to record episode trace", "id", rep.ID, "node", rep.SourceNode, "error", err)
	case inserted:
		i.metrics.TracesPersisted.WithLabelValues("ok").Inc()
		slog.Debug("episode trace recorded", "id", rep.ID, "node", rep.SourceNode)
	default:
		i.metrics.TracesPersisted.WithLabelValues("conflict").Inc() // on file already: a replay, a backfill or another replica
	}
}

// backfillTraces reads the leader's ring once the stream has proven itself: a report announced
// before this stream existed is on the leader, not on the stream.
func (i *Ingester) backfillTraces(ctx context.Context, established <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-established:
	}
	v, err := i.ctrl.Version(ctx)
	if err != nil || !v.HasCapability(capabilityTraces) {
		return
	}
	window := i.traceBackfill
	if window <= 0 {
		window = defaultTraceBackfill
	}
	reps, err := i.ctrl.Traces(ctx, time.Now().Add(-window))
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("episode trace backfill failed; the next reconnect retries it", "error", err)
		}
		return
	}
	for k := range reps {
		if ctx.Err() != nil {
			return
		}
		i.storeTrace(ctx, &reps[k])
	}
}
