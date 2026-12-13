-- +goose Up
-- +goose StatementBegin
CREATE TABLE segment_deletions (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stream       TEXT        NOT NULL,
    object_key   TEXT        NOT NULL DEFAULT '',
    path         TEXT        NOT NULL DEFAULT '',
    delete_after TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_segment_deletions_delete_after ON segment_deletions (delete_after);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_segment_deletions_object_key ON segment_deletions (object_key) WHERE object_key <> '';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE segment_deletions;
-- +goose StatementEnd
