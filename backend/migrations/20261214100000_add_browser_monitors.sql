-- +goose Up
-- +goose StatementBegin
ALTER TABLE synthetic_probe_members
    ADD COLUMN browser  BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN browsers JSONB   NOT NULL DEFAULT '[]';
-- +goose StatementEnd

-- Failure screenshots of browser monitors. A row outlives its project (project_id becomes NULL) until
-- the sweep has deleted its picture.
-- +goose StatementBegin
CREATE TABLE synthetic_screenshots (
    id         UUID PRIMARY KEY,
    project_id UUID REFERENCES projects (id) ON DELETE SET NULL,
    path       TEXT        NOT NULL,
    in_bucket  BOOLEAN     NOT NULL,
    size_bytes INTEGER     NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_synthetic_screenshots_project ON synthetic_screenshots (project_id, created_at);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_synthetic_screenshots_created ON synthetic_screenshots (created_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE synthetic_screenshots;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE synthetic_probe_members DROP COLUMN browsers, DROP COLUMN browser;
-- +goose StatementEnd
