-- +goose Up
-- +goose StatementBegin
-- raw_bytes: a chunk's size before Postgres compresses it, what applying it costs in memory.
-- connection_id: which connection it is for, without reading the payload. Both are missing on
-- chunks an older version stages, so they stay optional.
ALTER TABLE cloud_cost_batches
    ADD COLUMN raw_bytes     BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN connection_id UUID;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE cost_advice_batches
    ADD COLUMN raw_bytes     BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN connection_id UUID;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE posture_batches
    ADD COLUMN raw_bytes     BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN connection_id UUID;
-- +goose StatementEnd

-- +goose StatementBegin
-- Batches applied in the last days: a chunk sent again after its batch was applied is known.
CREATE TABLE cloud_batches_applied (
    project_id UUID        NOT NULL,
    batch_id   TEXT        NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (project_id, batch_id)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE cloud_batches_applied
    ADD CONSTRAINT fk_cloud_batches_applied_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_cloud_batches_applied_applied_at ON cloud_batches_applied (applied_at);
-- +goose StatementEnd

-- +goose StatementBegin
-- covered: the delivered days as ranges ([["2026-10-01","2026-10-11"], ...]), so a gap shows as
-- missing. NULL: everything from covered_from to covered_to, as before.
ALTER TABLE cloud_cost_sources ADD COLUMN covered JSONB;
-- +goose StatementEnd

-- +goose StatementBegin
-- How far a connection's cost was read, kept for whichever probe instance reads it next.
CREATE TABLE cloud_cost_progress (
    project_id    UUID        NOT NULL,
    connection_id UUID        NOT NULL,
    state         JSONB       NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (project_id, connection_id)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE cloud_cost_progress
    ADD CONSTRAINT fk_cloud_cost_progress_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
-- Connections that stopped reading cost into a project (Site). Their days are removed only where
-- another connection has them too, all of them when an admin asks (remove_all). cleaned_at NULL:
-- to be looked at again. asked: how often that was asked, so a pass that began before the last time
-- doesn't count as done.
CREATE TABLE cloud_cost_retired (
    project_id    UUID        NOT NULL,
    connection_id UUID        NOT NULL,
    retired_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    remove_all    BOOLEAN     NOT NULL DEFAULT FALSE,
    cleaned_at    TIMESTAMPTZ,
    asked         INTEGER     NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, connection_id)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE cloud_cost_retired
    ADD CONSTRAINT fk_cloud_cost_retired_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
-- The same on the control plane: which connection stopped reading cost into which destination, for
-- a probe to tell its Site.
CREATE TABLE cloud_cost_retirements (
    connection_id  UUID        NOT NULL,
    destination_id UUID        NOT NULL,
    probe_id       UUID        NOT NULL,
    retired_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (connection_id, destination_id)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE cloud_cost_retirements
    ADD CONSTRAINT fk_cloud_cost_retirements_destination_id
    FOREIGN KEY (destination_id)
    REFERENCES synthetic_destinations (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS cloud_cost_retirements;
DROP TABLE IF EXISTS cloud_cost_retired;
DROP TABLE IF EXISTS cloud_cost_progress;
ALTER TABLE cloud_cost_sources DROP COLUMN IF EXISTS covered;
DROP TABLE IF EXISTS cloud_batches_applied;
ALTER TABLE posture_batches DROP COLUMN IF EXISTS connection_id, DROP COLUMN IF EXISTS raw_bytes;
ALTER TABLE cost_advice_batches DROP COLUMN IF EXISTS connection_id, DROP COLUMN IF EXISTS raw_bytes;
ALTER TABLE cloud_cost_batches DROP COLUMN IF EXISTS connection_id, DROP COLUMN IF EXISTS raw_bytes;
-- +goose StatementEnd
