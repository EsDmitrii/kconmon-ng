package webhooks

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// KconmonConsoleWebhookDeliveryFailing reads these per endpoint: it fires on the first final failure
// and resolves on the next success, whichever replica delivered.
func TestRefreshStateExportsEachEnabledEndpointFromItsRow(t *testing.T) {
	st := newFakeStore()
	d, m, _ := newTestDispatcher(t, st)
	failingID := st.add(t, d, "http://127.0.0.1:1/a", []string{store.WebhookEventIncidentCreated}, true, 2)
	at := time.Date(2026, 11, 15, 10, 0, 0, 500_000_000, time.UTC)
	st.mu.Lock()
	h := st.hooks[failingID]
	h.LastAttempt = &at
	st.hooks[failingID] = h
	st.mu.Unlock()
	okID := st.add(t, d, "http://127.0.0.1:1/b", []string{store.WebhookEventIncidentCreated}, true, 0)
	offID := st.add(t, d, "http://127.0.0.1:1/c", []string{store.WebhookEventIncidentCreated}, false, 5)

	d.refreshState(context.Background())

	if got := testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(failingID)); got != 1 {
		t.Errorf("failing{%s} = %v, want 1", failingID, got)
	}
	if got := testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(okID)); got != 0 {
		t.Errorf("failing{%s} = %v, want 0", okID, got)
	}
	if got := testutil.ToFloat64(m.WebhookEndpointLastDelivery.WithLabelValues(failingID)); got != float64(at.Unix()) {
		t.Errorf("last_delivery{%s} = %v, want %d (whole seconds)", failingID, got, at.Unix())
	}
	if n := testutil.CollectAndCount(m.WebhookEndpointFailing); n != 2 {
		t.Errorf("failing has %d series, want 2: a disabled endpoint has none", n)
	}
	if n := testutil.CollectAndCount(m.WebhookEndpointLastDelivery); n != 1 {
		t.Errorf("last_delivery has %d series, want 1: none before an endpoint's first delivery", n)
	}

	// Deleted, or switched off: not failing at once, so a page on it resolves without waiting out the
	// rules' hold of a vanished series.
	st.mu.Lock()
	delete(st.hooks, okID)
	st.order = []string{failingID, offID}
	h = st.hooks[failingID]
	h.Enabled = false
	st.hooks[failingID] = h
	st.mu.Unlock()
	d.refreshState(context.Background())
	if n := testutil.CollectAndCount(m.WebhookEndpointFailing); n != 2 {
		t.Errorf("failing has %d series after a delete and a disable, want 2 kept for stateRetired", n)
	}
	for _, id := range []string{failingID, okID} {
		if got := testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(id)); got != 0 {
			t.Errorf("failing{%s} = %v after a delete or a disable, want 0", id, got)
		}
	}
	if got := testutil.ToFloat64(m.WebhookEndpointLastDelivery.WithLabelValues(failingID)); got != float64(at.Unix()) {
		t.Errorf("last_delivery{%s} = %v after a disable, want %d kept", failingID, got, at.Unix())
	}
}

// An endpoint switched off or deleted reads not failing for stateRetired, then loses its series; one
// switched on again within it reads its row again.
func TestRefreshStateRetiresAGoneEndpointAtZeroThenDropsIt(t *testing.T) {
	st := newFakeStore()
	d, m, _ := newTestDispatcher(t, st)
	goneID := st.add(t, d, "http://127.0.0.1:1/a", []string{store.WebhookEventIncidentCreated}, true, 3)
	backID := st.add(t, d, "http://127.0.0.1:1/b", []string{store.WebhookEventIncidentCreated}, true, 3)
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	d.refreshState(context.Background())

	setEnabled := func(id string, on bool) {
		st.mu.Lock()
		h := st.hooks[id]
		h.Enabled = on
		st.hooks[id] = h
		st.mu.Unlock()
	}
	setEnabled(goneID, false)
	setEnabled(backID, false)
	d.refreshState(context.Background())
	now = now.Add(stateRetired / 2)
	setEnabled(backID, true)
	d.refreshState(context.Background())
	if got := testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(backID)); got != 1 {
		t.Errorf("failing{%s} = %v switched on again, want 1 from its row", backID, got)
	}
	now = now.Add(stateRetired/2 - time.Second)
	d.refreshState(context.Background())
	if n := testutil.CollectAndCount(m.WebhookEndpointFailing); n != 2 {
		t.Errorf("failing has %d series a second before stateRetired, want 2", n)
	}
	now = now.Add(time.Second)
	d.refreshState(context.Background())
	if n := testutil.CollectAndCount(m.WebhookEndpointFailing); n != 1 {
		t.Errorf("failing has %d series at stateRetired, want 1: the switched-off endpoint's goes", n)
	}
	if got := testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(backID)); got != 1 {
		t.Errorf("failing{%s} = %v, want 1: switched on again, it is not retired", backID, got)
	}
	// Switched off once more, it gets its full stateRetired again.
	setEnabled(backID, false)
	d.refreshState(context.Background())
	if n := testutil.CollectAndCount(m.WebhookEndpointFailing); n != 1 {
		t.Errorf("failing has %d series right after the second switch-off, want 1 at 0", n)
	}
}

// A replica that cannot read the rows keeps its last values for a while, then drops them rather than
// holding an endpoint failing that another replica has since delivered to.
func TestRefreshStateKeepsTheLastReadThenDropsIt(t *testing.T) {
	st := newFakeStore()
	d, m, _ := newTestDispatcher(t, st)
	id := st.add(t, d, "http://127.0.0.1:1/a", []string{store.WebhookEventIncidentCreated}, true, 1)
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	d.refreshState(context.Background())

	st.mu.Lock()
	st.listErr = errors.New("database down")
	st.mu.Unlock()
	now = now.Add(stateStaleAfter)
	d.refreshState(context.Background())
	if got := testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(id)); got != 1 {
		t.Errorf("failing{%s} = %v %v after the last read, want 1 kept", id, got, stateStaleAfter)
	}
	now = now.Add(time.Second)
	d.refreshState(context.Background())
	if n := testutil.CollectAndCount(m.WebhookEndpointFailing); n != 0 {
		t.Errorf("failing has %d series past stateStaleAfter without a read, want 0", n)
	}
}

// The delivering replica's own series follow its outcome at once, not a poll later: a final failure
// sets failing, the next success clears it.
func TestRunRefreshesTheStateOnEachOutcome(t *testing.T) {
	st := newFakeStore()
	d, m, sl := newTestDispatcher(t, st)
	sl.block = nil
	rec := newReceiver(t, http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError, http.StatusOK)
	id := st.add(t, d, rec.srv.URL, []string{store.WebhookEventIncidentCreated}, true, 0)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.Run(ctx)

	waitFailing := func(want float64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if testutil.CollectAndCount(m.WebhookEndpointFailing) == 1 &&
				testutil.ToFloat64(m.WebhookEndpointFailing.WithLabelValues(id)) == want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("failing{%s} never reached %v", id, want)
	}
	waitFailing(0)
	d.Notify(context.Background(), store.WebhookEventIncidentCreated, testIncident())
	st.waitOutcomes(t, 1)
	waitFailing(1)
	d.Notify(context.Background(), store.WebhookEventIncidentCreated, testIncident())
	st.waitOutcomes(t, 2)
	waitFailing(0)
}

// The endpoint label carries the id: for Slack and Telegram the URL is the credential, and every
// series reaches whoever reads the scrape (row 77).
func TestEndpointSeriesAreLabelledByIDNeverByURL(t *testing.T) {
	st := newFakeStore()
	d, m, _ := newTestDispatcher(t, st)
	const hook = "https://hooks.slack.example.com/services/T000/B000/credential-path"
	id := st.add(t, d, hook, []string{store.WebhookEventAlertFired}, true, 1)
	at := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	st.mu.Lock()
	h := st.hooks[id]
	h.LastAttempt = &at
	st.hooks[id] = h
	st.mu.Unlock()

	d.refreshState(context.Background())

	seen := 0
	for _, c := range []prometheus.Collector{m.WebhookEndpointFailing, m.WebhookEndpointLastDelivery} {
		ch := make(chan prometheus.Metric, 8)
		c.Collect(ch)
		close(ch)
		for metric := range ch {
			var pb dto.Metric
			if err := metric.Write(&pb); err != nil {
				t.Fatal(err)
			}
			for _, lp := range pb.GetLabel() {
				seen++
				if lp.GetName() != "endpoint" || lp.GetValue() != id {
					t.Errorf("label %s=%q, want only endpoint=%q", lp.GetName(), lp.GetValue(), id)
				}
			}
		}
	}
	if seen != 2 {
		t.Errorf("saw %d labels, want one per gauge", seen)
	}
}
