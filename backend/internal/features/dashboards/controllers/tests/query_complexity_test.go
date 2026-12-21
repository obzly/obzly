package dashboards_controllers_tests

import (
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
)

func Test_CreateDashboard_WithAPanelFilterOverTheSearchLimits_Returns400(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("Panel Filter Limits", owner.Token, router)
	url := fmt.Sprintf("/api/v1/projects/dashboards/%s", project.ID.String())

	for name, filter := range map[string]*logs_core.QueryNode{
		"too many conditions": nestedContains(60, 15),
		"too wide":            orOfContains(21),
		"too deep":            deepNot(12),
	} {
		response := test_utils.MakePostRequest(t, router, url, "Bearer "+owner.Token,
			dashboards_dto.CreateDashboardRequestDTO{Title: "Heavy " + name, Tabs: []dashboards_models.Tab{{
				ID: "tab", Title: "Default", Panels: []dashboards_models.Panel{{
					ID: "p", Title: "Heavy", Type: dashboards_models.PanelTypeStat, Query: filter,
				}},
			}}},
			http.StatusBadRequest)
		assert.Contains(t, string(response.Body), "filter", name)
	}

	test_utils.MakePostRequest(t, router, url, "Bearer "+owner.Token,
		dashboards_dto.CreateDashboardRequestDTO{Title: "Within", Tabs: []dashboards_models.Tab{{
			ID: "tab", Title: "Default", Panels: []dashboards_models.Panel{{
				ID: "p", Title: "Fine", Type: dashboards_models.PanelTypeStat, Query: orOfContains(20),
			}},
		}}},
		http.StatusOK)
}

// An unsaved panel (a preview) reaches storage, which refuses a filter far
// past the limits instead of scanning with it.
func Test_ExecutePanelQuery_WithAHugeFilter_Returns400(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner, project, _ := SetUpProjectWithLogs(t, router, "Panel Huge Filter")
	url := fmt.Sprintf("/api/v1/projects/dashboards/%s/query", project.ID.String())

	for _, panel := range []dashboards_models.Panel{
		{Type: dashboards_models.PanelTypeStat, Query: nestedContains(5000, 50)},
		{
			Type: dashboards_models.PanelTypeTable, Source: dashboards_models.PanelSourceLogsSQL,
			SQL: "SELECT count(*) FROM logs", Query: nestedContains(5000, 50),
		},
	} {
		response := test_utils.MakePostRequest(t, router, url, "Bearer "+owner.Token,
			dashboards_dto.PanelQueryRequestDTO{Panel: panel, TimeRange: timeRangeCoveringNow()},
			http.StatusBadRequest)
		assert.Contains(t, string(response.Body), "the filter has more than", string(panel.Source))
	}
}

func orOfContains(count int) *logs_core.QueryNode {
	children := make([]logs_core.QueryNode, count)
	for i := range children {
		children[i] = logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
			Field: "message", Operator: logs_core.ConditionOperatorContains, Value: fmt.Sprintf("needle-%d", i),
		}}
	}
	return &logs_core.QueryNode{
		Type:  logs_core.QueryNodeTypeLogical,
		Logic: &logs_core.LogicalNode{Operator: logs_core.LogicalOperatorOr, Children: children},
	}
}

// nestedContains is count contains conditions in OR groups of perGroup, all
// under one OR: wide enough for the save limit's group size to not decide.
func nestedContains(count, perGroup int) *logs_core.QueryNode {
	var groups []logs_core.QueryNode
	for count > 0 {
		n := min(perGroup, count)
		groups = append(groups, *orOfContains(n))
		count -= n
	}
	return &logs_core.QueryNode{
		Type:  logs_core.QueryNodeTypeLogical,
		Logic: &logs_core.LogicalNode{Operator: logs_core.LogicalOperatorOr, Children: groups},
	}
}

func deepNot(depth int) *logs_core.QueryNode {
	node := *orOfContains(1)
	for range depth {
		node = logs_core.QueryNode{
			Type:  logs_core.QueryNodeTypeLogical,
			Logic: &logs_core.LogicalNode{Operator: logs_core.LogicalOperatorNot, Children: []logs_core.QueryNode{node}},
		}
	}
	return &node
}
