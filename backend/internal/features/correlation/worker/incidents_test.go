package correlation_worker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	correlation_core "obzly/internal/features/correlation/core"
	correlation_worker "obzly/internal/features/correlation/worker"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
)

// faultySpans fails or stalls the error-span reads of ranges that end by
// until, which are the look-back's.
type faultySpans struct {
	spans_core.SpanRepository
	until time.Time
	stall bool
	hits  int
}

func (r *faultySpans) ErrorSpans(ctx context.Context, projectID uuid.UUID, timeRange *spans_core.TimeRangeDTO,
	limit int,
) ([]spans_core.SpanDTO, error) {
	if timeRange.To.After(r.until) {
		return r.SpanRepository.ErrorSpans(ctx, projectID, timeRange, limit)
	}
	r.hits++
	if r.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("segment unreadable")
}

// hookedSessions runs beforeScan when a project's scan begins, beforeExtend,
// or fails creating sessions of failService.
type hookedSessions struct {
	correlation_core.IncidentSessionRepository
	beforeScan   func()
	beforeExtend func(sessionID uuid.UUID)
	failExtend   bool
	failService  string
}

func (r *hookedSessions) GetWatermark(projectID uuid.UUID) (time.Time, error) {
	if r.beforeScan != nil {
		r.beforeScan()
	}
	return r.IncidentSessionRepository.GetWatermark(projectID)
}

func (r *hookedSessions) CreateSession(
	session *correlation_core.IncidentSession, signals []*correlation_core.IncidentSessionSignal,
) error {
	if r.failService != "" && session.ServiceName == r.failService {
		return errors.New("insert refused")
	}
	return r.IncidentSessionRepository.CreateSession(session, signals)
}

func (r *hookedSessions) ExtendSession(
	projectID, sessionID uuid.UUID, signals []*correlation_core.IncidentSessionSignal, quiet time.Duration,
) error {
	if r.beforeExtend != nil {
		r.beforeExtend(sessionID)
	}
	if r.failExtend {
		return errors.New("deadlock detected")
	}
	return r.IncidentSessionRepository.ExtendSession(projectID, sessionID, signals, quiet)
}

// Regression: every monitor's failures were one incident of "obzly-probe".
func Test_CorrelateProject_WhenMonitorsFail_NamesTheIncidentsAfterTheMonitors(t *testing.T) {
	projectID := createTestProject(t)
	at := time.Now().UTC().Add(-time.Minute)
	storeFailedRun(t, projectID, "mon-1", "Public API health", at, 60)
	storeFailedRun(t, projectID, "mon-2", "Public API health", at, 60) // another monitor of the same name
	storeFailedRun(t, projectID, "", "Checkout page", at, 60)          // no id: the name stands in
	storeFailedRun(t, projectID, "mon-3", "checkout", at, 60)          // named like a service
	storeErrorLog(t, projectID, "checkout", at, "")
	storeErrorLog(t, projectID, report.ServiceName, at, "") // the probe's own error, of no monitor

	runWorker(t, projectID)

	type identity struct{ monitorID, service, trigger, summary string }
	var got []identity
	for _, s := range listSessions(t, projectID) {
		got = append(got, identity{s.MonitorID, s.ServiceName, s.TriggerType, s.TriggerSummary})
		require.Equal(t, []string{s.ServiceName}, s.Services)
		require.Equal(t, int64(1), s.ErrorLogs)
		require.Zero(t, s.ErrorSpans)
	}
	serviceSummary := "1 error log(s), 0 error span(s) across service(s): [%s] " +
		"(dimensional+temporal correlation only, not semantic/ML)"
	require.ElementsMatch(t, []identity{
		{"mon-1", "Public API health", "monitor_down", `1 failed run(s) of monitor "Public API health"`},
		{"mon-2", "Public API health", "monitor_down", `1 failed run(s) of monitor "Public API health"`},
		{"Checkout page", "Checkout page", "monitor_down", `1 failed run(s) of monitor "Checkout page"`},
		{"mon-3", "checkout", "monitor_down", `1 failed run(s) of monitor "checkout"`},
		{"", "checkout", "error_log", fmt.Sprintf(serviceSummary, "checkout")},
		{"", "obzly-probe", "error_log", fmt.Sprintf(serviceSummary, "obzly-probe")},
	}, got)
}

// Regression: each one-minute scan stored another incident of one outage.
func Test_CorrelateProject_WhenFailuresGoOnOverSeveralRuns_StaysOneIncident(t *testing.T) {
	projectID := createTestProject(t)
	start := time.Now().UTC().Add(-3 * time.Minute)
	storeFailedRun(t, projectID, "mon-1", "Public API health", start, 60)
	storeErrorLog(t, projectID, "checkout", start, "")
	runWorker(t, projectID)
	first := sessionOf(t, projectID, "Public API health")

	var last time.Time
	for range 3 {
		last = time.Now().UTC()
		storeFailedRun(t, projectID, "mon-1", "Public API health", last, 60)
		storeErrorLog(t, projectID, "checkout", last, "")
		runWorker(t, projectID)
	}

	require.Len(t, listSessions(t, projectID), 2)
	monitor := sessionOf(t, projectID, "Public API health")
	require.Equal(t, first.ID, monitor.ID)
	require.WithinDuration(t, start, monitor.WindowStart, time.Millisecond)
	require.WithinDuration(t, last, monitor.WindowEnd, time.Millisecond)
	require.Equal(t, int64(4), monitor.ErrorLogs)
	require.Equal(t, `4 failed run(s) of monitor "Public API health"`, monitor.TriggerSummary)
	service := sessionOf(t, projectID, "checkout")
	require.Equal(t, int64(4), service.ErrorLogs)
	require.Contains(t, service.TriggerSummary, "4 error log(s), 0 error span(s) across service(s): [checkout]")
	requireEachOnce(t, sessionSignalRefs(t, projectID), 8)
}

func Test_CorrelateProject_WhenAMonitorFailsAgainAfterTheQuietPeriod_OpensASecondIncident(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	storeFailedRun(t, projectID, "mon-1", "Public API health", now.Add(-40*time.Minute), 60)
	storeFailedRun(t, projectID, "mon-1", "Public API health", now.Add(-30*time.Minute), 60)
	runWorker(t, projectID)
	require.Len(t, listSessions(t, projectID), 1, "10 minutes apart")

	storeFailedRun(t, projectID, "mon-1", "Public API health", now.Add(-14*time.Minute), 60)
	runWorker(t, projectID)

	require.Len(t, listSessions(t, projectID), 2, "16 minutes apart")
}

// A monitor run every 30 minutes that keeps failing is one incident, when
// its probe says how often it runs.
func Test_CorrelateProject_WhenAMonitorRunsRarely_ItsIntervalKeepsTheIncidentOpen(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	for i := range 4 {
		at := now.Add(-time.Duration(30*i+1) * time.Minute)
		storeFailedRun(t, projectID, "mon-new", "Nightly report", at, 1800)
		storeFailedRun(t, projectID, "mon-old", "Old probe's monitor", at, 0)
	}

	runWorker(t, projectID)

	count := map[string]int{}
	for _, s := range listSessions(t, projectID) {
		count[s.MonitorID]++
	}
	require.Equal(t, map[string]int{"mon-new": 1, "mon-old": 4}, count)
}

// Regression: a log that arrived after a scan had passed its time was never
// in any incident.
func Test_CorrelateProject_WhenALogArrivesLate_JoinsItsIncidentOnceAndMovesItsStartBack(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	storeFailedRun(t, projectID, "mon-1", "Public API health", now.Add(-time.Minute), 60)
	runWorker(t, projectID)

	late := now.Add(-3 * time.Minute)
	storeFailedRun(t, projectID, "mon-1", "Public API health", late, 60)
	storeErrorLog(t, projectID, "billing", late, "") // the first signal of its incident, late too
	storeErrorLog(t, projectID, "too-late", now.Add(-20*time.Minute), "")
	for range 3 {
		runWorker(t, projectID)
	}

	require.Len(t, listSessions(t, projectID), 2, "what is older than the look-back stays out")
	monitor := sessionOf(t, projectID, "Public API health")
	require.WithinDuration(t, late, monitor.WindowStart, time.Millisecond)
	require.Equal(t, int64(2), monitor.ErrorLogs)
	require.Equal(t, int64(1), sessionOf(t, projectID, "billing").ErrorLogs)
	requireEachOnce(t, sessionSignalRefs(t, projectID), 3)
}

// The service graph of late signals covers their time, not only the new part.
func Test_CorrelateProject_WhenTracedSignalsArriveLate_MergesConnectedServices(t *testing.T) {
	projectID := createTestProject(t)
	runWorker(t, projectID)
	at := time.Now().UTC().Add(-5 * time.Minute)
	storeErrorLog(t, projectID, "frontend", at, "trace-late")
	storeSpan(t, projectID, "frontend", "trace-late", "span-f", "", spans_core.StatusCodeOK, at)
	storeSpan(t, projectID, "backend", "trace-late", "span-b", "span-f", spans_core.StatusCodeError, at)

	runWorker(t, projectID)

	sessions := listSessions(t, projectID)
	require.Len(t, sessions, 1)
	require.Equal(t, []string{"backend", "frontend"}, sessions[0].Services)
	require.Equal(t, "backend", sessions[0].ServiceName)
	require.Equal(t, "trace_id_link", sessions[0].TriggerType)
	require.Equal(t, int64(1), sessions[0].ErrorLogs)
	require.Equal(t, int64(1), sessions[0].ErrorSpans)
}

// A batch delivered twice stores its logs twice, under the same ids.
func Test_CorrelateProject_WhenABatchIsRedelivered_CountsEachLogOnce(t *testing.T) {
	projectID := createTestProject(t)
	item := &logs_core.LogItem{
		ID: uuid.New(), ProjectID: projectID, Timestamp: time.Now().UTC().Add(-time.Minute),
		Level: logs_core.LogLevelError, Message: "failed", Fields: map[string]any{"service.name": "orders"},
	}
	for range 2 {
		storeLogs(t, projectID, item)
	}
	runWorker(t, projectID)
	storeLogs(t, projectID, item)
	runWorker(t, projectID)

	require.Equal(t, int64(1), sessionOf(t, projectID, "orders").ErrorLogs)
	requireEachOnce(t, sessionSignalRefs(t, projectID), 1)
}

func Test_CorrelateProject_WhenTheLookBackFailsOrTimesOut_StoresTheNewSignalsAndMovesTheWatermark(t *testing.T) {
	for name, stall := range map[string]bool{"fails": false, "times out": true} {
		t.Run(name, func(t *testing.T) {
			projectID := createTestProject(t)
			runWorker(t, projectID)
			repository := correlation_core.GetIncidentSessionRepository()
			before, err := repository.GetWatermark(projectID)
			require.NoError(t, err)
			storeErrorLog(t, projectID, "late", before.Add(-time.Minute), "")
			storeSpan(t, projectID, "late-span", "trace-1", "span-1", "", spans_core.StatusCodeError, before.Add(-time.Minute))
			storeErrorLog(t, projectID, "new", time.Now().UTC(), "")
			t.Cleanup(correlation_worker.SetScanLimitsForTest(5000, 1000, 4*time.Second))
			previous := spans_core.GetSpanCoreRepository()
			faulty := &faultySpans{SpanRepository: previous, until: before, stall: stall}
			spans_core.SetRepository(faulty)
			t.Cleanup(func() { spans_core.SetRepository(previous) })

			runWorker(t, projectID)

			require.Equal(t, 2, faulty.hits, "the whole look-back, then its last minutes")
			require.Len(t, listSessions(t, projectID), 2)
			require.Equal(t, int64(1), sessionOf(t, projectID, "new").ErrorLogs)
			require.Equal(t, int64(1), sessionOf(t, projectID, "late").ErrorLogs, "read apart from the spans")
			after, err := repository.GetWatermark(projectID)
			require.NoError(t, err)
			require.True(t, after.After(before))

			spans_core.SetRepository(previous)
			runWorker(t, projectID)
			require.Equal(t, int64(1), sessionOf(t, projectID, "late-span").ErrorSpans, "the next run finds it")
		})
	}
}

// Regression: a crash between storing the sessions and moving the watermark
// stored every signal again.
func Test_CorrelateProject_WhenTheSameWindowIsScannedAgain_AddsNothing(t *testing.T) {
	projectID := createTestProject(t)
	at := time.Now().UTC().Add(-2 * time.Minute)
	storeErrorLog(t, projectID, "orders", at, "")
	storeSpan(t, projectID, "orders", "trace-1", "span-1", "", spans_core.StatusCodeError, at)
	storeFailedRun(t, projectID, "mon-1", "Public API health", at, 60)
	runWorker(t, projectID)
	before := listSessions(t, projectID)

	require.NoError(t, storage.GetDb().Exec("DELETE FROM correlation_watermarks WHERE project_id = ?", projectID).Error)
	runWorker(t, projectID)

	require.Equal(t, before, listSessions(t, projectID))
	requireEachOnce(t, sessionSignalRefs(t, projectID), 3)
}

// A group joins the smallest incident that has all its services, and never
// adds a service to one.
func Test_CorrelateProject_WhenServicesOverlap_JoinsOnlyIncidentsThatHaveThemAll(t *testing.T) {
	projectID := createTestProject(t)
	at := time.Now().UTC().Add(-2 * time.Minute)
	both := storeSession(t, projectID, []string{"checkout", "payments"}, "", at)
	alone := storeSession(t, projectID, []string{"checkout"}, "", at)
	storeSession(t, projectID, []string{"checkout"}, "", at.Add(-time.Hour)) // ended
	monitor := storeSession(t, projectID, []string{"payments"}, "mon-1", at)

	now := time.Now().UTC()
	storeErrorLog(t, projectID, "checkout", now, "")
	storeErrorLog(t, projectID, "payments", now, "")
	// search and payments share a trace and an edge: more than any incident has.
	storeErrorLog(t, projectID, "search", now, "trace-wide")
	storeSpan(t, projectID, "search", "trace-wide", "span-s", "", spans_core.StatusCodeOK, now)
	storeSpan(t, projectID, "cart", "trace-wide", "span-c", "span-s", spans_core.StatusCodeError, now)

	runWorker(t, projectID)

	sessions := map[string]correlation_core.SessionSummaryDTO{}
	for _, s := range listSessions(t, projectID) {
		sessions[s.ID] = s
	}
	require.Len(t, sessions, 5)
	require.Equal(t, int64(2), sessions[alone].ErrorLogs, "checkout's log joined the smaller set")
	require.Equal(t, int64(2), sessions[both].ErrorLogs, "payments' log joined the only set with it")
	require.Equal(t, []string{"checkout", "payments"}, sessions[both].Services)
	require.Equal(t, int64(1), sessions[monitor].ErrorLogs, "a service never joins a monitor")
	require.Equal(t, []string{"cart", "search"}, sessionOf(t, projectID, "cart").Services)
}

func Test_CorrelateProject_WhenAnIncidentIsFromBeforeSessionsGrew_NeverExtendsIt(t *testing.T) {
	projectID := createTestProject(t)
	at := time.Now().UTC().Add(-2 * time.Minute)
	old := storeSession(t, projectID, []string{"checkout"}, "", at)
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE incident_sessions SET services = '[]', error_logs = 0 WHERE id = ?", old).Error)
	storeErrorLog(t, projectID, "checkout", time.Now().UTC(), "")

	runWorker(t, projectID)

	sessions := listSessions(t, projectID)
	require.Len(t, sessions, 2)
	for _, s := range sessions {
		if s.ID == old {
			require.WithinDuration(t, at, s.WindowEnd, time.Millisecond)
			require.Zero(t, s.ErrorLogs)
		}
	}
}

func Test_CorrelateProject_WhenRetentionRemovesTheIncidentMeanwhile_BeginsANewOne(t *testing.T) {
	projectID := createTestProject(t)
	old := storeSession(t, projectID, []string{"checkout", "payments"}, "", time.Now().UTC().Add(-2*time.Minute))
	storeErrorLog(t, projectID, "checkout", time.Now().UTC(), "")
	hookSessions(t, &hookedSessions{beforeExtend: func(sessionID uuid.UUID) {
		require.NoError(t, storage.GetDb().Exec("DELETE FROM incident_sessions WHERE id = ?", sessionID).Error)
	}})

	runWorker(t, projectID)

	sessions := listSessions(t, projectID)
	require.Len(t, sessions, 1)
	require.NotEqual(t, old, sessions[0].ID)
	require.Equal(t, []string{"checkout"}, sessions[0].Services, "only what its signals name")
	require.Equal(t, int64(1), sessions[0].ErrorLogs)
	requireEachOnce(t, sessionSignalRefs(t, projectID), 1)
}

func Test_CorrelateProject_WhenOneIncidentCannotBeStored_StoresTheOthersAndTheNextRunRetriesIt(t *testing.T) {
	projectID := createTestProject(t)
	at := time.Now().UTC().Add(-time.Minute)
	storeErrorLog(t, projectID, "refused", at, "")
	storeErrorLog(t, projectID, "stored", at, "")
	hooked := &hookedSessions{failService: "refused"}
	hookSessions(t, hooked)

	runWorker(t, projectID)
	require.Len(t, listSessions(t, projectID), 1)
	require.Equal(t, int64(1), sessionOf(t, projectID, "stored").ErrorLogs)

	hooked.failService = ""
	runWorker(t, projectID)
	require.Equal(t, int64(1), sessionOf(t, projectID, "refused").ErrorLogs)
	requireEachOnce(t, sessionSignalRefs(t, projectID), 2)
}

// Regression: error logs without a service were read, counted against the
// cap and dropped, so the ones that name a service were reached runs later.
func Test_CorrelateProject_WhenLogsNameNoService_TheyDoNotUseUpTheCap(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	var unlabelled []*logs_core.LogItem
	for i := range 10 {
		unlabelled = append(unlabelled, &logs_core.LogItem{
			ID: uuid.New(), ProjectID: projectID, Timestamp: now.Add(-10*time.Minute + time.Duration(i)*time.Second),
			Level: logs_core.LogLevelError, Message: "container failed", Fields: map[string]any{"pod": "web-0"},
		})
	}
	storeLogs(t, projectID, unlabelled...)
	storeErrorLog(t, projectID, "orders", now.Add(-time.Minute), "")
	t.Cleanup(correlation_worker.SetScanLimitsForTest(3, 2, 20*time.Second))

	runWorker(t, projectID)

	require.Equal(t, int64(1), sessionOf(t, projectID, "orders").ErrorLogs)
	watermark, err := correlation_core.GetIncidentSessionRepository().GetWatermark(projectID)
	require.NoError(t, err)
	require.False(t, watermark.Before(now.Truncate(time.Microsecond)), "the scan was not capped")
}

// Monitor names come from ingested logs: too long, or with characters
// Postgres refuses, they must not lose the incident.
func Test_CorrelateProject_WhenAMonitorsNameIsHostile_StillStoresItsIncident(t *testing.T) {
	projectID := createTestProject(t)
	storeFailedRun(t, projectID, " mon\x00-1"+strings.Repeat("9", 300), " Pub\x00lic "+strings.Repeat("é", 300),
		time.Now().UTC().Add(-time.Minute), 60)

	runWorker(t, projectID)

	sessions := listSessions(t, projectID)
	require.Len(t, sessions, 1)
	require.Equal(t, "Public "+strings.Repeat("é", 193), sessions[0].ServiceName)
	require.Equal(t, "mon-1"+strings.Repeat("9", 95), sessions[0].MonitorID)
}

// storeFailedRun stores the log line a probe sends for a failed run
// (intervalSeconds 0: a probe from before it was sent).
func storeFailedRun(t *testing.T, projectID uuid.UUID, monitorID, monitor string, at time.Time, intervalSeconds int) {
	t.Helper()
	request := report.Logs(nil, []spec.RunResult{{
		CheckID: monitorID, Check: monitor, Type: spec.TypeHTTP, Target: "https://shop.example.com",
		Location: "office-blr", Probe: "probe-1", StartedAt: at, Status: spec.StatusDown, IntervalSeconds: intervalSeconds,
	}})
	record := request.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	fields := map[string]any{"service.name": report.ServiceName}
	for _, attribute := range record.Attributes {
		switch value := attribute.Value.Value.(type) {
		case *commonv1.AnyValue_StringValue:
			fields[attribute.Key] = value.StringValue
		case *commonv1.AnyValue_IntValue:
			fields[attribute.Key] = value.IntValue
		case *commonv1.AnyValue_DoubleValue:
			fields[attribute.Key] = value.DoubleValue
		}
	}
	storeLogs(t, projectID, &logs_core.LogItem{
		ID: uuid.New(), ProjectID: projectID, Timestamp: at, Level: logs_core.LogLevel(record.SeverityText),
		Message: record.Body.GetStringValue(), Fields: fields,
	})
}

func storeLogs(t *testing.T, projectID uuid.UUID, items ...*logs_core.LogItem) {
	t.Helper()
	require.NoError(t, logs_core.GetLogCoreRepository().StoreLogsBatch(
		map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
	require.NoError(t, logs_core.GetLogCoreRepository().ForceFlush())
}

// storeSession stores an incident with one error log at at, and returns its id.
func storeSession(t *testing.T, projectID uuid.UUID, services []string, monitorID string, at time.Time) string {
	t.Helper()
	session := &correlation_core.IncidentSession{
		ProjectID: projectID, ServiceName: services[0], Services: services, MonitorID: monitorID,
		WindowStart: at, WindowEnd: at, TriggerType: correlation_core.TriggerTypeErrorLog, ErrorLogs: 1,
	}
	require.NoError(t, correlation_core.GetIncidentSessionRepository().CreateSession(session,
		[]*correlation_core.IncidentSessionSignal{{
			SignalType: correlation_core.SignalTypeLog,
			SignalRef:  correlation_core.SignalRefLog(uuid.NewString()), OccurredAt: at,
		}}))
	return session.ID.String()
}

func hookSessions(t *testing.T, hooked *hookedSessions) {
	t.Helper()
	previous := correlation_core.GetIncidentSessionRepository()
	hooked.IncidentSessionRepository = previous
	correlation_core.SetRepository(hooked)
	t.Cleanup(func() { correlation_core.SetRepository(previous) })
}

// sessionOf is the project's one session of that service or monitor.
func sessionOf(t *testing.T, projectID uuid.UUID, name string) correlation_core.SessionSummaryDTO {
	t.Helper()
	var found []correlation_core.SessionSummaryDTO
	for _, s := range listSessions(t, projectID) {
		if s.ServiceName == name {
			found = append(found, s)
		}
	}
	require.Len(t, found, 1, "incidents of %s", name)
	return found[0]
}
