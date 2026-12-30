package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func testTraceReport(id, node, trigger string, start time.Time) model.TraceReport {
	return model.TraceReport{
		ID: id, SourceNode: node, NetworkMode: model.TraceNetworkHost, Mode: model.TraceModeICMP,
		Destination: model.TraceDestination{Kind: "anchor", Name: "cloudflare", Address: "1.1.1.1"},
		Size:        1000, Cycles: 200, Interval: time.Second, Start: start, End: start.Add(200 * time.Second),
		Trigger: model.TraceTrigger{Kind: trigger, LossRatio: 0.06, Window: time.Minute, At: start},
		Reached: true,
		Hops: []model.TraceHop{
			{Number: 1, Address: "192.0.2.1", Sent: 200, Received: 197, LossRatio: 0.015, Avg: 10 * time.Millisecond},
			{Number: 2, Address: "1.1.1.1", Sent: 200, Received: 188, LossRatio: 0.06, Avg: 12 * time.Millisecond},
		},
	}
}

func traceRequest(t *testing.T, agentID string, rep *model.TraceReport) *pb.TraceReportRequest {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	return &pb.TraceReportRequest{AgentId: agentID, ReportJson: raw}
}

// traceServer is a leader with events on, a captured event channel, two registered agents on n1
// and n2 (n1's from 10.0.0.1), and a reverse tracer that records its dispatches.
type traceServer struct {
	srv      *GRPCServer
	events   chan *pb.Event
	mu       sync.Mutex
	dispatch []dispatched
	refuse   map[string]bool // agent id -> refuses the trace
}

type dispatched struct {
	agent string
	spec  *pb.TraceSpec
}

func newTraceServer(t *testing.T, isLeader func() bool) *traceServer {
	t.Helper()
	reg := NewRegistry(30 * time.Second)
	m := metrics.NewPrometheusMetrics("test_traces", prometheus.NewRegistry())
	ts := &traceServer{srv: NewGRPCServer(reg, m, isLeader != nil, isLeader, true), events: make(chan *pb.Event, 16), refuse: map[string]bool{}}
	reg.Register(model.AgentInfo{ID: "n1/agent-1", NodeName: "n1", PodIP: "10.0.0.1", Caller: "10.0.0.1"})
	reg.Register(model.AgentInfo{ID: "n2/agent-2", NodeName: "n2", PodIP: "10.0.0.2"})
	reg.Register(model.AgentInfo{ID: "n3/agent-3", NodeName: "n3", PodIP: "10.0.0.3"})
	ts.srv.eventsMu.Lock()
	ts.srv.eventSubs["test"] = ts.events
	ts.srv.eventsMu.Unlock()
	ts.srv.nodeAddresses = func(node string) []string { return []string{node + ".example", "192.0.2." + node[1:]} }
	rev := ts.srv.traces().reverse
	rev.spawn = func(f func()) { f() }
	rev.dispatch = func(_ context.Context, agentID string, req *pb.TaskRequest) (*pb.TaskResult, error) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		ts.dispatch = append(ts.dispatch, dispatched{agent: agentID, spec: req.GetTrace()})
		if ts.refuse[agentID] {
			return &pb.TaskResult{Success: false, Error: "trace refused: cooldown"}, nil
		}
		return &pb.TaskResult{Success: true}, nil
	}
	return ts
}

func (ts *traceServer) completedEvents() []*pb.TraceCompleted {
	var out []*pb.TraceCompleted
	for {
		select {
		case ev := <-ts.events:
			if tc := ev.GetTraceCompleted(); tc != nil {
				out = append(out, tc)
			}
		default:
			return out
		}
	}
}

// A report is stored once by id and announced once as trace.completed, however often the agent
// sends it (G3's "once", G4's "no duplicate").
func TestReportTraceIsIdempotentByID(t *testing.T) {
	ts := newTraceServer(t, nil)
	rep := testTraceReport("r1", "n1", "peer", time.Now().UTC())
	for range 3 {
		if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
			t.Fatalf("ReportTrace: %v", err)
		}
	}
	if n := ts.srv.TraceStore().Len(); n != 1 {
		t.Fatalf("store holds %d reports, want 1", n)
	}
	evs := ts.completedEvents()
	if len(evs) != 1 || evs[0].GetId() != "r1" || evs[0].GetSourceNode() != "n1" || evs[0].GetDestinationName() != "cloudflare" {
		t.Fatalf("trace.completed events %v, want one for r1", evs)
	}
	var back model.TraceReport
	if err := json.Unmarshal(evs[0].GetReportJson(), &back); err != nil || back.ID != "r1" || len(back.Hops) != 2 {
		t.Fatalf("event report %+v (%v)", back, err)
	}
}

// An agent reports only its own node's traces, from where it registered.
func TestReportTraceAuthn(t *testing.T) {
	ts := newTraceServer(t, nil)
	other := testTraceReport("r-other", "n2", "peer", time.Now().UTC())
	_, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &other))
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("n1's agent reporting n2's trace: %v, want PermissionDenied", err)
	}
	own := testTraceReport("r-own", "n1", "peer", time.Now().UTC())
	_, err = ts.srv.ReportTrace(from("10.0.0.99:4000"), traceRequest(t, "n1/agent-1", &own))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("n1's report from another address: %v, want NotFound", err)
	}
	_, err = ts.srv.ReportTrace(context.Background(), traceRequest(t, "n9/agent-9", &own))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("report of an unregistered agent: %v, want NotFound", err)
	}
	bad := own
	bad.ID = "a/b"
	_, err = ts.srv.ReportTrace(context.Background(), traceRequest(t, "n1/agent-1", &bad))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("report id with a separator: %v, want InvalidArgument", err)
	}
	_, err = ts.srv.ReportTrace(context.Background(), &pb.TraceReportRequest{AgentId: "n1/agent-1", ReportJson: []byte("{")})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("broken JSON: %v, want InvalidArgument", err)
	}
	if n := ts.srv.TraceStore().Len(); n != 0 || len(ts.completedEvents()) != 0 {
		t.Fatalf("refused reports left %d stored", n)
	}
}

// A standby answers Unavailable, so the agent retries and reaches the leader. G4: after a failover
// the agent re-sends its ring to the new leader, which stores it; a second re-send adds nothing.
func TestReportTraceG4LeaderFailover(t *testing.T) {
	var oldLeads sync.Mutex
	oldIsLeader := true
	oldLeader := newTraceServer(t, func() bool { oldLeads.Lock(); defer oldLeads.Unlock(); return oldIsLeader })
	newIsLeader := false
	newLeader := newTraceServer(t, func() bool { return newIsLeader })

	rep := testTraceReport("r1", "n1", "peer", time.Now().UTC())
	if _, err := newLeader.srv.ReportTrace(context.Background(), traceRequest(t, "n2/agent-2", &rep)); status.Code(err) != codes.Unavailable {
		t.Fatalf("standby took a report: %v, want Unavailable", err)
	}
	if _, err := oldLeader.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
		t.Fatalf("leader: %v", err)
	}

	oldLeads.Lock()
	oldIsLeader = false
	oldLeads.Unlock()
	newIsLeader = true
	for range 2 { // the ring re-sent after the reconnect, and once more after a second one
		if _, err := newLeader.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
			t.Fatalf("new leader: %v", err)
		}
	}
	if newLeader.srv.TraceStore().Len() != 1 || len(newLeader.completedEvents()) != 1 {
		t.Fatal("the new leader does not hold the re-sent report exactly once")
	}
}

// The store keeps 2000 reports or 8 MiB, the oldest go first.
func TestTraceStoreBounds(t *testing.T) {
	s := NewTraceStore()
	for i := range traceStoreMaxReports + 10 {
		s.Add(&model.TraceReport{ID: fmt.Sprintf("r%04d", i)}, 100)
	}
	if s.Len() != traceStoreMaxReports {
		t.Fatalf("%d reports kept, want %d", s.Len(), traceStoreMaxReports)
	}
	if _, ok := s.Get("r0009"); ok {
		t.Fatal("the oldest reports were not dropped first")
	}
	if !s.Add(&model.TraceReport{ID: "r0000"}, 100) {
		t.Fatal("a dropped id is not taken again")
	}
	b := NewTraceStore()
	for i := range 10 {
		b.Add(&model.TraceReport{ID: fmt.Sprintf("big%d", i)}, 1<<20)
	}
	if b.Len() != 8 {
		t.Fatalf("%d reports of 1 MiB kept, want 8 under the 8 MiB bound", b.Len())
	}
}

// G5 (Amendment 1): a gateway- or anchor-triggered report gets one reverse trace from an agent on
// another node toward the node's address, with the report's size and cycles, at most once per 15m.
func TestReverseTraceG5(t *testing.T) {
	ts := newTraceServer(t, nil)
	clock := time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)
	ts.srv.traces().reverse.now = func() time.Time { return clock }
	send := func(id, trigger string) {
		t.Helper()
		rep := testTraceReport(id, "n1", trigger, clock)
		if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
			t.Fatal(err)
		}
	}

	send("peer-1", "peer")
	if len(ts.dispatch) != 0 {
		t.Fatalf("a peer-triggered report asked for a reverse trace: %+v", ts.dispatch)
	}
	send("gw-1", "gateway")
	if len(ts.dispatch) != 1 {
		t.Fatalf("%d reverse dispatches after a gateway report, want 1", len(ts.dispatch))
	}
	d := ts.dispatch[0]
	if d.agent != "n2/agent-2" || d.spec.GetDestinationAddress() != "192.0.2.1" || d.spec.GetDestinationName() != "n1" ||
		d.spec.GetCycles() != 200 || d.spec.GetSize() != 1000 || d.spec.GetIntervalNs() != int64(time.Second) ||
		d.spec.GetReverseOf() != "gw-1" {
		t.Fatalf("reverse dispatch %s %+v", d.agent, d.spec)
	}
	clock = clock.Add(10 * time.Minute)
	send("anchor-1", "anchor")
	if len(ts.dispatch) != 1 {
		t.Fatal("a second reverse trace for n1 inside 15m")
	}
	clock = clock.Add(6 * time.Minute)
	send("anchor-2", "anchor")
	if len(ts.dispatch) != 2 {
		t.Fatalf("%d dispatches 16m after the first, want 2", len(ts.dispatch))
	}
}

// A refusal stamps nothing: the next candidate is asked, and when every candidate refuses the
// next report of the node tries again.
func TestReverseTraceRefusalTriesTheNextAgent(t *testing.T) {
	ts := newTraceServer(t, nil)
	ts.refuse["n2/agent-2"] = true
	rep := testTraceReport("gw-1", "n1", "gateway", time.Now().UTC())
	if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
		t.Fatal(err)
	}
	if len(ts.dispatch) != 2 || ts.dispatch[1].agent != "n3/agent-3" {
		t.Fatalf("dispatches %+v, want n2 then n3", ts.dispatch)
	}
	ts.refuse["n3/agent-3"] = true
	ts.srv.traces().reverse.last = map[string]time.Time{}
	rep2 := testTraceReport("gw-2", "n1", "gateway", time.Now().UTC())
	if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep2)); err != nil {
		t.Fatal(err)
	}
	rep3 := testTraceReport("gw-3", "n1", "gateway", time.Now().UTC())
	if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep3)); err != nil {
		t.Fatal(err)
	}
	if len(ts.dispatch) != 6 {
		t.Fatalf("%d dispatches, want 6: each refused report asks both candidates again", len(ts.dispatch))
	}
}

// With segments known, the reverse trace comes from another segment.
func TestReverseTraceFromAnotherSegment(t *testing.T) {
	ts := newTraceServer(t, nil)
	ts.srv.traces().reverse.segmentOf = func(node string) string {
		if node == "n3" {
			return "198.51.100.1"
		}
		return "203.0.113.1"
	}
	rep := testTraceReport("gw-1", "n1", "gateway", time.Now().UTC())
	if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
		t.Fatal(err)
	}
	if len(ts.dispatch) != 1 || ts.dispatch[0].agent != "n3/agent-3" {
		t.Fatalf("dispatches %+v, want n3 (n2 shares n1's gateway)", ts.dispatch)
	}
}

func TestTracesHTTPAPI(t *testing.T) {
	store := NewTraceStore()
	t0 := time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)
	for i, node := range []string{"n1", "n2", "n1"} {
		rep := testTraceReport(fmt.Sprintf("r%d", i), node, "gateway", t0.Add(time.Duration(i)*time.Hour))
		store.Add(&rep, 100)
	}
	h := NewHTTPServer(NewRegistry(time.Minute), nil, prometheus.NewRegistry(), nil)
	h.SetTracesHandler(NewTracesHandler(store))
	get := func(path string) (int, string, string) {
		rec := httptest.NewRecorder()
		h.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody))
		return rec.Code, rec.Header().Get("Content-Type"), rec.Body.String()
	}

	code, _, body := get("/api/v1/traces?node=n1&since=" + t0.Add(30*time.Minute).Format(time.RFC3339))
	var list TraceList
	if err := json.Unmarshal([]byte(body), &list); code != http.StatusOK || err != nil || len(list.Traces) != 1 || list.Traces[0].ID != "r2" {
		t.Fatalf("list: %d %s", code, body)
	}
	code, _, body = get("/api/v1/traces?target=1.1.1.1")
	if err := json.Unmarshal([]byte(body), &list); code != http.StatusOK || err != nil || len(list.Traces) != 3 {
		t.Fatalf("list by target address: %d %s", code, body)
	}
	if code, _, _ = get("/api/v1/traces?since=2h"); code != http.StatusBadRequest {
		t.Fatalf("since=2h: %d, want 400", code)
	}
	code, ctype, body := get("/api/v1/traces/r1?format=text")
	if code != http.StatusOK || !strings.HasPrefix(ctype, "text/plain") ||
		!strings.Contains(body, "Trigger: gateway loss 6.0% over 60s at 2026-11-30T12:00:00Z") || !strings.Contains(body, "HOST: n2") {
		t.Fatalf("text: %d %s\n%s", code, ctype, body)
	}
	code, _, body = get("/api/v1/traces/r1")
	var one model.TraceReport
	if err := json.Unmarshal([]byte(body), &one); code != http.StatusOK || err != nil || one.SourceNode != "n2" {
		t.Fatalf("json: %d %s", code, body)
	}
	if code, _, _ = get("/api/v1/traces/nope"); code != http.StatusNotFound {
		t.Fatalf("unknown id: %d, want 404", code)
	}
	if code, _, _ = get("/api/v1/traces/r1?format=xml"); code != http.StatusBadRequest {
		t.Fatalf("format=xml: %d, want 400", code)
	}

	h.SetLeaderGate(true, func() bool { return false })
	if code, _, _ = get("/api/v1/traces"); code != http.StatusServiceUnavailable {
		t.Fatalf("standby: %d, want 503", code)
	}
}

func TestReverseRespectsTraceBounds(t *testing.T) {
	ts := newTraceServer(t, nil)
	rep := testTraceReport("r1", "n1", "anchor", time.Now())
	rep.Size, rep.Cycles = 65001, 1001
	_, _ = ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep))
	for _, d := range ts.dispatch {
		if d.spec.GetSize() > 65000 || d.spec.GetCycles() > 1000 {
			t.Errorf("dispatched outside MTR config limits: %v", d.spec)
		}
	}
}

func TestReverseUsesNodeAddress(t *testing.T) {
	ts := newTraceServer(t, nil)
	ctx := from("10.0.0.1:4000")
	// Simulate stale advisory metadata. The node lookup knows n1 as 192.0.2.1.
	meta := &pb.AgentMeta{Id: "n1/agent-1", NodeName: "n1", PodName: "agent-1", PodIp: "10.0.0.1", HostIp: "192.0.2.99"}
	if _, err := ts.srv.Register(ctx, &pb.RegisterRequest{Agent: meta}); err != nil {
		t.Fatal(err)
	}
	rep := testTraceReport("r1", "n1", "gateway", time.Now())
	if _, err := ts.srv.ReportTrace(ctx, traceRequest(t, meta.Id, &rep)); err != nil {
		t.Fatal(err)
	}
	for _, d := range ts.dispatch {
		if got := d.spec.GetDestinationAddress(); got != "192.0.2.1" {
			t.Errorf("asked %s to trace %s outside n1's node addresses", d.agent, got)
		}
	}
}
