-- +goose Up
-- Hours are only summarised for projects whose report was opened lately.
-- Projects that use Web analytics now count as opened today. Pods of the
-- release before don't know the columns: their inserts take the defaults
-- and their updates leave them alone.
-- +goose StatementBegin
ALTER TABLE web_analytics_settings
    ADD COLUMN build_enabled  BOOLEAN     NOT NULL DEFAULT TRUE,
    ADD COLUMN last_opened_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE web_analytics_sources
    ADD COLUMN count_in_totals BOOLEAN NOT NULL DEFAULT TRUE;
-- +goose StatementEnd

-- Totals before builds, as a worker storing an hour locks them: the other way
-- round, one that does so during the upgrade and this migration deadlock.
-- NULL: summarised before page views were counted.
-- +goose StatementBegin
ALTER TABLE web_analytics_totals
    ADD COLUMN page_views BIGINT;
-- +goose StatementEnd

-- NULL: summarised before late logs were looked for.
-- +goose StatementBegin
ALTER TABLE web_analytics_builds
    ADD COLUMN segments_hash TEXT,
    ADD COLUMN log_rows      BIGINT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE web_analytics_totals
    DROP COLUMN page_views;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE web_analytics_builds
    DROP COLUMN log_rows,
    DROP COLUMN segments_hash;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE web_analytics_sources
    DROP COLUMN count_in_totals;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE web_analytics_settings
    DROP COLUMN last_opened_at,
    DROP COLUMN build_enabled;
-- +goose StatementEnd
