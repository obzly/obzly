-- +goose Up
-- +goose StatementBegin
-- A removed Site's id, address and pinned shared-config key: re-registering
-- the id is root-only and starts from that key, so delete + create can't
-- repoint a Site past the root-only address change.
CREATE TABLE deleted_sites (
    id                TEXT        PRIMARY KEY,
    api_url           TEXT        NOT NULL DEFAULT '',
    shared_config_key TEXT        NOT NULL DEFAULT '',
    deleted_by        UUID,
    deleted_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE deleted_sites
    ADD CONSTRAINT fk_deleted_sites_deleted_by
    FOREIGN KEY (deleted_by)
    REFERENCES users (id) ON DELETE SET NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS deleted_sites;
-- +goose StatementEnd
