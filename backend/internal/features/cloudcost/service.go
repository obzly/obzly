package cloudcost

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"obzly/internal/cache"
	"obzly/internal/features/cloudstaging"
	projects_services "obzly/internal/features/projects/services"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/util/leaderlock"
)

const (
	maintenanceEvery = time.Hour
	// cleanEvery: how soon cost counted twice is removed.
	cleanEvery = time.Minute
)

type Service struct {
	log *slog.Logger
	now func() time.Time

	costBatches   *cloudstaging.Queue
	adviceBatches *cloudstaging.Queue
}

func newService(log *slog.Logger, now func() time.Time) *Service {
	s := &Service{log: log, now: now}
	s.costBatches, s.adviceBatches = s.costQueue(), s.adviceQueue()
	return s
}

// projectsFor is the projects user can read, narrowed to projectID when one is given.
func (s *Service) projectsFor(user *users_models.User, projectID string) ([]uuid.UUID, error) {
	list, err := projects_services.GetProjectService().GetUserProjects(user)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, project := range list.Projects {
		if projectID != "" && project.ID.String() != strings.TrimSpace(projectID) {
			continue
		}
		ids = append(ids, project.ID)
	}
	if projectID != "" && len(ids) == 0 {
		return nil, ErrForbidden
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	return ids, nil
}

// StartMaintenance finishes what probes sent and measures realized savings, across replicas
// (leader-locked), and starts the daily retention.
func (s *Service) StartMaintenance(ctx context.Context) {
	startRetention(ctx)
	s.costBatches.StartSweep(ctx)
	s.adviceBatches.StartSweep(ctx)
	go s.every(ctx, "cloud-cost-retired", cleanEvery, s.cleanRetired)
	go s.every(ctx, "cloud-cost-maintenance", maintenanceEvery, func(ctx context.Context) error {
		if err := cloudstaging.ForgetApplied(ctx, s.now()); err != nil {
			return err
		}
		return s.realizeSavings(ctx, s.now())
	})
}

func (s *Service) every(ctx context.Context, name string, interval time.Duration, run func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), name, interval, 2*interval, run); err != nil {
				s.log.Warn("Cloud cost maintenance failed", "task", name, "error", err)
			}
		}
	}
}
