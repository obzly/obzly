package logs_cleanup

import (
	"fmt"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The count quota used to search the project's whole history for a cutoff
// every 5 s, and deleted nothing when no segment ended before it. It now
// deletes the oldest whole segments until the project is at or under quota.
func Test_EnforceProjectQuotas_OverCountQuota_DeletesOldestSegmentsDownToTheQuota(t *testing.T) {
	projectID := uuid.New()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Millisecond)
	storeSegments(t, projectID, base, "checkout", "billing", "search")
	project := &projects_models.Project{ID: projectID, IsRateLimitingEnabled: true, MaxLogsAmount: 3}

	require.NoError(t, GetLogCleanupBackgroundService().enforceProjectQuotas(projectID, project))

	stats, err := logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
	require.NoError(t, err)
	require.EqualValues(t, 2, stats.TotalLogs, "the two oldest 2-row segments cover the 3 rows over")
	require.WithinDuration(t, base.Add(2*time.Hour), stats.OldestLogTime, time.Second, "the newest segment stays")
	require.Equal(t, []string{"search"}, indexedServices(t, projectID),
		"sources only the deleted segments had are forgotten")
}

func Test_EnforceProjectQuotas_UnderQuota_DeletesNothing(t *testing.T) {
	projectID := uuid.New()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Millisecond)
	storeSegments(t, projectID, base, "checkout", "billing")
	project := &projects_models.Project{ID: projectID, IsRateLimitingEnabled: true, MaxLogsAmount: 4, MaxLogsSizeMB: 100}

	require.NoError(t, GetLogCleanupBackgroundService().enforceProjectQuotas(projectID, project))

	stats, err := logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
	require.NoError(t, err)
	require.EqualValues(t, 4, stats.TotalLogs)
}

func Test_EnforceProjectQuotas_RateLimitingOff_DeletesNothing(t *testing.T) {
	projectID := uuid.New()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Millisecond)
	storeSegments(t, projectID, base, "checkout", "billing")
	project := &projects_models.Project{ID: projectID, IsRateLimitingEnabled: false, MaxLogsAmount: 1}

	require.NoError(t, GetLogCleanupBackgroundService().enforceProjectQuotas(projectID, project))

	stats, err := logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
	require.NoError(t, err)
	require.EqualValues(t, 4, stats.TotalLogs)
}

// storeSegments writes one 2-row segment per service, an hour apart.
func storeSegments(t *testing.T, projectID uuid.UUID, base time.Time, services ...string) {
	t.Helper()
	repo := logs_core.GetLogCoreRepository()
	t.Cleanup(func() { _ = repo.DeleteLogsByProject(projectID) })
	for i, service := range services {
		at := base.Add(time.Duration(i) * time.Hour)
		var entries []*logs_core.LogItem
		for j := range 2 {
			entries = append(entries, &logs_core.LogItem{
				ID:        uuid.New(),
				ProjectID: projectID,
				Timestamp: at.Add(time.Duration(j) * time.Second),
				Level:     logs_core.LogLevelInfo,
				Message:   fmt.Sprintf("quota test %d", j),
				Fields:    map[string]any{"service_name": service},
			})
		}
		require.NoError(t, repo.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: entries}))
		require.NoError(t, repo.ForceFlush())
	}
}

func indexedServices(t *testing.T, projectID uuid.UUID) []string {
	t.Helper()
	var services []string
	require.NoError(t, storage.GetDb().Raw(`SELECT attributes->>'service_name' FROM log_source_index
		WHERE project_id = ? ORDER BY 1`, projectID).Scan(&services).Error)
	return services
}
