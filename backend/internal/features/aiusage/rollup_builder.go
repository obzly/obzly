package aiusage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	projects_models "obzly/internal/features/projects/models"
	projects_services "obzly/internal/features/projects/services"
	"obzly/internal/storage/segments"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"
)

const (
	rollupBuildEvery = 5 * time.Minute
	// rollupBackfill: how far back a project's missing hours are built
	// (the views' 30-day range); older built hours are kept to retention.
	rollupBackfill = 31 * 24 * time.Hour
	// rollupHoursPerPass / rollupPassTimeBudget bound one project's work per
	// pass, so a backfill doesn't hold the worker.
	rollupHoursPerPass   = 24
	rollupPassTimeBudget = 3 * time.Minute
	// rollupMaxFailures: hours that may fail in one project's pass before
	// the rest wait for the next pass.
	rollupMaxFailures = 2
	// rollupParallelism: projects built at once, each with that share of
	// the builder's scan memory.
	rollupParallelism = 2
	// rollupActiveFor: projects whose AI views were opened this recently are
	// built; rollupForgetAfter: older ones' rollups are dropped.
	rollupActiveFor   = 14 * 24 * time.Hour
	rollupForgetAfter = 45 * 24 * time.Hour
	// rollupSettleTime: an hour is built this long after it closes (plus
	// the L0 buffer age with JetStream), so most of its rows are written.
	rollupSettleTime = 4 * time.Minute
	// rollupMaxRetentionDays applies when the data is kept forever.
	rollupMaxRetentionDays = 400
	// Builder scan memory, as Web analytics' hour scans.
	rollupScanShare = 3.0 / 16
	rollupScanFloor = 512_000_000
	rollupScanCap   = 1_000_000_000
)

// RollupBuilder builds the hourly AI usage rollups on one worker replica
// (leader-locked): each closed hour of the projects whose AI views were
// opened lately, newest first, and again when an hour's segments change.
type RollupBuilder struct {
	rollups *usageRollups
	log     *slog.Logger
	now     func() time.Time
}

// WithMaxPartialRows is this builder with partial statements capped at
// rows (tests of hours too large to roll up).
func (b *RollupBuilder) WithMaxPartialRows(rows int) *RollupBuilder {
	clone := *b
	clone.rollups = b.rollups.with(b.rollups.enabled, rows)
	return &clone
}

// Start runs the build loop until ctx ends (not at all with AI_USAGE_ROLLUPS=false).
func (b *RollupBuilder) Start(ctx context.Context) {
	if !b.rollups.enabled() {
		b.log.Info("AI usage rollups are off (AI_USAGE_ROLLUPS=false)")
		return
	}
	go func() {
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if _, err := leaderlock.RunExclusive(ctx, cache.GetCache(), "ai-usage-rollups", 2*rollupBuildEvery,
				b.BuildAll); err != nil {
				b.log.Error("AI usage rollups failed", "error", err)
			}
			timer.Reset(rollupBuildEvery)
		}
	}()
}

// BuildAll builds the recently viewed projects' missing and stale hours,
// rollupParallelism projects at once, and drops idle projects' rollups.
func (b *RollupBuilder) BuildAll(ctx context.Context) error {
	now := b.now()
	if err := b.rollups.store.forgetIdle(ctx, now.Add(-rollupForgetAfter)); err != nil {
		b.log.Warn("failed to drop idle AI usage rollups", "error", err)
	}
	projects, err := b.rollups.store.requested(ctx, now.Add(-rollupActiveFor))
	if err != nil {
		return err
	}
	shares := semaphore.NewWeighted(rollupParallelism)
	var wg sync.WaitGroup
	for _, project := range projects {
		if err := shares.Acquire(ctx, 1); err != nil {
			break
		}
		wg.Go(func() {
			defer shares.Release(1)
			defer recovery.Log(b.log, "ai-usage-rollups")
			if _, err := b.buildProject(ctx, project.ProjectID, project.Kind, rollupParallelism); err != nil {
				b.log.Warn("AI usage rollups failed for project", "projectId", project.ProjectID,
					"kind", project.Kind, "error", err)
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}

// BuildProject builds up to rollupHoursPerPass of a project's missing or
// stale closed hours of kind (events or llm), newest first, applies
// retention, and returns the hours it built.
func (b *RollupBuilder) BuildProject(ctx context.Context, projectID uuid.UUID, kind string) (int, error) {
	return b.buildProject(ctx, projectID, kind, 1)
}

func (b *RollupBuilder) buildProject(ctx context.Context, projectID uuid.UUID, kind string, shares int) (int, error) {
	now := b.now()
	cutoff := now.Add(-time.Duration(rollupRetentionDays(projectID, kind)) * 24 * time.Hour).Truncate(time.Hour)
	if err := b.rollups.store.deleteBefore(ctx, projectID, kind, cutoff); err != nil {
		return 0, err
	}
	newest := lastBuildableHour(now)
	horizon := now.Truncate(time.Hour).Add(-rollupBackfill)
	if horizon.Before(cutoff) {
		horizon = cutoff
	}
	end := newest.Add(time.Hour)
	built, err := b.rollups.store.hours(ctx, projectID, kind, cutoff, end)
	if err != nil {
		return 0, err
	}
	oldest := horizon
	for hour := range built {
		if hour.Before(oldest) {
			oldest = hour
		}
	}
	records, err := b.rollups.listSegments(projectID, rollupStream(kind), oldest, end)
	if err != nil {
		return 0, err
	}
	byHour := segmentsByHour(records, oldest, end)
	settings := ""
	if kind == rollupKindLLM {
		settings, _ = llmSettings(projectID)
	}

	// Missing hours in the backfill window, and stale built hours anywhere.
	var due []time.Time
	for hour := horizon; hour.Before(end); hour = hour.Add(time.Hour) {
		if built[hour] == nil {
			due = append(due, hour)
		}
	}
	for hour, build := range built {
		if !build.fresh(settings, byHour[hour]) {
			due = append(due, hour)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].After(due[j]) })

	memory := rollupScanMemory() * int64(shares) / rollupParallelism
	started := time.Now()
	done, failed := 0, 0
	for _, hour := range due {
		if done >= rollupHoursPerPass || failed >= rollupMaxFailures || time.Since(started) > rollupPassTimeBudget ||
			ctx.Err() != nil {
			break
		}
		if err := b.BuildHour(ctx, projectID, kind, hour, memory); err != nil {
			failed++
			b.log.Warn("AI usage rollup hour failed", "projectId", projectID, "kind", kind,
				"hour", hour.Format(time.RFC3339), "error", err)
			continue
		}
		done++
	}
	if failed > 0 && done == 0 {
		return 0, fmt.Errorf("%d hours failed", failed)
	}
	return done, nil
}

// BuildHour summarises one closed hour [hour, hour+1h) of kind and stores
// it with the segments it was read from (memoryLimit 0: the querier's cap).
func (b *RollupBuilder) BuildHour(
	ctx context.Context, projectID uuid.UUID, kind string, hour time.Time, memoryLimit int64,
) error {
	started := time.Now()
	hour = hour.UTC()
	// Listed before reading: a segment written meanwhile makes the hour stale.
	records, err := b.rollups.listSegments(projectID, rollupStream(kind), hour, hour.Add(time.Hour))
	if err != nil {
		return err
	}
	build := &rollupHour{ProjectID: projectID, Kind: kind, Hour: hour, BuiltAt: b.now(), Segments: printOf(records),
		Usable: true}
	to := hour.Add(time.Hour - time.Nanosecond)
	var parts map[string][]byte
	switch kind {
	case rollupKindEvents:
		state, err := b.rollups.readEventsPartial(projectID, hour, to, 0, memoryLimit)
		if err == nil {
			build.RowsRead = state.rows()
			var data []byte
			if data, err = state.encode(); err == nil {
				parts = map[string][]byte{eventsPart: data}
			}
		}
		if err != nil && !errors.Is(err, errPartialTooLarge) {
			return err
		}
	case rollupKindLLM:
		build.Settings, _ = llmSettings(projectID)
		state, err := b.rollups.readLLMPartial(ctx, projectID, hour, to, 0)
		if err == nil {
			build.RowsRead = state.rows()
			parts, err = state.encode()
		}
		if err != nil && !errors.Is(err, errPartialTooLarge) {
			return err
		}
	default:
		return errors.New("unknown AI usage rollup kind " + kind)
	}
	if parts == nil {
		// Too many groups: recorded, so it isn't retried until it changes; read raw.
		build.Usable = false
		b.log.Warn("AI usage rollup hour has too many groups - it is read raw", "projectId", projectID,
			"kind", kind, "hour", hour.Format(time.RFC3339))
	}
	build.DurationMs = time.Since(started).Milliseconds()
	return b.rollups.store.save(ctx, build, parts)
}

// lastBuildableHour is the newest hour that closed at least the build lag ago.
func lastBuildableHour(now time.Time) time.Time {
	lag := rollupSettleTime
	if env := config.GetEnv(); env.UsesJetStream() {
		age := env.IngestL0MaxAge
		if age <= 0 {
			age = config.DefaultIngestL0MaxAge
		}
		lag += age
	}
	return now.Add(-lag).Truncate(time.Hour).Add(-time.Hour)
}

// rollupRetentionDays: how long the project keeps kind's raw data (AI logs
// follow the logs retention, LLM spans the traces one), capped.
func rollupRetentionDays(projectID uuid.UUID, kind string) int {
	project, err := projects_services.GetProjectService().GetProjectWithCache(projectID)
	if err != nil || project == nil {
		return rollupMaxRetentionDays
	}
	policies, err := projects_services.GetRetentionPolicyService().PoliciesFor(projectID)
	if err != nil {
		return rollupMaxRetentionDays
	}
	signal := projects_models.SignalLogs
	if kind == rollupKindLLM {
		signal = projects_models.SignalTraces
	}
	days := project.EffectiveRetentionDays(policies[signal])
	if days <= 0 || days > rollupMaxRetentionDays {
		return rollupMaxRetentionDays
	}
	return days
}

func rollupScanMemory() int64 {
	return segments.MemoryLimitBytes(
		segments.ContainerShare(segments.ContainerMemoryLimit(), rollupScanShare, rollupScanFloor, rollupScanCap))
}
