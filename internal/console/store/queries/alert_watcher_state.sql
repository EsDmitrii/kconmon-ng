-- name: GetAlertWatcherState :one
SELECT state FROM alert_watcher_state WHERE id = 1;

-- name: SaveAlertWatcherState :exec
INSERT INTO alert_watcher_state (id, state, updated_at)
VALUES (1, $1, now())
ON CONFLICT (id) DO UPDATE SET state = EXCLUDED.state, updated_at = EXCLUDED.updated_at;
