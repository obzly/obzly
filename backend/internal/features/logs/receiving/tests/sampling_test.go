package logs_receiving_tests

import (
	"net/http"
	"testing"

	"obzly/internal/features/ingestion"
	logs_core "obzly/internal/features/logs/core"
	logs_receiving "obzly/internal/features/logs/receiving"
	projects_models "obzly/internal/features/projects/models"
	projects_services "obzly/internal/features/projects/services"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	users_testing "obzly/internal/features/users/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func setLogRules(t *testing.T, projectID uuid.UUID, rules projects_models.LogSampleRules) *users_models.User {
	t.Helper()
	admin := &users_models.User{
		ID:   users_testing.CreateTestUser(users_enums.UserRoleAdmin).UserID,
		Role: users_enums.UserRoleAdmin,
	}
	_, err := projects_services.GetRetentionPolicyService().SetRetentionPolicies(projectID,
		[]projects_models.RetentionPolicy{
			{Signal: projects_models.SignalLogs, SampleRate: 1, SampleRules: rules},
		}, admin)
	require.NoError(t, err)
	return admin
}

func logItems(n int, level logs_core.LogLevel, uniqueID string) []logs_receiving.LogItemRequestDTO {
	items := CreateValidLogItems(n, uniqueID)
	for i := range items {
		items[i].Level = level
	}
	return items
}

// Lines a rule drops took the project's whole limit, so its errors were
// refused although nothing was stored.
func Test_SubmitLogs_WhenARuleDropsTheNoise_TheRateLimitIsLeftForTheRest(t *testing.T) {
	testData := setupRateLimitTest("Sampled rate limit", 2) // burst 10
	setLogRules(t, testData.Project.ID, projects_models.LogSampleRules{{Level: "debug", Rate: 0}})
	submit := func(items []logs_receiving.LogItemRequestDTO) int {
		return makeRateLimitTestRequest(t, testData.Router, testData.Project.ID,
			&logs_receiving.SubmitLogsRequestDTO{Logs: items}).StatusCode
	}

	require.Equal(t, http.StatusAccepted, submit(logItems(10, "debug", testData.UniqueID)))
	require.Equal(t, http.StatusAccepted, submit(logItems(2, "error", testData.UniqueID)))
	// Refused by neither check: 30 dropped lines take 3 of the limit.
	require.Equal(t, http.StatusAccepted, submit(logItems(30, "debug", testData.UniqueID)))

	require.Equal(t, http.StatusTooManyRequests, submit(logItems(9, "error", testData.UniqueID)), "kept lines still do")
}

func Test_SubmitLogs_WithSamplingRules_SettingsSayWhatEachRemoved(t *testing.T) {
	testData := setupRateLimitTest("Sampling counts", 0)
	rules := projects_models.LogSampleRules{{Level: "debug", Rate: 0}, {Service: "web", Rate: 0.5}}
	admin := setLogRules(t, testData.Project.ID, rules)
	statsOf := func() []projects_models.LogSampleStats {
		policies, err := projects_services.GetRetentionPolicyService().GetRetentionPolicies(testData.Project.ID, admin)
		require.NoError(t, err)
		return policies[0].SampleStats
	}
	require.Empty(t, statsOf())

	for range 2 { // two flushes of the same hour add up
		require.Equal(t, http.StatusAccepted, makeRateLimitTestRequest(t, testData.Router, testData.Project.ID,
			&logs_receiving.SubmitLogsRequestDTO{Logs: append(logItems(7, "debug", testData.UniqueID),
				logItems(3, "info", testData.UniqueID)...)}).StatusCode)
		require.NoError(t, ingestion.GetTracker().Flush(t.Context()))
	}

	stats := statsOf()
	require.Len(t, stats, 1, "a rule that matched nothing has no counts")
	require.Equal(t, "debug", stats[0].Level)
	require.EqualValues(t, 14, stats[0].Matched)
	require.EqualValues(t, 14, stats[0].Removed)
	require.False(t, stats[0].LastMatchedAt.IsZero())

	// Another rate is still the rule for the same lines; other lines are not.
	rules[0].Rate = 0.1
	setLogRules(t, testData.Project.ID, rules)
	require.Len(t, statsOf(), 1)
	rules[0].Level = "info"
	setLogRules(t, testData.Project.ID, rules)
	require.Empty(t, statsOf())
}
