-- +goose Up
-- last_seen_at: the last refresh that still recommended a change found done, so the days before it
-- are compared, not the days it was already done but not noticed. measure_after: when to try again to
-- measure what a done change saved.
-- +goose StatementBegin
ALTER TABLE cost_recommendation_states
    ADD COLUMN last_seen_at  TIMESTAMPTZ,
    ADD COLUMN measure_after TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE cost_recommendation_states
    DROP COLUMN IF EXISTS last_seen_at,
    DROP COLUMN IF EXISTS measure_after;
-- +goose StatementEnd
