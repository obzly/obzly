-- +goose Up
-- +goose StatementBegin
CREATE TABLE ai_usage_rollup_projects (
    project_id   UUID        NOT NULL,
    kind         TEXT        NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (project_id, kind)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_usage_rollup_projects
    ADD CONSTRAINT fk_ai_usage_rollup_projects_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE ai_usage_rollup_hours (
    project_id  UUID        NOT NULL,
    kind        TEXT        NOT NULL,
    hour        TIMESTAMPTZ NOT NULL,
    built_at    TIMESTAMPTZ NOT NULL,
    settings    TEXT        NOT NULL DEFAULT '',
    segments    BYTEA       NOT NULL,
    rows_read   BIGINT      NOT NULL DEFAULT 0,
    bytes       BIGINT      NOT NULL DEFAULT 0,
    duration_ms BIGINT      NOT NULL DEFAULT 0,
    usable      BOOLEAN     NOT NULL DEFAULT TRUE,
    PRIMARY KEY (project_id, kind, hour)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_usage_rollup_hours
    ADD CONSTRAINT fk_ai_usage_rollup_hours_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE ai_usage_rollup_parts (
    project_id UUID        NOT NULL,
    kind       TEXT        NOT NULL,
    hour       TIMESTAMPTZ NOT NULL,
    part       TEXT        NOT NULL,
    data       BYTEA       NOT NULL,
    PRIMARY KEY (project_id, kind, hour, part)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_usage_rollup_parts
    ADD CONSTRAINT fk_ai_usage_rollup_parts_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE ai_usage_rollup_parts;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE ai_usage_rollup_hours;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE ai_usage_rollup_projects;
-- +goose StatementEnd
