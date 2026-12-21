package posture

import (
	"context"
	"time"

	"obzly/internal/config"
	"obzly/internal/util/retention"

	"github.com/google/uuid"
)

// startRetention deletes findings resolved longer than
// POSTURE_RESOLVED_RETENTION_DAYS ago and daily scores past
// POSTURE_SCORE_RETENTION_DAYS once a day (leader-locked): nothing else
// ever removed them.
func startRetention(ctx context.Context) {
	retention.StartDaily(ctx, "cloud-posture-retention", func(ctx context.Context, now time.Time) error {
		env := config.GetEnv()
		projects, err := retention.ProjectIDs(ctx)
		if err != nil {
			return err
		}
		for _, projectID := range projects {
			if err := deleteExpired(ctx, projectID, now, env.PostureResolvedRetentionDays,
				env.PostureScoreRetentionDays); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteExpired deletes one project's findings resolved more than
// resolvedDays ago, with their history (the events cascade, a batch of
// findings per statement, so a finding never loses its events but stays),
// and its scores older than scoreDays. 0 keeps them.
func deleteExpired(ctx context.Context, projectID uuid.UUID, now time.Time, resolvedDays, scoreDays int) error {
	if cutoff, ok := retention.Cutoff(now, resolvedDays); ok {
		if _, err := retention.DeleteBatched(ctx, "posture_findings",
			"project_id = ? AND status = 'resolved' AND resolved_at < ?", projectID, cutoff); err != nil {
			return err
		}
	}
	if cutoff, ok := retention.Cutoff(now, scoreDays); ok {
		if _, err := retention.DeleteBatched(ctx, "posture_scores_daily", "project_id = ? AND day < ?", projectID,
			cutoff.UTC().Format(dayLayout)); err != nil {
			return err
		}
	}
	return nil
}
