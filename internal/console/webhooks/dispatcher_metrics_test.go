package webhooks

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/EsDmitrii/kconmon-ng/internal/console/metrics"
)

// The chart's KconmonConsoleWebhookDeliveryFailing counts failed deliveries with increase(): a counter
// born at its first failure has no earlier sample to rise from, and Prometheus and VictoriaMetrics
// disagree on whether that first failure counts.
func TestNewExportsTheDeliveryOutcomesTheAlertReadsAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	d, err := New(testKey, newFakeStore(), metrics.New("kconmon_ng", reg))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.Close)

	n, err := testutil.GatherAndCount(reg, "kconmon_ng_console_webhook_deliveries_total")
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	if n != 2 {
		t.Fatalf("webhook_deliveries_total has %d series before any delivery, want 2 (ok, failed)", n)
	}
	for _, result := range []string{resultOK, resultFailed} {
		if got := testutil.ToFloat64(d.m.WebhookDeliveries.WithLabelValues(result)); got != 0 {
			t.Errorf("webhook_deliveries_total{result=%q} = %v, want 0", result, got)
		}
	}
}
