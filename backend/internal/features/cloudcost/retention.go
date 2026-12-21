package cloudcost

import (
	"context"
	"time"

	"obzly/internal/config"
	"obzly/internal/util/retention"

	"github.com/google/uuid"
)

// startRetention deletes daily cost rows past CLOUD_COST_RETENTION_DAYS and
// anomalies past COST_ANOMALY_RETENTION_DAYS once a day (leader-locked):
// nothing else ever removed them.
func startRetention(ctx context.Context) {
	retention.StartDaily(ctx, "cloud-cost-retention", func(ctx context.Context, now time.Time) error {
		env := config.GetEnv()
		projects, err := retention.ProjectIDs(ctx)
		if err != nil {
			return err
		}
		for _, projectID := range projects {
			if err := deleteExpired(ctx, projectID, now, env.CloudCostRetentionDays,
				env.CostAnomalyRetentionDays); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteExpired deletes one project's cost days older than costDays and
// anomalies older than anomalyDays (0 keeps them), by the day they are for.
func deleteExpired(ctx context.Context, projectID uuid.UUID, now time.Time, costDays, anomalyDays int) error {
	if cutoff, ok := retention.Cutoff(utcDay(now), costDays); ok {
		if _, err := retention.DeleteBatched(ctx, "cloud_cost_daily", "project_id = ? AND day < ?", projectID,
			cutoff.Format(dayLayout)); err != nil {
			return err
		}
	}
	if cutoff, ok := retention.Cutoff(utcDay(now), anomalyDays); ok {
		if _, err := retention.DeleteBatched(ctx, "cost_anomalies", "project_id = ? AND day < ?", projectID,
			cutoff.Format(dayLayout)); err != nil {
			return err
		}
	}
	return nil
}
