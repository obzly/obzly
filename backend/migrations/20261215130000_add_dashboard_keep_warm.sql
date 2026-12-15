-- +goose Up
-- +goose StatementBegin
ALTER TABLE dashboards
    ADD COLUMN keep_warm BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE dashboards DROP COLUMN keep_warm;
-- +goose StatementEnd
