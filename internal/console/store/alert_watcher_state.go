package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store/gen"
)

// AlertWatcherStateStore keeps the alert webhook watcher's state between polls, for every replica
// and across restarts. The value is opaque here: webhooks owns its shape.
type AlertWatcherStateStore interface {
	// LoadAlertWatcherState returns the saved state, or nil when none was ever saved.
	LoadAlertWatcherState(ctx context.Context) (json.RawMessage, error)
	SaveAlertWatcherState(ctx context.Context, state json.RawMessage) error
}

var _ AlertWatcherStateStore = (*DB)(nil)

func (db *DB) LoadAlertWatcherState(ctx context.Context) (json.RawMessage, error) {
	start := time.Now()
	state, err := gen.New(db.pool).GetAlertWatcherState(ctx)
	err = wrapNoRows(err)
	if errors.Is(err, ErrNotFound) {
		db.observe(queryGetAlertWatcherState, start, resultOK)
		return nil, nil
	}
	db.observe(queryGetAlertWatcherState, start, queryResult(err))
	if err != nil {
		return nil, fmt.Errorf("store: load alert watcher state: %w", err)
	}
	return state, nil
}

func (db *DB) SaveAlertWatcherState(ctx context.Context, state json.RawMessage) error {
	start := time.Now()
	err := gen.New(db.pool).SaveAlertWatcherState(ctx, state)
	db.observe(querySaveAlertWatcherState, start, queryResult(err))
	if err != nil {
		return fmt.Errorf("store: save alert watcher state: %w", err)
	}
	return nil
}
