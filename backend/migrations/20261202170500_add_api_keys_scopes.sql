-- Space-separated API key scopes. Every key ingests; 'cloud' also lets it post
-- cloud cost, advice and posture batches. Keys from before scopes existed keep
-- 'cloud', since deployed probes post with them; new keys start ingest-only.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE api_keys
    ADD COLUMN scopes TEXT NOT NULL DEFAULT 'ingest';
-- +goose StatementEnd

-- +goose StatementBegin
UPDATE api_keys SET scopes = 'ingest cloud';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE api_keys DROP COLUMN scopes;
-- +goose StatementEnd
