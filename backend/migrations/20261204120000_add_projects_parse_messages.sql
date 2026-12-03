-- +goose Up
-- +goose StatementBegin
ALTER TABLE projects
    ADD COLUMN parse_json_messages BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE projects
    ADD COLUMN parse_kv_messages BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE projects DROP COLUMN parse_kv_messages;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE projects DROP COLUMN parse_json_messages;
-- +goose StatementEnd
