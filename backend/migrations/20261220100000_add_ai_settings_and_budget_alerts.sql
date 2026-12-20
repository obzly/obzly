-- +goose Up
-- +goose StatementBegin
CREATE TABLE ai_project_settings (
    project_id             UUID        PRIMARY KEY,
    capture_content        BOOLEAN     NOT NULL DEFAULT FALSE,
    content_sample_percent INTEGER     NOT NULL DEFAULT 100,
    content_retention_days INTEGER     NOT NULL DEFAULT 7,
    redact_content         BOOLEAN     NOT NULL DEFAULT TRUE,
    customer_attribute     TEXT        NOT NULL DEFAULT '',
    feature_attribute      TEXT        NOT NULL DEFAULT '',
    updated_by             UUID,
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_project_settings
    ADD CONSTRAINT fk_ai_project_settings_project_id
    FOREIGN KEY (project_id)
    REFERENCES projects (id) ON DELETE CASCADE;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_project_settings
    ADD CONSTRAINT fk_ai_project_settings_updated_by
    FOREIGN KEY (updated_by)
    REFERENCES users (id) ON DELETE SET NULL;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_project_settings
    ADD CONSTRAINT chk_ai_project_settings_values
    CHECK (content_sample_percent BETWEEN 1 AND 100
        AND content_retention_days BETWEEN 1 AND 30);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_model_prices
    ADD COLUMN cache_write_per_million DOUBLE PRECISION;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_budgets
    ADD COLUMN alert_on_forecast BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN alert_on_anomaly  BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE ai_budgets
    DROP COLUMN alert_on_forecast,
    DROP COLUMN alert_on_anomaly;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE ai_model_prices DROP COLUMN cache_write_per_million;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE ai_project_settings;
-- +goose StatementEnd
