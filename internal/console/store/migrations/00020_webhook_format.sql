-- +goose Up
-- +goose StatementBegin

-- The body an endpoint receives. Every row that exists before this migration was delivered the
-- generic body, so the default keeps those deliveries byte-identical. No CHECK constraint, like
-- events: the closed set lives in store.WebhookInput.Validate, and a new format must not need a
-- migration.
ALTER TABLE webhooks ADD COLUMN IF NOT EXISTS format TEXT NOT NULL DEFAULT 'generic';
-- Telegram's sendMessage target; '' for every other format.
ALTER TABLE webhooks ADD COLUMN IF NOT EXISTS chat_id TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE webhooks DROP COLUMN IF EXISTS chat_id;
ALTER TABLE webhooks DROP COLUMN IF EXISTS format;
-- +goose StatementEnd
