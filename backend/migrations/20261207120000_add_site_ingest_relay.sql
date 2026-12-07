-- +goose Up
-- +goose StatementBegin
ALTER TABLE sites
    ADD COLUMN ingest_relay_enabled BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sites DROP COLUMN ingest_relay_enabled;
-- +goose StatementEnd
