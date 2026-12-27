-- A worker cut off for a while may still hold the file of a segment given up
-- as lost, the only copy: its path keeps the worker from deleting it.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE lost_segments
    ADD COLUMN path TEXT NOT NULL DEFAULT '';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE lost_segments DROP COLUMN path;
-- +goose StatementEnd
