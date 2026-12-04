-- +goose Up
-- +goose StatementBegin
-- Ingestion status: refused records per source (the source identity of
-- ingestion_sources), per project, hour, signal and reason, with the newest
-- few samples, so the status page can say who sent them and what they looked
-- like. Kept a week, like ingestion_refusals.
CREATE TABLE ingestion_refusal_sources (
    project_id    UUID        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    hour          TIMESTAMPTZ NOT NULL,
    signal        TEXT        NOT NULL,
    reason        TEXT        NOT NULL,
    source_key    TEXT        NOT NULL,
    identified_by TEXT        NOT NULL,
    attributes    JSONB       NOT NULL DEFAULT '{}'::jsonb,
    count         BIGINT      NOT NULL,
    last_at       TIMESTAMPTZ NOT NULL,
    samples       JSONB       NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (project_id, hour, signal, reason, source_key)
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_ingestion_refusal_sources_hour ON ingestion_refusal_sources (hour);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE ingestion_refusal_sources;
-- +goose StatementEnd
