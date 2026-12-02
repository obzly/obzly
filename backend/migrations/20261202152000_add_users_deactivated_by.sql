-- Who deactivated an account: 'admin' or 'scim'. SCIM may re-activate only
-- what SCIM deactivated; NULL on an inactive account (before this column)
-- counts as an admin's.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE users
    ADD COLUMN deactivated_by TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN deactivated_by;
-- +goose StatementEnd
