-- +goose Up
-- The controls behind a day's counts: a project's score counts a control once, however many
-- connections evaluate it, so days are only comparable with the control lists. NULL for days before
-- this release, and where a pod of the previous version wrote the row; those are added up by count.
-- +goose StatementBegin
ALTER TABLE posture_scores_daily
    ADD COLUMN passed_controls JSONB,
    ADD COLUMN failed_controls JSONB;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE posture_scores_daily
    DROP COLUMN IF EXISTS passed_controls,
    DROP COLUMN IF EXISTS failed_controls;
-- +goose StatementEnd
