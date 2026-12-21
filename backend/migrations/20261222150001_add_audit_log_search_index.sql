-- A trigram index for the audit log's "Search actions" (message ILIKE
-- '%term%'), which read every entry: about 1 s per 7 million entries, 2 ms
-- with the index. It needs the pg_trgm extension: where the database user may
-- not create it, the index is skipped and search works as before. Building it
-- blocks audit writes (about 5 s per million entries), so on an audit log of
-- more than 2 million entries it is skipped too; create it there by hand
-- without blocking (docs/configuration.md "Retention"):
--   CREATE EXTENSION IF NOT EXISTS pg_trgm;
--   CREATE INDEX CONCURRENTLY idx_audit_logs_message_trgm ON audit_logs USING gin (message gin_trgm_ops);

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    BEGIN
        CREATE EXTENSION IF NOT EXISTS pg_trgm;
    EXCEPTION WHEN OTHERS THEN
        RAISE NOTICE 'pg_trgm not available (%), audit log search stays unindexed', SQLERRM;
    END;
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')
        AND (SELECT reltuples FROM pg_class WHERE oid = 'audit_logs'::regclass) < 2000000 THEN
        BEGIN
            CREATE INDEX IF NOT EXISTS idx_audit_logs_message_trgm ON audit_logs USING gin (message gin_trgm_ops);
        EXCEPTION WHEN OTHERS THEN
            RAISE NOTICE 'audit log search index not built (%)', SQLERRM;
        END;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_audit_logs_message_trgm;
-- +goose StatementEnd
