-- +goose Up
-- +goose StatementBegin

-- Compaction plans from a project's segments below the cold level
-- (ListCompactable) and orders projects by that backlog
-- (CompactionBacklog). Cold segments are most of the catalog and never
-- merge again, so they stay out of the index.
CREATE INDEX idx_segments_compactable
    ON stream_segments (project_id, min_time)
    WHERE level < 2;

-- Upload reconciliation reads a stream's newest uploads (ListUploaded).
CREATE INDEX idx_segments_uploaded_at
    ON stream_segments (uploaded_at)
    WHERE uploaded_at IS NOT NULL;

-- The token filter backfill's queue (ListUploadedWithoutTokenBloom), on the
-- two streams that have filters only: on spans and metrics every uploaded
-- row would match. Empty once the backfill is done.
CREATE INDEX idx_segments_logs_token_bloom_backfill
    ON stream_segments_logs (max_time)
    WHERE uploaded_at IS NOT NULL AND object_key <> '' AND (stats IS NULL OR stats->>'token_bloom' IS NULL);

CREATE INDEX idx_segments_ai_logs_token_bloom_backfill
    ON stream_segments_ai_logs (max_time)
    WHERE uploaded_at IS NOT NULL AND object_key <> '' AND (stats IS NULL OR stats->>'token_bloom' IS NULL);

-- Retention marks the rollups of aging metrics segments by source
-- (MarkRollupsAged).
CREATE INDEX idx_segments_metrics_5m_source
    ON stream_segments_metrics_5m (project_id, (stats->>'source'));

CREATE INDEX idx_segments_metrics_1h_source
    ON stream_segments_metrics_1h (project_id, (stats->>'source'));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_segments_metrics_1h_source;
DROP INDEX IF EXISTS idx_segments_metrics_5m_source;
DROP INDEX IF EXISTS idx_segments_ai_logs_token_bloom_backfill;
DROP INDEX IF EXISTS idx_segments_logs_token_bloom_backfill;
DROP INDEX IF EXISTS idx_segments_uploaded_at;
DROP INDEX IF EXISTS idx_segments_compactable;

-- +goose StatementEnd
