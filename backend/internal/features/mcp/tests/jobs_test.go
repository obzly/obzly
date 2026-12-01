package mcp_server_tests

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_MCP_SearchLogs_MaxRows_KeepsRowsToPageAndQueryWithSQL(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("Kept "+uuid.NewString()[:8], owner, router)
	now := time.Now().UTC()
	items := make([]*logs_core.LogItem, 120)
	for i := range items {
		level := logs_core.LogLevelInfo
		if i < 30 {
			level = logs_core.LogLevelError
		}
		items[i] = &logs_core.LogItem{ID: uuid.New(), ProjectID: project.ID, Level: level,
			Timestamp: now.Add(-time.Duration(i) * time.Second), Message: "checkout step",
			Fields: map[string]any{"service_name": "checkout"}}
	}
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{project.ID: items}))
	require.NoError(t, repository.ForceFlush())
	session := connect(t, server.URL, createToken(t, router, owner))

	type page struct {
		Status     string           `json:"status"`
		QueryID    string           `json:"queryId"`
		RowsKept   int              `json:"rowsKept"`
		Logs       []map[string]any `json:"logs"`
		NextCursor string           `json:"nextCursor"`
		Window     struct{ From, To string }
	}
	args := map[string]any{"project": project.ID.String(), "limit": 50, "maxRows": 120, "since": "1h"}
	var first page
	require.NoError(t, json.Unmarshal([]byte(callText(t, session, "search_logs", args)), &first))
	require.Equal(t, "done", first.Status)
	assert.Equal(t, 120, first.RowsKept)
	require.NotEmpty(t, first.QueryID)

	seen := map[any]bool{}
	current := first
	for range 10 {
		for _, log := range current.Logs {
			assert.False(t, seen[log["id"]], "log %v returned twice", log["id"])
			seen[log["id"]] = true
		}
		if current.NextCursor == "" {
			break
		}
		next := map[string]any{"project": project.ID.String(), "limit": 50, "maxRows": 120,
			"from": first.Window.From, "to": first.Window.To, "cursor": current.NextCursor}
		current = page{}
		require.NoError(t, json.Unmarshal([]byte(callText(t, session, "search_logs", next)), &current))
	}
	assert.Len(t, seen, 120)

	var counted struct {
		Rows [][]any `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(callText(t, session, "query_result_sql", map[string]any{
		"queryId": first.QueryID, "sql": "SELECT level, count(*) AS n FROM result GROUP BY level ORDER BY level",
	})), &counted))
	require.Len(t, counted.Rows, 2)
	assert.Equal(t, []any{"error", float64(30)}, counted.Rows[0])
	assert.Equal(t, []any{"info", float64(90)}, counted.Rows[1])

	cancelled := callText(t, session, "cancel_query", map[string]any{"queryId": first.QueryID})
	assert.Contains(t, cancelled, `"cancelled"`)
	assert.Contains(t, callError(t, session, "query_result_sql", map[string]any{
		"queryId": first.QueryID, "sql": "SELECT count(*) FROM result",
	}), "finished")
}

func Test_MCP_QueryLogsSQL_ReturnsRowsAndAQueryIDForMore(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("SQL "+uuid.NewString()[:8], owner, router)
	now := time.Now().UTC()
	items := make([]*logs_core.LogItem, 300)
	for i := range items {
		items[i] = &logs_core.LogItem{ID: uuid.New(), ProjectID: project.ID, Level: logs_core.LogLevelInfo,
			Timestamp: now.Add(-time.Duration(i) * time.Second), Message: "line"}
	}
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{project.ID: items}))
	require.NoError(t, repository.ForceFlush())
	session := connect(t, server.URL, createToken(t, router, owner))

	var result struct {
		Status     string  `json:"status"`
		QueryID    string  `json:"queryId"`
		RowCount   int     `json:"rowCount"`
		Rows       [][]any `json:"rows"`
		NextCursor string  `json:"nextCursor"`
	}
	text := callText(t, session, "query_logs_sql", map[string]any{
		"project": project.ID.String(), "since": "1h", "sql": "SELECT timestamp FROM logs ORDER BY timestamp DESC",
	})
	require.NoError(t, json.Unmarshal([]byte(text), &result), text)
	assert.Equal(t, "done", result.Status)
	assert.Equal(t, 300, result.RowCount)
	assert.Len(t, result.Rows, 200)
	require.NotEmpty(t, result.NextCursor)

	var rest struct {
		Rows       [][]any `json:"rows"`
		NextCursor string  `json:"nextCursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(callText(t, session, "get_query_result", map[string]any{
		"queryId": result.QueryID, "cursor": result.NextCursor, "limit": 200,
	})), &rest))
	assert.Len(t, rest.Rows, 100)
	assert.Empty(t, rest.NextCursor)
}
