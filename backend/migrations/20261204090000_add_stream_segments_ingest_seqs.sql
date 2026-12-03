-- +goose Up
-- +goose StatementBegin
ALTER TABLE stream_segments
    ADD COLUMN ingest_seqs BIGINT[],
    ADD COLUMN acked_at    TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE stream_segments
    DROP COLUMN acked_at,
    DROP COLUMN ingest_seqs;
-- +goose StatementEnd
