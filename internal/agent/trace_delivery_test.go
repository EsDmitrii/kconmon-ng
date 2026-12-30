package agent

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/uplink"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestTraceRingExpirationAndAcknowledgment(t *testing.T) {
	r := newTraceRing()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.add(&model.TraceReport{ID: "expired", End: now.Add(-traceRingMaxAge)})
	r.add(&model.TraceReport{ID: "live", End: now})
	if got := r.reports(); len(got) != 1 || got[0].ID != "live" {
		t.Fatal("retention boundary")
	}
	r.markDone("live", 0)
	if !r.entries[0].done {
		t.Fatal("ack ignored")
	}
	r.resendAll()
	if r.generation != 1 {
		t.Fatalf("first replay generation %d", r.generation)
	}
	r.markDone("live", 0)
	if r.entries[0].done {
		t.Fatal("stale ack accepted")
	}
}

func TestTraceDeliveryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := newTraceRing()
		start := time.Now()
		r.add(&model.TraceReport{ID: "retry", End: start})
		<-r.kick
		var attempts []time.Duration
		r.run(ctx, ringSenderFunc(func(context.Context, *model.TraceReport) error {
			attempts = append(attempts, time.Since(start))
			if len(attempts) == 4 {
				cancel()
			}
			return context.DeadlineExceeded
		}))
		if !slices.Equal(attempts, []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second}) {
			t.Fatalf("attempts %v", attempts)
		}
	})
}

func TestTraceLimitsFollowReload(t *testing.T) {
	cfg := reloadConfig(t)
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	next := cloneConfig(cfg)
	next.Checkers.MTR.Cycles++
	a.ApplyConfig(next)
	if a.traces.limits.engine.Cycles != next.Checkers.MTR.Cycles {
		t.Fatal("old cycle count after reload")
	}
	// The checker exposes no timeout accessor. Inspect the idle instance
	// before Run so this wiring test never needs a live trace socket.
	if got := time.Duration(reflect.ValueOf(a.mtrChecker).Elem().FieldByName("timeout").Int()); got != 2*time.Second {
		t.Fatalf("probe timeout %v", got)
	}
}

func TestUplinkObservations(t *testing.T) {
	s := NewScheduler(checker.Target{NodeName: "self"}, nil)
	s.SetSelfMetrics(metrics.NewPrometheusMetrics("test", prometheus.NewRegistry()))
	s.setUplinkGateway(func() string { t.Fatal("empty burst classified"); return "" })
	s.countPeerPackets(&checker.Target{}, &model.CheckResult{Type: model.CheckUDP, Details: &model.UDPDetails{}})
	s.SetUplinkChecker(nil)
	if s.uplinkGateway.Load() != nil {
		t.Fatal("retained disabled gateway")
	}
	uc := uplink.New(uplink.Config{}, uplink.Env{})
	s.SetUplinkChecker(uc)
	if s.uplinkGateway.Load() == nil {
		t.Fatal("missing gateway provider")
	}
	s.observeExternal(&model.CheckResult{Type: model.CheckExternal, Details: []model.ExternalDetails{{Name: "web", Address: "192.0.2.1"}}})
	// Route classification requires a discovered gateway. Inspect the
	// pending observation before the checker starts instead.
	if reflect.ValueOf(uc).Elem().FieldByName("via").Len() != 1 {
		t.Fatal("external observation dropped")
	}
	e := attachTestTracer(t, s).tracer
	s.observeUplinkTrace(&model.CheckResult{Type: model.CheckUplink, Details: &model.UplinkDetails{Targets: []model.UplinkTarget{
		{Name: "empty", Counted: true}, {Name: "edge", Counted: true, Sent: 10, Received: 9},
	}}})
	w := e.targets["anchor/edge"]
	if len(e.targets) != 1 || w == nil || len(w.samples) != 1 || w.samples[0].lost != 1 {
		t.Fatal("incorrect uplink accounting")
	}
}

func TestMalformedReportIsPermanentFailure(t *testing.T) {
	var client GRPCClient
	rep := model.TraceReport{Start: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := client.ReportTrace(t.Context(), &rep); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("marshal error should park report: %v", err)
	}
}
