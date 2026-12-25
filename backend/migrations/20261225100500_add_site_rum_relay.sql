-- +goose Up
-- +goose StatementBegin
ALTER TABLE sites
    ADD COLUMN rum_relay_enabled BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sites DROP COLUMN rum_relay_enabled;
-- +goose StatementEnd
