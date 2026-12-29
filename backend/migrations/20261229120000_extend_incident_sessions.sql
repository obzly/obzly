-- One outage is one incident: the correlation worker now extends a stored
-- session while its signals keep coming, instead of storing one per scan, and
-- a synthetic monitor's failed runs are an incident of that monitor.
--
-- Every new column has a default, so a worker of the previous version keeps
-- inserting rows during a rolling upgrade. Its rows, like all from before
-- this migration, have services '[]' and are never extended.
--
-- These statements lock the tables for a moment only; the indexes, which take
-- their time, are the next migration.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE incident_sessions
    ADD COLUMN services      JSONB   NOT NULL DEFAULT '[]', -- every service of the incident, sorted
    ADD COLUMN monitor_id    TEXT    NOT NULL DEFAULT '',   -- set: a synthetic monitor's incident
    ADD COLUMN error_logs    BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN error_spans   BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN quiet_seconds INTEGER NOT NULL DEFAULT 900,  -- open this long after window_end
    -- Signals stored but not yet counted by the incident notifications: a
    -- worker that stops in between leaves them for the next scan.
    ADD COLUMN pending_logs  BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN pending_spans BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN pending_from  TIMESTAMPTZ,
    ADD COLUMN pending_to    TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE incident_notifications
    ADD COLUMN monitor_id    TEXT    NOT NULL DEFAULT '',
    ADD COLUMN quiet_seconds INTEGER NOT NULL DEFAULT 900; -- it ends after this long without a signal
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE incident_notifications
    DROP COLUMN quiet_seconds,
    DROP COLUMN monitor_id;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE incident_sessions
    DROP COLUMN pending_to,
    DROP COLUMN pending_from,
    DROP COLUMN pending_spans,
    DROP COLUMN pending_logs,
    DROP COLUMN quiet_seconds,
    DROP COLUMN error_spans,
    DROP COLUMN error_logs,
    DROP COLUMN monitor_id,
    DROP COLUMN services;
-- +goose StatementEnd
