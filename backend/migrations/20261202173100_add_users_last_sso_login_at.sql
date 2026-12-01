-- The last sign-in through an SSO connector. Access tokens of an account
-- that can only sign in through SSO stop working once it is older than
-- SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS, so removal at the identity provider ends
-- them. Existing SSO accounts start the clock at the upgrade.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE users
    ADD COLUMN last_sso_login_at TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose StatementBegin
UPDATE users
SET last_sso_login_at = NOW()
WHERE id IN (SELECT user_id FROM user_sso_identities);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN last_sso_login_at;
-- +goose StatementEnd
