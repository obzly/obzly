-- Open dynamic registration: a client that never gets a token is deleted after
-- a day. Clients that already have refresh tokens count as used.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE oauth_clients
    ADD COLUMN used_at TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose StatementBegin
UPDATE oauth_clients c
SET used_at = c.created_at
WHERE EXISTS (SELECT 1 FROM oauth_refresh_tokens r WHERE r.client_id = c.client_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_oauth_clients_unused_created_at ON oauth_clients (created_at) WHERE used_at IS NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX idx_oauth_clients_unused_created_at;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE oauth_clients DROP COLUMN used_at;
-- +goose StatementEnd
