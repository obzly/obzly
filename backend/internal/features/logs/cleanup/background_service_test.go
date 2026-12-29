package logs_cleanup

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_models "obzly/internal/features/projects/models"
	projects_services "obzly/internal/features/projects/services"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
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

// It said "Retention cleanup completed" every minute for any project with a
// retention setting: half of a Site's log.
func Test_EnforceAllProjectsRetention_NothingDeleted_LogsNothing(t *testing.T) {
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	router := projects_testing.CreateTestRouter(projects_controllers.GetProjectController())
	project := projects_testing.CreateTestProjectWithoutPlan("Retention "+uuid.NewString()[:8], owner, router)
	projects_testing.UpdateProject(
		project, &projects_models.Project{Name: project.Name, MaxLogsLifeDays: 7}, owner.Token, router)
	storeSegments(t, project.ID, time.Now().UTC().Add(-time.Hour), "checkout")
	var out bytes.Buffer
	service := &LogCleanupBackgroundService{
		projectService: projects_services.GetProjectService(),
		logger:         slog.New(slog.NewTextHandler(&out, nil)),
	}

	require.NoError(t, service.enforceAllProjectsRetention())

	// Other packages' tests share the database, so a pass may find their old
	// segments: then it names how many went.
	if strings.Contains(out.String(), "Retention cleanup completed") {
		require.Regexp(t, `segmentsDeleted=[1-9]`, out.String())
	}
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
