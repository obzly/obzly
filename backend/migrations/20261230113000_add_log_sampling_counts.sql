-- +goose Up
-- +goose StatementBegin
-- What each log sampling rule removed, per project and hour, so the settings
-- can say it. rule_key is a hash of the rule's service, level and pattern:
-- rules have no id. Kept a week.
CREATE TABLE log_sampling_counts (
    project_id    UUID        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    hour          TIMESTAMPTZ NOT NULL,
    rule_key      TEXT        NOT NULL,
    matched       BIGINT      NOT NULL,
    removed       BIGINT      NOT NULL,
    older_pattern BOOLEAN     NOT NULL,
    last_at       TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (project_id, hour, rule_key)
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_log_sampling_counts_hour ON log_sampling_counts (hour);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE log_sampling_counts;
-- +goose StatementEnd
