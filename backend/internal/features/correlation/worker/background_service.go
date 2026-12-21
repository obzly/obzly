// Package correlation_worker is the leader-locked worker that groups error
// logs and error spans into incident sessions. Per project and run it:
//  1. reads [watermark, now) of ERROR logs and error spans, oldest first, two
//     set-based scans (not metrics: there is no metric-threshold signal to
//     reuse yet); a cold start goes back maxColdStartLookback, and after a
//     run out of time the window is halved until one fits (windowCaps);
//  2. buckets them by (service, groupingWindow);
//  3. merges buckets across services only when they share a trace_id and
//     the spans-derived service graph connects them, so the merge is bounded
//     by observed edges rather than O(services²);
//  4. stores the sessions and moves the watermark to where the scans were
//     complete: end, or the last signal read when a scan hit its cap. A run
//     out of time stores nothing and keeps the watermark, so no signal is
//     ever stored twice.
//
// Projects run on a pool of correlationWorkers; a project with no logs or
// spans since its watermark is skipped (ProjectsToScan).
//
// Correlation is dimensional and temporal only, not semantic/ML.
package correlation_worker

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/alerting"
	correlation_core "obzly/internal/features/correlation/core"
	correlation_repository "obzly/internal/features/correlation/repository"
	logs_core "obzly/internal/features/logs/core"
	projects_services "obzly/internal/features/projects/services"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/util/leaderlock"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

const (
	correlationInterval = 1 * time.Minute

	// maxColdStartLookback bounds a never-scanned (or stale) project's first scan.
	maxColdStartLookback = 24 * time.Hour
	// minScanWindow: a window is halved after a run out of time down to this.
	minScanWindow = time.Minute

	// groupingWindow is a fixed, non-overlapping bucket: an incident that
	// straddles a boundary may split into two sessions (accepted tradeoff).
	groupingWindow = 5 * time.Minute

	// correlationWorkers: projects scanned at once.
	correlationWorkers = 4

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
	// scanBudget: a project's scans past it are cancelled; nothing is stored
	// and a shorter window is read next run.
	scanBudget = 20 * time.Second
)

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

// ExecuteAllTasksForTest runs one correlation pass synchronously.
func (s *CorrelationBackgroundService) ExecuteAllTasksForTest() error {
	return s.correlateAllProjects()
}

// ExecuteTaskForProjectForTest scans one project only: the shared test
// database holds thousands of other projects, which would swamp a
// per-project scan-cost assertion.
func (s *CorrelationBackgroundService) ExecuteTaskForProjectForTest(projectID uuid.UUID) error {
	return s.correlateProject(projectID)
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
				func(ctx context.Context) error { return s.correlateAllProjects() })
			if err != nil {
				s.logger.Error("Error during correlation scan", slog.String("error", err.Error()))
			} else if !ran {
				s.logger.Debug("Skipping correlation pass - ran or is running on another replica this interval")
			}
		}
	}
}

func (s *CorrelationBackgroundService) correlateAllProjects() error {
	now := time.Now().UTC()
	projectIDs, err := correlation_core.GetIncidentSessionRepository().
		ProjectsToScan(now.Add(-maxColdStartLookback), idleSlack)
	if err != nil {
		return err
	}

	var failures atomic.Int64
	work := make(chan uuid.UUID)
	var wg sync.WaitGroup
	for range correlationWorkers {
		wg.Go(func() {
			for projectID := range work {
				if err := s.correlateProject(projectID); err != nil {
					failures.Add(1)
					s.logger.Error("Failed to correlate signals for project",
						slog.String("projectId", projectID.String()),
						slog.String("error", err.Error()))
				}
			}
		})
	}
	for _, projectID := range projectIDs {
		work <- projectID
	}
	close(work)
	wg.Wait()

	if err := alerting.EndQuietIncidents(time.Now().UTC()); err != nil {
		s.logger.Error("Failed to end quiet incidents", slog.String("error", err.Error()))
	}

	s.logger.Debug("Correlation scan completed",
		slog.Int("scannedProjects", len(projectIDs)),
		slog.Int64("failures", failures.Load()))

	if failures.Load() > 0 {
		return fmt.Errorf("correlation scan failed for %d projects", failures.Load())
	}
	return nil
}

// correlateProject runs one incremental pass (see the package doc).
func (s *CorrelationBackgroundService) correlateProject(projectID uuid.UUID) error {
	watermark, err := correlation_core.GetIncidentSessionRepository().GetWatermark(projectID)
	if err != nil {
		return fmt.Errorf("failed to load watermark: %w", err)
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
		return correlation_core.GetIncidentSessionRepository().SetWatermark(projectID, windowEnd)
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
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to scan project signals: %w", err)
	}
	if limit, ok := s.windowCap(projectID); ok {
		if doubled := 2 * limit; doubled < maxColdStartLookback {
			s.windowCaps.Store(projectID, doubled)
		} else {
			s.windowCaps.Delete(projectID)
		}
	}
	return s.store(projectID, buildSessionGroups(bucketsOf(signals), connected), through)
}

// store persists the sessions, queues their notifications and moves the
// watermark to through.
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

func (s *CorrelationBackgroundService) store(projectID uuid.UUID, groups []*sessionGroup, through time.Time) error {
	observed := make([]alerting.ObservedSession, 0, len(groups))
	for _, group := range groups {
		session, signals := group.toSession(projectID)
		if err := correlation_core.GetIncidentSessionRepository().CreateSession(session, signals); err != nil {
			s.logger.Error("Failed to persist incident session",
				slog.String("projectId", projectID.String()),
				slog.String("error", err.Error()))
			continue
		}
		observed = append(observed, group.observed(session))
	}
	// Incident notifications never fail the scan: the sessions are stored.
	if err := alerting.ObserveIncidentSessions(projectID, observed, time.Now().UTC()); err != nil {
		s.logger.Error("Failed to queue incident notifications",
			slog.String("projectId", projectID.String()),
			slog.String("error", err.Error()))
	}
	return correlation_core.GetIncidentSessionRepository().SetWatermark(projectID, through)
}

type candidateSignal struct {
	Type       correlation_core.SignalType
	Ref        correlation_core.JSONMap
	OccurredAt time.Time
	TraceID    string
	Service    string
	Anomaly    bool
}

type bucketKey struct {
	Service string
	Bucket  int64
}

func bucketFor(service string, t time.Time) bucketKey {
	return bucketKey{Service: service, Bucket: t.Unix() / int64(groupingWindow.Seconds())}
}

// sessionGroup is one session to persist: a single bucket, or buckets
// merged across connected services via a shared trace_id.
type sessionGroup struct {
	services map[string]bool
	signals  []candidateSignal
	trigger  correlation_core.TriggerType
}

func (g *sessionGroup) toSession(
	projectID uuid.UUID,
) (*correlation_core.IncidentSession, []*correlation_core.IncidentSessionSignal) {
	serviceName := g.primaryService()

	windowStart := g.signals[0].OccurredAt
	windowEnd := g.signals[0].OccurredAt
	logCount, spanCount := 0, 0
	for _, sig := range g.signals {
		if sig.OccurredAt.Before(windowStart) {
			windowStart = sig.OccurredAt
		}
		if sig.OccurredAt.After(windowEnd) {
			windowEnd = sig.OccurredAt
		}
		switch sig.Type {
		case correlation_core.SignalTypeLog:
			logCount++
		case correlation_core.SignalTypeSpan:
			spanCount++
		}
	}

	session := &correlation_core.IncidentSession{
		ID:             uuid.New(),
		ProjectID:      projectID,
		ServiceName:    serviceName,
		WindowStart:    windowStart,
		WindowEnd:      windowEnd,
		TriggerType:    g.trigger,
		TriggerSummary: g.summary(logCount, spanCount),
	}

	signals := make([]*correlation_core.IncidentSessionSignal, 0, len(g.signals))
	for _, sig := range g.signals {
		signals = append(signals, &correlation_core.IncidentSessionSignal{
			SessionID:  session.ID,
			SignalType: sig.Type,
			SignalRef:  sig.Ref,
			OccurredAt: sig.OccurredAt,
		})
	}

	return session, signals
}

// observed is the stored session as incident notifications see it.
func (g *sessionGroup) observed(session *correlation_core.IncidentSession) alerting.ObservedSession {
	services := make([]string, 0, len(g.services))
	for name := range g.services {
		services = append(services, name)
	}
	sort.Strings(services)
	result := alerting.ObservedSession{
		ID: session.ID, Services: services, WindowStart: session.WindowStart, WindowEnd: session.WindowEnd,
	}
	for _, sig := range g.signals {
		switch sig.Type {
		case correlation_core.SignalTypeLog:
			result.ErrorLogs++
		case correlation_core.SignalTypeSpan:
			result.ErrorSpans++
		}
	}
	return result
}

// primaryService is the lexicographically first member: a session has one
// ServiceName column, and the other services remain in its signals.
func (g *sessionGroup) primaryService() string {
	names := make([]string, 0, len(g.services))
	for name := range g.services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names[0]
}

func (g *sessionGroup) summary(logCount, spanCount int) string {
	names := make([]string, 0, len(g.services))
	for name := range g.services {
		names = append(names, name)
	}
	sort.Strings(names)

	return fmt.Sprintf(
		"%d error log(s), %d error span(s) across service(s): %v (dimensional+temporal correlation only, not semantic/ML)",
		logCount,
		spanCount,
		names,
	)
}

// loadSignals reads [start, end)'s error logs and error spans, oldest first,
// and returns those before through: end, or where a capped stream stopped.
func loadSignals(ctx context.Context, projectID uuid.UUID, start, end time.Time,
) ([]candidateSignal, time.Time, error) {
	logs, logsThrough, err := loadErrorLogs(ctx, projectID, start, end)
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

// cutAt is where a stream read oldest first is complete: end when it was
// read whole, else its last row's time (rows at that time may continue
// past the cap; they are read next run). When every row shares the start's
// time the cut moves just past it, or the watermark would never move.
func cutAt(start, end, last time.Time, capped bool) time.Time {
	if !capped {
		return end
	}
	if !last.After(start) {
		return last.Add(time.Nanosecond)
	}
	return last
}

func loadErrorLogs(ctx context.Context, projectID uuid.UUID, start, end time.Time,
) ([]candidateSignal, time.Time, error) {
	trackTotal := false
	request := &logs_core.LogQueryRequestDTO{
		Query: &logs_core.QueryNode{
			Type: logs_core.QueryNodeTypeCondition,
			Condition: &logs_core.ConditionNode{
				Field:    "level",
				Operator: logs_core.ConditionOperatorEquals,
				Value:    string(logs_core.LogLevelError),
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
			signals = append(signals, candidateSignal{
				Type:       correlation_core.SignalTypeLog,
				Ref:        correlation_core.SignalRefLog(log.ID),
				OccurredAt: log.Timestamp.UTC(),
				TraceID:    log.TraceID,
				Service:    logs_core.PromotedColumnValue(log.Fields, "service_name"),
				Anomaly:    true,
			})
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
			Ref:        correlation_core.SignalRefSpan(span.TraceID, span.SpanID),
			OccurredAt: span.StartTime,
			TraceID:    span.TraceID,
			Service:    span.ServiceName,
			Anomaly:    true,
		})
	}
	if len(spans) < signalsPerStream {
		return signals, end, nil
	}
	return signals, cutAt(start, end, spans[len(spans)-1].StartTime, true), nil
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
		key := bucketFor(sig.Service, sig.OccurredAt)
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
			services: map[string]bool{key.Service: true},
			signals:  append([]candidateSignal{}, signals...),
			trigger:  triggerFor(signals),
		}
	}
	sort.Slice(keys, func(i, j int) bool {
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
			target = &sessionGroup{services: make(map[string]bool)}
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
