package alerting_test

import (
	"fmt"
	"net/http"
	"testing"

	"obzly/internal/features/alerting"
	logs_core "obzly/internal/features/logs/core"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
)

// A 15-second rule runs its filter on every evaluation: it stays within the
// limits a Logs search has.
func Test_CreateAlertRule_WithALogsFilterOverTheSearchLimits_Returns400(t *testing.T) {
	router := projects_testing.CreateTestRouter(projects_controllers.GetProjectController(), alerting.GetController())
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("Alert Filter Limits", owner.Token, router)
	url := "/api/v1/projects/" + project.ID.String() + "/alert-rules"

	for _, source := range []string{alerting.SourceLogs, alerting.SourceLogPatterns} {
		response := test_utils.MakePostRequest(t, router, url, "Bearer "+owner.Token, alerting.RuleRequest{
			Name: "Heavy " + source, Source: source, Comparison: ">", IntervalSeconds: 15,
			Query: alerting.RuleQuery{Logs: containsGroups(3, 20)},
		}, http.StatusBadRequest)
		assert.Contains(t, string(response.Body), "more than 50", source)
	}

	test_utils.MakePostRequest(t, router, url, "Bearer "+owner.Token, alerting.RuleRequest{
		Name: "Within", Source: alerting.SourceLogs, Comparison: ">",
		Query: alerting.RuleQuery{Logs: containsGroups(2, 20)},
	}, http.StatusOK)
}

// containsGroups is an OR of groups, each an OR of perGroup contains conditions.
func containsGroups(groups, perGroup int) *logs_core.QueryNode {
	or := func(children []logs_core.QueryNode) logs_core.QueryNode {
		return logs_core.QueryNode{Type: logs_core.QueryNodeTypeLogical,
			Logic: &logs_core.LogicalNode{Operator: logs_core.LogicalOperatorOr, Children: children}}
	}
	outer := make([]logs_core.QueryNode, groups)
	for g := range outer {
		inner := make([]logs_core.QueryNode, perGroup)
		for i := range inner {
			inner[i] = logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
				Field: "message", Operator: logs_core.ConditionOperatorContains, Value: fmt.Sprintf("needle-%d-%d", g, i),
			}}
		}
		outer[g] = or(inner)
	}
	root := or(outer)
	return &root
}
