package events_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/EsDmitrii/kconmon-ng/internal/console/cache"
	"github.com/EsDmitrii/kconmon-ng/internal/console/events"
	"github.com/EsDmitrii/kconmon-ng/internal/console/metrics"
)

const connectedMetric = "kconmon_ng_console_ingester_connected"

// The chart's KconmonConsoleIngesterDisconnected reads ingester_connected == 0: a console that never
// reaches the controller (a NetworkPolicy, a wrong address) must export 0, not nothing.
func TestIngesterExportsDisconnectedBeforeItsFirstStream(t *testing.T) {
	_, ctrl := startFakeController(t) // no capabilities: the ingester never connects
	addr, _ := countingListener(t)
	reg := prometheus.NewRegistry()
	ing := events.NewIngester(ctrl, addr, cache.NewInProcessBus(), metrics.New("kconmon_ng", reg))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); ing.Run(ctx) }()

	waitFor(t, "the ingester_connected series", func() bool {
		n, err := testutil.GatherAndCount(reg, connectedMetric)
		return err == nil && n == 1
	})
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() == connectedMetric {
			if got := mf.GetMetric()[0].GetGauge().GetValue(); got != 0 {
				t.Errorf("%s = %v before any stream, want 0", connectedMetric, got)
			}
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after ctx cancel")
	}
}

// Ingestion switched off is not a disconnection: no series, so the alert stays silent.
func TestDisabledIngesterExportsNoConnectedSeries(t *testing.T) {
	reg := prometheus.NewRegistry()
	ing := events.NewIngester(nil, "", cache.NewInProcessBus(), metrics.New("kconmon_ng", reg))
	ing.Run(context.Background())
	if n, err := testutil.GatherAndCount(reg, connectedMetric); err != nil || n != 0 {
		t.Errorf("%s has %d series with ingestion off (err %v), want 0", connectedMetric, n, err)
	}
}
