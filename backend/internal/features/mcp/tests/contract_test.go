package mcp_server_tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dashboards_models "obzly/internal/features/dashboards/models"
	metrics_core "obzly/internal/features/metrics/core"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_MCP_SavedQueries_ListAndRunAProjectsSQLPanelForMembersOnly(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("MCP saved "+uuid.NewString()[:8], owner, router)
	marker := "saved-" + uuid.NewString()[:8]
	storeLogs(t, project.ID, marker)
	var dashboard dashboards_models.Dashboard
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/projects/dashboards/"+project.ID.String(),
		"Bearer "+owner.Token, map[string]any{"title": "Payments", "tabs": []any{map[string]any{
			"title": "Main", "panels": []any{map[string]any{
				"id": "p1", "title": "Errors by level", "type": "table", "source": "logs_sql",
				"sql":     "SELECT level, count(*) AS n FROM logs GROUP BY level ORDER BY level",
				"gridPos": map[string]any{"x": 0, "y": 0, "w": 6, "h": 4},
			}},
		}}}, http.StatusOK, &dashboard)
	panelID := dashboard.Tabs[0].Panels[0].ID
	session := connect(t, server.URL, createToken(t, router, owner))

	listed := callText(t, session, "list_saved_queries", map[string]any{"project": project.ID.String()})
	var saved struct {
		SavedQueries []map[string]any `json:"savedQueries"`
	}
	require.NoError(t, json.Unmarshal([]byte(listed), &saved), listed)
	require.Len(t, saved.SavedQueries, 1)
	id := saved.SavedQueries[0]["id"].(string)
	assert.Equal(t, dashboard.ID.String()+":"+panelID, id)
	assert.Equal(t, "sql", saved.SavedQueries[0]["kind"])

	ran := callText(t, session, "run_saved_query", map[string]any{
		"project": project.ID.String(), "savedQueryId": id, "since": "1h",
	})
	assert.Contains(t, ran, `"columns":["level","n"]`)
	assert.Contains(t, ran, `"savedQuery"`)

	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)
	other := connect(t, server.URL, createToken(t, router, outsider))
	for name, args := range map[string]map[string]any{
		"list_saved_queries": {"project": project.ID.String()},
		"run_saved_query":    {"project": project.ID.String(), "savedQueryId": id},
	} {
		result, err := other.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(t, err)
		assert.True(t, result.IsError, name)
		assert.NotContains(t, text(result), "Errors by level", name)
	}
}

func Test_MCP_MetricLabels_ListsAMetricsLabelNames(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("MCP labels "+uuid.NewString()[:8], owner, router)
	samples := make([]*metrics_core.MetricSample, 0, 3)
	for i := range 3 {
		samples = append(samples, &metrics_core.MetricSample{ID: uuid.New(), ProjectID: project.ID,
			MetricName: "checkout_requests_total", Type: metrics_core.MetricTypeCounter, Value: 1,
			Labels:    map[string]string{fmt.Sprintf("label_%d", i): "x", "service_name": "checkout"},
			Timestamp: time.Now().UTC().Add(-time.Minute)})
	}
	require.NoError(t, metrics_core.GetMetricCoreRepository().StoreSamplesBatch(
		map[uuid.UUID][]*metrics_core.MetricSample{project.ID: samples}))
	require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())
	session := connect(t, server.URL, createToken(t, router, owner))

	listed := callText(t, session, "metric_labels", map[string]any{
		"project": project.Name, "metric": "checkout_requests_total", "limit": 2,
	})

	var labels struct {
		Labels     []string `json:"labels"`
		Total      int      `json:"total"`
		NextCursor string   `json:"nextCursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(listed), &labels), listed)
	assert.Len(t, labels.Labels, 2)
	assert.GreaterOrEqual(t, labels.Total, 4)
	assert.NotEmpty(t, labels.NextCursor)
}
