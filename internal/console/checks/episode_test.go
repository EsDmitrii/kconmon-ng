package checks_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/console/checks"
	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// episodeStore keeps runs by id the way InsertEpisodeRun's ON CONFLICT does.
type episodeStore struct {
	runs  map[string]store.EpisodeRunInput
	snaps []store.PathSnapshotInput
}

func (s *episodeStore) InsertEpisodeRun(_ context.Context, in *store.EpisodeRunInput) (store.RunResult, bool, error) {
	if s.runs == nil {
		s.runs = map[string]store.EpisodeRunInput{}
	}
	old, exists := s.runs[in.ID]
	if exists {
		if !old.ProjectPath {
			return store.RunResult{}, false, nil
		}
		in = &old
	} else {
		s.runs[in.ID] = *in
	}
	return store.RunResult{RunID: in.ID, SourceNode: in.SourceNode, DestinationNode: in.DestinationNode, Result: in.Result, RecordedAt: in.End}, !exists, nil
}

func (s *episodeStore) ProjectEpisodePath(_ context.Context, in *store.PathSnapshotInput) error {
	run := s.runs[in.RunID]
	run.ProjectPath = false
	s.runs[in.RunID] = run
	s.snaps = append(s.snaps, *in)
	return nil
}

func reverseReport() *model.TraceReport {
	start := time.Date(2026, 11, 30, 11, 15, 2, 0, time.UTC)
	return &model.TraceReport{
		ID: "8a0e1c1e-3b7f-4c55-a1d2-0f1e2d3c4b5a", AgentVersion: "3.0.0", SourceNode: "adm-kuber-08",
		NetworkMode: model.TraceNetworkHost, Mode: model.TraceModeICMP, Size: 1000, Cycles: 200,
		Interval: time.Second, Start: start, End: start.Add(201 * time.Second), Reached: true,
		Destination: model.TraceDestination{Kind: "peer", Name: "adm-kuber-10", Address: "138.199.240.10"},
		Trigger:     model.TraceTrigger{Kind: "reverse", Detail: "of 2b0c6a0e-6f0a-4a63-9d4f-111111111111", At: start},
		Hops: []model.TraceHop{
			{Number: 1, Address: "213.133.96.127", Sent: 200, Received: 197, LossRatio: 0.015, Avg: 10 * time.Millisecond},
			{Number: 2, Sent: 200, LossRatio: 1},
			{Number: 3, Address: "138.199.240.10", Sent: 200, Received: 181, LossRatio: 0.095, Avg: 12 * time.Millisecond},
		},
	}
}

// A report is recorded once, as a finished `episode` run toward its destination node, and projected
// into path history once: a second delivery (another replica, a backfill) changes nothing.
func TestRecordEpisodeTraceIsIdempotentByReportID(t *testing.T) {
	st := &episodeStore{}
	rep := reverseReport()
	for i, want := range []bool{true, false} {
		got, err := checks.RecordEpisodeTrace(context.Background(), st, rep)
		if err != nil || got != want {
			t.Fatalf("delivery %d: inserted=%v err=%v, want %v", i+1, got, err, want)
		}
	}
	if len(st.runs) != 1 || len(st.snaps) != 1 {
		t.Fatalf("runs=%d snapshots=%d, want 1 and 1", len(st.runs), len(st.snaps))
	}
	run := st.runs[rep.ID]
	if run.SourceNode != "adm-kuber-08" || run.DestinationNode != "adm-kuber-10" || !run.Start.Equal(rep.Start) || !run.End.Equal(rep.End) {
		t.Errorf("run = %+v", run)
	}
	// The reverse trace is listed under both nodes: its spec names the tracer and the traced node.
	var spec checks.EpisodeSpec
	if err := json.Unmarshal(run.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	if strings.Join(spec.Sources, ",") != "adm-kuber-08" || strings.Join(spec.Destinations, ",") != "adm-kuber-10" ||
		spec.Episode.ReportID != rep.ID || spec.Episode.Trigger.Kind != "reverse" {
		t.Errorf("spec = %+v", spec)
	}
	// The stored result is an mtr result to every MTR reader and still carries the report.
	hops, hash, ok := checks.TraceFromResult(run.Result)
	if !ok || len(hops) != 3 || hops[1].IP != "*" || hash != st.snaps[0].PathHash {
		t.Errorf("TraceFromResult = %v %q %v, snapshot hash %q", hops, hash, ok, st.snaps[0].PathHash)
	}
	back, ok := checks.EpisodeReportFrom(run.Result)
	if !ok || checks.EpisodeText(back) != trace.Text(rep) {
		t.Errorf("the stored report does not render the agent's text")
	}
	if snap := st.snaps[0]; snap.SourceNode != "adm-kuber-08" || snap.Destination != "adm-kuber-10" || !snap.SeenAt.Equal(rep.End) {
		t.Errorf("snapshot = %+v", snap)
	}
}

func TestEpisodeRunIDAndDestination(t *testing.T) {
	if got := checks.EpisodeRunID("8A0E1C1E-3B7F-4C55-A1D2-0F1E2D3C4B5A"); got != "8a0e1c1e-3b7f-4c55-a1d2-0f1e2d3c4b5a" {
		t.Errorf("a UUID report id is the run id, got %q", got)
	}
	a, b := checks.EpisodeRunID("trace-17"), checks.EpisodeRunID("trace-17")
	if a != b || a == checks.EpisodeRunID("trace-18") || len(a) != 36 {
		t.Errorf("a non-UUID id must map to one stable UUID: %q %q", a, b)
	}
	for _, tc := range []struct {
		dest model.TraceDestination
		want string
	}{
		{model.TraceDestination{Kind: "gateway", Name: "gateway", Address: "213.133.96.127"}, "gateway"},
		{model.TraceDestination{Kind: "anchor", Name: "cloudflare", Address: "1.1.1.1"}, "cloudflare"},
		{model.TraceDestination{Kind: "anchor", Address: "8.8.8.8"}, "8.8.8.8"},
		{model.TraceDestination{Kind: "peer", Name: "n2", Address: "10.0.0.2"}, "n2"},
	} {
		if got := checks.EpisodeDestination(&model.TraceReport{Destination: tc.dest}); got != tc.want {
			t.Errorf("EpisodeDestination(%+v) = %q, want %q", tc.dest, got, tc.want)
		}
	}
	if _, ok := checks.EpisodeReportFrom(json.RawMessage(`{"type":"mtr","details":{"hops":[]}}`)); ok {
		t.Error("a dispatched mtr result is not an episode trace")
	}
}

func TestValidateCycles(t *testing.T) {
	for _, tc := range []struct {
		typ     string
		cycles  int
		timeout time.Duration
		ok      bool
	}{
		{"mtr", 0, 60 * time.Second, true},
		{"icmp", 0, 60 * time.Second, true},
		{"mtr", 50, 60 * time.Second, true},
		{"mtr", 57, 60 * time.Second, true},
		{"mtr", 58, 60 * time.Second, false},
		{"mtr", 100, 120 * time.Second, true},
		{"mtr", 100, 103 * time.Second, true},
		{"mtr", 101, 120 * time.Second, false},
		{"mtr", -1, 60 * time.Second, false},
		{"icmp", 20, 60 * time.Second, false},
	} {
		err := checks.ValidateCycles(tc.typ, tc.cycles, tc.timeout)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateCycles(%s, %d, %v) = %v, want ok=%v", tc.typ, tc.cycles, tc.timeout, err, tc.ok)
		}
	}
}

type flakyProjectionStore struct {
	episodeStore
	failed bool
}

func (s *flakyProjectionStore) ProjectEpisodePath(ctx context.Context, in *store.PathSnapshotInput) error {
	if !s.failed {
		s.failed = true
		return errors.New("transient projection failure")
	}
	return s.episodeStore.ProjectEpisodePath(ctx, in)
}

func TestEpisodeReplayAfterProjectionFailure(t *testing.T) {
	st := &flakyProjectionStore{}
	rep := reverseReport()
	if _, err := checks.RecordEpisodeTrace(t.Context(), st, rep); err == nil {
		t.Fatal("expected transient write error")
	}
	if _, err := checks.RecordEpisodeTrace(t.Context(), st, rep); err != nil {
		t.Fatal(err)
	}
	if len(st.snaps) != 1 {
		t.Errorf("after replay: %d runs, %d path snapshots", len(st.runs), len(st.snaps))
	}
}
