-- +goose Up
-- +goose StatementBegin
-- The span of samples whose label values the label index left out (at its
-- cap, or a failed write): label lookups overlapping it read the series
-- stream instead of the index.
ALTER TABLE metric_series_coverage
    ADD COLUMN label_index_gap_from TIMESTAMPTZ,
    ADD COLUMN label_index_gap_to   TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose StatementBegin
-- Retention prunes the label index by last_seen every minute.
CREATE INDEX idx_metric_label_index_last_seen
    ON metric_label_index (project_id, last_seen);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX idx_metric_label_index_last_seen;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE metric_series_coverage
    DROP COLUMN label_index_gap_from,
    DROP COLUMN label_index_gap_to;
-- +goose StatementEnd
