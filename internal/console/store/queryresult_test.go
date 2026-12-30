package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/EsDmitrii/kconmon-ng/internal/console/metrics"
)

// pgx hands a cancelled caller back as context.Canceled itself (normalizeTimeoutError) or wrapped
// (contextAlreadyDoneError, pgxpool's acquire), and the store wraps it once more with %w.
func TestQueryResultLabelsACancelledCallerCanceled(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, "ok"},
		{"not found", fmt.Errorf("store: get: %w", ErrNotFound), "ok"},
		{"conflict", fmt.Errorf("store: create: %w", ErrAlreadyExists), "conflict"},
		{"canceled", context.Canceled, "canceled"},
		{"canceled, wrapped twice", fmt.Errorf("store: list: %w", fmt.Errorf("acquire: %w", context.Canceled)), "canceled"},
		{"deadline", context.DeadlineExceeded, "error"},
		{"database", errors.New("FATAL: terminating connection due to administrator command"), "error"},
	} {
		if got := queryResult(tc.err); got != tc.want {
			t.Errorf("%s: queryResult = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The event store and the k8s event writer classify their own failures; a closed tab cancelling a
// history page read must not land in result="error" there either.
func TestObserveCountsACancelledReadAsCanceled(t *testing.T) {
	m := metrics.New("kconmon_ng", prometheus.NewRegistry())
	db := &DB{m: m}
	db.observe(queryListK8sEvents, time.Now(), queryResult(fmt.Errorf("store: list: %w", context.Canceled)))
	s := &eventStore{m: m}
	s.observe(queryListTopologyEvents, time.Now(), queryResult(context.Canceled))

	for _, q := range []string{queryListK8sEvents, queryListTopologyEvents} {
		if got := testutil.ToFloat64(m.StoreQueries.WithLabelValues(q, "canceled")); got != 1 {
			t.Errorf("StoreQueries(%s, canceled) = %v, want 1", q, got)
		}
		if got := testutil.ToFloat64(m.StoreQueries.WithLabelValues(q, "error")); got != 0 {
			t.Errorf("StoreQueries(%s, error) = %v, want 0", q, got)
		}
	}
}
