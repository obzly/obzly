-- Open dynamic registration is capped per source (a hash of the caller's IP, or
-- its /64 for IPv6), so one caller can't fill the global cap. Older rows have
-- no source and count toward the global cap only.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE oauth_clients
    ADD COLUMN registered_from TEXT;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_oauth_clients_unused_registered_from
    ON oauth_clients (registered_from, created_at)
    WHERE used_at IS NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX idx_oauth_clients_unused_registered_from;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE oauth_clients DROP COLUMN registered_from;
-- +goose StatementEnd
