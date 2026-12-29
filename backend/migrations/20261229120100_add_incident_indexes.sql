-- The indexes for 20261229120000, built CONCURRENTLY (so outside a
-- transaction): the stored signals can be hundreds of millions of rows, and
-- pods of the previous version go on reading and writing them meanwhile.
-- One that is there already (built by hand before the upgrade, see
-- docs/runbooks/upgrade.md) is kept.

-- +goose NO TRANSACTION

-- +goose Up
-- A build that was cut off leaves its index invalid: never used, and
-- IF NOT EXISTS would keep it. One still being built is invalid too: Postgres
-- goes on after the pod that asked for it is gone, and it may be an
-- operator's, so those are waited for. COMMIT, because a build waits for
-- every older transaction, and lock_timeout, because a DROP that waits for a
-- long query would hold up everything after it. A build gives up its locks
-- just before the commit that makes the index valid (pg_index.xmax is that
-- transaction then), so it is looked at again under the table's lock.
-- +goose StatementBegin
DO $$
DECLARE
    leftover REGCLASS;
    of_table REGCLASS;
BEGIN
    LOOP
        -- By the locks: whose table a build is on, only its own role may read.
        IF EXISTS (
            SELECT 1 FROM pg_stat_progress_create_index b
            JOIN pg_locks l ON l.pid = b.pid AND l.locktype = 'relation'
            JOIN pg_database d ON d.oid = l.database AND d.datname = current_database()
            WHERE l.relation IN (
                'incident_sessions'::regclass, 'incident_session_signals'::regclass,
                'incident_notifications'::regclass, 'notification_outbox'::regclass)
        ) THEN
            COMMIT;
            PERFORM pg_sleep(1);
            COMMIT;
            CONTINUE;
        END IF;
        SELECT i.indexrelid, i.indrelid INTO leftover, of_table
        FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
        WHERE NOT i.indisvalid AND pg_table_is_visible(c.oid) AND c.relname = ANY(ARRAY[
            'idx_incident_sessions_project_window_end',
            'idx_incident_sessions_pending',
            'idx_incident_session_signals_session_occurred',
            'idx_incident_notifications_project_last_seen',
            'idx_notification_outbox_unsent'])
        LIMIT 1;
        EXIT WHEN NOT FOUND;
        BEGIN
            PERFORM set_config('lock_timeout', '500ms', TRUE);
            EXECUTE format('LOCK TABLE %s IN SHARE UPDATE EXCLUSIVE MODE', of_table);
            PERFORM 1 FROM pg_index i
            WHERE i.indexrelid = leftover AND NOT i.indisvalid AND NOT EXISTS (
                SELECT 1 FROM pg_locks l WHERE l.locktype = 'transactionid' AND l.transactionid = i.xmax);
            IF FOUND THEN
                EXECUTE format('DROP INDEX %s', leftover);
            END IF;
        EXCEPTION WHEN lock_not_available THEN
            NULL;
        END;
        COMMIT;
        PERFORM pg_sleep(1);
        COMMIT;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- The incidents still open near a time, and the list by latest activity.
-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_incident_sessions_project_window_end
    ON incident_sessions (project_id, window_end);
-- +goose StatementEnd

-- The incidents with signals the notifications haven't counted.
-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_incident_sessions_pending
    ON incident_sessions (project_id, pending_to) WHERE pending_to IS NOT NULL;
-- +goose StatementEnd

-- An incident now holds days of signals: its first, its latest, and those of
-- a few minutes are read without the rest.
-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_incident_session_signals_session_occurred
    ON incident_session_signals (session_id, occurred_at);
-- +goose StatementEnd

-- A scan looks for the incidents its signals continue, ended ones too, which
-- idx_incident_notifications_open doesn't have.
-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_incident_notifications_project_last_seen
    ON incident_notifications (project_id, last_seen_at);
-- +goose StatementEnd

-- An incident's notification waits for the one before it on the channel.
-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_notification_outbox_unsent
    ON notification_outbox (channel_id, fingerprint, created_at)
    WHERE sent_at IS NULL AND failed_at IS NULL;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS idx_incident_session_signals_session_id;
-- +goose StatementEnd

-- Not recorded as done with an index missing: the next start tries again.
-- +goose StatementBegin
DO $$
DECLARE
    missing TEXT;
BEGIN
    SELECT string_agg(wanted.name, ', ') INTO missing
    FROM unnest(ARRAY[
        'idx_incident_sessions_project_window_end',
        'idx_incident_sessions_pending',
        'idx_incident_session_signals_session_occurred',
        'idx_incident_notifications_project_last_seen',
        'idx_notification_outbox_unsent']) AS wanted(name)
    WHERE NOT EXISTS (
        SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
        WHERE c.relname = wanted.name AND pg_table_is_visible(c.oid) AND i.indisvalid);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'indexes not built: %', missing;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_incident_session_signals_session_id
    ON incident_session_signals (session_id);
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS idx_notification_outbox_unsent;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS idx_incident_notifications_project_last_seen;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS idx_incident_session_signals_session_occurred;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS idx_incident_sessions_pending;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS idx_incident_sessions_project_window_end;
-- +goose StatementEnd
