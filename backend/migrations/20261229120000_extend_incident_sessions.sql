-- One outage is one incident: the correlation worker now extends a stored
-- session while its signals keep coming, instead of storing one per scan, and
-- a synthetic monitor's failed runs are an incident of that monitor.
--
-- Every new column has a default, so a worker of the previous version keeps
-- inserting rows during a rolling upgrade. Its rows, like all from before
-- this migration, have services '[]' and are never extended.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE incident_sessions
    ADD COLUMN services      JSONB   NOT NULL DEFAULT '[]', -- every service of the incident, sorted
    ADD COLUMN monitor_id    TEXT    NOT NULL DEFAULT '',   -- set: a synthetic monitor's incident
    ADD COLUMN error_logs    BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN error_spans   BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN quiet_seconds INTEGER NOT NULL DEFAULT 900;  -- open this long after window_end
-- +goose StatementEnd

-- The incidents still open near a time, and the list by latest activity.
-- +goose StatementBegin
CREATE INDEX idx_incident_sessions_project_window_end
    ON incident_sessions (project_id, window_end);
-- +goose StatementEnd

-- An incident now holds days of signals: its first, its latest, and those of
-- a few minutes are read without the rest.
-- +goose StatementBegin
CREATE INDEX idx_incident_session_signals_session_occurred
    ON incident_session_signals (session_id, occurred_at);
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX idx_incident_session_signals_session_id;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE incident_notifications
    ADD COLUMN monitor_id    TEXT    NOT NULL DEFAULT '',
    ADD COLUMN quiet_seconds INTEGER NOT NULL DEFAULT 900; -- it ends after this long without a signal
-- +goose StatementEnd

-- A scan looks for the incidents its signals continue, ended ones too, which
-- idx_incident_notifications_open doesn't have.
-- +goose StatementBegin
CREATE INDEX idx_incident_notifications_project_last_seen
    ON incident_notifications (project_id, last_seen_at);
-- +goose StatementEnd

-- An incident's notification waits for the one before it on the channel.
-- +goose StatementBegin
CREATE INDEX idx_notification_outbox_unsent
    ON notification_outbox (channel_id, fingerprint, created_at) WHERE sent_at IS NULL AND failed_at IS NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX idx_notification_outbox_unsent;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX idx_incident_notifications_project_last_seen;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE incident_notifications
    DROP COLUMN quiet_seconds,
    DROP COLUMN monitor_id;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_incident_session_signals_session_id ON incident_session_signals (session_id);
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX idx_incident_session_signals_session_occurred;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX idx_incident_sessions_project_window_end;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE incident_sessions
    DROP COLUMN quiet_seconds,
    DROP COLUMN error_spans,
    DROP COLUMN error_logs,
    DROP COLUMN monitor_id,
    DROP COLUMN services;
-- +goose StatementEnd
