-- +goose Up
-- +goose StatementBegin

-- The alert webhook watcher's state between polls: the firing set it last saw and the edges a
-- maintenance window holds. One row, written by whichever replica holds the watcher's advisory lock,
-- so a restart or a failover diffs Prometheus against what the previous holder delivered instead of
-- taking a fresh baseline. No row means no baseline has been taken yet.
CREATE TABLE IF NOT EXISTS alert_watcher_state (
    id         SMALLINT    PRIMARY KEY CHECK (id = 1),
    state      JSONB       NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS alert_watcher_state;
-- +goose StatementEnd
