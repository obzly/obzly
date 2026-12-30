package dashboards_controllers_tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_CreateDashboard_LogFieldVariable_IsCheckedAndKept(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("Log Field Variable", owner.Token, router)
	url := fmt.Sprintf("/api/v1/projects/dashboards/%s", project.ID)
	variable := dashboards_models.Variable{Key: "webacl", Label: "Web ACL",
		Source: dashboards_models.VariableSourceLogField, LogFieldName: " webaclId ", LogServiceName: "aws-waf-eu "}

	var created dashboards_models.Dashboard
	test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token,
		dashboards_dto.CreateDashboardRequestDTO{Title: "AWS WAF", Variables: []dashboards_models.Variable{variable}},
		http.StatusOK, &created)
	require.Len(t, created.Variables, 1)
	assert.Equal(t, "webaclId", created.Variables[0].LogFieldName)
	assert.Equal(t, "aws-waf-eu", created.Variables[0].LogServiceName)

	variable.LogFieldName = " "
	response := test_utils.MakePostRequest(t, router, url, "Bearer "+owner.Token,
		dashboards_dto.CreateDashboardRequestDTO{Title: "AWS WAF", Variables: []dashboards_models.Variable{variable}},
		http.StatusBadRequest)
	assert.Contains(t, string(response.Body), "logFieldName is required")
}

func Test_ImportDashboard_ObzlyFormat_KeepsALogFieldVariable(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("Import Log Field", owner.Token, router)
	filter := &logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
		Field: "webaclId", Operator: logs_core.ConditionOperatorEquals, Value: "${webacl}"}}
	export, err := json.Marshal(map[string]any{
		"obzlyDashboard": 1, "title": "AWS WAF - aws-waf-eu",
		"tabs": []dashboards_models.Tab{{Title: "Overview", Panels: dashboards_models.Panels{
			{Title: "Requests", Type: dashboards_models.PanelTypeStat, Query: filter}}}},
		"variables": []map[string]any{{"key": "webacl", "label": "Web ACL", "source": "logField",
			"logFieldName": "webaclId", "logServiceName": "aws-waf-eu"}},
	})
	require.NoError(t, err)

	var imported dashboards_dto.ImportDashboardResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router,
		fmt.Sprintf("/api/v1/projects/dashboards/%s/import", project.ID), "Bearer "+owner.Token,
		dashboards_dto.ImportDashboardRequestDTO{Format: "obzly", JSON: string(export)}, http.StatusOK, &imported)

	assert.Empty(t, imported.Warnings)
	assert.Equal(t, dashboards_models.Variables{{Key: "webacl", Label: "Web ACL",
		Source: dashboards_models.VariableSourceLogField, LogFieldName: "webaclId", LogServiceName: "aws-waf-eu"}},
		imported.Dashboard.Variables)
	assert.Equal(t, "${webacl}", imported.Dashboard.Tabs[0].Panels[0].Query.Condition.Value)
}

// An older control plane sends the token as it is saved. It means "all" only
// when it is a variable of the panel's own dashboard.
func Test_ExecutePanelQuery_SavedPanelWithAnUnsetVariable_ReadsAllLogs(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner, project, _ := SetUpProjectWithLogs(t, router, "Unset Variable")
	url := fmt.Sprintf("/api/v1/projects/dashboards/%s", project.ID)
	level := func(value string) *logs_core.QueryNode {
		return &logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
			Field: "level", Operator: logs_core.ConditionOperatorEquals, Value: value}}
	}
	panels := dashboards_models.Panels{
		{ID: "stat", Title: "Logs", Type: dashboards_models.PanelTypeStat, Query: level("${lvl}")},
		{ID: "sql", Title: "Logs", Type: dashboards_models.PanelTypeStat, Source: dashboards_models.PanelSourceLogsSQL,
			SQL: "SELECT count(*) AS lines FROM logs", Query: level("${lvl}")},
	}
	var created dashboards_models.Dashboard
	test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token, dashboards_dto.CreateDashboardRequestDTO{
		Title: "Levels", Tabs: []dashboards_models.Tab{{Title: "One", Panels: panels}},
		Variables: []dashboards_models.Variable{{Key: "lvl", Source: dashboards_models.VariableSourceLogField, LogFieldName: "level"}},
	}, http.StatusOK, &created)

	viewer := users_testing.CreateTestUser(users_enums.UserRoleMember)
	projects_testing.AddMemberToProject(project, viewer, users_enums.ProjectRoleViewer, owner.Token, router)
	run := func(panel dashboards_models.Panel) dashboards_dto.PanelQueryResponseDTO {
		var response dashboards_dto.PanelQueryResponseDTO
		test_utils.MakePostRequestAndUnmarshal(t, router, url+"/query", "Bearer "+viewer.Token,
			dashboards_dto.PanelQueryRequestDTO{Panel: panel, TimeRange: timeRangeCoveringNow()}, http.StatusOK, &response)
		return response
	}
	count := func(response dashboards_dto.PanelQueryResponseDTO) (total float64) {
		for _, bucket := range response.Buckets {
			total += bucket.Value
		}
		return total
	}
	assert.Equal(t, float64(5), count(run(panels[0])))
	assert.Equal(t, [][]any{{float64(5)}}, run(panels[1]).Table.Rows)

	picked := panels[0]
	picked.Query = level("error")
	assert.Equal(t, float64(2), count(run(picked)))

	other := panels[0]
	other.Query = level("${HOME}")
	assert.Equal(t, float64(0), count(run(other)), "not a variable of this dashboard")
	unsaved := panels[0]
	unsaved.ID = "another-panel"
	assert.Equal(t, float64(0), count(run(unsaved)))

	// What the dropdown asks for, by someone who can only read.
	values := dashboards_models.Panel{ID: "variable-lvl", Type: dashboards_models.PanelTypeRankedList,
		GroupField: "level", Limit: 500}
	assert.Equal(t, float64(5), count(run(values)))

	// Postgres can't look for this id: its error stays in the server's log.
	broken := panels[0]
	broken.ID = "\x00"
	refused := test_utils.MakePostRequest(t, router, url+"/query", "Bearer "+viewer.Token,
		dashboards_dto.PanelQueryRequestDTO{Panel: broken, TimeRange: timeRangeCoveringNow()}, http.StatusInternalServerError)
	assert.NotContains(t, string(refused.Body), "SQLSTATE")
}
