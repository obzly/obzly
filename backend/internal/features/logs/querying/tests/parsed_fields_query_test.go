package logs_querying_tests

import (
	"net/http"
	"testing"

	logs_core "obzly/internal/features/logs/core"
	logs_receiving "obzly/internal/features/logs/receiving"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ExecuteQuery_ProjectParsingMessages_FiltersOnFieldsFromJSONAndKVMessages(t *testing.T) {
	router := CreateLogQueryTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	uniqueID := uuid.NewString()
	off := false
	project := projects_testing.CreateTestProjectWithConfiguration("Parsed fields "+uniqueID[:8], owner, router,
		&projects_testing.ProjectConfigurationDTO{
			IsRateLimitingEnabled: &off, ParseJSONMessages: true, ParseKVMessages: true,
		})
	purchaseID := "5f2b9c0e8a1d4e7f9b3c2a10"
	SubmitLogsAndProcess(t, router, project.ID, []logs_receiving.LogItemRequestDTO{
		{
			Level:   logs_core.LogLevelInfo,
			Message: "Routing done purchaseId=" + purchaseID + ", rule=EU-cards mid=MID-204",
			Fields:  map[string]any{"test_id": uniqueID},
		},
		{
			Level:   logs_core.LogLevelInfo,
			Message: `{"message":"routing decision","purchaseId":"` + purchaseID + `","selectedMid":"MID-204"}`,
			Fields:  map[string]any{"test_id": uniqueID},
		},
		{
			Level:   "gold",
			Message: "tier level=GOLD for merchant",
			Fields:  map[string]any{"test_id": uniqueID},
		},
	})
	WaitForLogsToBeIndexed(t, router, project.ID, 3, uniqueID, "Bearer "+owner.Token)

	byPurchase := ExecuteTestQuery(t, router, project.ID,
		BuildSimpleConditionQuery("purchaseId", "equals", purchaseID), owner.Token, http.StatusOK)
	assert.Len(t, byPurchase.Logs, 2, "the key=value line and the JSON line")

	byMid := ExecuteTestQuery(t, router, project.ID,
		BuildSimpleConditionQuery("selectedMid", "equals", "MID-204"), owner.Token, http.StatusOK)
	assert.Len(t, byMid.Logs, 1)

	kept := ExecuteTestQuery(t, router, project.ID,
		BuildSimpleConditionQuery(logs_receiving.FieldOriginalLevel, "equals", "gold"), owner.Token, http.StatusOK)
	require.Len(t, kept.Logs, 1, "the log with an unknown level is kept")
	assert.Equal(t, string(logs_core.LogLevelInfo), kept.Logs[0].Level)
}

func Test_ExecuteQuery_ProjectParsingJSON_LogWithoutLevelTakesTheMessagesLevel(t *testing.T) {
	router := CreateLogQueryTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	uniqueID := uuid.NewString()
	off := false
	project := projects_testing.CreateTestProjectWithConfiguration("JSON level "+uniqueID[:8], owner, router,
		&projects_testing.ProjectConfigurationDTO{IsRateLimitingEnabled: &off, ParseJSONMessages: true})
	SubmitLogsAndProcess(t, router, project.ID, []logs_receiving.LogItemRequestDTO{
		{
			Message: `{"level":"DEBUG","logger":"web.Dispatcher","message":"Completed 401 UNAUTHORIZED"}`,
			Fields:  map[string]any{"test_id": uniqueID},
		},
		{
			Level:   logs_core.LogLevelWarn,
			Message: `{"level":"DEBUG","message":"the sender's level wins"}`,
			Fields:  map[string]any{"test_id": uniqueID},
		},
	})
	WaitForLogsToBeIndexed(t, router, project.ID, 2, uniqueID, "Bearer "+owner.Token)

	byLogger := ExecuteTestQuery(t, router, project.ID,
		BuildSimpleConditionQuery("logger", "equals", "web.Dispatcher"), owner.Token, http.StatusOK)
	require.Len(t, byLogger.Logs, 1)
	assert.Equal(t, string(logs_core.LogLevelDebug), byLogger.Logs[0].Level)

	byTest := ExecuteTestQuery(t, router, project.ID,
		BuildSimpleConditionQuery("test_id", "equals", uniqueID), owner.Token, http.StatusOK)
	levels := []string{}
	for _, log := range byTest.Logs {
		levels = append(levels, log.Level)
	}
	assert.ElementsMatch(t, []string{"debug", "warn"}, levels)
}
