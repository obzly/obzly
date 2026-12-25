-- +goose Up
-- +goose StatementBegin
CREATE TABLE rum_summary_buckets (
    project_id  UUID        NOT NULL,
    granularity TEXT        NOT NULL,
    bucket      TIMESTAMPTZ NOT NULL,
    built_at    TIMESTAMPTZ NOT NULL,
    complete    BOOLEAN     NOT NULL DEFAULT TRUE,
    rows_read   BIGINT      NOT NULL DEFAULT 0,
    bytes       BIGINT      NOT NULL DEFAULT 0,
    duration_ms BIGINT      NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, granularity, bucket)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE rum_summary_buckets
    ADD CONSTRAINT fk_rum_summary_buckets_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE rum_summaries (
    app_id      UUID        NOT NULL,
    granularity TEXT        NOT NULL,
    part        TEXT        NOT NULL,
    bucket      TIMESTAMPTZ NOT NULL,
    data        BYTEA       NOT NULL,
    PRIMARY KEY (app_id, granularity, part, bucket)
);
-- +goose StatementEnd

-- +goose StatementBegin
-- The data is gzipped already.
ALTER TABLE rum_summaries ALTER COLUMN data SET STORAGE EXTERNAL;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE rum_summaries
    ADD CONSTRAINT fk_rum_summaries_app_id
    FOREIGN KEY (app_id)
    REFERENCES rum_apps (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE rum_error_groups (
    app_id      UUID        NOT NULL,
    error_group TEXT        NOT NULL,
    first_seen  TIMESTAMPTZ NOT NULL,
    last_seen   TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (app_id, error_group)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE rum_error_groups
    ADD CONSTRAINT fk_rum_error_groups_app_id
    FOREIGN KEY (app_id)
    REFERENCES rum_apps (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_rum_error_groups_app_id_last_seen ON rum_error_groups (app_id, last_seen);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE rum_error_groups;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE rum_summaries;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE rum_summary_buckets;
-- +goose StatementEnd
