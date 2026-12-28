package correlation_worker_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/features/alerting"
	correlation_core "obzly/internal/features/correlation/core"
	correlation_worker "obzly/internal/features/correlation/worker"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// faultyLogs fails or stalls the first page of the look-back's read of its
// whole window, the only one from that long before until.
type faultyLogs struct {
	logs_core.LogRepository
	until time.Time
	stall bool
	hits  int
}

func (r *faultyLogs) ExecuteQueryForProjectContext(ctx context.Context, projectID uuid.UUID,
	request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	service := request.Query.Logic.Children[1].Condition
	if service.Operator != logs_core.ConditionOperatorExists || request.TimeRange.To.After(r.until) ||
		request.TimeRange.To.Sub(*request.TimeRange.From) < 10*time.Minute {
		return r.LogRepository.ExecuteQueryForProjectContext(ctx, projectID, request)
	}
	r.hits++
	if r.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("segment unreadable")
}

// Regression: signals already stored used up the look-back's cap, so in a
// busy project a late one was found only when it was the oldest, 10 to 15
// minutes later.
func Test_CorrelateProject_WhenTheLookBackHoldsMoreThanTheCap_FindsLateSignalsOnTheNextRun(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	storeErrorsOf(t, projectID, "web", now.Add(-14*time.Minute-15*time.Second), 30*time.Second, 28)
	storeErrorSpans(t, projectID, "web", now.Add(-14*time.Minute-15*time.Second), 30*time.Second, 28)
	runWorker(t, projectID)
	require.Equal(t, int64(28), sessionOf(t, projectID, "web").ErrorLogs)
	t.Cleanup(correlation_worker.SetScanLimitsForTest(10, 5, 20*time.Second))

	storeFailedRun(t, projectID, "mon-1", "Public API health", now.Add(-90*time.Second), 60)
	storeFailedRun(t, projectID, "mon-2", "Checkout page", now.Add(-8*time.Minute), 60)
	storeErrorLog(t, projectID, "billing", now.Add(-90*time.Second), "")
	storeSpan(t, projectID, "search", "trace-late", "span-late", "", spans_core.StatusCodeError, now.Add(-90*time.Second))
	storeErrorLog(t, projectID, "leaving", now.Add(-14*time.Minute-20*time.Second), "")
	runWorker(t, projectID)

	for _, name := range []string{"Public API health", "Checkout page", "billing", "leaving"} {
		require.Equal(t, int64(1), sessionOf(t, projectID, name).ErrorLogs, name)
	}
	require.Equal(t, int64(1), sessionOf(t, projectID, "search").ErrorSpans)
	requireEachOnce(t, sessionSignalRefs(t, projectID), 2*28+5)
}

func Test_CorrelateProject_WhenTheLookBackFitsTheCap_ReadsItOnce(t *testing.T) {
	projectID := createTestProject(t)
	storeErrorLog(t, projectID, "web", time.Now().UTC().Add(-time.Minute), "")
	runWorker(t, projectID)
	logReads, spanReads := countReads(t)

	runWorker(t, projectID)

	require.Equal(t, map[string]int{"ExecuteQueryForProjectContext": 2}, logReads.calls, "the new part and the look-back")
	require.Equal(t, map[string]int{"ErrorSpans": 2}, spanReads.calls)
}

func Test_CorrelateProject_WhenTheWholeLookBackCannotBeRead_StillFindsTheRecentSignalsAndFailedRuns(t *testing.T) {
	for name, stall := range map[string]bool{"fails": false, "times out": true} {
		t.Run(name, func(t *testing.T) {
			projectID := createTestProject(t)
			runWorker(t, projectID)
			watermark := watermarkOf(t, projectID)
			storeFailedRun(t, projectID, "mon-1", "Public API health", watermark.Add(-8*time.Minute), 60)
			storeErrorLog(t, projectID, "billing", watermark.Add(-90*time.Second), "")
			t.Cleanup(correlation_worker.SetScanLimitsForTest(5000, 1000, 8*time.Second))
			previous := logs_core.GetLogCoreRepository()
			faulty := &faultyLogs{LogRepository: previous, until: watermark, stall: stall}
			logs_core.SetRepository(faulty)
			t.Cleanup(func() { logs_core.SetRepository(previous) })

			runWorker(t, projectID)

			require.Equal(t, 1, faulty.hits)
			require.Equal(t, int64(1), sessionOf(t, projectID, "Public API health").ErrorLogs)
			require.Equal(t, int64(1), sessionOf(t, projectID, "billing").ErrorLogs)
		})
	}
}

// Any sender can name thousands of monitors or services: a run begins only so
// many incidents, and the next ones the rest, with nothing lost and the
// watermark never moved back.
func Test_CorrelateProject_WhenARunFindsTooManyNewIncidents_TheNextRunsStoreTheRest(t *testing.T) {
	const monitors = 8
	for name, c := range map[string]struct {
		late bool
		step time.Duration
	}{
		"one after another": {step: time.Second},
		"at one instant":    {},
		"late":              {late: true, step: time.Second},
		"late, one instant": {late: true},
	} {
		t.Run(name, func(t *testing.T) {
			projectID := createTestProject(t)
			from := time.Now().UTC().Add(-5 * time.Minute)
			storeSession(t, projectID, []string{"checkout"}, "", from.Add(-time.Minute))
			if c.late {
				runWorker(t, projectID)
			}
			previous := watermarkOf(t, projectID)
			for i := range monitors {
				id := fmt.Sprintf("mon-%d", i)
				storeFailedRun(t, projectID, id, "Page "+id, from.Add(time.Duration(i)*c.step), 60)
			}
			storeErrorLog(t, projectID, "checkout", from.Add(monitors*c.step), "")
			t.Cleanup(correlation_worker.SetNewIncidentLimitForTest(3))

			for _, stored := range []int{3, 6, 8, 8} {
				runWorker(t, projectID)

				require.Len(t, listSessions(t, projectID), 1+stored)
				require.Equal(t, int64(2), sessionOf(t, projectID, "checkout").ErrorLogs, "one that goes on isn't left")
				watermark := watermarkOf(t, projectID)
				require.False(t, watermark.Before(previous), "the watermark moved back")
				if stored < monitors && !c.late {
					require.False(t, watermark.After(from.Add(time.Duration(stored)*c.step)), "past what is left")
				}
				previous = watermark
			}
			require.WithinDuration(t, time.Now().UTC(), previous, 30*time.Second, "caught up")
			requireEachOnce(t, sessionSignalRefs(t, projectID), 1+1+monitors)
		})
	}
}

// Incidents that can never be stored must not hold the project back forever.
func Test_CorrelateProject_WhenNoneOfTooManyNewIncidentsCanBeStored_MovesOn(t *testing.T) {
	projectID := createTestProject(t)
	at := time.Now().UTC().Add(-30 * time.Minute)
	storeErrorLog(t, projectID, "refused", at, "")
	storeErrorLog(t, projectID, "waiting", at.Add(time.Second), "")
	t.Cleanup(correlation_worker.SetNewIncidentLimitForTest(1))
	hookSessions(t, &hookedSessions{failService: "refused"})

	runWorker(t, projectID)

	require.WithinDuration(t, time.Now().UTC(), watermarkOf(t, projectID), 30*time.Second)
}

// Regression: an outage read more slowly than it happened was ended and
// opened again on every pass.
func Test_CorrelateProjects_WhenScanningIsBehind_NotifiesOneOpeningAndOneEnding(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 2)
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE incident_notification_settings SET notify_end = TRUE WHERE project_id = ?", projectID).Error)
	start := time.Now().UTC().Add(-140 * time.Minute)
	storeErrorsOf(t, projectID, "checkout", start, time.Minute, 120)
	storeErrorsOf(t, projectID, "recovered", start, time.Second, 2)
	t.Cleanup(correlation_worker.SetScanLimitsForTest(20, 10, 20*time.Second))
	worker := correlation_worker.GetCorrelationBackgroundService()

	passesBehind := 0
	for range 20 {
		require.NoError(t, worker.ExecutePassForTest(context.Background(), projectID))
		if time.Since(watermarkOf(t, projectID)) < time.Minute {
			break
		}
		passesBehind++
		require.Equal(t, []string{alerting.StatusFiring}, notifiedStatuses(t, projectID, "checkout"),
			"pass %d", passesBehind)
	}
	require.Greater(t, passesBehind, 3)
	for range 2 {
		require.Equal(t, []string{alerting.StatusFiring, alerting.StatusResolved},
			notifiedStatuses(t, projectID, "checkout"))
		require.NoError(t, worker.ExecutePassForTest(context.Background(), projectID))
	}
	require.Equal(t, int64(120), sessionOf(t, projectID, "checkout").ErrorLogs)
}

// Regression: a project that kept logging more than one run reads was left out
// of ending, so what had recovered hours ago stayed open as long as that went on.
func Test_CorrelateProjects_WhenAProjectStaysBehind_StillEndsWhatRecovered(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 2)
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE incident_notification_settings SET notify_end = TRUE WHERE project_id = ?", projectID).Error)
	start := time.Now().UTC().Add(-10 * time.Hour)
	storeErrorsOf(t, projectID, "checkout", start, time.Minute, 500)
	storeErrorsOf(t, projectID, "recovered", start, time.Second, 2)
	t.Cleanup(correlation_worker.SetScanLimitsForTest(20, 10, 20*time.Second))

	for range 4 {
		require.NoError(t, correlation_worker.GetCorrelationBackgroundService().
			ExecutePassForTest(context.Background(), projectID))
	}

	require.Greater(t, time.Since(watermarkOf(t, projectID)), 5*time.Hour, "still behind")
	require.Equal(t, []string{alerting.StatusFiring, alerting.StatusResolved},
		notifiedStatuses(t, projectID, "recovered"))
	require.Equal(t, []string{alerting.StatusFiring}, notifiedStatuses(t, projectID, "checkout"))
}

// Regression: after a gap in scanning, one failed write ended an incident that
// was going on.
func Test_CorrelateProjects_WhenStoringAnOpenIncidentsSignalsFails_DoesNotEndIt(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 2)
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE incident_notification_settings SET notify_end = TRUE WHERE project_id = ?", projectID).Error)
	start := time.Now().UTC().Add(-30 * time.Minute)
	storeErrorsOf(t, projectID, "checkout", start, time.Minute, 5)
	runWorker(t, projectID)
	require.NoError(t, correlation_core.GetIncidentSessionRepository().
		SetWatermark(projectID, start.Add(270*time.Second)))
	storeErrorsOf(t, projectID, "checkout", start.Add(5*time.Minute), time.Minute, 25)
	worker := correlation_worker.GetCorrelationBackgroundService()
	failing := &hookedSessions{failExtend: true}
	hookSessions(t, failing)

	require.NoError(t, worker.ExecutePassForTest(context.Background(), projectID))
	require.Equal(t, []string{alerting.StatusFiring}, notifiedStatuses(t, projectID, "checkout"))

	failing.failExtend = false
	require.NoError(t, worker.ExecutePassForTest(context.Background(), projectID))
	require.Equal(t, []string{alerting.StatusFiring}, notifiedStatuses(t, projectID, "checkout"))
}

// Regression: signals that were stored but not counted, or late ones that
// couldn't be read, ended an incident that was going on.
func Test_CorrelateProjects_WhenNotificationsMissedAnIncidentsSignals_DoesNotEndIt(t *testing.T) {
	setUp := func(t *testing.T) (uuid.UUID, time.Time) {
		projectID := createTestProject(t)
		notifyIncidents(t, projectID, 2)
		require.NoError(t, storage.GetDb().Exec(
			"UPDATE incident_notification_settings SET notify_end = TRUE WHERE project_id = ?", projectID).Error)
		now := time.Now().UTC()
		storeErrorsOf(t, projectID, "checkout", now.Add(-21*time.Minute), time.Minute, 2)
		return projectID, now
	}
	pass := func(t *testing.T, projectID uuid.UUID) []string {
		require.NoError(t, correlation_worker.GetCorrelationBackgroundService().
			ExecutePassForTest(context.Background(), projectID))
		return notifiedStatuses(t, projectID, "checkout")
	}

	t.Run("stored, not counted", func(t *testing.T) {
		projectID, now := setUp(t)
		runWorker(t, projectID)
		// As a failed ObserveIncidentSessions leaves them: stored, unknown to it.
		session := sessionOf(t, projectID, "checkout")
		require.NoError(t, storage.GetDb().Exec("UPDATE incident_sessions SET window_end = ? WHERE id = ?",
			now.Add(-time.Minute), session.ID).Error)

		require.Equal(t, []string{alerting.StatusFiring}, pass(t, projectID))
	})

	t.Run("late, not read", func(t *testing.T) {
		projectID, now := setUp(t)
		runWorker(t, projectID)
		storeErrorsOf(t, projectID, "checkout", now.Add(-8*time.Minute), time.Second, 2)
		previous := logs_core.GetLogCoreRepository()
		logs_core.SetRepository(&faultyLogs{LogRepository: previous, until: watermarkOf(t, projectID)})
		t.Cleanup(func() { logs_core.SetRepository(previous) })
		require.Equal(t, []string{alerting.StatusFiring}, pass(t, projectID))

		logs_core.SetRepository(previous)
		require.Equal(t, []string{alerting.StatusFiring}, pass(t, projectID))
		require.Equal(t, int64(4), sessionOf(t, projectID, "checkout").ErrorLogs)
	})
}

// When the leader lock is lost another replica scans the projects: this one
// finishes those under way and takes no more.
func Test_CorrelateProjects_WhenTheLeaderLockIsLost_TakesNoFurtherProject(t *testing.T) {
	var projectIDs []uuid.UUID
	for range 12 {
		projectIDs = append(projectIDs, createTestProject(t))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var scans atomic.Int64
	hookSessions(t, &hookedSessions{beforeScan: func() {
		scans.Add(1)
		cancel()
	}})

	err := correlation_worker.GetCorrelationBackgroundService().ExecutePassForTest(ctx, projectIDs...)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, scans.Load(), int64(len(projectIDs)))
	var finished int64
	require.NoError(t, storage.GetDb().Table("correlation_watermarks").Where("project_id IN ?", projectIDs).
		Count(&finished).Error)
	require.Equal(t, scans.Load(), finished, "a project isn't left half-way")
}

// The incident keeps the longest quiet period any of its failed runs asked
// for, also when a later one comes from a probe that sends no interval.
func Test_CorrelateProject_WhenAMonitorsIntervalIsLongerThanItsNewRunSays_KeepsTheIncidentOpen(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	storeFailedRun(t, projectID, "mon-1", "Nightly report", now.Add(-61*time.Minute), 60)
	storeFailedRun(t, projectID, "mon-1", "Nightly report", now.Add(-60*time.Minute), 1800)
	storeErrorLog(t, projectID, "checkout", now, "")
	runWorker(t, projectID)
	require.Equal(t, 3900, sessionOf(t, projectID, "Nightly report").QuietSeconds)
	require.Equal(t, 900, sessionOf(t, projectID, "checkout").QuietSeconds)

	storeFailedRun(t, projectID, "mon-1", "Nightly report", time.Now().UTC(), 0)
	runWorker(t, projectID)

	session := sessionOf(t, projectID, "Nightly report")
	require.Equal(t, int64(3), session.ErrorLogs)
	require.Equal(t, 3900, session.QuietSeconds)

	storeFailedRun(t, projectID, "mon-1", "Nightly report", time.Now().UTC(), 3600)
	runWorker(t, projectID)
	require.Equal(t, 7500, sessionOf(t, projectID, "Nightly report").QuietSeconds, "it grows with a longer one")
}

// storeErrorsOf stores count error logs of service from start on, step apart.
func storeErrorsOf(t *testing.T, projectID uuid.UUID, service string, start time.Time, step time.Duration, count int) {
	t.Helper()
	var items []*logs_core.LogItem
	for i := range count {
		items = append(items, &logs_core.LogItem{
			ID: uuid.New(), ProjectID: projectID, Timestamp: start.Add(time.Duration(i) * step),
			Level: logs_core.LogLevelError, Message: "failed", Fields: map[string]any{"service.name": service},
		})
	}
	storeLogs(t, projectID, items...)
}

// storeErrorSpans is storeErrorsOf for error spans, each of its own trace.
func storeErrorSpans(t *testing.T, projectID uuid.UUID, service string, start time.Time, step time.Duration, count int) {
	t.Helper()
	var spans []*spans_core.Span
	for i := range count {
		at := start.Add(time.Duration(i) * step)
		spans = append(spans, &spans_core.Span{
			ID: uuid.New(), ProjectID: projectID, TraceID: uuid.NewString(), SpanID: uuid.NewString(), Name: "handle",
			ServiceName: service, Kind: spans_core.SpanKindServer, StartTime: at, EndTime: at.Add(time.Millisecond),
			StatusCode: spans_core.StatusCodeError,
		})
	}
	require.NoError(t, spans_core.GetSpanCoreRepository().StoreSpansBatch(
		map[uuid.UUID][]*spans_core.Span{projectID: spans}))
	require.NoError(t, spans_core.GetSpanCoreRepository().ForceFlush())
}

func watermarkOf(t *testing.T, projectID uuid.UUID) time.Time {
	t.Helper()
	watermark, err := correlation_core.GetIncidentSessionRepository().GetWatermark(projectID)
	require.NoError(t, err)
	return watermark
}

// notifiedStatuses is the statuses of the queued notifications of service's
// incident, in order.
func notifiedStatuses(t *testing.T, projectID uuid.UUID, service string) []string {
	t.Helper()
	var statuses []string
	require.NoError(t, storage.GetDb().Table("notification_outbox").Where("project_id = ? AND payload->>'ruleName' = ?", projectID, "Incident: "+service).
		Order("created_at").Pluck("status", &statuses).Error)
	return statuses
}
