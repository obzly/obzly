-- MCP token scope and activity.
-- Tokens and OAuth grants can be limited to Sites, projects and toolsets
-- (space-separated; empty sites/projects = all). Rows from before this keep
-- every toolset ('all'), and so do rows an older replica writes during a
-- rolling upgrade; new code always writes the toolsets it grants.
-- MCP calls already land in audit_logs; token_id (a personal token, or an
-- OAuth grant's family) and category make them listable per token and filterable.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE access_tokens
    ADD COLUMN scope_sites    TEXT NOT NULL DEFAULT '',
    ADD COLUMN scope_projects TEXT NOT NULL DEFAULT '',
    ADD COLUMN toolsets       TEXT NOT NULL DEFAULT 'all';
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE oauth_refresh_tokens
    ADD COLUMN scope_sites    TEXT NOT NULL DEFAULT '',
    ADD COLUMN scope_projects TEXT NOT NULL DEFAULT '',
    ADD COLUMN toolsets       TEXT NOT NULL DEFAULT 'all';
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE audit_logs
    ADD COLUMN token_id UUID,
    ADD COLUMN category TEXT,
    ADD COLUMN details  JSONB;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_audit_logs_token_id ON audit_logs (token_id, created_at) WHERE token_id IS NOT NULL;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_audit_logs_category ON audit_logs (category, created_at) WHERE category IS NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_audit_logs_category;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX IF EXISTS idx_audit_logs_token_id;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE audit_logs
    DROP COLUMN details,
    DROP COLUMN category,
    DROP COLUMN token_id;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE oauth_refresh_tokens
    DROP COLUMN toolsets,
    DROP COLUMN scope_projects,
    DROP COLUMN scope_sites;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE access_tokens
    DROP COLUMN toolsets,
    DROP COLUMN scope_projects,
    DROP COLUMN scope_sites;
-- +goose StatementEnd
