package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/console/authz"
	"github.com/EsDmitrii/kconmon-ng/internal/console/checks"
	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// capturedEpisode records what RecordEpisodeTrace would write, so a test serves the exact bytes the
// console stores.
type capturedEpisode struct {
	in   store.EpisodeRunInput
	snap store.PathSnapshotInput
}

func (c *capturedEpisode) InsertEpisodeRun(_ context.Context, in *store.EpisodeRunInput) (store.RunResult, bool, error) {
	c.in = *in
	return store.RunResult{RunID: in.ID, RecordedAt: in.End, SourceNode: in.SourceNode, DestinationNode: in.DestinationNode, Result: in.Result}, true, nil
}

func (c *capturedEpisode) ProjectEpisodePath(_ context.Context, in *store.PathSnapshotInput) error {
	c.snap = *in
	return nil
}

// A hop address is whatever answered the probe, so the text must survive anything a router or a
// forged reply can put there; the console renders it and the page copies it, neither escapes it.
const hostileHop = `<img src=x onerror=alert(1)>"&'`

func episodeReport() *model.TraceReport {
	start := time.Date(2026, 11, 30, 11, 11, 42, 0, time.UTC)
	return &model.TraceReport{
		ID: "2b0c6a0e-6f0a-4a63-9d4f-111111111111", AgentVersion: "3.0.0", SourceNode: "adm-kuber-10",
		NetworkMode: model.TraceNetworkHost, Mode: model.TraceModeICMP, Size: 1000, Cycles: 200, Interval: time.Second,
		Start: start, End: start.Add(200 * time.Second), Reached: true,
		Destination: model.TraceDestination{Kind: "gateway", Address: "213.133.96.127"},
		Trigger:     model.TraceTrigger{Kind: "gateway", LossRatio: 0.06, Window: time.Minute, At: start.Add(-51 * time.Second)},
		Hops: []model.TraceHop{
			{Number: 1, Address: "213.133.96.127", Sent: 200, Received: 197, LossRatio: 0.015, Avg: 10 * time.Millisecond},
			{Number: 2, Address: hostileHop, Sent: 200, Received: 190, LossRatio: 0.05, Avg: 11 * time.Millisecond},
		},
	}
}

func recordedEpisode(t *testing.T) (*model.TraceReport, *capturedEpisode) {
	t.Helper()
	rep := episodeReport()
	c := &capturedEpisode{}
	if _, err := checks.RecordEpisodeTrace(context.Background(), c, rep); err != nil {
		t.Fatal(err)
	}
	return rep, c
}

func seedEpisodeRun(t *testing.T, runner *fakeRunner) (*model.TraceReport, string) {
	t.Helper()
	rep, c := recordedEpisode(t)
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.runs[c.in.ID] = checks.Run{
		ID: c.in.ID, CreatedAt: c.in.Start, Status: "succeeded", CheckType: "mtr", Plane: "pod", Spec: c.in.Spec,
		InitiatorKind: store.InitiatorEpisode, InitiatorID: c.in.SourceNode, PairTotal: 1, PairOK: 1,
	}
	runner.runs["manual"] = checks.Run{ID: "manual", Status: "succeeded", CheckType: "mtr", InitiatorKind: "user", InitiatorID: "u1"}
	runner.results[c.in.ID] = []store.RunResult{{
		RunID: c.in.ID, SourceNode: c.in.SourceNode, DestinationNode: c.in.DestinationNode, Success: true,
		Result: c.in.Result, RecordedAt: c.in.End,
	}}
	return rep, c.in.ID
}

// runsOnlyServer holds runs:read without mtr:read: a custom role, since every built-in reader has both.
func runsOnlyServer(t *testing.T, runner RunService) *Server {
	t.Helper()
	policy := authz.NewPolicy(map[string][]authz.Permission{"runs-only": {authz.PermRunsRead}})
	authr := fakeAuthenticator{subject: authz.Subject{Kind: authz.SubjectUser, ID: "u1"}}
	return newAuthzServer(t, authr, policy, Deps{Runner: runner, Roles: fakeRoleResolver{roles: []string{"runs-only"}}})
}

func listedRunIDs(t *testing.T, s *Server, query string) (int, []string) {
	t.Helper()
	w := doRequest(t, s, http.MethodGet, "/api/v1/runs"+query, nil, nil)
	if w.Code != http.StatusOK {
		return w.Code, nil
	}
	var body runsListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, r := range body.Runs {
		ids = append(ids, r.ID)
	}
	return w.Code, ids
}

// mtr:read gates episode runs: a runs:read caller without it never sees one in the list, is refused
// when it asks for them by name or by id; a viewer (both permissions) gets them with their text.
func TestEpisodeRunsAreGatedByMTRRead(t *testing.T) {
	runner := newFakeRunner()
	rep, id := seedEpisodeRun(t, runner)

	t.Run("runs:read only", func(t *testing.T) {
		s := runsOnlyServer(t, runner)
		code, ids := listedRunIDs(t, s, "")
		if code != http.StatusOK || len(ids) != 1 || ids[0] != "manual" {
			t.Errorf("list = %d %v, want 200 [manual]", code, ids)
		}
		if runner.listFilter.ExcludeInitiatorKind != store.InitiatorEpisode {
			t.Errorf("list filter = %+v, want episodes excluded in the store", runner.listFilter)
		}
		if code, _ := listedRunIDs(t, s, "?initiatorKind=episode"); code != http.StatusForbidden {
			t.Errorf("?initiatorKind=episode = %d, want 403", code)
		}
		if w := doRequest(t, s, http.MethodGet, "/api/v1/runs/"+id, nil, nil); w.Code != http.StatusForbidden {
			t.Errorf("GET episode run = %d, want 403: %s", w.Code, w.Body)
		}
		if w := doRequest(t, s, http.MethodGet, "/api/v1/runs/manual", nil, nil); w.Code != http.StatusOK {
			t.Errorf("GET manual run = %d, want 200", w.Code)
		}
	})

	t.Run("viewer", func(t *testing.T) {
		s := newRunsTestServer(t, runner, "viewer")
		if code, ids := listedRunIDs(t, s, "?initiatorKind=episode"); code != http.StatusOK || len(ids) != 1 || ids[0] != id {
			t.Errorf("?initiatorKind=episode = %d %v, want 200 [%s]", code, ids, id)
		}
		if code, ids := listedRunIDs(t, s, ""); code != http.StatusOK || len(ids) != 2 {
			t.Errorf("unfiltered list = %d %v, want both runs", code, ids)
		}
		w := doRequest(t, s, http.MethodGet, "/api/v1/runs/"+id, nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET episode run = %d: %s", w.Code, w.Body)
		}
		var body runDetailResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.InitiatorKind != store.InitiatorEpisode || len(body.Results) != 1 {
			t.Fatalf("detail = %+v", body)
		}
		if got := body.Results[0].ReportText; got != trace.Text(rep) {
			t.Errorf("reportText differs from the agent's rendering:\n%q\nwant\n%q", got, trace.Text(rep))
		}
		if !strings.Contains(body.Results[0].ReportText, hostileHop) {
			t.Errorf("the hop string was altered on the way: %q", body.Results[0].ReportText)
		}
	})
}

// An episode trace in a route's trace list carries its badge data and its text; a dispatched trace
// carries none.
func TestMTRTracesMarkEpisodeTraces(t *testing.T) {
	rep, c := recordedEpisode(t)
	st := newFakeMTRStore()
	id := st.addSnapshot(c.snap.SourceNode, c.snap.Destination, c.snap.Hops, c.in.End)
	snap := st.snaps[id]
	snap.PathHash = c.snap.PathHash
	snap.FirstSeen, snap.LastSeen = c.in.End.Add(-time.Minute), c.in.End.Add(time.Minute)
	st.snaps[id] = snap
	st.traces = []store.RunResult{{ID: 7, RunID: c.in.ID, SourceNode: c.in.SourceNode, DestinationNode: c.in.DestinationNode,
		Success: true, Result: c.in.Result, RecordedAt: c.in.End}}

	s := newM5TestServer(t, "viewer", Deps{MTR: st})
	w := doRequest(t, s, http.MethodGet, "/api/v1/mtr/snapshots/"+id+"/traces", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var body mtrTracesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Traces) != 1 || body.Traces[0].Episode == nil {
		t.Fatalf("traces = %s, want one episode trace", w.Body)
	}
	ep := body.Traces[0].Episode
	if ep.ReportID != rep.ID || ep.Trigger.Kind != "gateway" || ep.Text != trace.Text(rep) {
		t.Errorf("episode = %+v", ep)
	}
}
