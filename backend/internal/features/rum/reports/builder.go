package rum_reports

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"obzly/internal/broker"
	"obzly/internal/cache"
	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/features/orgplan"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/storage/segments"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
	"golang.org/x/sync/semaphore"
)

const (
	buildEvery = 5 * time.Minute
	// settleTime: how long after its last possible event an hour is built, on
	// top of the time rows may wait for a segment. It never gets a second
	// look, so this is generous; until then the hour is read raw.
	settleTime = 15 * time.Minute
	// maxBacklogWait: hours wait for a worker that is behind, but not forever.
	maxBacklogWait = 12 * time.Hour
	// hoursPerPass / passTimeBudget bound one project's work per pass, so a
	// backfill doesn't hold the worker.
	hoursPerPass   = 24
	passTimeBudget = 3 * time.Minute
	// maxHourFailures: hours that may fail in one project's pass before the
	// rest wait for the next pass.
	maxHourFailures = 2
	// buildParallelism: projects built at once, each with that share of the
	// builder's scan memory.
	buildParallelism = 2
	hourScanTimeout  = 2 * time.Minute
	hourScanBudget   = 10 * time.Minute
	// Builder scan memory. An hour at an app's default daily limit fits in
	// 128 MB, the least one gets; a larger one is read in halves.
	scanShare = 1.0 / 8
	scanFloor = 256_000_000
	scanCap   = 512_000_000
	// keepHourly: the 7-day view reads hours, and those of the week before to
	// compare; longer ranges read days.
	keepHourly = 15 * 24 * time.Hour
	// notedErrorGroups are recorded as seen per app and hour, more than are
	// shown, so a rare error isn't called new when it becomes common.
	notedErrorGroups = 1000
)

// Builder summarises each hour of the projects with web apps, once, after its
// last events can have arrived, then each day from its hours; on one worker
// replica (leader-locked). A summarised hour is never rebuilt: its raw events
// expire long before it does.
type Builder struct {
	store store
	logs  func() logs_core.LogRepository
	// projects lists the projects with web apps, disabled ones included.
	projects func(ctx context.Context) ([]uuid.UUID, error)
	behind   func(ctx context.Context) bool
	log      *slog.Logger
	now      func() time.Time

	mu sync.Mutex
	// failures counts, per project, the failed attempts at hours still
	// missing. In memory: another replica or a restart starts over.
	failures map[uuid.UUID]map[time.Time]int
}

// Start runs the build loop until ctx ends.
func (b *Builder) Start(ctx context.Context) {
	go func() {
		// Late enough for a worker that was down to report its backlog.
		timer := time.NewTimer(90 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if _, err := leaderlock.RunExclusive(ctx, cache.GetCache(), "rum-summaries", 2*buildEvery,
				b.BuildAll); err != nil {
				b.log.Error("RUM summaries failed", "error", err)
			}
			timer.Reset(buildEvery)
		}
	}()
}

// BuildAll builds every project's missing hours and days, buildParallelism
// projects at once, and applies retention.
func (b *Builder) BuildAll(ctx context.Context) error {
	projects, err := b.projects(ctx)
	if err != nil || len(projects) == 0 {
		return err
	}
	shares := semaphore.NewWeighted(buildParallelism)
	var wg sync.WaitGroup
	for _, projectID := range projects {
		if err := shares.Acquire(ctx, 1); err != nil {
			break
		}
		wg.Go(func() {
			defer shares.Release(1)
			defer recovery.Log(b.log, "rum-summaries")
			if _, err := b.BuildProject(ctx, projectID); err != nil {
				b.log.Warn("RUM summaries failed for project", "projectId", projectID, "error", err)
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}

// BuildProject applies retention, builds up to hoursPerPass of the project's
// missing hours, then its days, and returns the hours it built.
func (b *Builder) BuildProject(ctx context.Context, projectID uuid.UUID) (int, error) {
	apps, err := b.store.apps(ctx, projectID)
	if err != nil || len(apps) == 0 {
		return 0, err
	}
	now := b.now()
	expired := now.AddDate(0, 0, -retentionDays(rum_core.SummaryRetentionDays))
	if err := b.store.deleteBefore(ctx, projectID, granularityDay, expired.Truncate(24*time.Hour)); err != nil {
		return 0, err
	}
	hoursKept := now.Add(-keepHourly)
	if hoursKept.Before(expired) {
		hoursKept = expired
	}
	if err := b.store.deleteBefore(ctx, projectID, granularityHour, hoursKept.Truncate(time.Hour)); err != nil {
		return 0, err
	}
	if err := b.store.deleteBefore(ctx, projectID, granularityLost, now.Add(-keepHourly)); err != nil {
		return 0, err
	}

	newest := lastBuildableHour(now)
	if b.behind(ctx) {
		newest = newest.Add(-maxBacklogWait)
	}
	horizon := rawHorizon(now)
	if start := startOf(apps); start.After(horizon) {
		horizon = start
	}
	built, err := b.store.buckets(ctx, projectID, granularityHour, horizon, newest.Add(time.Hour))
	if err != nil {
		return 0, err
	}
	var missing []time.Time
	for hour := newest; !hour.Before(horizon); hour = hour.Add(-time.Hour) {
		if _, ok := built[hour]; !ok {
			missing = append(missing, hour)
		}
	}
	started := time.Now()
	done, failed := 0, 0
	for _, hour := range b.inOrder(projectID, missing) {
		if done >= hoursPerPass || failed >= maxHourFailures || time.Since(started) > passTimeBudget ||
			ctx.Err() != nil {
			break
		}
		if err := b.buildHour(ctx, projectID, apps, hour, expired); err != nil {
			failed++
			b.noteFailure(projectID, hour)
			b.log.Warn("RUM summary hour failed", "projectId", projectID, "hour", hour.Format(time.RFC3339),
				"error", err)
			continue
		}
		done++
	}
	if err := b.buildDays(ctx, projectID, apps, hoursKept, horizon, newest); err != nil {
		return done, err
	}
	if failed > 0 && done == 0 {
		return 0, fmt.Errorf("%d hours failed", failed)
	}
	return done, nil
}

// inOrder is a project's missing hours, given newest first, with those that
// failed after the others, fewest failures first: hours that always fail
// would otherwise use up every pass, and the ones behind them never be built.
func (b *Builder) inOrder(projectID uuid.UUID, missing []time.Time) []time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	failures := map[time.Time]int{}
	for _, hour := range missing {
		if n := b.failures[projectID][hour]; n > 0 {
			failures[hour] = n
		}
	}
	if len(failures) == 0 {
		delete(b.failures, projectID)
		return missing
	}
	b.failures[projectID] = failures
	slices.SortStableFunc(missing, func(x, y time.Time) int { return cmp.Compare(failures[x], failures[y]) })
	return missing
}

func (b *Builder) noteFailure(projectID uuid.UUID, hour time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures == nil {
		b.failures = map[uuid.UUID]map[time.Time]int{}
	}
	if b.failures[projectID] == nil {
		b.failures[projectID] = map[time.Time]int{}
	}
	b.failures[projectID][hour]++
}

// NoteLost records the hours a quota is about to delete raw events of, so that
// reports show them as incomplete. Call it before deleting: a summary or
// report reading meanwhile looks for these marks after its read.
func NoteLost(ctx context.Context, projectID uuid.UUID, spans []logs_core.TimeSpan) error {
	now := utcNow()
	oldest := now.Add(-keepHourly).Truncate(time.Hour)
	seen := map[time.Time]bool{}
	var hours []time.Time
	for _, span := range spans {
		hour, last := span.From.UTC().Truncate(time.Hour), span.To.UTC()
		if hour.Before(oldest) {
			hour = oldest
		}
		for ; !hour.After(last) && !hour.After(now); hour = hour.Add(time.Hour) {
			if !seen[hour] {
				seen[hour] = true
				hours = append(hours, hour)
			}
		}
	}
	return store{}.noteLost(ctx, projectID, hours, now)
}

// buildHour summarises one hour of raw events. An hour without events is
// recorded too, so reports take it as empty rather than missing.
func (b *Builder) buildHour(
	ctx context.Context, projectID uuid.UUID, apps []rum_core.App, hour, expired time.Time,
) error {
	started := time.Now()
	ids := make([]uuid.UUID, len(apps))
	for i := range apps {
		ids[i] = apps[i].ID
	}
	states, err := readRaw(ctx, b.logs(), scanRequest{
		projectID: projectID, apps: ids, from: hour, to: hour.Add(time.Hour), dims: allDims,
		errorGroups: notedErrorGroups, requests: true,
		limits: scanLimits{memory: scanMemory(), threads: 1, timeout: hourScanTimeout,
			deadline: started.Add(hourScanBudget)},
	})
	if err != nil {
		return err
	}
	lost, err := b.store.buckets(ctx, projectID, granularityLost, hour, hour.Add(time.Hour))
	if err != nil {
		return err
	}
	// Before the hour is marked built: noting twice is harmless, never isn't.
	if err := b.store.noteErrors(ctx, projectID, states, expired); err != nil {
		return err
	}
	var rows int64
	for _, s := range states {
		s.truncate()
		total := s.total()
		rows += total.views + total.errors + total.requests
	}
	return b.store.save(ctx, &summaryBucket{
		ProjectID: projectID, Granularity: granularityHour, Bucket: hour, BuiltAt: b.now(),
		Complete: len(lost) == 0,
		RowsRead: rows, DurationMs: time.Since(started).Milliseconds(),
	}, states)
}

// buildDays merges each closed day from its hours once none of them can still
// be built. A day with hours that never were, or incomplete ones, is stored
// as incomplete.
func (b *Builder) buildDays(
	ctx context.Context, projectID uuid.UUID, apps []rum_core.App, hoursKept, horizon, newest time.Time,
) error {
	first := hoursKept.Truncate(24 * time.Hour).Add(24 * time.Hour)
	start := startOf(apps)
	if day := start.Truncate(24 * time.Hour); day.After(first) {
		first = day
	}
	end := newest.Add(time.Hour).Truncate(24 * time.Hour)
	days, err := b.store.buckets(ctx, projectID, granularityDay, first, end)
	if err != nil {
		return err
	}
	hours, err := b.store.buckets(ctx, projectID, granularityHour, first, end)
	if err != nil {
		return err
	}
	for day := first; day.Before(end); day = day.Add(24 * time.Hour) {
		if _, ok := days[day]; ok {
			continue
		}
		found, missing, waiting := 0, false, false
		for hour := day; hour.Before(day.Add(24 * time.Hour)); hour = hour.Add(time.Hour) {
			if complete, ok := hours[hour]; ok {
				found++
				missing = missing || !complete
			} else if !hour.Before(horizon) {
				waiting = true
			} else if !hour.Before(start) {
				missing = true
			}
		}
		if waiting || found == 0 {
			continue
		}
		if err := b.buildDay(ctx, projectID, apps, day, !missing); err != nil {
			return err
		}
	}
	return nil
}

func (b *Builder) buildDay(
	ctx context.Context, projectID uuid.UUID, apps []rum_core.App, day time.Time, complete bool,
) error {
	started := time.Now()
	states := make(map[uuid.UUID]*state, len(apps))
	for i := range apps {
		merged := newState()
		if err := b.store.read(ctx, apps[i].ID, granularityHour, allParts, day, day.Add(24*time.Hour),
			func(_ time.Time, s *state) { merged.merge(s) }); err != nil {
			return err
		}
		merged.truncate()
		states[apps[i].ID] = merged
	}
	return b.store.save(ctx, &summaryBucket{
		ProjectID: projectID, Granularity: granularityDay, Bucket: day, BuiltAt: b.now(), Complete: complete,
		DurationMs: time.Since(started).Milliseconds(),
	}, states)
}

// lastBuildableHour is the newest hour no more events can arrive for: they
// are at most MaxEventAge old on arrival, then wait for a segment.
func lastBuildableHour(now time.Time) time.Time {
	lag := rum_core.MaxEventAge + settleTime
	if env := config.GetEnv(); env.UsesJetStream() {
		age := env.IngestL0MaxAge
		if age <= 0 {
			age = config.DefaultIngestL0MaxAge
		}
		lag += age
	}
	return now.Add(-lag).Truncate(time.Hour).Add(-time.Hour)
}

// rawHorizon is the oldest hour whose raw events are all still there.
func rawHorizon(now time.Time) time.Time {
	return now.AddDate(0, 0, -retentionDays(rum_core.RawRetentionDays)).Truncate(time.Hour).Add(2 * time.Hour)
}

// startOf is the first hour the apps can have events in.
func startOf(apps []rum_core.App) time.Time {
	start := apps[0].CreatedAt
	for _, app := range apps[1:] {
		if app.CreatedAt.Before(start) {
			start = app.CreatedAt
		}
	}
	return start.UTC().Add(-rum_core.MaxEventAge).Truncate(time.Hour)
}

// retentionDays is days, or the organization plan's when that is shorter.
func retentionDays(days int) int {
	return orgplan.Stricter(days, orgplan.Current().MaxLogsLifeDays)
}

func scanMemory() int64 {
	return segments.MemoryLimitBytes(
		segments.ContainerShare(segments.ContainerMemoryLimit(), scanShare, scanFloor, scanCap)) / buildParallelism
}

// ingestBehind: some worker reports rows waiting in the logs queue, which
// carries RUM too. An hour built now could miss them for good.
func ingestBehind(ctx context.Context) bool {
	if !config.GetEnv().UsesJetStream() {
		return false
	}
	client := cache.GetCache()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	listed, err := client.Do(ctx, client.B().Get().Key(broker.BacklogKey(broker.SignalLogs)).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return false
	}
	return err != nil && !errors.Is(err, context.Canceled) || listed != ""
}
