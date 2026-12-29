package logs_cleanup

import (
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/features/orgplan"
	projects_models "obzly/internal/features/projects/models"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_EnforceRUMRetention_KeepsFourteenDaysOrThePlansShorterOnes(t *testing.T) {
	now := time.Now().UTC()
	projectID := uuid.New()
	storeRUM(t, projectID, now.AddDate(0, 0, -15), now.AddDate(0, 0, -10), now.AddDate(0, 0, -2))
	storeSegments(t, projectID, now.AddDate(0, 0, -20), "checkout")
	previous := orgplan.Current()
	t.Cleanup(func() { orgplan.Set(previous) })

	orgplan.Set(orgplan.Limits{MaxLogsLifeDays: 90})
	deleted, err := GetLogCleanupBackgroundService().enforceRUMRetention(now)
	require.NoError(t, err)
	require.Positive(t, deleted)
	require.EqualValues(t, 2, rumRows(t, projectID), "14 days, even when the plan allows more")

	orgplan.Set(orgplan.Limits{MaxLogsLifeDays: 7})
	_, err = GetLogCleanupBackgroundService().enforceRUMRetention(now)
	require.NoError(t, err)
	require.EqualValues(t, 1, rumRows(t, projectID), "a shorter plan wins")

	stats, err := logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
	require.NoError(t, err)
	require.EqualValues(t, 2, stats.TotalLogs, "logs keep their own retention")
}

func Test_EnforceLogRetention_LeavesRUMEventsToTheirOwnRetention(t *testing.T) {
	now := time.Now().UTC()
	projectID := uuid.New()
	storeRUM(t, projectID, now.AddDate(0, 0, -5))
	storeSegments(t, projectID, now.AddDate(0, 0, -5), "checkout")

	deleted, err := GetLogCleanupBackgroundService().enforceLogRetention(projectID, 1)
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
	deleted, err = GetLogCleanupBackgroundService().enforceLogRetention(projectID, 1)
	require.NoError(t, err)
	require.Zero(t, deleted)

	stats, err := logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
	require.NoError(t, err)
	require.Zero(t, stats.TotalLogs)
	require.EqualValues(t, 1, rumRows(t, projectID))
}

// Anybody can send visitors' events, so they get the logs' quotas as a budget
// of their own: too many of them never push out a log, nor logs them.
func Test_EnforceProjectQuotas_ForLogsAndRUMEvents_TrimsEachToTheQuota(t *testing.T) {
	now := time.Now().UTC()
	previous := orgplan.Current()
	t.Cleanup(func() { orgplan.Set(previous) })
	hours := func(n int) (at []time.Time) {
		for i := range n {
			at = append(at, now.Add(time.Duration(i-n)*time.Hour))
		}
		return at
	}
	for name, tc := range map[string]struct {
		project projects_models.Project
		plan    orgplan.Limits
	}{
		"the project's quota":                {project: projects_models.Project{IsRateLimitingEnabled: true, MaxLogsAmount: 4}},
		"the plan's, with rate limiting off": {plan: orgplan.Limits{MaxLogsAmount: 4}},
	} {
		t.Run(name, func(t *testing.T) {
			orgplan.Set(tc.plan)
			flooded, busy := uuid.New(), uuid.New()
			storeRUM(t, flooded, hours(7)...)
			storeSegments(t, flooded, now.Add(-20*time.Hour), "checkout", "billing")
			storeRUM(t, busy, hours(3)...)
			storeSegments(t, busy, now.Add(-20*time.Hour), "checkout", "billing", "search")

			for _, projectID := range []uuid.UUID{flooded, busy} {
				project := tc.project
				project.ID = projectID
				require.NoError(t, GetLogCleanupBackgroundService().enforceProjectQuotas(projectID, &project))
				stats, err := logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
				require.NoError(t, err)
				require.EqualValues(t, 4, stats.TotalLogs)
			}
			require.EqualValues(t, 4, rumRows(t, flooded))
			require.EqualValues(t, 3, rumRows(t, busy))
		})
	}
}

// A project's row can go before its events do; they expire all the same.
func Test_EnforceRUMRetention_OfAProjectThatNoLongerExists_DeletesItsOldEvents(t *testing.T) {
	now := time.Now().UTC()
	projectID := uuid.New()
	storeRUM(t, projectID, now.AddDate(0, 0, -15), now.AddDate(0, 0, -2))
	var projects int64
	require.NoError(t, storage.GetDb().Table("projects").Where("id = ?", projectID).Count(&projects).Error)
	require.Zero(t, projects)

	_, err := GetLogCleanupBackgroundService().enforceRUMRetention(now)
	require.NoError(t, err)

	require.EqualValues(t, 1, rumRows(t, projectID))
}

func Test_CompactSmallSegments_MergesRUMEventsAndKeepsThemApartFromLogs(t *testing.T) {
	start := time.Now().UTC().Add(-48 * time.Hour)
	projectID := uuid.New()
	var at []time.Time
	for i := range 5 {
		at = append(at, start.Add(time.Duration(i)*time.Minute))
	}
	storeRUM(t, projectID, at...)
	test_utils.AgeSegments(t, projectID, logs_core.StreamRUM, 48*time.Hour)

	for _, repository := range logs_core.GetAllRepositories() {
		require.NoError(t, repository.CompactSmallSegments(projectID))
	}

	repo := &segments.SegmentRepository{}
	merged, err := repo.ListByProject(projectID, logs_core.StreamRUM)
	require.NoError(t, err)
	require.Len(t, merged, 1)
	require.Equal(t, segments.LevelCompacted, merged[0].Level)
	require.EqualValues(t, 5, rumRows(t, projectID))
	for _, stream := range []string{logs_core.StreamLogs, logs_core.StreamLogsRollup} {
		others, err := repo.ListByProject(projectID, stream)
		require.NoError(t, err)
		require.Empty(t, others, "no "+stream+" segments or counts come from visitor events")
	}
}

func Test_LogSearchAndSQL_NeverReturnRUMEvents(t *testing.T) {
	now := time.Now().UTC()
	projectID := uuid.New()
	storeRUM(t, projectID, now.Add(-time.Minute))
	storeSegments(t, projectID, now.Add(-2*time.Minute), "checkout")
	from, to := now.Add(-time.Hour), now.Add(time.Hour)

	found, err := logs_core.GetLogCoreRepository().ExecuteQueryForProject(projectID, &logs_core.LogQueryRequestDTO{
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Limit: 50,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, found.Total)
	for _, item := range found.Logs {
		require.NotEqual(t, "view", item.Message)
	}
	counted, err := logs_core.GetLogCoreRepository().ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: from, To: to, Statements: []logs_core.ScopedSQLStatement{{SQL: "SELECT count(*) FROM logs"}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, counted[0].Rows[0][0])
}

func Test_DeleteAProjectsData_RemovesItsRUMEvents(t *testing.T) {
	projectID := uuid.New()
	storeRUM(t, projectID, time.Now().UTC())

	for _, repository := range logs_core.GetAllRepositories() {
		require.NoError(t, repository.DeleteLogsByProject(projectID))
	}

	require.Zero(t, rumRows(t, projectID))
}

// storeRUM writes one 1-row segment per time.
func storeRUM(t *testing.T, projectID uuid.UUID, times ...time.Time) {
	t.Helper()
	repo := logs_core.GetRUMRepository()
	t.Cleanup(func() { _ = repo.DeleteLogsByProject(projectID) })
	for _, at := range times {
		require.NoError(t, repo.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: {{
			ID: uuid.New(), ProjectID: projectID, Timestamp: at, Level: logs_core.LogLevelInfo, Message: "view",
			Fields: map[string]any{"scope_name": logs_core.RUMScope, "event_name": "rum.view"},
		}}}))
		require.NoError(t, repo.ForceFlush())
	}
}

func rumRows(t *testing.T, projectID uuid.UUID) int64 {
	t.Helper()
	stats, err := logs_core.GetRUMRepository().GetProjectLogStats(projectID)
	require.NoError(t, err)
	return stats.TotalLogs
}
