//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/EsDmitrii/kconmon-ng/internal/console/checks"
	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func episodeInput(id string, start time.Time, success bool) *store.EpisodeRunInput {
	return &store.EpisodeRunInput{
		ID: id, SourceNode: "adm-kuber-10", DestinationNode: "gateway",
		Start: start, End: start.Add(200 * time.Second), Success: success,
		Spec:   json.RawMessage(`{"Sources":["adm-kuber-10"],"Destinations":["gateway"],"Type":"mtr","Plane":"pod"}`),
		Result: json.RawMessage(`{"type":"mtr","details":{"hops":[]},"report":{"id":"` + id + `"}}`),
	}
}

// An episode run is idempotent by its id: the second insert of the same report writes nothing and
// leaves the first row as it was, so a redelivery cannot add a result or move a timestamp.
func TestInsertEpisodeRunIsIdempotentByReportID(t *testing.T) {
	db, _ := newChecksDB(t)
	ctx := context.Background()
	id := uuid.NewString()
	start := time.Date(2026, 11, 30, 11, 11, 42, 0, time.UTC)

	row, inserted, err := db.InsertEpisodeRun(ctx, episodeInput(id, start, true))
	if err != nil || !inserted {
		t.Fatalf("first insert: inserted=%v err=%v", inserted, err)
	}
	if !row.RecordedAt.Equal(start.Add(200*time.Second)) || row.RunID != id || row.DestinationNode != "gateway" {
		t.Errorf("result row = %+v", row)
	}
	again := episodeInput(id, start.Add(time.Hour), false)
	if _, inserted, err = db.InsertEpisodeRun(ctx, again); err != nil || inserted {
		t.Fatalf("second insert: inserted=%v err=%v, want a no-op", inserted, err)
	}

	run, err := db.GetRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if run.InitiatorKind != store.InitiatorEpisode || run.InitiatorID != "adm-kuber-10" || run.Status != "succeeded" ||
		run.CheckType != "mtr" || !run.CreatedAt.Equal(start) || run.PairTotal != 1 || run.PairOK != 1 {
		t.Errorf("run = %+v", run)
	}
	results, _, err := db.GetRunResults(ctx, id)
	if err != nil || len(results) != 1 || !results[0].Success {
		t.Fatalf("results = %+v err=%v, want the first delivery's one row", results, err)
	}

	// A failed trace is a failed run.
	failedID := uuid.NewString()
	if _, _, err := db.InsertEpisodeRun(ctx, episodeInput(failedID, start, false)); err != nil {
		t.Fatal(err)
	}
	if run, _ := db.GetRun(ctx, failedID); run.Status != "failed" || run.PairFailed != 1 {
		t.Errorf("failed run = %+v", run)
	}
}

// ListRuns selects episode runs by initiator kind, or leaves them out.
func TestListRunsFiltersByInitiatorKind(t *testing.T) {
	db, _ := newChecksDB(t)
	ctx := context.Background()
	manual := mustCreateRun(ctx, t, db, 1)
	episode := uuid.NewString()
	if _, _, err := db.InsertEpisodeRun(ctx, episodeInput(episode, time.Now().Add(-time.Minute), true)); err != nil {
		t.Fatal(err)
	}
	ids := func(f store.RunFilter) []string {
		page, err := db.ListRuns(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(page.Runs))
		for _, r := range page.Runs {
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(store.RunFilter{InitiatorKind: store.InitiatorEpisode}); len(got) != 1 || got[0] != episode {
		t.Errorf("only episodes = %v, want [%s]", got, episode)
	}
	if got := ids(store.RunFilter{ExcludeInitiatorKind: store.InitiatorEpisode}); len(got) != 1 || got[0] != manual.ID {
		t.Errorf("without episodes = %v, want [%s]", got, manual.ID)
	}
	if got := ids(store.RunFilter{}); len(got) != 2 {
		t.Errorf("all = %v, want both", got)
	}
}

// Episode runs age out with every other run: a trace older than retention goes with its result row.
func TestPrunerRemovesOldEpisodeRuns(t *testing.T) {
	db, _ := newChecksDB(t)
	ctx := context.Background()
	oldID, freshID := uuid.NewString(), uuid.NewString()
	if _, _, err := db.InsertEpisodeRun(ctx, episodeInput(oldID, time.Now().Add(-200*24*time.Hour), true)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.InsertEpisodeRun(ctx, episodeInput(freshID, time.Now().Add(-time.Hour), true)); err != nil {
		t.Fatal(err)
	}

	deleted, err := store.NewPruner(db, retention90d, newTestMetrics()).PruneOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if deleted["check_runs"] != 1 {
		t.Errorf("deleted[check_runs] = %d, want 1", deleted["check_runs"])
	}
	if _, err := db.GetRun(ctx, oldID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("old episode run after prune: %v, want ErrNotFound", err)
	}
	if res, _, _ := db.GetRunResults(ctx, oldID); len(res) != 0 {
		t.Errorf("old episode results after prune = %d, want 0", len(res))
	}
	if _, err := db.GetRun(ctx, freshID); err != nil {
		t.Errorf("fresh episode run after prune: %v", err)
	}
}

// Recorded through the console's own path, an episode trace is one route in path history, listed
// among that pair's traces, and a redelivery does not count it twice.
func TestRecordEpisodeTraceProjectsOnceIntoPathHistory(t *testing.T) {
	db, _ := newChecksDB(t)
	ctx := context.Background()
	start := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	rep := &model.TraceReport{
		ID: uuid.NewString(), SourceNode: "adm-kuber-08", NetworkMode: "host", Mode: "icmp", Size: 1000, Cycles: 200,
		Interval: time.Second, Start: start, End: start.Add(200 * time.Second), Reached: true,
		Destination: model.TraceDestination{Kind: "peer", Name: "adm-kuber-10", Address: "138.199.240.10"},
		Trigger:     model.TraceTrigger{Kind: "reverse", Detail: "of x", At: start},
		Hops: []model.TraceHop{
			{Number: 1, Address: "213.133.96.127", Sent: 200, Received: 197, LossRatio: 0.015},
			{Number: 2, Address: "138.199.240.10", Sent: 200, Received: 181, LossRatio: 0.095},
		},
	}
	for range 2 {
		if _, err := checks.RecordEpisodeTrace(ctx, db, rep); err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := db.ListPathSnapshots(ctx, store.SnapshotFilter{SourceNode: "adm-kuber-08", Destination: "adm-kuber-10", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps.Snapshots) != 1 || snaps.Snapshots[0].TraceCount != 1 || snaps.Snapshots[0].RunID != rep.ID {
		t.Fatalf("snapshots = %+v, want one route with one trace of run %s", snaps.Snapshots, rep.ID)
	}
	s := snaps.Snapshots[0]
	traces, err := db.ListPathTraces(ctx, store.TraceFilter{SourceNode: s.SourceNode, Destination: s.Destination,
		From: s.FirstSeen.Add(-time.Second), To: s.LastSeen, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(traces.Traces) != 1 {
		t.Fatalf("traces = %d, want 1", len(traces.Traces))
	}
	if got, ok := checks.EpisodeReportFrom(traces.Traces[0].Result); !ok || got.ID != rep.ID {
		t.Errorf("the listed trace does not carry its report")
	}
}

// A live report can beat a reconnect backfill for the same path.
func TestEpisodeBackfillKeepsBothTracesInSnapshotWindow(t *testing.T) {
	db, _ := newChecksDB(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	rep := model.TraceReport{SourceNode: "a", Destination: model.TraceDestination{Kind: "peer", Name: "b", Address: "192.0.2.2"}, Reached: true,
		Hops: []model.TraceHop{{Number: 1, Address: "192.0.2.2", Sent: 1, Received: 1}}}
	for _, at := range []time.Time{now, now.Add(-time.Hour)} {
		rep.ID = uuid.NewString()
		rep.Start, rep.End = at.Add(-time.Second), at
		if _, err := checks.RecordEpisodeTrace(ctx, db, &rep); err != nil {
			t.Fatal(err)
		}
	}
	page, err := db.ListPathSnapshots(ctx, store.SnapshotFilter{SourceNode: "a", Destination: "b"})
	if err != nil || len(page.Snapshots) != 1 {
		t.Fatalf("snapshots %+v: %v", page, err)
	}
	snap := page.Snapshots[0]
	traces, err := db.ListPathTraces(ctx, store.TraceFilter{SourceNode: "a", Destination: "b", From: snap.FirstSeen.Add(-5 * time.Second), To: snap.LastSeen})
	if err != nil {
		t.Fatal(err)
	}
	if len(traces.Traces) != 2 || snap.TraceCount != 2 || snap.RunID != rep.ID || !snap.FirstSeen.Equal(rep.End) || !snap.LastSeen.Equal(now) {
		t.Fatalf("route counts %d traces but returns %d, first %v last %v, earliest run %s, want %s", snap.TraceCount, len(traces.Traces), snap.FirstSeen, snap.LastSeen, snap.RunID, rep.ID)
	}
}

// Exercise rollback after claiming the projection, before the snapshot is written.
type brokenEpisodePath struct{ *store.DB }

func (b brokenEpisodePath) ProjectEpisodePath(ctx context.Context, in *store.PathSnapshotInput) error {
	in.Hops = nil
	return b.DB.ProjectEpisodePath(ctx, in)
}

func TestEpisodeProjectionRollbackAndReplay(t *testing.T) {
	db, _ := newChecksDB(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	rep := model.TraceReport{ID: uuid.NewString(), SourceNode: "a", Start: now.Add(-time.Second), End: now,
		Destination: model.TraceDestination{Kind: "peer", Name: "b", Address: "192.0.2.2"}, Reached: true,
		Hops: []model.TraceHop{{Number: 1, Address: "192.0.2.2", Sent: 1, Received: 1}}}
	if inserted, err := checks.RecordEpisodeTrace(ctx, brokenEpisodePath{db}, &rep); err == nil || !inserted {
		t.Fatalf("expected committed run and failed projection: %t %v", inserted, err)
	}
	if _, err := db.GetRun(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	// Replays must use the committed data, even on an ID collision.
	rep.Destination.Name = "another"
	for range 2 {
		if inserted, err := checks.RecordEpisodeTrace(ctx, db, &rep); err != nil || inserted {
			t.Fatalf("replay: %t %v", inserted, err)
		}
	}
	page, err := db.ListPathSnapshots(ctx, store.SnapshotFilter{SourceNode: "a"})
	if err != nil || len(page.Snapshots) != 1 || page.Snapshots[0].TraceCount != 1 || page.Snapshots[0].Destination != "b" {
		t.Fatalf("snapshots %+v: %v", page, err)
	}
}
