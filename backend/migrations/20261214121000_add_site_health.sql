-- +goose Up
-- +goose StatementBegin

-- One row per running replica: what it last reported about itself. A replica that shuts
-- down cleanly deletes its row, so one found at startup means the last run was killed.
CREATE TABLE system_replicas (
    instance     TEXT        NOT NULL,
    service_mode TEXT        NOT NULL,
    version      TEXT        NOT NULL,
    started_at   TIMESTAMPTZ NOT NULL,
    reported_at  TIMESTAMPTZ NOT NULL,
    crashes      JSONB       NOT NULL DEFAULT '[]',
    stats        JSONB       NOT NULL DEFAULT '{}',
    PRIMARY KEY (instance, service_mode)
);

-- Where the Site health alert goes: every channel open to all projects, chosen ones, or none.
CREATE TABLE site_health_settings (
    id          SMALLINT    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    alert_mode  TEXT        NOT NULL DEFAULT 'all' CHECK (alert_mode IN ('all', 'custom', 'none')),
    channel_ids JSONB       NOT NULL DEFAULT '[]',
    updated_by  UUID,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE alert_rules DROP CONSTRAINT chk_alert_rules_values;
ALTER TABLE alert_rules
    ADD CONSTRAINT chk_alert_rules_values
    CHECK (source IN ('metrics', 'logs', 'traces', 'log_patterns', 'logs_sql', 'ai_cost', 'cloud_cost',
                      'cloud_posture', 'site_health')
        AND comparison IN ('>', '>=', '<', '<=', '==', '!=')
        AND window_seconds > 0 AND interval_seconds >= 15 AND for_seconds >= 0 AND repeat_seconds >= 0);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE alert_rules DROP CONSTRAINT chk_alert_rules_values;
DELETE FROM alert_rules WHERE source = 'site_health';
ALTER TABLE alert_rules
    ADD CONSTRAINT chk_alert_rules_values
    CHECK (source IN ('metrics', 'logs', 'traces', 'log_patterns', 'logs_sql', 'ai_cost', 'cloud_cost',
                      'cloud_posture')
        AND comparison IN ('>', '>=', '<', '<=', '==', '!=')
        AND window_seconds > 0 AND interval_seconds >= 15 AND for_seconds >= 0 AND repeat_seconds >= 0);
DROP TABLE IF EXISTS site_health_settings;
DROP TABLE IF EXISTS system_replicas;
-- +goose StatementEnd
