-- +goose Up
-- +goose StatementBegin
-- Sessions whose sign-in is older than this are refused ("sign out everywhere",
-- email change). NULL: no such cut-off.
ALTER TABLE users
    ADD COLUMN sessions_valid_after TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose StatementBegin
-- The root admin's bootstrap token stops working after this. NULL on an install
-- set up before it existed; such a token is replaced at the next startup.
ALTER TABLE users
    ADD COLUMN bootstrap_token_expires_at TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN IF EXISTS bootstrap_token_expires_at;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE users DROP COLUMN IF EXISTS sessions_valid_after;
-- +goose StatementEnd
