-- An asset's latest metrics and last sighting change on every inventory build
-- (every 5 minutes), while the rest of its row rarely does. They move to this
-- narrow table, so a steady build rewrites a small row with one index instead
-- of every wide asset row with its JSON and four indexes. inventory_assets
-- keeps its metrics and last_seen columns for replicas still on the old
-- version during a rolling upgrade; readers take this table's values first.

-- +goose Up
-- +goose StatementBegin
CREATE TABLE inventory_asset_metrics (
    asset_id  UUID        PRIMARY KEY,
    metrics   JSONB       NOT NULL DEFAULT '{}',
    last_seen TIMESTAMPTZ NOT NULL
) WITH (fillfactor = 70);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE inventory_asset_metrics
    ADD CONSTRAINT fk_inventory_asset_metrics_asset_id
    FOREIGN KEY (asset_id)
    REFERENCES inventory_assets (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
INSERT INTO inventory_asset_metrics (asset_id, metrics, last_seen)
SELECT id, metrics, last_seen FROM inventory_assets
ON CONFLICT (asset_id) DO NOTHING;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- The newest values go back to the asset rows before the table goes.
UPDATE inventory_assets AS a SET metrics = m.metrics, last_seen = m.last_seen
FROM inventory_asset_metrics AS m WHERE m.asset_id = a.id;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE IF EXISTS inventory_asset_metrics;
-- +goose StatementEnd
