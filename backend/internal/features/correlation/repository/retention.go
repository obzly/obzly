package correlation_repository

import (
	"context"
	"time"

	"obzly/internal/config"
	"obzly/internal/util/retention"

	"github.com/google/uuid"
)

// StartRetention deletes incident sessions past INCIDENT_SESSION_RETENTION_DAYS
// once a day (leader-locked): nothing else ever removed them.
func StartRetention(ctx context.Context) {
	retention.StartDaily(ctx, "incident-session-retention", func(ctx context.Context, now time.Time) error {
		cutoff, ok := retention.Cutoff(now, config.GetEnv().IncidentSessionRetentionDays)
		if !ok {
			return nil
		}
		projects, err := retention.ProjectIDs(ctx)
		if err != nil {
			return err
		}
		repository := New()
		for _, projectID := range projects {
			if _, err := repository.DeleteSessionsBefore(ctx, projectID, cutoff); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteSessionsBefore deletes the project's sessions that started before
// cutoff, their signals first, so no single statement cascades through a
// large backlog. It returns how many sessions went.
func (r *IncidentSessionRepository) DeleteSessionsBefore(
	ctx context.Context, projectID uuid.UUID, cutoff time.Time,
) (int64, error) {
	if _, err := retention.DeleteBatched(ctx, "incident_session_signals",
		`session_id IN (SELECT id FROM incident_sessions WHERE project_id = ? AND window_start < ?)`,
		projectID, cutoff); err != nil {
		return 0, err
	}
	return retention.DeleteBatched(ctx, "incident_sessions", "project_id = ? AND window_start < ?", projectID, cutoff)
}
