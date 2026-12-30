-- +goose Up
-- +goose StatementBegin

-- Version 4 starts with this upgrade: JSON messages keep their level and
-- text, access logs in more formats and health checks get their own
-- templates, and dates, addresses, URLs and lists are masked. A Site without
-- logs yet has no older hashes to compare against.
INSERT INTO log_pattern_versions (version, since)
SELECT 4, NOW()
WHERE EXISTS (SELECT 1 FROM stream_segments WHERE stream = 'logs')
ON CONFLICT (version) DO NOTHING;

-- What a pattern of an earlier version is called now, for saved searches,
-- dashboards and alerts that filter on its old hash. Found from its last lines
-- the first time such a filter runs, and kept because those lines expire.
CREATE TABLE log_pattern_aliases (
    project_id UUID        NOT NULL,
    old_hash   TEXT        NOT NULL,
    version    INT         NOT NULL,
    hashes     TEXT[]      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (project_id, old_hash, version)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE log_pattern_aliases;
DELETE FROM log_pattern_versions WHERE version = 4;
-- +goose StatementEnd
