-- +goose Up
-- +goose StatementBegin
-- Which connection stopped reading security posture into which destination, for a probe to tell its
-- Site (control plane).
CREATE TABLE cloud_posture_retirements (
    connection_id   UUID        NOT NULL,
    destination_id  UUID        NOT NULL,
    probe_id        UUID        NOT NULL,
    connection_name TEXT        NOT NULL DEFAULT '',
    provider        TEXT        NOT NULL,
    retired_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (connection_id, destination_id)
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE cloud_posture_retirements
    ADD CONSTRAINT fk_cloud_posture_retirements_destination_id
    FOREIGN KEY (destination_id)
    REFERENCES synthetic_destinations (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS cloud_posture_retirements;
-- +goose StatementEnd
