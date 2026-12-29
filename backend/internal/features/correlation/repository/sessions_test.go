package correlation_repository_test

import (
	"context"
	"testing"
	"time"

	correlation_core "obzly/internal/features/correlation/core"
	correlation_repository "obzly/internal/features/correlation/repository"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Regression: Postgres takes at most 65,535 parameters per statement, 13,107
// signals, so a larger incident could not be stored.
func Test_CreateAndExtendSession_WhenSignalsExceedOneStatement_StoresThemAll(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	const many = 65_535/5 + 500
	session := monitorSession(projectID, start)
	session.ErrorLogs = many

	require.NoError(t, repo.CreateSession(session, logSignals(many, start, time.Millisecond)))
	require.NoError(t, repo.ExtendSession(projectID, session.ID,
		logSignals(many, start.Add(-time.Minute), time.Millisecond), 0))

	stored, err := repo.GetSession(projectID, session.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2*many), stored.ErrorLogs)
	require.Equal(t, start.Add(-time.Minute), stored.WindowStart.UTC())
	require.Equal(t, `27214 failed run(s) of monitor "Public API health"`, stored.TriggerSummary)
	var signals int64
	require.NoError(t, storage.GetDb().Table("incident_session_signals").Where("session_id = ?", session.ID).
		Count(&signals).Error)
	require.Equal(t, int64(2*many), signals)
}

func Test_ExtendSession_WhenTheSessionIsGoneOrAnotherProjects_ReturnsNotFound(t *testing.T) {
	projectID, otherProjectID := createTestProject(t), createTestProject(t)
	repo := correlation_repository.New()
	at := time.Now().UTC()
	session := monitorSession(projectID, at)
	require.NoError(t, repo.CreateSession(session, logSignals(1, at, 0)))

	require.ErrorIs(t, repo.ExtendSession(otherProjectID, session.ID, logSignals(1, at, 0), 0),
		correlation_core.ErrSessionNotFound)
	require.ErrorIs(t, repo.ExtendSession(projectID, uuid.New(), logSignals(1, at, 0), 0),
		correlation_core.ErrSessionNotFound)
}

func Test_StoredSignalKeys_ReturnsOnlyTheAskedOnesOfTheProjectWithinTheRange(t *testing.T) {
	projectID, otherProjectID := createTestProject(t), createTestProject(t)
	repo := correlation_repository.New()
	at := time.Now().UTC()
	store := func(project uuid.UUID, ref correlation_core.JSONMap, signalType correlation_core.SignalType, when time.Time) {
		session := monitorSession(project, at.Add(-time.Hour))
		session.WindowEnd = at
		require.NoError(t, repo.CreateSession(session, []*correlation_core.IncidentSessionSignal{
			{SignalType: signalType, SignalRef: ref, OccurredAt: when},
		}))
	}
	store(projectID, correlation_core.SignalRefLog("log-1"), correlation_core.SignalTypeLog, at)
	store(projectID, correlation_core.SignalRefSpan("trace-1", "span-1"), correlation_core.SignalTypeSpan, at)
	store(projectID, correlation_core.SignalRefLog("log-before"), correlation_core.SignalTypeLog, at.Add(-time.Hour))
	store(otherProjectID, correlation_core.SignalRefLog("log-other"), correlation_core.SignalTypeLog, at)

	store(projectID, correlation_core.SignalRefLog("log-not-asked"), correlation_core.SignalTypeLog, at)

	keys, err := repo.StoredSignalKeys(projectID, []correlation_core.JSONMap{
		correlation_core.SignalRefLog("log-1"), correlation_core.SignalRefLog("log-1"),
		correlation_core.SignalRefSpan("trace-1", "span-1"), correlation_core.SignalRefSpan("trace-1", "span-2"),
		correlation_core.SignalRefLog("log-before"), correlation_core.SignalRefLog("log-other"),
		correlation_core.SignalRefLog("log-new"),
	}, at.Add(-time.Minute), at.Add(time.Millisecond))

	require.NoError(t, err)
	require.Equal(t, map[string]bool{
		correlation_core.SignalKey(correlation_core.SignalTypeLog, correlation_core.SignalRefLog("log-1")):               true,
		correlation_core.SignalKey(correlation_core.SignalTypeSpan, correlation_core.SignalRefSpan("trace-1", "span-1")): true,
	}, keys)
}

// Only sessions a scan's groups can continue are read, however many are open.
// Rows from before sessions grew, or stored by a worker of the previous
// version during an upgrade, take the columns' defaults and stay closed.
func Test_OpenSessions_ReturnsTheNamedMonitorsAndServicesWithinTheirRanges(t *testing.T) {
	projectID, otherProjectID := createTestProject(t), createTestProject(t)
	repo := correlation_repository.New()
	now := time.Now().UTC()
	create := func(project uuid.UUID, monitorID string, at time.Time, services ...string) uuid.UUID {
		session := monitorSession(project, at)
		session.MonitorID, session.Services, session.ServiceName = monitorID, services, services[0]
		require.NoError(t, repo.CreateSession(session, logSignals(1, at, 0)))
		return session.ID
	}
	monitor := create(projectID, "mon-1", now.Add(-2*time.Hour), "checkout")
	create(projectID, "mon-1", now.Add(-7*time.Hour), "checkout")
	create(projectID, "mon-2", now, "checkout")
	create(otherProjectID, "mon-1", now, "checkout")
	one := create(projectID, "", now, "checkout")
	several := create(projectID, "", now, "cart", "checkout", "it's \"quoted\", {odd}?")
	odd := create(projectID, "", now, "it's \"quoted\", {odd}?")
	create(projectID, "", now, "search")
	create(projectID, "", now.Add(-time.Hour), "checkout")
	create(otherProjectID, "", now, "checkout")
	require.NoError(t, storage.GetDb().Exec(`INSERT INTO incident_sessions
		(id, project_id, service_name, window_start, window_end, trigger_type, trigger_summary, created_at)
		VALUES (?, ?, 'checkout', ?, ?, 'error_log', '', ?)`, uuid.New(), projectID, now, now, now).Error)
	open := func(monitors, services []string) []uuid.UUID {
		sessions, err := repo.OpenSessions(projectID,
			correlation_core.SessionFilter{Names: monitors, From: now.Add(-6 * time.Hour), To: now.Add(time.Minute)},
			correlation_core.SessionFilter{Names: services, From: now.Add(-time.Minute), To: now.Add(time.Minute)})
		require.NoError(t, err)
		ids := []uuid.UUID{}
		for _, session := range sessions {
			ids = append(ids, session.ID)
		}
		return ids
	}

	require.ElementsMatch(t, []uuid.UUID{monitor, one, several},
		open([]string{"mon-1", "mon-9"}, []string{"cart", "checkout"}), "each once")
	require.ElementsMatch(t, []uuid.UUID{several, odd}, open(nil, []string{"it's \"quoted\", {odd}?"}))
	require.Empty(t, open(nil, nil))
}

func Test_ExtendSession_WhenTheQuietPeriodDiffers_KeepsTheLongest(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	at := time.Now().UTC()
	session := monitorSession(projectID, at)
	require.NoError(t, repo.CreateSession(session, logSignals(1, at, 0)))

	for _, step := range []struct{ asked, want time.Duration }{
		{0, 15 * time.Minute}, {time.Hour, time.Hour}, {15 * time.Minute, time.Hour},
	} {
		require.NoError(t, repo.ExtendSession(projectID, session.ID, logSignals(1, at, 0), step.asked))
		stored, err := repo.GetSession(projectID, session.ID)
		require.NoError(t, err)
		require.Equal(t, step.want, stored.Quiet)
		require.Equal(t, int(step.want/time.Second), stored.ToSummaryDTO().QuietSeconds)
	}
}

// The first and the latest signals, oldest first, with how many there are.
func Test_GetSessionDetail_WhenAnIncidentIsLong_ReturnsItsFirstAndLatestSignals(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	start := time.Now().UTC().Add(-50 * time.Hour).Truncate(time.Millisecond)
	long, short := monitorSession(projectID, start), monitorSession(projectID, start)
	require.NoError(t, repo.CreateSession(long, logSignals(450, start, time.Minute)))
	require.NoError(t, repo.CreateSession(short, logSignals(300, start, time.Minute)))

	detail, err := repo.GetSessionDetail(context.Background(), projectID, long.ID)
	require.NoError(t, err)
	require.Equal(t, int64(450), detail.SignalCount)
	require.Len(t, detail.Signals, 300)
	require.Equal(t, start, detail.Signals[0].OccurredAt.UTC())
	require.Equal(t, start.Add(99*time.Minute), detail.Signals[99].OccurredAt.UTC())
	require.Equal(t, start.Add(250*time.Minute), detail.Signals[100].OccurredAt.UTC())
	require.Equal(t, start.Add(449*time.Minute), detail.Signals[299].OccurredAt.UTC())

	detail, err = repo.GetSessionDetail(context.Background(), projectID, short.ID)
	require.NoError(t, err)
	require.Equal(t, int64(300), detail.SignalCount)
	require.Len(t, detail.Signals, 300)
}

// The searches for the signals end with the request, or after the limit, and
// the detail comes back with what they found.
func Test_GetSessionDetail_WhenTheLookupsTakeTooLong_ReturnsTheRestAsNotAvailable(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	start := time.Now().UTC().Add(-50 * time.Hour)
	session := monitorSession(projectID, start)
	require.NoError(t, repo.CreateSession(session, logSignals(5, start, 10*time.Hour))) // five searches
	previous := logs_core.GetLogCoreRepository()
	slow := &slowLogs{LogRepository: previous}
	logs_core.SetRepository(slow)
	t.Cleanup(func() { logs_core.SetRepository(previous) })
	correlation_repository.SetDetailLookupLimit(t, 300*time.Millisecond)

	began := time.Now()
	detail, err := repo.GetSessionDetail(context.Background(), projectID, session.ID)

	require.NoError(t, err)
	require.Less(t, time.Since(began), 10*time.Second)
	require.Len(t, detail.Signals, 5)
	require.True(t, detail.Signals[0].Available)
	for _, signal := range detail.Signals[1:] {
		require.False(t, signal.Available)
	}
	require.Equal(t, 2, slow.calls, "no search after the limit")

	ctx, cancel := context.WithCancel(context.Background())
	slow.calls, slow.onStall = 0, cancel
	correlation_repository.SetDetailLookupLimit(t, time.Minute)
	began = time.Now()
	_, err = repo.GetSessionDetail(ctx, projectID, session.ID)
	require.NoError(t, err)
	require.Less(t, time.Since(began), 30*time.Second, "the caller has left")
	require.Equal(t, 2, slow.calls)
}

// An incident that goes on is listed first and isn't cut by the limit,
// however long ago it began.
// Regression: an hourly monitor that was down was missing from a short range,
// though the Overview counted it.
func Test_ListSessions_WhenASessionIsStillOpenAtTheRangesEnd_ListsIt(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	now := time.Now().UTC()
	create := func(end, quiet time.Duration) string {
		session := monitorSession(projectID, now.Add(-end))
		session.Quiet = quiet
		require.NoError(t, repo.CreateSession(session, logSignals(1, now.Add(-end), 0)))
		return session.ID.String()
	}
	hourly := create(50*time.Minute, 125*time.Minute)
	create(130*time.Minute, 125*time.Minute)
	create(50*time.Minute, 15*time.Minute)
	from := now.Add(-15 * time.Minute)

	for _, to := range []time.Time{now, now.Add(23 * time.Hour)} { // a day given as the end ends later today
		response, err := repo.ListSessions(projectID, &correlation_core.ListSessionsRequestDTO{
			TimeRange: &correlation_core.TimeRangeDTO{From: &from, To: &to},
		})

		require.NoError(t, err)
		require.Len(t, response.Sessions, 1)
		require.Equal(t, hourly, response.Sessions[0].ID)
	}
}

func Test_ListSessions_OrdersByLatestActivity(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	now := time.Now().UTC()
	create := func(start, end time.Duration) uuid.UUID {
		session := monitorSession(projectID, now.Add(-start))
		session.WindowEnd = now.Add(-end)
		require.NoError(t, repo.CreateSession(session, logSignals(1, now.Add(-end), 0)))
		return session.ID
	}
	recent := create(2*time.Hour, 90*time.Minute)
	ongoing := create(72*time.Hour, 0)
	shorter := create(time.Hour, 90*time.Minute)

	response, err := repo.ListSessions(projectID, &correlation_core.ListSessionsRequestDTO{})
	require.NoError(t, err)
	var ids []string
	for _, session := range response.Sessions {
		ids = append(ids, session.ID)
	}
	require.Equal(t, []string{ongoing.String(), shorter.String(), recent.String()}, ids)

	from := now.Add(-time.Hour)
	response, err = repo.ListSessions(projectID, &correlation_core.ListSessionsRequestDTO{
		TimeRange: &correlation_core.TimeRangeDTO{From: &from, To: &now}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, response.Sessions, 1)
	require.Equal(t, ongoing.String(), response.Sessions[0].ID)
}

// slowLogs finds every log of the first search; the later ones last until
// their context ends.
type slowLogs struct {
	logs_core.LogRepository
	calls   int
	onStall func()
}

func (r *slowLogs) ExecuteQueryForProjectContext(
	ctx context.Context, _ uuid.UUID, request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	r.calls++
	if r.calls == 1 {
		response := &logs_core.LogQueryResponseDTO{}
		for _, child := range request.Query.Logic.Children {
			id, _ := child.Condition.Value.(string)
			response.Logs = append(response.Logs, logs_core.LogItemDTO{ID: id, Message: "found"})
		}
		return response, nil
	}
	if r.onStall != nil {
		r.onStall()
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func monitorSession(projectID uuid.UUID, at time.Time) *correlation_core.IncidentSession {
	return &correlation_core.IncidentSession{
		ProjectID: projectID, ServiceName: "Public API health", Services: []string{"Public API health"},
		MonitorID: "mon-1", WindowStart: at, WindowEnd: at, TriggerType: correlation_core.TriggerTypeMonitorDown,
	}
}

// logSignals is count log signals from start on, step apart.
func logSignals(count int, start time.Time, step time.Duration) []*correlation_core.IncidentSessionSignal {
	signals := make([]*correlation_core.IncidentSessionSignal, 0, count)
	for i := range count {
		signals = append(signals, &correlation_core.IncidentSessionSignal{
			SignalType: correlation_core.SignalTypeLog,
			SignalRef:  correlation_core.SignalRefLog(uuid.NewString()),
			OccurredAt: start.Add(time.Duration(i) * step),
		})
	}
	return signals
}
