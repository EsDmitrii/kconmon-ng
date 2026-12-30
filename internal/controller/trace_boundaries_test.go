package controller

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestTraceWireLimitsAndAddressLookup(t *testing.T) {
	ts := newTraceServer(t, nil)
	rep := testTraceReport(strings.Repeat("a", traceIDMaxLen), "n1", "peer", time.Unix(1, 0))
	req := traceRequest(t, "n1/agent-1", &rep)
	req.ReportJson = append(req.ReportJson, bytes.Repeat([]byte(" "), traceReportMaxBytes-len(req.ReportJson))...)
	if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), req); err != nil {
		t.Fatal(err)
	}
	store := ts.srv.TraceStore()
	if got := store.List("", rep.Destination.Address, time.Time{}); len(got) != 1 || got[0].ID != rep.ID {
		t.Fatal("missing address match")
	}
	if got := store.List("", rep.Destination.Name, time.Time{}); len(got) != 1 || got[0].ID != rep.ID {
		t.Fatal("missing name match")
	}
	if got := store.List("", "other", time.Time{}); len(got) != 0 {
		t.Fatal("unrelated destination matched")
	}
	// Even a single oversize entry must not evict itself.
	rep.ID = "large"
	if !store.Add(&rep, traceStoreMaxBytes+1) || store.Len() != 1 {
		t.Fatal("lost latest report")
	}
}

func TestTraceRefreshAndReverseCooldown(t *testing.T) {
	rig := newLostRig(t, config.TopologyConfig{}, "n1/z1")
	rig.c.grpcServer.nodeAddresses = func(string) []string { return []string{"192.0.2.1"} }
	agents := []model.AgentInfo{{NodeName: "n1", ID: "n1/agent-1", HostIP: "192.0.2.2"}}
	rig.c.buildPeerView(agents)
	if agents[0].HostIP != "192.0.2.1" {
		t.Fatal("stale node address")
	}
	ts := newTraceServer(t, nil)
	r := ts.srv.traces().reverse
	now := time.Unix(10000, 0)
	r.now = func() time.Time { return now }
	rep := testTraceReport("r1", "n1", "anchor", now)
	r.consider(&rep)
	now = now.Add(reverseTraceCooldown)
	rep.ID = "r2"
	r.consider(&rep)
	if len(ts.dispatch) != 2 {
		t.Fatalf("dispatches %v", ts.dispatch)
	}
}

func TestTraceEncodingErrorLogged(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	writeJSONBody(httptest.NewRecorder(), make(chan int))
	if !strings.Contains(log.String(), "unsupported type") {
		t.Fatal("missing encoder error")
	}
}

func TestDiagnosticsShortBudget(t *testing.T) {
	for _, cycles := range []string{"0", "7"} {
		disp := &fakeDispatcher{}
		h := newDiagTestHandler(t, disp, false, false)
		body := `{"source":"node-a","destination":"node-b","type":"mtr","cycles":` + cycles + "}"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/diagnostics?timeout=2", strings.NewReader(body)))
		if cycles == "0" {
			if disp.gotReq == nil {
				t.Fatalf("default cycles blocked: %s", w.Body)
			}
		} else if w.Code != 400 || !strings.Contains(w.Body.String(), "7 mtr cycles take about 10s, more than the 2s timeout") {
			t.Fatalf("budget: %s", w.Body)
		}
	}
}

func TestTraceReportHopLimit(t *testing.T) {
	rep := testTraceReport("r", "n1", "peer", time.Unix(1, 0))
	rep.Hops = make([]model.TraceHop, 64)
	if err := validateTraceReport(&rep); err != nil {
		t.Fatal(err)
	}
	rep.Hops = append(rep.Hops, model.TraceHop{})
	if validateTraceReport(&rep) == nil {
		t.Fatal("accepted 65 hops")
	}
	rep.Hops = nil
	rep.SourceNode = ""
	if validateTraceReport(&rep) == nil {
		t.Fatal("accepted missing source")
	}
}

// Before pod UID lookup is available, two registrations can name the
// same node. An already ordered pair should not reverse on a second pass.
func TestReverseCandidatesEqualNames(t *testing.T) {
	agents := []model.AgentInfo{{ID: "a", NodeName: "n2"}, {ID: "b", NodeName: "n2"}}
	r := reverseTracer{agents: func() []model.AgentInfo { return agents }}
	got := r.candidates("n1")
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("reordered equal names: %v", got)
	}
}
