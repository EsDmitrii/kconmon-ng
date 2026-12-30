package webhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// AlertWatcherLockKey is the advisory-lock key every replica's poll runs under,
// crc32.ChecksumIEEE([]byte("kconmon-ng.webhooks.AlertWatcher")).
const AlertWatcherLockKey int64 = 2213577481

// alertWatcherStateVersion is the shape of the saved state; a row of another version is read as no
// state at all, which takes a fresh baseline.
const alertWatcherStateVersion = 1

// AlertStateStore keeps the watcher's state where every replica and the next process read it. The
// poll runs under the lock and reads the state the previous holder left, so each edge is delivered
// by one replica, once, and a restart or a failover delivers what the previous holder had not.
type AlertStateStore interface {
	WithAdvisoryLock(ctx context.Context, key int64, fn func(context.Context) error) (bool, error)
	store.AlertWatcherStateStore
}

var _ AlertStateStore = (*store.DB)(nil)

// watcherState is everything a poll reads and writes besides its seams.
type watcherState struct {
	V              int              `json:"v"`
	BaselineAt     time.Time        `json:"baselineAt"`
	Firing         map[string]Alert `json:"firing"`
	Suppressed     []string         `json:"suppressed"`
	Unchecked      []string         `json:"unchecked"`
	PendingResolve map[string]Alert `json:"pendingResolve"`
}

// tick is one poll: in process memory alone without a state store, else under the lock with the
// state loaded before and saved after. A replica that does not get the lock skips the poll: the
// holder is polling the same Prometheus.
func (w *AlertWatcher) tick(ctx context.Context) {
	if w.state == nil {
		w.poll(ctx)
		return
	}
	_, err := w.state.WithAdvisoryLock(ctx, AlertWatcherLockKey, func(ctx context.Context) error {
		if w.load(ctx) {
			w.poll(ctx)
			w.save(ctx)
		}
		return nil
	})
	if err != nil && ctx.Err() == nil && w.logs.allow("lock") {
		slog.Warn("alert webhook watcher: taking the poll lock failed, this replica skips the poll", "error", err)
	}
}

// load replaces the in-memory state with the saved one. It keeps memory when the last save failed
// and nobody wrote since: that poll's deliveries went out, and the older row would repeat them. A
// failed read freezes the poll, like a failed Prometheus read.
func (w *AlertWatcher) load(ctx context.Context) bool {
	raw, err := w.state.LoadAlertWatcherState(ctx)
	if err != nil {
		if w.logs.allow("state") {
			slog.Warn("alert webhook watcher: reading the saved state failed, nothing is delivered "+
				"until it can be read", "error", err)
		}
		return false
	}
	if w.dirty && bytes.Equal(raw, w.persisted) {
		return true
	}
	w.persisted, w.dirty = raw, false
	var st watcherState
	if raw != nil {
		if err := json.Unmarshal(raw, &st); err != nil || st.V != alertWatcherStateVersion {
			slog.Warn("alert webhook watcher: the saved state is unreadable, taking a fresh baseline",
				"version", st.V, "error", err)
			st = watcherState{}
		}
	}
	w.restore(&st)
	return true
}

// restore sets the poll's fields from st; a zero st is the state before the first baseline.
func (w *AlertWatcher) restore(st *watcherState) {
	w.baselined = st.V == alertWatcherStateVersion
	w.baselineAt = st.BaselineAt
	w.firing = orEmpty(st.Firing)
	w.pendingResolve = orEmpty(st.PendingResolve)
	w.suppressed = setOf(st.Suppressed)
	w.unchecked = setOf(st.Unchecked)
}

// save writes the state when it changed. A failed write keeps memory ahead of the row (see load);
// another replica that takes the lock first reads the older row and may deliver this poll's edges
// again, which beats losing them.
func (w *AlertWatcher) save(ctx context.Context) {
	if !w.baselined {
		return
	}
	raw, err := json.Marshal(watcherState{
		V:              alertWatcherStateVersion,
		BaselineAt:     w.baselineAt,
		Firing:         w.firing,
		Suppressed:     slices.Sorted(maps.Keys(w.suppressed)),
		Unchecked:      slices.Sorted(maps.Keys(w.unchecked)),
		PendingResolve: w.pendingResolve,
	})
	if err != nil {
		slog.Error("alert webhook watcher: encoding the state failed", "error", err)
		return
	}
	if !w.dirty && bytes.Equal(raw, w.persisted) {
		return
	}
	if err := w.state.SaveAlertWatcherState(ctx, raw); err != nil {
		w.dirty = true
		if w.logs.allow("save") {
			slog.Warn("alert webhook watcher: saving the state failed; another replica or a restart "+
				"may deliver this poll's edges again", "error", err)
		}
		return
	}
	w.persisted, w.dirty = raw, false
}

func orEmpty(m map[string]Alert) map[string]Alert {
	if m == nil {
		return map[string]Alert{}
	}
	return m
}

func setOf(keys []string) map[string]struct{} {
	out := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		out[k] = struct{}{}
	}
	return out
}
