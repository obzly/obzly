// Package correlation_worker is the leader-locked worker that groups error
// logs and error spans into incident sessions. Per project and run it:
//  1. reads [watermark, now) of ERROR logs and error spans, oldest first, two
//     set-based scans (not metrics: there is no metric-threshold signal to
//     reuse yet); a cold start goes back maxColdStartLookback, and after a
//     run out of time the window is halved until one fits (windowCaps);
//  2. reads the lateLookback before the watermark again, for signals that
//     arrived after a scan had passed their time (best effort, see
//     loadLateSignals);
//  3. drops the signals already stored, so one worker at a time stores a
//     signal once however often it is read: by the look-back, from a
//     redelivered batch, or again after a crash between storing and moving
//     the watermark (two that overlap when the leader lock is lost may not);
//  4. buckets the rest by (service or synthetic monitor, groupingWindow);
//  5. merges buckets across services only when they share a trace_id and
//     the spans-derived service graph connects them, so the merge is bounded
//     by observed edges rather than O(services²);
//  6. adds each group to the incident it continues, one whose signals ended
//     less than a quiet period before, or makes it a new one, up to
//     newIncidentsPerRun;
//  7. stores the incidents and moves the watermark to where the scans were
//     complete: end, the last signal read when a scan hit its cap, or the
//     first group left for the next run. A run out of time stores nothing and
//     keeps the watermark.
//
// A synthetic monitor's failed runs are logs of the probe, not of a service:
// they make incidents of the monitor, apart from every service's.
//
// Projects run on a pool of correlationWorkers (one at a time, and not beside
// merges, on a worker too small for more: segments.MergeTurns); a project with no logs or
// spans since its watermark is skipped (ProjectsToScan). After them, the
// incidents gone quiet are ended, except those of projects scanned only up to
// some time ago (scanBehind).
//
// Correlation is dimensional and temporal only, not semantic/ML.
package correlation_worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/alerting"
	correlation_core "obzly/internal/features/correlation/core"
	correlation_repository "obzly/internal/features/correlation/repository"
	logs_core "obzly/internal/features/logs/core"
	projects_services "obzly/internal/features/projects/services"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage/segments"
	"obzly/internal/synthetics/report"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
	"gorm.io/gorm"
)

const (
	correlationInterval = 1 * time.Minute

	// maxColdStartLookback bounds a never-scanned (or stale) project's first scan.
	maxColdStartLookback = 24 * time.Hour
	// minScanWindow: a window is halved after a run out of time down to this.
	minScanWindow = time.Minute

	// groupingWindow is a fixed, non-overlapping bucket. Neighbouring buckets
	// end up in one incident (see incident.takes).
	groupingWindow = 5 * time.Minute

	// lateLookback: how far before the watermark signals are looked for again.
	// A probe stamps a run with its start and sends it once it ended, batched
	// up to 10 s and retried up to 5 min apart, so most arrive after the scan
	// that covered their time.
	lateLookback = 15 * time.Minute
	// maxPendingPerTransaction: how many sessions the notifications count at
	// once, to keep a transaction short and its statements' parameters few.
	maxPendingPerTransaction = 1000
	// recentLookback is the end of the look-back that is read on its own when a
	// busy project has more signals in it than one read returns: most late
	// signals arrive within it.
	recentLookback = 3 * time.Minute

	// quietGrace: added to two of a monitor's intervals, for runs that start
	// late or are retried.
	quietGrace = 5 * time.Minute

	// storedTimePadding widens the reads of stored signals and incidents past
	// Postgres's microsecond rounding.
	storedTimePadding = time.Millisecond

	// maxMonitorName and maxMonitorID (in characters) cap what a log says about
	// its monitor: any sender can write those fields.
	maxMonitorName = 200
	maxMonitorID   = 100

	// correlationWorkers: projects scanned at once.
	correlationWorkers = 4

	// mergeWait: how long a pass waits for running merges in all, where a scan
	// and a merge don't fit in memory together.
	mergeWait = 30 * time.Second

	// idleSlack: how far before its watermark a project's received logs or
	// spans still make it worth a scan (ingestion sources move last_seen in
	// steps and are written every 30 s).
	idleSlack = 5 * time.Minute
)

var (
	// signalsPerStream: error logs, and error spans, one run reads per
	// project; past it the watermark moves only to the last one read.
	signalsPerStream = 5000
	// logPageSize: a log search page (the search caps it at 1000).
	logPageSize = 1000
	// newIncidentsPerRun: the incidents one run begins per project. Any sender
	// can name as many monitors or services as it likes, and each incident is
	// stored on its own, in time taken from the other projects.
	newIncidentsPerRun = 1000
	// scanBudget: a project's scans past it are cancelled; nothing is stored
	// and a shorter window is read next run.
	scanBudget = 20 * time.Second
)

// lateBudgetShare: the look-back may use this share of scanBudget, from what
// the forward scan left of it.
const lateBudgetShare = 4

type CorrelationBackgroundService struct {
	projectService *projects_services.ProjectService
	logger         *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	leaderLockClient valkey.Client

	// windowCaps: per project, the window a run may read after one ran out
	// of time (absent: no cap). Lost when the leader moves, which only costs
	// one more run out of time.
	windowCaps sync.Map
}

func (s *CorrelationBackgroundService) StartWorkers() {
	s.ctx, s.cancel = context.WithCancel(context.Background())

	s.logger.Info("Starting correlation background worker",
		slog.Duration("interval", correlationInterval))

	s.wg.Add(1)
	go s.correlationWorker()
	// Sessions past INCIDENT_SESSION_RETENTION_DAYS (leader-locked, daily).
	correlation_repository.StartRetention(s.ctx)

	s.logger.Info("Correlation worker started successfully")
}

func (s *CorrelationBackgroundService) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
}

// ExecutePassForTest runs one pass over projectIDs alone, the end of their
// quiet incidents included.
func (s *CorrelationBackgroundService) ExecutePassForTest(ctx context.Context, projectIDs ...uuid.UUID) error {
	return s.correlateProjects(ctx, projectIDs, time.Now().UTC(), alerting.IncidentScope{Only: projectIDs})
}

// ExecuteTaskForProjectForTest scans one project only: the shared test
// database holds thousands of other projects, which would swamp a
// per-project scan-cost assertion.
func (s *CorrelationBackgroundService) ExecuteTaskForProjectForTest(projectID uuid.UUID) error {
	_, err := s.correlateProject(projectID)
	return err
}

// SetScanLimitsForTest sets the signals one run reads per stream, the log
// page size and a project's scan budget, until the returned func restores them.
func SetScanLimitsForTest(perStream, pageSize int, budget time.Duration) func() {
	previousPerStream, previousPageSize, previousBudget := signalsPerStream, logPageSize, scanBudget
	signalsPerStream, logPageSize, scanBudget = perStream, pageSize, budget
	return func() {
		signalsPerStream, logPageSize, scanBudget = previousPerStream, previousPageSize, previousBudget
	}
}

// SetNewIncidentLimitForTest sets the incidents one run begins, until the
// returned func restores it.
func SetNewIncidentLimitForTest(limit int) func() {
	previous := newIncidentsPerRun
	newIncidentsPerRun = limit
	return func() { newIncidentsPerRun = previous }
}

func (s *CorrelationBackgroundService) correlationWorker() {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Correlation worker panicked and recovered",
				slog.Any("panic", r),
				slog.String("worker", "correlation"))
		}
	}()

	ticker := time.NewTicker(correlationInterval)
	defer ticker.Stop()

	s.logger.Info("Correlation worker started", slog.Duration("interval", correlationInterval))

	for {
		if config.IsShouldShutdown() {
			s.logger.Info("Correlation worker shutting down due to shutdown signal")
			return
		}

		select {
		case <-s.ctx.Done():
			s.logger.Info("Correlation worker shutting down")
			return

		case <-ticker.C:
			ran, err := leaderlock.RunAtMostEvery(s.ctx, s.leaderLockClient, "correlation-scan",
				correlationInterval, correlationInterval,
				s.correlateAllProjects)
			if errors.Is(err, context.Canceled) {
				s.logger.Warn("Correlation pass stopped early (shutdown, or the leader lock was lost) - " +
					"the next one goes on from the watermarks")
			} else if err != nil {
				s.logger.Error("Error during correlation scan", slog.String("error", err.Error()))
			} else if !ran {
				s.logger.Debug("Skipping correlation pass - ran or is running on another replica this interval")
			}
		}
	}
}

func (s *CorrelationBackgroundService) correlateAllProjects(ctx context.Context) error {
	started := time.Now().UTC()
	projectIDs, err := correlation_core.GetIncidentSessionRepository().
		ProjectsToScan(started.Add(-maxColdStartLookback), idleSlack)
	if err != nil {
		return err
	}
	return s.correlateProjects(ctx, projectIDs, started, alerting.IncidentScope{})
}

// correlateProjects scans the projects, then ends the quiet incidents within
// scope. Once ctx is cancelled (the leader lock is lost) it takes no further
// project and ends nothing: the new leader does. The scans under way finish.
func (s *CorrelationBackgroundService) correlateProjects(
	ctx context.Context, projectIDs []uuid.UUID, started time.Time, scope alerting.IncidentScope,
) error {
	var mu sync.Mutex
	failures := 0
	scope.Behind = map[uuid.UUID]time.Time{}
	turns := segments.NewMergeTurns(mergeWait)
	work := make(chan uuid.UUID)
	var wg sync.WaitGroup
	for range correlationWorkers {
		wg.Go(func() {
			for projectID := range work {
				var through time.Time
				err := recovery.Error(s.logger, "correlation", func() (err error) {
					turns.Run(ctx, func() {
						if err = ctx.Err(); err != nil {
							return // the lock was lost while it waited: the new leader scans it
						}
						through, err = s.correlateProject(projectID)
					})
					return err
				})
				if err != nil && ctx.Err() == nil {
					s.logger.Error("Failed to correlate signals for project",
						slog.String("projectId", projectID.String()),
						slog.String("error", err.Error()))
				}
				mu.Lock()
				if err != nil {
					failures++
				}
				if err != nil {
					through = time.Time{}
				}
				if through.Before(started) {
					scope.Behind[projectID] = through
				}
				mu.Unlock()
			}
		})
	}
	for _, projectID := range projectIDs {
		if ctx.Err() != nil {
			break
		}
		select {
		case work <- projectID:
		case <-ctx.Done():
		}
	}
	close(work)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("correlation pass stopped: %w", err)
	}

	// As of the pass's start, which every project not behind was scanned to: in
	// a long pass, signals since then may be unread.
	if err := alerting.EndQuietIncidents(started, time.Now().UTC(), scope); err != nil {
		s.logger.Error("Failed to end quiet incidents", slog.String("error", err.Error()))
	}

	s.logger.Debug("Correlation scan completed",
		slog.Int("scannedProjects", len(projectIDs)),
		slog.Int("behind", len(scope.Behind)),
		slog.Int("failures", failures))

	if failures > 0 {
		return fmt.Errorf("correlation scan failed for %d projects", failures)
	}
	return nil
}

// correlateProject runs one incremental pass (see the package doc) and returns
// the time up to which the project is scanned: zero when the run stored
// nothing, earlier than the watermark when reading late signals or storing
// something failed.
func (s *CorrelationBackgroundService) correlateProject(projectID uuid.UUID) (time.Time, error) {
	watermark, err := correlation_core.GetIncidentSessionRepository().GetWatermark(projectID)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to load watermark: %w", err)
	}

	now := time.Now().UTC()
	windowStart := watermark
	if windowStart.IsZero() || now.Sub(windowStart) > maxColdStartLookback {
		windowStart = now.Add(-maxColdStartLookback)
	}
	windowEnd := now
	if limit, ok := s.windowCap(projectID); ok && windowEnd.Sub(windowStart) > limit {
		windowEnd = windowStart.Add(limit)
	}

	if !windowStart.Before(windowEnd) {
		// Nothing new to scan; still a successful pass.
		return windowEnd, correlation_core.GetIncidentSessionRepository().SetWatermark(projectID, windowEnd)
	}

	ctx, cancel := context.WithTimeout(context.Background(), scanBudget)
	defer cancel()
	signals, through, err := loadSignals(ctx, projectID, windowStart, windowEnd)
	var connected map[[2]string]bool
	if err == nil && sharesTraceAcrossServices(signals) {
		connected, err = loadServiceGraph(ctx, projectID, windowStart, through)
	}
	if ctx.Err() != nil {
		limit := max(windowEnd.Sub(windowStart)/2, minScanWindow)
		s.windowCaps.Store(projectID, limit)
		s.logger.Warn(
			"Correlation scan out of time - nothing stored and watermark not advanced, will retry a shorter window",
			slog.String("projectId", projectID.String()),
			slog.Time("windowStart", windowStart),
			slog.Time("windowEnd", windowEnd),
			slog.Duration("nextWindow", limit),
		)
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to scan project signals: %w", err)
	}
	if limit, ok := s.windowCap(projectID); ok {
		if doubled := 2 * limit; doubled < maxColdStartLookback {
			s.windowCaps.Store(projectID, doubled)
		} else {
			s.windowCaps.Delete(projectID)
		}
	}

	// After the forward scan and its service graph, so nothing about late
	// signals can cost the new ones their time.
	var late []candidateSignal
	lateMissed := false // signals since lateStart may exist that this run didn't read or store
	lateStart := lateWindowStart(watermark, now)
	if lateStart.Before(watermark) {
		lateCtx, cancelLate := context.WithTimeout(ctx, scanBudget/lateBudgetShare)
		defer cancelLate()
		if late, err = loadLateSignals(lateCtx, projectID, lateStart, watermark); err != nil {
			lateMissed = true
			s.warnLateSignals(projectID, err)
		}
		signals, late, err = newSignals(projectID, signals, late)
		if err != nil {
			return time.Time{}, err
		}
		traced := withTrace(late, true)
		if len(traced) > 0 && sharesTraceAcrossServices(slices.Concat(traced, signals)) {
			graph, err := loadServiceGraph(lateCtx, projectID, lateStart, through)
			if err != nil {
				// Stored without the graph they would never be merged; the next run
				// finds them again.
				lateMissed = true
				s.warnLateSignals(projectID, err)
				late = withTrace(late, false)
			} else {
				connected = graph
			}
		}
	} else if signals, _, err = newSignals(projectID, signals, nil); err != nil {
		return time.Time{}, err
	}

	groups := buildSessionGroups(bucketsOf(slices.Concat(late, signals)), connected)
	known, err := s.store(projectID, groups, windowStart, through)
	if lateMissed {
		known = earliest(known, lateStart)
	}
	return known, err
}

// lateWindowStart is where the look-back before watermark begins: never
// before what a cold start reads, and the watermark itself (nothing to look
// back at) for a project never scanned.
func lateWindowStart(watermark, now time.Time) time.Time {
	if watermark.IsZero() {
		return watermark
	}
	start := watermark.Add(-lateLookback)
	if earliest := now.Add(-maxColdStartLookback); start.Before(earliest) {
		return earliest
	}
	return start
}

func (s *CorrelationBackgroundService) warnLateSignals(projectID uuid.UUID, err error) {
	s.logger.Warn("Late signals not all looked for this run - the others are stored all the same",
		slog.String("projectId", projectID.String()), slog.String("error", err.Error()))
}

// windowCap is the longest window the project's scan fits in its budget,
// if one ran out of time.
func (s *CorrelationBackgroundService) windowCap(projectID uuid.UUID) (time.Duration, bool) {
	value, ok := s.windowCaps.Load(projectID)
	if !ok {
		return 0, false
	}
	limit, ok := value.(time.Duration)
	return limit, ok
}

// store persists the incidents the groups continue or begin, queues their
// notifications and moves the watermark to through. It returns the time up to
// which the notifications know the project's signals: through, unless storing
// some failed. When
// groups had to be left for the next run it moves it only to the first of
// them, never before windowStart, where it was: what is stored by then is
// read again and dropped.
func (s *CorrelationBackgroundService) store(
	projectID uuid.UUID, groups []*sessionGroup, windowStart, through time.Time,
) (time.Time, error) {
	incidents, left, err := assignIncidents(projectID, groups)
	if err != nil {
		return time.Time{}, err
	}
	begun := 0
	known := through
	for _, incident := range incidents {
		// One that fails stops neither the others nor the watermark: the
		// look-back finds its signals not stored, and tries them again until
		// they are lateLookback old.
		if err := incident.persist(projectID); err != nil {
			s.logger.Error("Failed to persist incident session",
				slog.String("projectId", projectID.String()),
				slog.String("error", err.Error()))
			known = earliest(known, incident.groups[0].start)
			continue
		}
		if !incident.stored {
			begun++
		}
	}
	// Incident notifications never fail the scan: the sessions are stored, and
	// what couldn't be counted stays pending for the next run.
	if err := observePending(projectID, time.Now().UTC()); err != nil {
		s.logger.Error("Failed to queue incident notifications",
			slog.String("projectId", projectID.String()),
			slog.String("error", err.Error()))
		known = time.Time{}
	}
	if len(left) > 0 {
		s.logger.Warn("Too many new incidents in one run - the rest are left for the next ones",
			slog.String("projectId", projectID.String()),
			slog.Int("begun", begun), slog.Int("leftGroups", len(left)))
		// Begun none, all of them failing: the next run would only try the same
		// ones again, forever.
		if begun > 0 {
			// Truncated, so that rounding in Postgres can't move it past the group.
			through = earliest(through, left[0].start.Truncate(time.Microsecond))
			if through.Before(windowStart) {
				through = windowStart
			}
		}
	}
	return earliest(known, through), correlation_core.GetIncidentSessionRepository().SetWatermark(projectID, through)
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

type candidateSignal struct {
	Type       correlation_core.SignalType
	Ref        correlation_core.JSONMap
	OccurredAt time.Time
	TraceID    string
	// Service is the monitor's name when MonitorID is set.
	Service string
	Anomaly bool
	// MonitorID is set on a synthetic monitor's failed run.
	MonitorID string
	// Quiet: its incident stays open this long after it.
	Quiet time.Duration
}

// bucketKey holds the monitor's id beside the name, so two monitors with one
// name, or a monitor named like a service, stay apart.
type bucketKey struct {
	MonitorID string
	Service   string
	Bucket    int64
}

func bucketFor(sig candidateSignal) bucketKey {
	return bucketKey{
		MonitorID: sig.MonitorID,
		Service:   sig.Service,
		Bucket:    sig.OccurredAt.Unix() / int64(groupingWindow.Seconds()),
	}
}

// sessionGroup is what one run adds to one incident: a single bucket, or
// buckets merged across connected services via a shared trace_id.
type sessionGroup struct {
	monitorID string
	services  map[string]bool
	signals   []candidateSignal
	trigger   correlation_core.TriggerType
	// start and end are its first and last signal's time, quiet the longest of
	// its signals' (all set by settle).
	start, end time.Time
	quiet      time.Duration
}

func (g *sessionGroup) settle() {
	g.start, g.end, g.quiet = g.signals[0].OccurredAt, g.signals[0].OccurredAt, 0
	for _, sig := range g.signals {
		if sig.OccurredAt.Before(g.start) {
			g.start = sig.OccurredAt
		}
		if sig.OccurredAt.After(g.end) {
			g.end = sig.OccurredAt
		}
		g.quiet = max(g.quiet, sig.Quiet)
	}
}

func (g *sessionGroup) serviceNames() []string {
	names := make([]string, 0, len(g.services))
	for name := range g.services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// incident is one session a run adds signals to.
type incident struct {
	// session's window grows with each group added, so the next one is matched
	// against it; its counts and summary are settled when it is persisted.
	session *correlation_core.IncidentSession
	stored  bool
	groups  []*sessionGroup
}

// openIncidents finds the incidents a group can continue without comparing it
// with every one: a busy project has thousands.
type openIncidents struct {
	byMonitor map[string][]*incident
	byService map[string][]*incident
}

func (o *openIncidents) add(i *incident) {
	if i.session.MonitorID != "" {
		o.byMonitor[i.session.MonitorID] = append(o.byMonitor[i.session.MonitorID], i)
		return
	}
	for _, service := range i.session.Services {
		o.byService[service] = append(o.byService[service], i)
	}
}

// bestFor is the incident group continues, nil when there is none.
func (o *openIncidents) bestFor(group *sessionGroup) *incident {
	candidates := o.byMonitor[group.monitorID]
	if group.monitorID == "" {
		// It continues only incidents with all its services: those of the
		// service with the fewest are enough.
		first := true
		for service := range group.services {
			if having := o.byService[service]; first || len(having) < len(candidates) {
				candidates, first = having, false
			}
		}
	}
	var best *incident
	for _, candidate := range candidates {
		if candidate.takes(group) && (best == nil || candidate.fitsBetterThan(best)) {
			best = candidate
		}
	}
	return best
}

// assignIncidents adds each group, oldest first, to the incident it continues
// (stored, or begun by an earlier group) or begins one with it. It returns
// the incidents with something to store, and the groups, oldest first, that
// would begin one past newIncidentsPerRun.
func assignIncidents(
	projectID uuid.UUID, groups []*sessionGroup,
) (touched []*incident, left []*sessionGroup, err error) {
	if len(groups) == 0 {
		return nil, nil, nil
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if !a.start.Equal(b.start) {
			return a.start.Before(b.start)
		}
		if a.monitorID != b.monitorID {
			return a.monitorID < b.monitorID
		}
		if x, y := strings.Join(a.serviceNames(), "\x00"), strings.Join(b.serviceNames(), "\x00"); x != y {
			return x < y
		}
		return a.end.Before(b.end)
	})
	monitors, services := openSessionFilters(groups)
	sessions, err := correlation_core.GetIncidentSessionRepository().OpenSessions(projectID, monitors, services)
	if err != nil {
		return nil, nil, err
	}
	open := &openIncidents{byMonitor: map[string][]*incident{}, byService: map[string][]*incident{}}
	for _, session := range sessions {
		open.add(&incident{session: session, stored: true})
	}

	begun := 0
	for _, group := range groups {
		target := open.bestFor(group)
		if target == nil {
			if begun == newIncidentsPerRun {
				left = append(left, group)
				continue
			}
			begun++
			target = &incident{session: newSession(projectID, []*sessionGroup{group})}
			open.add(target)
		}
		if len(target.groups) == 0 {
			touched = append(touched, target)
		}
		target.add(group)
	}
	return touched, left, nil
}

// openSessionFilters asks for the sessions that groups can continue. A
// monitor's may have been told a longer interval than its group (another
// probe), so they are looked for over the longest quiet period.
func openSessionFilters(groups []*sessionGroup) (monitors, services correlation_core.SessionFilter) {
	monitorIDs, serviceNames := map[string]bool{}, map[string]bool{}
	const longest = correlation_core.MaxQuietPeriod + storedTimePadding
	for _, group := range groups {
		if group.monitorID != "" {
			monitorIDs[group.monitorID] = true
			monitors.Cover(group.start.Add(-longest), group.end.Add(longest))
			continue
		}
		for service := range group.services {
			serviceNames[service] = true
		}
		quiet := group.quiet + storedTimePadding
		services.Cover(group.start.Add(-quiet), group.end.Add(quiet))
	}
	monitors.Names, services.Names = slices.Collect(maps.Keys(monitorIDs)), slices.Collect(maps.Keys(serviceNames))
	return monitors, services
}

// takes reports whether group continues the incident: the same monitor, or
// only services the incident already has, with no gap over the quiet period,
// the longer of the two when a monitor's interval changed.
// Services are never added to an incident: joining on any shared one would,
// on a busy system where some service always logs errors, fuse everything
// into one endless incident.
func (i *incident) takes(group *sessionGroup) bool {
	if i.session.MonitorID != group.monitorID {
		return false
	}
	quiet := max(i.session.Quiet, group.quiet)
	if group.start.After(i.session.WindowEnd.Add(quiet)) || group.end.Before(i.session.WindowStart.Add(-quiet)) {
		return false
	}
	if group.monitorID != "" {
		return true
	}
	for service := range group.services {
		if _, known := slices.BinarySearch(i.session.Services, service); !known {
			return false
		}
	}
	return true
}

// fitsBetterThan prefers the incident with the fewest services, then the
// latest active one (then the lower id, to be deterministic).
func (i *incident) fitsBetterThan(other *incident) bool {
	a, b := i.session, other.session
	if len(a.Services) != len(b.Services) {
		return len(a.Services) < len(b.Services)
	}
	if !a.WindowEnd.Equal(b.WindowEnd) {
		return a.WindowEnd.After(b.WindowEnd)
	}
	return a.ID.String() < b.ID.String()
}

func (i *incident) add(group *sessionGroup) {
	i.groups = append(i.groups, group)
	if group.start.Before(i.session.WindowStart) {
		i.session.WindowStart = group.start
	}
	if group.end.After(i.session.WindowEnd) {
		i.session.WindowEnd = group.end
	}
	i.session.Quiet = max(i.session.Quiet, group.quiet)
}

// persist stores what this run added. An incident that retention removed
// since it was read starts again with these signals.
func (i *incident) persist(projectID uuid.UUID) error {
	repository := correlation_core.GetIncidentSessionRepository()
	if i.stored {
		err := repository.ExtendSession(projectID, i.session.ID, i.signals(), i.session.Quiet)
		if !errors.Is(err, correlation_core.ErrSessionNotFound) {
			return err
		}
	}
	i.session = newSession(projectID, i.groups)
	return repository.CreateSession(i.session, i.signals())
}

func (i *incident) signals() []*correlation_core.IncidentSessionSignal {
	var signals []*correlation_core.IncidentSessionSignal
	for _, group := range i.groups {
		for _, sig := range group.signals {
			signals = append(signals, &correlation_core.IncidentSessionSignal{
				SignalType: sig.Type,
				SignalRef:  sig.Ref,
				OccurredAt: sig.OccurredAt,
			})
		}
	}
	return signals
}

// observePending tells incident notifications of the signals stored since they
// last were: this run's, and those of one that stopped, or couldn't tell them,
// after it had stored its own. They keep their own totals, so each signal is
// told once.
func observePending(projectID uuid.UUID, now time.Time) error {
	for {
		told, err := observeEarliestPending(projectID, now)
		if err != nil || told < maxPendingPerTransaction {
			return err
		}
	}
}

func observeEarliestPending(projectID uuid.UUID, now time.Time) (told int, err error) {
	repository := correlation_core.GetIncidentSessionRepository()
	since := now.Add(-maxColdStartLookback - lateLookback)
	pending, err := repository.PendingSignals(projectID, since, maxPendingPerTransaction)
	if err != nil {
		return 0, err
	}
	observed := make([]alerting.ObservedSession, 0, len(pending))
	for _, added := range pending {
		observed = append(observed, alerting.ObservedSession{
			ID: added.Session.ID, Services: added.Session.Services, MonitorID: added.Session.MonitorID,
			ErrorLogs: int(added.ErrorLogs), ErrorSpans: int(added.ErrorSpans),
			WindowStart: added.From, WindowEnd: added.To, Quiet: added.Session.Quiet,
		})
	}
	return len(pending), alerting.ObserveIncidentSessions(projectID, observed, now,
		func(tx *gorm.DB) error { return repository.ClearPending(tx, pending) })
}

// newSession is a session of groups alone. Its ServiceName is the
// lexicographically first service (or the monitor's name).
func newSession(projectID uuid.UUID, groups []*sessionGroup) *correlation_core.IncidentSession {
	first := groups[0]
	session := &correlation_core.IncidentSession{
		ID:          uuid.New(),
		ProjectID:   projectID,
		MonitorID:   first.monitorID,
		WindowStart: first.start,
		WindowEnd:   first.end,
		TriggerType: first.trigger,
	}
	services := first.serviceNames()
	if first.monitorID == "" {
		all := &sessionGroup{services: map[string]bool{}}
		for _, group := range groups {
			for service := range group.services {
				all.services[service] = true
			}
		}
		services = all.serviceNames()
	}
	session.Services, session.ServiceName = services, services[0]
	for _, group := range groups {
		if group.start.Before(session.WindowStart) {
			session.WindowStart = group.start
		}
		if group.end.After(session.WindowEnd) {
			session.WindowEnd = group.end
		}
		session.Quiet = max(session.Quiet, group.quiet)
		for _, sig := range group.signals {
			switch sig.Type {
			case correlation_core.SignalTypeLog:
				session.ErrorLogs++
			case correlation_core.SignalTypeSpan:
				session.ErrorSpans++
			}
		}
	}
	session.TriggerSummary = session.Summary()
	return session
}

// newSignals drops, from signals and then late, those already stored and
// those that repeat.
func newSignals(projectID uuid.UUID, signals, late []candidateSignal) (fresh, freshLate []candidateSignal, err error) {
	all := slices.Concat(late, signals)
	if len(all) == 0 {
		return nil, nil, nil
	}
	from, to := all[0].OccurredAt, all[0].OccurredAt
	refs := make([]correlation_core.JSONMap, 0, len(all))
	for _, sig := range all {
		refs = append(refs, sig.Ref)
		if sig.OccurredAt.Before(from) {
			from = sig.OccurredAt
		}
		if sig.OccurredAt.After(to) {
			to = sig.OccurredAt
		}
	}
	seen, err := correlation_core.GetIncidentSessionRepository().
		StoredSignalKeys(projectID, refs, from.Add(-storedTimePadding), to.Add(storedTimePadding))
	if err != nil {
		return nil, nil, err
	}
	keep := func(candidates []candidateSignal) []candidateSignal {
		var kept []candidateSignal
		for _, sig := range candidates {
			key := correlation_core.SignalKey(sig.Type, sig.Ref)
			if seen[key] {
				continue
			}
			seen[key] = true
			kept = append(kept, sig)
		}
		return kept
	}
	return keep(signals), keep(late), nil
}

// loadSignals reads [start, end)'s error logs and error spans, oldest first,
// and returns those before through: end, or where a capped stream stopped.
func loadSignals(ctx context.Context, projectID uuid.UUID, start, end time.Time,
) ([]candidateSignal, time.Time, error) {
	logs, logsThrough, err := loadErrorLogs(ctx, projectID, start, end, namesAService)
	if err != nil {
		return nil, time.Time{}, err
	}
	spans, spansThrough, err := loadErrorSpans(ctx, projectID, start, end)
	if err != nil {
		return nil, time.Time{}, err
	}
	through := logsThrough
	if spansThrough.Before(through) {
		through = spansThrough
	}
	signals := make([]candidateSignal, 0, len(logs)+len(spans))
	for _, sig := range append(logs, spans...) {
		if sig.OccurredAt.Before(through) && sig.Service != "" {
			signals = append(signals, sig)
		}
	}
	return signals, through, nil
}

// loadLateSignals reads the look-back [start, end) for signals that weren't
// there when their time was scanned. Most of what it reads is stored already,
// and in a busy project more than one read returns. Then only the oldest are
// read whole, which looks at every signal once more before it leaves the
// look-back, and separately, each with its own cap:
//   - the synthetic monitors' failed runs, which are often late (see
//     lateLookback), so that no service's errors hide them;
//   - the last recentLookback, so that a late signal is found soon after it
//     arrives rather than when it is the oldest.
//
// A read that fails is part of the error; what the others found is returned
// all the same. The first read may use half of ctx's time, or a project too
// slow to read whole would never get to the others.
func loadLateSignals(ctx context.Context, projectID uuid.UUID, start, end time.Time) ([]candidateSignal, error) {
	wholeCtx, cancel := context.WithTimeout(ctx, scanBudget/lateBudgetShare/2)
	defer cancel()
	var found []candidateSignal
	var failed []error
	// read keeps what a read found and returns up to when it was complete.
	read := func(signals []candidateSignal, through time.Time, err error) time.Time {
		if err != nil {
			failed = append(failed, err)
			return start
		}
		found = append(found, signals...)
		return through
	}
	logsThrough := read(loadErrorLogs(wholeCtx, projectID, start, end, namesAService))
	spansThrough := read(loadErrorSpans(wholeCtx, projectID, start, end))
	recent := end.Add(-recentLookback)
	if logsThrough.Before(end) {
		read(loadErrorLogs(ctx, projectID, logsThrough, end, isTheProbe))
		read(loadErrorLogs(ctx, projectID, latest(logsThrough, recent), end, namesAService))
	}
	if spansThrough.Before(end) {
		read(loadErrorSpans(ctx, projectID, latest(spansThrough, recent), end))
	}
	named := slices.DeleteFunc(found, func(sig candidateSignal) bool { return sig.Service == "" })
	return named, errors.Join(failed...)
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// cutAt is where a stream read oldest first is complete: end when it was
// read whole, else its last row's time (rows at that time may continue
// past the cap; they are read next run). When every row shares the start's
// time the cut moves just past it, or the watermark would never move (by a
// microsecond, the smallest step Postgres stores).
func cutAt(start, end, last time.Time, capped bool) time.Time {
	if !capped {
		return end
	}
	if !last.After(start) {
		return last.Add(time.Microsecond)
	}
	return last
}

// loadErrorLogs' services. Logs that name none can't be grouped, and a project
// full of them (container logs without labels) would use up the cap with
// nothing to show.
var (
	namesAService = logs_core.ConditionNode{Field: "service_name", Operator: logs_core.ConditionOperatorExists}
	isTheProbe    = logs_core.ConditionNode{
		Field: "service_name", Operator: logs_core.ConditionOperatorEquals, Value: report.ServiceName,
	}
)

// loadErrorLogs reads the error logs of the services that service matches,
// oldest first, and up to when they are complete: end, or where the cap or
// the search stopped.
func loadErrorLogs(
	ctx context.Context, projectID uuid.UUID, start, end time.Time, service logs_core.ConditionNode,
) ([]candidateSignal, time.Time, error) {
	trackTotal := false
	request := &logs_core.LogQueryRequestDTO{
		Query: &logs_core.QueryNode{
			Type: logs_core.QueryNodeTypeLogical,
			Logic: &logs_core.LogicalNode{
				Operator: logs_core.LogicalOperatorAnd,
				Children: []logs_core.QueryNode{
					{
						Type: logs_core.QueryNodeTypeCondition,
						Condition: &logs_core.ConditionNode{
							Field:    "level",
							Operator: logs_core.ConditionOperatorEquals,
							Value:    string(logs_core.LogLevelError),
						},
					},
					{Type: logs_core.QueryNodeTypeCondition, Condition: &service},
				},
			},
		},
		TimeRange:  &logs_core.TimeRangeDTO{From: &start, To: &end},
		Limit:      min(logPageSize, signalsPerStream),
		SortOrder:  "asc",
		TrackTotal: &trackTotal,
	}
	var signals []candidateSignal
	for {
		response, err := logs_core.GetLogCoreRepository().ExecuteQueryForProjectContext(ctx, projectID, request)
		if err != nil {
			return nil, time.Time{}, err
		}
		for _, log := range response.Logs {
			signals = append(signals, logSignal(log))
		}
		if response.Partial && response.SearchedThrough != nil {
			return signals, response.SearchedThrough.UTC(), nil
		}
		if response.NextCursor == "" || len(response.Logs) == 0 {
			return signals, end, nil
		}
		if len(signals) >= signalsPerStream {
			return signals, cutAt(start, end, signals[len(signals)-1].OccurredAt, true), nil
		}
		request.Cursor = response.NextCursor
	}
}

func logSignal(log logs_core.LogItemDTO) candidateSignal {
	signal := candidateSignal{
		Type:       correlation_core.SignalTypeLog,
		Ref:        correlation_core.SignalRefLog(log.ID),
		OccurredAt: log.Timestamp.UTC(),
		TraceID:    log.TraceID,
		Service:    storable(logs_core.PromotedColumnValue(log.Fields, "service_name")),
		Anomaly:    true,
		Quiet:      alerting.IncidentQuietPeriod,
	}
	if signal.Service != report.ServiceName {
		return signal
	}
	// A failed run of a synthetic monitor; the probe's own error logs name none.
	monitor := cleanText(logs_core.PromotedColumnValue(log.Fields, "check"), maxMonitorName)
	if monitor == "" {
		return signal
	}
	signal.Service = monitor
	signal.MonitorID = cleanText(logs_core.PromotedColumnValue(log.Fields, "check_id"), maxMonitorID)
	if signal.MonitorID == "" {
		signal.MonitorID = monitor
	}
	// Without its trace a monitor is never merged with services.
	signal.TraceID = ""
	signal.Quiet = quietPeriod(logs_core.PromotedColumnValue(log.Fields, "interval_seconds"))
	return signal
}

// quietPeriod is how long a monitor's incident stays open after a failed run:
// at least the usual one, and long enough that a monitor run every
// intervalSeconds has failed again, or passed, before it ends. Probes from
// before v1.3.10 don't send the interval.
func quietPeriod(intervalSeconds string) time.Duration {
	seconds, err := strconv.ParseInt(intervalSeconds, 10, 64)
	if err != nil || seconds <= 0 {
		return alerting.IncidentQuietPeriod
	}
	interval := time.Duration(min(seconds, int64(correlation_core.MaxQuietPeriod/time.Second))) * time.Second
	return min(max(alerting.IncidentQuietPeriod, 2*interval+quietGrace), correlation_core.MaxQuietPeriod)
}

// cleanText is an ingested value fit to name a monitor: trimmed, without NUL
// characters, at most limit characters long.
func cleanText(value string, limit int) string {
	value = strings.TrimSpace(storable(value))
	if runes := []rune(value); len(runes) > limit {
		return strings.TrimSpace(string(runes[:limit]))
	}
	return value
}

// storable: Postgres refuses NUL characters and invalid UTF-8, which would
// lose the whole incident, or the run, for one bad value.
func storable(value string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(value, "\x00", ""), "\uFFFD")
}

func loadErrorSpans(ctx context.Context, projectID uuid.UUID, start, end time.Time,
) ([]candidateSignal, time.Time, error) {
	spans, err := spans_core.GetSpanCoreRepository().
		ErrorSpans(ctx, projectID, &spans_core.TimeRangeDTO{From: &start, To: &end}, signalsPerStream)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to list error spans: %w", err)
	}
	signals := make([]candidateSignal, 0, len(spans))
	for _, span := range spans {
		signals = append(signals, candidateSignal{
			Type:       correlation_core.SignalTypeSpan,
			Ref:        correlation_core.SignalRefSpan(storable(span.TraceID), storable(span.SpanID)),
			OccurredAt: span.StartTime,
			TraceID:    span.TraceID,
			Service:    storable(span.ServiceName),
			Anomaly:    true,
			Quiet:      alerting.IncidentQuietPeriod,
		})
	}
	if len(spans) < signalsPerStream {
		return signals, end, nil
	}
	return signals, cutAt(start, end, spans[len(spans)-1].StartTime, true), nil
}

// withTrace is the signals that have a trace id, or those that don't.
func withTrace(signals []candidateSignal, traced bool) []candidateSignal {
	var kept []candidateSignal
	for _, sig := range signals {
		if (sig.TraceID != "") == traced {
			kept = append(kept, sig)
		}
	}
	return kept
}

// sharesTraceAcrossServices: some trace id appears in two services' signals,
// the only case the service graph is needed for.
func sharesTraceAcrossServices(signals []candidateSignal) bool {
	serviceOf := map[string]string{}
	for _, sig := range signals {
		if sig.TraceID == "" {
			continue
		}
		if service, ok := serviceOf[sig.TraceID]; ok && service != sig.Service {
			return true
		}
		serviceOf[sig.TraceID] = sig.Service
	}
	return false
}

// loadServiceGraph is which services call each other in [start, end].
func loadServiceGraph(ctx context.Context, projectID uuid.UUID, start, end time.Time) (map[[2]string]bool, error) {
	edges, err := spans_core.GetSpanCoreRepository().
		ServiceCallEdges(ctx, projectID, &spans_core.TimeRangeDTO{From: &start, To: &end}, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to load span service edges: %w", err)
	}
	connected := make(map[[2]string]bool, 2*len(edges))
	for _, edge := range edges {
		markConnected(connected, edge.SrcService, edge.DstService)
	}
	return connected, nil
}

func markConnected(connected map[[2]string]bool, a, b string) {
	connected[[2]string{a, b}] = true
	connected[[2]string{b, a}] = true
}

func bucketsOf(signals []candidateSignal) map[bucketKey][]candidateSignal {
	buckets := make(map[bucketKey][]candidateSignal)
	for _, sig := range signals {
		key := bucketFor(sig)
		buckets[key] = append(buckets[key], sig)
	}
	return buckets
}

// buildSessionGroups makes each anomalous bucket a group, then merges
// groups whose signals share a trace_id only when the service graph
// connects their services.
func buildSessionGroups(
	buckets map[bucketKey][]candidateSignal,
	connected map[[2]string]bool,
) []*sessionGroup {
	groupByKey := make(map[bucketKey]*sessionGroup)

	var keys []bucketKey
	for key, signals := range buckets {
		if !hasAnomaly(signals) {
			continue
		}
		keys = append(keys, key)
		groupByKey[key] = &sessionGroup{
			monitorID: key.MonitorID,
			services:  map[string]bool{key.Service: true},
			signals:   append([]candidateSignal{}, signals...),
			trigger:   triggerFor(signals),
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].MonitorID != keys[j].MonitorID {
			return keys[i].MonitorID < keys[j].MonitorID
		}
		if keys[i].Service != keys[j].Service {
			return keys[i].Service < keys[j].Service
		}
		return keys[i].Bucket < keys[j].Bucket
	})

	// Indexing buckets by trace ID finds merge candidates in O(signals).
	traceToKeys := make(map[string]map[bucketKey]bool)
	for _, key := range keys {
		for _, sig := range groupByKey[key].signals {
			if sig.TraceID == "" {
				continue
			}
			if traceToKeys[sig.TraceID] == nil {
				traceToKeys[sig.TraceID] = make(map[bucketKey]bool)
			}
			traceToKeys[sig.TraceID][key] = true
		}
	}

	parent := make(map[bucketKey]bucketKey)
	for _, key := range keys {
		parent[key] = key
	}
	var find func(bucketKey) bucketKey
	find = func(k bucketKey) bucketKey {
		if parent[k] == k {
			return k
		}
		parent[k] = find(parent[k])
		return parent[k]
	}
	union := func(a, b bucketKey) {
		rootA, rootB := find(a), find(b)
		if rootA != rootB {
			parent[rootA] = rootB
		}
	}

	for _, memberKeys := range traceToKeys {
		var members []bucketKey
		for k := range memberKeys {
			members = append(members, k)
		}
		for i := 0; i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				a, b := members[i], members[j]
				if a.Service == b.Service {
					continue
				}
				if connected[[2]string{a.Service, b.Service}] {
					union(a, b)
				}
			}
		}
	}

	merged := make(map[bucketKey]*sessionGroup)
	for _, key := range keys {
		root := find(key)
		target, ok := merged[root]
		if !ok {
			target = &sessionGroup{monitorID: key.MonitorID, services: make(map[string]bool)}
			merged[root] = target
		}
		src := groupByKey[key]
		for service := range src.services {
			target.services[service] = true
		}
		target.signals = append(target.signals, src.signals...)
		if len(target.services) > 1 {
			target.trigger = correlation_core.TriggerTypeTraceIDLink
		} else if target.trigger == "" {
			target.trigger = src.trigger
		}
	}

	groups := make([]*sessionGroup, 0, len(merged))
	for _, group := range merged {
		group.settle()
		groups = append(groups, group)
	}
	return groups
}

func hasAnomaly(signals []candidateSignal) bool {
	for _, sig := range signals {
		if sig.Anomaly {
			return true
		}
	}
	return false
}

// triggerFor prefers error_log over span_error_status, just to be deterministic.
func triggerFor(signals []candidateSignal) correlation_core.TriggerType {
	if signals[0].MonitorID != "" {
		return correlation_core.TriggerTypeMonitorDown
	}
	hasLog, hasSpan := false, false
	for _, sig := range signals {
		switch sig.Type {
		case correlation_core.SignalTypeLog:
			hasLog = hasLog || sig.Anomaly
		case correlation_core.SignalTypeSpan:
			hasSpan = hasSpan || sig.Anomaly
		}
	}
	if hasLog {
		return correlation_core.TriggerTypeErrorLog
	}
	if hasSpan {
		return correlation_core.TriggerTypeSpanErrorStatus
	}
	return correlation_core.TriggerTypeErrorLog
}
