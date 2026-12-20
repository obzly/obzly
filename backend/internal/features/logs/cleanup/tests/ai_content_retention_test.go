package logs_cleanup_tests

import (
	"testing"
	"time"

	"obzly/internal/features/aicontent"
	logs_cleanup "obzly/internal/features/logs/cleanup"
	logs_core "obzly/internal/features/logs/core"
	logs_core_tests "obzly/internal/features/logs/core/tests"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_EnforceAIContentRetention_DeletesContentOlderThanProjectRetention(t *testing.T) {
	users_testing.CleanupPlans()
	test_utils.AcquireExclusiveGlobalQueue(t, "logs-pending-queue")

	router := projects_testing.CreateTestRouter(
		projects_controllers.GetProjectController(),
		projects_controllers.GetMembershipController(),
	)
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	uniqueID := uuid.New().String()[:8]
	project := projects_testing.CreateTestProject("AI Content Retention "+uniqueID, owner, router)
	_, err := aicontent.Save(project.ID, aicontent.SettingsRequest{
		CaptureContent: true, ContentSamplePercent: 100, ContentRetentionDays: 2, RedactContent: true,
	}, owner.UserID)
	require.NoError(t, err)

	repository := logs_core.GetAIContentRepository()
	now := time.Now().UTC()
	old := logs_core_tests.CreateTestLogEntriesWithUniqueFields(project.ID, now.AddDate(0, 0, -4),
		"gen_ai.content", map[string]any{"test_session": uniqueID, "kind": "old"})
	recent := logs_core_tests.CreateTestLogEntriesWithUniqueFields(project.ID, now.Add(-12*time.Hour),
		"gen_ai.content", map[string]any{"test_session": uniqueID, "kind": "recent"})
	logs_core_tests.StoreTestLogsAndFlush(t, repository, logs_core_tests.MergeLogEntries(old, recent))
	before := WaitForLogsToAppear(t, repository, project.ID, 2, 30000)
	require.Equal(t, int64(2), before.TotalLogs)

	require.NoError(t, logs_cleanup.GetLogCleanupBackgroundService().ExecuteAllTasksForTest())

	after := WaitForLogDeletion(t, repository, project.ID, 1, 30000)
	assert.Equal(t, int64(1), after.TotalLogs, "only content within the 2-day retention is kept")
}
