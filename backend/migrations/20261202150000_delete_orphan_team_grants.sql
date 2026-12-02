-- Team grants on Sites that were deleted: a Site re-registered under the same
-- id would inherit them. Deleting a Site now removes its grants.
-- +goose Up
-- +goose StatementBegin
DELETE FROM team_grants
WHERE site_id <> ''
  AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = team_grants.site_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SELECT 1;
-- +goose StatementEnd
