-- +goose Up
-- +goose StatementBegin

-- Whether a channel gets alerts about Obzly's own health.
ALTER TABLE notification_channels
    ADD COLUMN health_alerts BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE shared_channels
    ADD COLUMN health_alerts BOOLEAN NOT NULL DEFAULT TRUE;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE shared_channels DROP COLUMN health_alerts;
ALTER TABLE notification_channels DROP COLUMN health_alerts;
-- +goose StatementEnd
