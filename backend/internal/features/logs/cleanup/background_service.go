package logs_cleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"obzly/internal/broker"
	"obzly/internal/config"
	"obzly/internal/features/aicontent"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/features/orgplan"
	projects_models "obzly/internal/features/projects/models"
	projects_services "obzly/internal/features/projects/services"
	rum_core "obzly/internal/features/rum/core"
	rum_reports "obzly/internal/features/rum/reports"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/util/leaderlock"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

type LogCleanupBackgroundService struct {
	projectService *projects_services.ProjectService
	logger         *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// leaderLockClient backs a Valkey lease (util/leaderlock) taken before each
	// pass, so one replica runs a given pass once per interval.
	leaderLockClient valkey.Client
}

// leaderLockTTL is the lock's crash-safety fallback (it is released when a
// pass ends): long enough that a slow pass keeps it, short enough that a dead
// replica doesn't block takeover for long.
func leaderLockTTL(interval time.Duration) time.Duration {
	return interval
}

const (
	// quotaEnforcementInterval: a pass is a catalog sum per project, and a
	// project over quota loses whole segments, so a minute's overshoot is noise.
	quotaEnforcementInterval = 1 * time.Minute
	retentionCleanupInterval = 1 * time.Minute
	// compactionInterval is well above the 30s flush so each pass has a real
	// backlog of small segments to merge.
	compactionInterval = 5 * time.Minute
	// reconciliationInterval is independent: reconciliation only restores
	// missing local copies, so it has no ordering hazard with compaction/upload.
	reconciliationInterval = 10 * time.Minute
	// compactionPassBudget: a pass starts no project after this, so this
	// replica's uploads, which follow it, wait at most about an interval.
	compactionPassBudget = 4 * time.Minute
)

// compactionQueue orders passes by backlog and carries the projects a pass
// had no time for into the next.
var compactionQueue = segments.NewCompactionQueue(compactionPassBudget, logs_core.StreamLogs, logs_core.StreamAILogs,
	logs_core.StreamRUM)

func (s *LogCleanupBackgroundService) StartWorkers() {
	s.ctx, s.cancel = context.WithCancel(context.Background())

	s.logger.Info("Starting log cleanup background workers",
		slog.Duration("quotaInterval", quotaEnforcementInterval),
		slog.Duration("retentionInterval", retentionCleanupInterval),
		slog.Duration("compactionInterval", compactionInterval),
		slog.Duration("reconciliationInterval", reconciliationInterval))

	s.wg.Add(4)
	go s.quotaEnforcerWorker()
	go s.retentionWorker()
	go s.compactionWorker()
	go s.reconciliationWorker()

	s.logger.Info("Log cleanup workers started successfully")
}

func (s *LogCleanupBackgroundService) ExecuteAllTasksForTest() error {
	if err := s.enforceAllProjectQuotas(); err != nil {
		s.logger.Error("Error during quota enforcement in test execution", slog.String("error", err.Error()))
		return err
	}

	if err := s.enforceAllProjectsRetention(); err != nil {
		s.logger.Error("Error during retention cleanup in test execution", slog.String("error", err.Error()))
		return err
	}

	if err := s.compactAllProjects(nil); err != nil {
		s.logger.Error("Error during compaction in test execution", slog.String("error", err.Error()))
		return err
	}

	if err := s.reconcileSegments(); err != nil {
		s.logger.Error("Error during segment reconciliation in test execution", slog.String("error", err.Error()))
		return err
	}

	return nil
}

func (s *LogCleanupBackgroundService) quotaEnforcerWorker() {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Quota enforcer worker panicked and recovered",
				slog.Any("panic", r),
				slog.String("worker", "quotaEnforcer"))
		}
	}()

	ticker := time.NewTicker(quotaEnforcementInterval)
	defer ticker.Stop()

	s.logger.Info("Quota enforcer worker started",
		slog.Duration("interval", quotaEnforcementInterval))

	for {
		if config.IsShouldShutdown() {
			s.logger.Info("Quota enforcer worker shutting down due to shutdown signal")
			return
		}

		select {
		case <-s.ctx.Done():
			s.logger.Info("Quota enforcer worker shutting down")
			return

		case <-ticker.C:
			ran, err := leaderlock.RunAtMostEvery(s.ctx, s.leaderLockClient, "logs-quota-enforcement",
				quotaEnforcementInterval, leaderLockTTL(quotaEnforcementInterval),
				func(ctx context.Context) error { return s.enforceAllProjectQuotas() })
			if err != nil {
				s.logger.Error("Error during quota enforcement", slog.String("error", err.Error()))
			} else if !ran {
				s.logger.Debug("Skipping quota enforcement pass - ran or is running on another replica this interval")
			}
		}
	}
}

func (s *LogCleanupBackgroundService) retentionWorker() {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Retention worker panicked and recovered",
				slog.Any("panic", r),
				slog.String("worker", "retentionCleanup"))
		}
	}()

	ticker := time.NewTicker(retentionCleanupInterval)
	defer ticker.Stop()

	s.logger.Info("Retention cleanup worker started",
		slog.Duration("interval", retentionCleanupInterval))

	for {
		if config.IsShouldShutdown() {
			s.logger.Info("Retention cleanup worker shutting down due to shutdown signal")
			return
		}

		select {
		case <-s.ctx.Done():
			s.logger.Info("Retention cleanup worker shutting down")
			return

		case <-ticker.C:
			ran, err := leaderlock.RunAtMostEvery(s.ctx, s.leaderLockClient, "logs-retention-cleanup",
				retentionCleanupInterval, leaderLockTTL(retentionCleanupInterval),
				func(ctx context.Context) error { return s.enforceAllProjectsRetention() })
			if err != nil {
				s.logger.Error("Error during retention cleanup", slog.String("error", err.Error()))
			} else if !ran {
				s.logger.Debug("Skipping retention cleanup pass - ran or is running on another replica this interval")
			}
		}
	}
}

func (s *LogCleanupBackgroundService) compactionWorker() {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Compaction worker panicked and recovered",
				slog.Any("panic", r),
				slog.String("worker", "compaction"))
		}
	}()

	ticker := time.NewTicker(compactionInterval)
	defer ticker.Stop()

	s.logger.Info("Compaction worker started",
		slog.Duration("interval", compactionInterval))

	for {
		if config.IsShouldShutdown() {
			s.logger.Info("Compaction worker shutting down due to shutdown signal")
			return
		}

		select {
		case <-s.ctx.Done():
			s.logger.Info("Compaction worker shutting down")
			return

		case <-ticker.C:
			s.runCompaction(s.ctx)
			s.uploadPendingSegments()
		}
	}
}

// uploadPendingSegments uploads this replica's own pending segments, on every
// replica (uploads read local files). It runs after compaction so object
// storage mostly receives merged, full-sized segments. No-op without object
// storage.
func (s *LogCleanupBackgroundService) uploadPendingSegments() {
	for _, repository := range logs_core.GetAllRepositories() {
		if err := repository.UploadPendingSegments(); err != nil {
			s.logger.Error("Failed to upload pending segments", slog.String("error", err.Error()))
		}
	}
}

// runCompaction runs one compaction pass. With JetStream each worker compacts
// the projects whose ingest shard it owns, so compaction scales with workers;
// otherwise one replica at a time compacts everything.
func (s *LogCleanupBackgroundService) runCompaction(ctx context.Context) {
	if _, sharded := broker.OwnsProject(broker.SignalLogs, uuid.Nil); sharded {
		if err := leaderlock.RunUnlocked(ctx, "logs-compaction",
			func(context.Context) error { return s.compactAllProjects(ownedProject) }); err != nil {
			s.logger.Error("Error during compaction", slog.String("error", err.Error()))
		}
		return
	}
	ran, err := leaderlock.RunAtMostEvery(ctx, s.leaderLockClient, "logs-compaction",
		compactionInterval, leaderLockTTL(compactionInterval),
		func(context.Context) error { return s.compactAllProjects(nil) })
	if err != nil {
		s.logger.Error("Error during compaction", slog.String("error", err.Error()))
	} else if !ran {
		s.logger.Debug("Skipping compaction pass - ran or is running on another replica this interval")
	}
}

// compactAllProjects compacts every project, or only those owned accepts
// (nil: all). Not gated by project settings: it is pure maintenance.
func (s *LogCleanupBackgroundService) compactAllProjects(owned func(uuid.UUID) bool) error {
	projects, err := s.projectService.GetAllProjects()
	if err != nil {
		return fmt.Errorf("failed to get all projects: %w", err)
	}

	compactionFailures := 0
	ids := make([]uuid.UUID, 0, len(projects))
	for _, project := range projects {
		if owned == nil || owned(project.ID) {
			ids = append(ids, project.ID)
		}
	}
	processedProjects := compactionQueue.Run(ids, func(projectID uuid.UUID) {
		for _, repository := range logs_core.GetAllRepositories() {
			if err := repository.CompactSmallSegments(projectID); err != nil {
				compactionFailures++
				s.logger.Error("Failed to compact segments for project",
					slog.String("projectId", projectID.String()),
					slog.String("error", err.Error()))
			}
		}
	})

	s.logger.Debug("Compaction completed",
		slog.Int("processedProjects", processedProjects),
		slog.Int("compactionFailures", compactionFailures))

	if compactionFailures > 0 {
		return fmt.Errorf("compaction failed for %d projects", compactionFailures)
	}

	return nil
}

func (s *LogCleanupBackgroundService) reconciliationWorker() {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Reconciliation worker panicked and recovered",
				slog.Any("panic", r),
				slog.String("worker", "reconciliation"))
		}
	}()

	ticker := time.NewTicker(reconciliationInterval)
	defer ticker.Stop()

	s.logger.Info("Reconciliation worker started",
		slog.Duration("interval", reconciliationInterval))

	for {
		if config.IsShouldShutdown() {
			s.logger.Info("Reconciliation worker shutting down due to shutdown signal")
			return
		}

		select {
		case <-s.ctx.Done():
			s.logger.Info("Reconciliation worker shutting down")
			return

		case <-ticker.C:
			ran, err := leaderlock.RunAtMostEvery(s.ctx, s.leaderLockClient, "logs-reconciliation",
				reconciliationInterval, leaderLockTTL(reconciliationInterval),
				func(ctx context.Context) error { return s.reconcileSegments() })
			if err != nil {
				s.logger.Error("Error during segment reconciliation", slog.String("error", err.Error()))
			} else if !ran {
				s.logger.Debug("Skipping reconciliation pass - ran or is running on another replica this interval")
			}
		}
	}
}

// reconcileSegments is stream-wide, not per-project.
func (s *LogCleanupBackgroundService) reconcileSegments() error {
	for _, repository := range logs_core.GetAllRepositories() {
		if err := repository.ReconcileSegments(); err != nil {
			return err
		}
	}
	return nil
}

func (s *LogCleanupBackgroundService) enforceAllProjectQuotas() error {
	projects, err := s.projectService.GetAllProjects()
	if err != nil {
		return fmt.Errorf("failed to get all projects: %w", err)
	}

	s.logger.Debug(fmt.Sprintf("Enforcing quota for %d projects", len(projects)))

	quotaViolations := 0
	processedProjects := 0

	for _, project := range projects {
		if err := s.enforceProjectQuotas(project.ID, project); err != nil {
			quotaViolations++
			s.logger.Error("Failed to enforce quotas for project",
				slog.String("projectId", project.ID.String()),
				slog.String("error", err.Error()))
		}
		processedProjects++
	}

	s.logger.Debug("Quota enforcement completed",
		slog.Int("processedProjects", processedProjects),
		slog.Int("quotaViolations", quotaViolations))

	if quotaViolations > 0 {
		return fmt.Errorf("quota violations detected in %d projects", quotaViolations)
	}

	return nil
}

func (s *LogCleanupBackgroundService) enforceAllProjectsRetention() error {
	projects, err := s.projectService.GetAllProjects()
	if err != nil {
		return fmt.Errorf("failed to get all projects: %w", err)
	}

	policies, err := projects_services.GetRetentionPolicyService().AllPolicies()
	if err != nil {
		return err
	}

	cleanupFailures := 0
	processedProjects := 0
	segmentsDeleted := 0

	for _, project := range projects {
		days := project.EffectiveRetentionDays(
			projects_services.PolicyOf(policies, project.ID, projects_models.SignalLogs))
		if days > 0 {
			deleted, err := s.enforceLogRetention(project.ID, days)
			segmentsDeleted += deleted
			if err != nil {
				cleanupFailures++
				s.logger.Error("Failed to enforce retention for project",
					slog.String("projectId", project.ID.String()),
					slog.String("error", err.Error()))
			}
		}
		processedProjects++
	}

	deleted, err := s.enforceAIContentRetention(projects)
	segmentsDeleted += deleted
	if err != nil {
		cleanupFailures++
		s.logger.Error("Failed to enforce AI content retention", slog.String("error", err.Error()))
	}

	deleted, err = s.enforceRUMRetention(time.Now().UTC())
	segmentsDeleted += deleted
	if err != nil {
		cleanupFailures++
		s.logger.Error("Failed to enforce RUM retention", slog.String("error", err.Error()))
	}

	// Routine passes log at debug; a pass that deleted data stays visible.
	logRetention := s.logger.Debug
	if segmentsDeleted > 0 {
		logRetention = s.logger.Info
	}
	logRetention("Retention cleanup completed",
		slog.Int("processedProjects", processedProjects),
		slog.Int("cleanupFailures", cleanupFailures),
		slog.Int("segmentsDeleted", segmentsDeleted))

	if cleanupFailures > 0 {
		return fmt.Errorf("retention cleanup failed for %d projects", cleanupFailures)
	}

	return nil
}

// enforceAIContentRetention keeps prompts and responses only for each
// project's content retention (aicontent), shorter than its logs'.
func (s *LogCleanupBackgroundService) enforceAIContentRetention(projects []*projects_models.Project) (int, error) {
	repository, ok := logs_core.LookupAIContentRepository()
	if !ok {
		return 0, nil
	}
	days, err := aicontent.RetentionDays()
	if err != nil {
		return 0, err
	}
	// Few projects keep content: look only at those with a segment older than
	// the shortest retention, instead of a query per project every cycle.
	now := time.Now().UTC()
	var withContent []uuid.UUID
	if err := storage.GetDb().Raw("SELECT DISTINCT project_id FROM stream_segments WHERE stream = ? AND min_time < ?",
		logs_core.StreamAIContent, now.AddDate(0, 0, -1)).Scan(&withContent).Error; err != nil {
		return 0, fmt.Errorf("failed to list projects with AI content: %w", err)
	}
	if len(withContent) == 0 {
		return 0, nil
	}
	hasContent := make(map[uuid.UUID]bool, len(withContent))
	for _, id := range withContent {
		hasContent[id] = true
	}
	deleted, failures := 0, 0
	for _, project := range projects {
		if !hasContent[project.ID] {
			continue
		}
		keep, ok := days[project.ID]
		if !ok {
			keep = aicontent.DefaultContentRetentionDays
		}
		count, err := repository.DeleteOldLogs(project.ID, now.AddDate(0, 0, -keep))
		deleted += count
		if err != nil {
			failures++
			s.logger.Error("Failed to delete old AI content",
				slog.String("projectId", project.ID.String()), slog.String("error", err.Error()))
		}
	}
	if failures > 0 {
		return deleted, fmt.Errorf("AI content retention failed for %d projects", failures)
	}
	return deleted, nil
}

// enforceRUMRetention keeps visitors' events for rum_core.RawRetentionDays, or
// the organization plan's days when that is shorter. A project's own log
// retention doesn't apply: it is often longer, or unlimited.
func (s *LogCleanupBackgroundService) enforceRUMRetention(now time.Time) (int, error) {
	repository, ok := logs_core.LookupRUMRepository()
	if !ok {
		return 0, nil
	}
	days := orgplan.Stricter(rum_core.RawRetentionDays, orgplan.Current().MaxLogsLifeDays)
	cutoff := now.AddDate(0, 0, -days)
	var expired []uuid.UUID
	if err := storage.GetDb().Raw("SELECT DISTINCT project_id FROM stream_segments WHERE stream = ? AND max_time < ?",
		logs_core.StreamRUM, cutoff).Scan(&expired).Error; err != nil {
		return 0, fmt.Errorf("failed to list projects with expired RUM events: %w", err)
	}
	deleted, failures := 0, 0
	for _, projectID := range expired {
		count, err := repository.DeleteOldLogs(projectID, cutoff)
		deleted += count
		if err != nil {
			failures++
			s.logger.Error("Failed to delete old RUM events",
				slog.String("projectId", projectID.String()), slog.String("error", err.Error()))
		}
	}
	if failures > 0 {
		return deleted, fmt.Errorf("RUM retention failed for %d projects", failures)
	}
	return deleted, nil
}

// enforceProjectQuotas deletes the project's oldest log segments over its
// row-count and size quotas, from catalog sums: no log is read. Visitors'
// events have the same quotas as a budget of their own: anybody can send
// them, so they must not push out logs.
func (s *LogCleanupBackgroundService) enforceProjectQuotas(
	projectID uuid.UUID,
	project *projects_models.Project,
) error {
	// Quotas are skipped when the project turns rate limiting off, but retention
	// (below) always applies. The organization's plan applies either way.
	maxLogsAmount := project.EffectiveMaxLogsAmount()
	maxLogsSizeMB := project.EffectiveMaxLogsSizeMB()
	if maxLogsAmount == 0 && maxLogsSizeMB == 0 {
		return nil
	}

	enforce := func(repository logs_core.LogRepository, stream string,
		deleting func([]logs_core.TimeSpan) error,
	) error {
		deleted, err := repository.EnforceQuotas(projectID, maxLogsAmount, maxLogsSizeMB, deleting)
		if deleted > 0 {
			s.logger.Info("Deleted the oldest log segments of a project over its quota",
				slog.String("projectId", projectID.String()),
				slog.String("stream", stream),
				slog.Int("segments", deleted),
				slog.Int64("maxLogs", maxLogsAmount),
				slog.Int("maxSizeMB", maxLogsSizeMB))
		}
		if err != nil {
			return fmt.Errorf("quota enforcement failed for %s of project %s: %w", stream, projectID, err)
		}
		return nil
	}
	err := enforce(logs_core.GetLogCoreRepository(), logs_core.StreamLogs, nil)
	if rum, ok := logs_core.LookupRUMRepository(); ok {
		err = errors.Join(err, enforce(rum, logs_core.StreamRUM, func(spans []logs_core.TimeSpan) error {
			return rum_reports.NoteLost(context.Background(), projectID, spans)
		}))
	}
	return err
}

func (s *LogCleanupBackgroundService) enforceLogRetention(projectID uuid.UUID, maxLifeDays int) (int, error) {
	if maxLifeDays <= 0 {
		return 0, nil
	}

	cutoffTime := time.Now().UTC().AddDate(0, 0, -maxLifeDays)

	deleted := 0
	rum, _ := logs_core.LookupRUMRepository()
	for _, repository := range logs_core.GetAllRepositories() {
		if repository == rum {
			continue // enforceRUMRetention
		}
		count, err := repository.DeleteOldLogs(projectID, cutoffTime)
		deleted += count
		if err != nil {
			return deleted, fmt.Errorf("failed to delete old logs: %w", err)
		}
	}

	return deleted, nil
}

func ownedProject(projectID uuid.UUID) bool {
	owns, _ := broker.OwnsProject(broker.SignalLogs, projectID)
	return owns
}
