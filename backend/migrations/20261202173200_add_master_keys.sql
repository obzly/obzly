-- The master key ring (docs/runbooks/master-key-rotation.md). key_id is a
-- fingerprint of the key; secret is NULL for a key supplied through
-- OBZLY_MASTER_KEY(_FILE), which never reaches the database. One key is
-- active (new values and sessions); the others only decrypt and verify until
-- retired. The server imports the old secret_keys row as the legacy key on
-- first start, which keeps writing the old format until a rotation.
-- +goose Up
-- +goose StatementBegin
CREATE TABLE master_keys (
    key_id       TEXT        PRIMARY KEY,
    secret       TEXT,
    legacy       BOOLEAN     NOT NULL DEFAULT FALSE,
    active       BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    activated_at TIMESTAMPTZ
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX idx_master_keys_one_active ON master_keys (active) WHERE active;
-- +goose StatementEnd

-- +goose Down
-- Keys added by a rotation are lost: roll back only before rotating.
-- +goose StatementBegin
DROP TABLE IF EXISTS master_keys;
-- +goose StatementEnd
