-- +goose Up
-- +goose StatementBegin
ALTER TABLE stream_segments
    ADD COLUMN compaction_retry_at TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose StatementBegin
-- Segments given up on until now are tried again over the next day, not all at
-- once: some took the worker down. Those of one project, stream and UTC day
-- share a time, so they still merge together.
UPDATE stream_segments
SET compaction_retry_at = now() + interval '1 minute' * mod(
    hashtext(project_id::text || stream || (min_time AT TIME ZONE 'UTC')::date::text)::bigint + 2147483648, 1440)
WHERE compaction_attempts >= 3;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE stream_segments DROP COLUMN compaction_retry_at;
-- +goose StatementEnd
