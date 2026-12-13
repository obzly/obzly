-- +goose Up
-- +goose StatementBegin

-- One message for the alerts of a rule that change together.
ALTER TABLE alert_rules ADD COLUMN group_alerts BOOLEAN NOT NULL DEFAULT TRUE;

-- A grouped notification still collecting alerts until it is due.
ALTER TABLE notification_outbox ADD COLUMN group_open BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX idx_notification_outbox_group_open ON notification_outbox (rule_id, channel_id) WHERE group_open;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_notification_outbox_group_open;
ALTER TABLE notification_outbox DROP COLUMN IF EXISTS group_open;
ALTER TABLE alert_rules DROP COLUMN IF EXISTS group_alerts;
-- +goose StatementEnd
