-- +goose Up
-- +goose StatementBegin
CREATE TABLE rum_apps (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id          UUID        NOT NULL,
    name                TEXT        NOT NULL,
    public_key          TEXT        NOT NULL,
    allowed_origins     TEXT        NOT NULL,
    sample_rate         INTEGER     NOT NULL DEFAULT 100,
    rate_limits_enabled BOOLEAN     NOT NULL DEFAULT TRUE,
    daily_limit         BIGINT      NOT NULL DEFAULT 2000000,
    trace_enabled       BOOLEAN     NOT NULL DEFAULT FALSE,
    trace_origins       TEXT        NOT NULL DEFAULT '',
    wait_for_consent    BOOLEAN     NOT NULL DEFAULT FALSE,
    remember_session    BOOLEAN     NOT NULL DEFAULT TRUE,
    country_enabled     BOOLEAN     NOT NULL DEFAULT TRUE,
    enabled             BOOLEAN     NOT NULL DEFAULT TRUE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE rum_apps
    ADD CONSTRAINT fk_rum_apps_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE rum_apps
    ADD CONSTRAINT chk_rum_apps_values
    CHECK (sample_rate BETWEEN 1 AND 100 AND daily_limit BETWEEN 1000 AND 1000000000);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX idx_rum_apps_public_key ON rum_apps (public_key);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX idx_rum_apps_project_name ON rum_apps (project_id, lower(name));
-- +goose StatementEnd

-- +goose StatementBegin
-- Visitors' events are their own stream. Rows a pre-release build put in the
-- default partition would block the new one.
DELETE FROM stream_segments WHERE stream = 'rum';
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE stream_segments_rum PARTITION OF stream_segments
    FOR VALUES IN ('rum') PARTITION BY RANGE (max_time);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE stream_segments_rum_default PARTITION OF stream_segments_rum DEFAULT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE stream_segments_rum;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE rum_apps;
-- +goose StatementEnd
