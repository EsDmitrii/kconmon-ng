//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// The watcher's row: none before the first save, the last save after, one row whatever the count.
func TestAlertWatcherStateRoundTrip(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	got, err := db.LoadAlertWatcherState(ctx)
	if err != nil || got != nil {
		t.Fatalf("Load before any save = %s, %v, want nil, nil", got, err)
	}
	for _, v := range []string{`{"v":1,"firing":{}}`, `{"v":1,"firing":{"r/x":{"ruleId":"r"}}}`} {
		if saveErr := db.SaveAlertWatcherState(ctx, json.RawMessage(v)); saveErr != nil {
			t.Fatalf("Save: %v", saveErr)
		}
		got, err = db.LoadAlertWatcherState(ctx)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if mustCanon(t, string(got)) != mustCanon(t, v) {
			t.Errorf("Load = %s, want %s", got, v)
		}
	}
}

// Two consoles on one database: the second replica's try-lock fails while the first polls.
func TestAlertWatcherLockIsExclusiveAcrossConnections(t *testing.T) {
	db := newWebhooksDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	other, err := store.Open(ctx, testDSN(t), 5, connectTimeout, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer other.Close()

	const key = 2213577481 // webhooks.AlertWatcherLockKey; store must not import webhooks
	var inner bool
	held, err := db.WithAdvisoryLock(ctx, key, func(ctx context.Context) error {
		got, innerErr := other.WithAdvisoryLock(ctx, key, func(context.Context) error { return nil })
		inner = got
		return innerErr
	})
	if err != nil || !held || inner {
		t.Fatalf("outer held %v, inner held %v, err %v: want only the outer", held, inner, err)
	}
}

func mustCanon(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(v)
	return string(out)
}
