package audit_logs

import (
	"net/http"
	"testing"

	user_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_GetMCPUsage_OwnCalls_SumsOutcomesDurationsAndBreakdowns(t *testing.T) {
	users_testing.CleanupPlans()
	actor := users_testing.CreateTestUser(user_enums.UserRoleMember)
	router := createRouter()
	client := "client-" + uuid.NewString()[:8]
	token := uuid.New()
	service := GetAuditLogService()
	service.WriteMCPActivity("MCP tool search_logs", actor.UserID, &token, MCPCallDetails{
		Kind: "tool", Name: "search_logs", Project: "shop", Site: "eu-1", Outcome: "ok", Bytes: 100,
		DurationMs: 200, Client: client,
	})
	service.WriteMCPActivity("MCP tool search_logs", actor.UserID, &token, MCPCallDetails{
		Kind: "tool", Name: "search_logs", Project: "shop", Site: "eu-1", Outcome: "failed", DurationMs: 20000,
		Client: client, Failure: "timeout",
	})
	service.WriteMCPActivity("MCP tool list_projects", actor.UserID, &token, MCPCallDetails{
		Kind: "tool", Name: "list_projects", Outcome: "refused", Client: client, Failure: "refused",
	})
	// An entry from before v1.3.4: no duration, client or failure.
	service.WriteMCPActivity("MCP tool whoami", actor.UserID, &token, MCPCallDetails{
		Kind: "tool", Name: "whoami", Outcome: "failed", Status: 502,
	})

	var usage MCPUsageResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/audit-logs/mcp-usage", "Bearer "+actor.Token,
		http.StatusOK, &usage)

	assert.False(t, usage.All)
	assert.EqualValues(t, 4, usage.Summary.Calls)
	assert.EqualValues(t, 1, usage.Summary.Users)
	assert.EqualValues(t, 1, usage.Summary.Tokens)
	assert.EqualValues(t, 2, usage.Summary.Failed)
	assert.EqualValues(t, 1, usage.Summary.Refused)
	assert.EqualValues(t, 100, usage.Summary.Bytes)
	assert.InDelta(t, 10100, usage.Summary.P50Ms, 0.1, "only entries with a duration count")
	require.NotEmpty(t, usage.Tools)
	assert.Equal(t, "search_logs", usage.Tools[0].Key)
	assert.EqualValues(t, 2, usage.Tools[0].Calls)
	assert.EqualValues(t, 1, usage.Tools[0].Failed)
	require.Len(t, usage.Clients, 1)
	assert.Equal(t, client, usage.Clients[0].Key)
	assert.EqualValues(t, 3, usage.Clients[0].Calls)
	require.Len(t, usage.Projects, 1)
	assert.Equal(t, "eu-1 / shop", usage.Projects[0].Key)
	failures := map[string]int64{}
	for _, row := range usage.Failures {
		failures[row.Key] = row.Calls
	}
	assert.Equal(t, map[string]int64{"timeout": 1, "refused": 1, "failed": 1}, failures)
	require.NotEmpty(t, usage.Timeseries)
	assert.EqualValues(t, 86400, usage.BucketSeconds, "the default 7 days go by day")
}

func Test_GetMCPUsage_EveryonesCalls_OnlyForAdministrators(t *testing.T) {
	users_testing.CleanupPlans()
	admin := users_testing.CreateTestUser(user_enums.UserRoleAdmin)
	member := users_testing.CreateTestUser(user_enums.UserRoleMember)
	router := createRouter()
	client := "client-" + uuid.NewString()[:8]
	GetAuditLogService().WriteMCPActivity("MCP tool search_logs", member.UserID, nil, MCPCallDetails{
		Kind: "tool", Name: "search_logs", Outcome: "ok", Client: client,
	})

	test_utils.MakeGetRequest(t, router, "/api/v1/audit-logs/mcp-usage?all=true", "Bearer "+member.Token,
		http.StatusForbidden)

	var usage MCPUsageResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/audit-logs/mcp-usage?all=true",
		"Bearer "+admin.Token, http.StatusOK, &usage)
	assert.True(t, usage.All)
	clients := []string{}
	for _, row := range usage.Clients {
		clients = append(clients, row.Key)
	}
	assert.Contains(t, clients, client)

	var own MCPUsageResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/audit-logs/mcp-usage", "Bearer "+admin.Token,
		http.StatusOK, &own)
	assert.Zero(t, own.Summary.Calls, "an administrator's own view leaves other users out")
}

func Test_GetMCPUsage_RangeOverLimit_ReturnsBadRequest(t *testing.T) {
	member := users_testing.CreateTestUser(user_enums.UserRoleMember)
	router := createRouter()

	test_utils.MakeGetRequest(t, router,
		"/api/v1/audit-logs/mcp-usage?from=2026-01-01T00:00:00Z&to=2026-12-01T00:00:00Z", "Bearer "+member.Token,
		http.StatusBadRequest)
}
