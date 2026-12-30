-- +goose Up
-- Existing runs have already contributed to trace_count. Only new episodes
-- can leave a retryable projection behind.
ALTER TABLE check_runs ADD COLUMN episode_pending boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE check_runs DROP COLUMN episode_pending;
