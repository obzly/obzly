-- +goose Up
-- +goose StatementBegin
-- Browser sessions: a short access token in memory plus a rotating refresh token
-- in an HttpOnly cookie. One family per sign-in; reusing a rotated token revokes it.
CREATE TABLE session_refresh_tokens (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    family_id         UUID NOT NULL,
    user_id           UUID NOT NULL,
    token_hash        TEXT NOT NULL,
    signed_in_at      TIMESTAMPTZ NOT NULL,
    claims            JSONB NOT NULL DEFAULT '{}'::jsonb,
    family_expires_at TIMESTAMPTZ NOT NULL,
    used_at           TIMESTAMPTZ,
    revoked_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE session_refresh_tokens
    ADD CONSTRAINT fk_session_refresh_tokens_user_id
    FOREIGN KEY (user_id)
    REFERENCES users (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX idx_session_refresh_tokens_token_hash ON session_refresh_tokens (token_hash);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_session_refresh_tokens_family_id ON session_refresh_tokens (family_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_session_refresh_tokens_user_id ON session_refresh_tokens (user_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_session_refresh_tokens_family_expires_at ON session_refresh_tokens (family_expires_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS session_refresh_tokens;
-- +goose StatementEnd
