package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/console/cache"
	"github.com/EsDmitrii/kconmon-ng/internal/console/controllerclient"
	"github.com/EsDmitrii/kconmon-ng/internal/console/events"
	"github.com/EsDmitrii/kconmon-ng/internal/console/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// traceController is a controller HTTP API with a ring of episode traces.
type traceController struct {
	caps       []string
	reports    []model.TraceReport
	traceCalls atomic.Int64
	since      atomic.Value // string: the last ?since=
}

func (c *traceController) start(t *testing.T) *controllerclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "3.0.0", "capabilities": c.caps})
		case "/api/v1/traces":
			c.traceCalls.Add(1)
			c.since.Store(r.URL.Query().Get("since"))
			_ = json.NewEncoder(w).Encode(map[string]any{"traces": c.reports})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return controllerclient.New(srv.URL, 5*time.Second)
}

type traceSink struct {
	mu  sync.Mutex
	ids []string
}

func (s *traceSink) RecordTrace(_ context.Context, rep *model.TraceReport) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, rep.ID)
	return true, nil
}

func (s *traceSink) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ids...)
}

func traceReport(id, node string) model.TraceReport {
	start := time.Date(2026, 11, 30, 11, 11, 42, 0, time.UTC)
	return model.TraceReport{
		ID: id, SourceNode: node, NetworkMode: model.TraceNetworkHost, Mode: model.TraceModeICMP,
		Destination: model.TraceDestination{Kind: "gateway", Address: "213.133.96.127"},
		Size:        1000, Cycles: 200, Interval: time.Second, Start: start, End: start.Add(200 * time.Second),
		Trigger: model.TraceTrigger{Kind: "gateway", LossRatio: 0.06, Window: time.Minute, At: start},
		Reached: true,
	}
}

func runIngester(t *testing.T, ing *events.Ingester) {
	t.Helper()
	ing.SetConnectGrace(preconditionGrace)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); ing.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitFor(t, "the ingester to establish a stream", ing.Healthy)
}

// A trace.completed event is stored through the trace sink and is not a live-feed event.
func TestIngesterRecordsTraceCompletedAndKeepsItOffTheLiveFeed(t *testing.T) {
	ctrl := (&traceController{caps: []string{"events"}}).start(t)
	fake, addr := startFakeEventStream(t)
	bus := cache.NewInProcessBus()
	msgs, unsubscribe := bus.Subscribe(liveBusTopic)
	defer unsubscribe()
	sink := &traceSink{}
	runIngester(t, events.NewIngester(ctrl, addr, bus, newTestMetrics(), events.WithTraceSink(sink, 0)))

	rep := traceReport("2b0c6a0e-6f0a-4a63-9d4f-111111111111", "adm-kuber-10")
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	fake.send(t, &pb.Event{Seq: 3, Timestamp: timestamppb.Now(), Payload: &pb.Event_TraceCompleted{TraceCompleted: &pb.TraceCompleted{
		Id: rep.ID, SourceNode: rep.SourceNode, DestinationKind: "gateway", ReportJson: raw,
	}}})
	waitFor(t, "the trace to reach the sink", func() bool { return len(sink.got()) == 1 })
	if got := sink.got()[0]; got != rep.ID {
		t.Errorf("sink got %q, want %q", got, rep.ID)
	}
	select {
	case m := <-msgs:
		t.Errorf("trace.completed reached the live feed: %s", m.Data)
	case <-time.After(100 * time.Millisecond):
	}
}

// Every established stream reads the leader's ring back over the backfill window, so a trace
// announced while the console was away still arrives; a controller without "traces" is not asked.
func TestIngesterBackfillsTracesOnConnect(t *testing.T) {
	for _, tc := range []struct {
		name  string
		caps  []string
		calls int64
	}{
		{name: "traces advertised", caps: []string{"events", "traces"}, calls: 1},
		{name: "older controller", caps: []string{"events"}, calls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &traceController{caps: tc.caps, reports: []model.TraceReport{
				traceReport("r-1", "n1"), traceReport("r-2", "n2"),
			}}
			ctrl := c.start(t)
			_, addr := startFakeEventStream(t)
			sink := &traceSink{}
			before := time.Now()
			runIngester(t, events.NewIngester(ctrl, addr, cache.NewInProcessBus(), newTestMetrics(),
				events.WithTraceSink(sink, 48*time.Hour)))

			if tc.calls == 0 {
				time.Sleep(200 * time.Millisecond)
				if n := c.traceCalls.Load(); n != 0 || len(sink.got()) != 0 {
					t.Fatalf("an older controller was asked for traces: calls=%d stored=%v", n, sink.got())
				}
				return
			}
			waitFor(t, "the backfill to store both reports", func() bool { return len(sink.got()) == 2 })
			since, err := time.Parse(time.RFC3339, c.since.Load().(string))
			if err != nil {
				t.Fatalf("since = %q: %v", c.since.Load(), err)
			}
			if want := before.Add(-48 * time.Hour); since.Before(want.Add(-2*time.Second)) || since.After(want.Add(2*time.Second)) {
				t.Errorf("since = %v, want about %v (the retention window)", since, want)
			}
		})
	}
}

// outcomeSink answers per report: "fail" is a write error, a report seen before is on file already.
type outcomeSink struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (s *outcomeSink) RecordTrace(_ context.Context, rep *model.TraceReport) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rep.ID == "fail" {
		return false, errors.New("database is gone")
	}
	if s.seen[rep.ID] {
		return false, nil
	}
	s.seen[rep.ID] = true
	return true, nil
}

// Every trace outcome is counted, so a console that cannot write episode traces shows on /metrics
// and not only in a WARN line.
func TestIngesterCountsTraceOutcomes(t *testing.T) {
	ctrl := (&traceController{caps: []string{"events"}}).start(t)
	fake, addr := startFakeEventStream(t)
	m := metrics.New("kconmon_ng", prometheus.NewRegistry())
	runIngester(t, events.NewIngester(ctrl, addr, cache.NewInProcessBus(), m,
		events.WithTraceSink(&outcomeSink{seen: map[string]bool{}}, 0)))

	seq := uint64(3)
	for _, id := range []string{"r-1", "r-1", "fail", ""} {
		raw := []byte("{not json")
		if id != "" {
			var err error
			if raw, err = json.Marshal(traceReport(id, "n1")); err != nil {
				t.Fatal(err)
			}
		}
		seq++
		fake.send(t, &pb.Event{Seq: seq, Timestamp: timestamppb.Now(), Payload: &pb.Event_TraceCompleted{
			TraceCompleted: &pb.TraceCompleted{Id: id, SourceNode: "n1", DestinationKind: "gateway", ReportJson: raw},
		}})
	}
	count := func(result string) float64 { return testutil.ToFloat64(m.TracesPersisted.WithLabelValues(result)) }
	waitFor(t, "all four traces to be counted", func() bool {
		return count("ok")+count("conflict")+count("error")+count("invalid") == 4
	})
	for _, result := range []string{"ok", "conflict", "error", "invalid"} {
		if got := count(result); got != 1 {
			t.Errorf("traces_persisted_total{result=%q} = %v, want 1", result, got)
		}
	}
}
