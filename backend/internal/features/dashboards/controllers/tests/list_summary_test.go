package dashboards_controllers_tests

import (
	"fmt"
	"net/http"
	"testing"

	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// view=summary lists dashboards without their panels (GET one for them);
// without it the list stays whole, for older callers.
func Test_ListDashboards_SummaryView_LeavesPanelsOut(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("List summaries", owner.Token, router)
	base := fmt.Sprintf("/api/v1/projects/dashboards/%s", project.ID)
	for i := range 3 {
		panels := make([]dashboards_models.Panel, 20)
		for j := range panels {
			panels[j] = dashboards_models.Panel{ID: fmt.Sprintf("p%d", j), Title: fmt.Sprintf("Panel %d", j),
				Type: dashboards_models.PanelTypeLine, Source: dashboards_models.PanelSourceMetrics,
				PromQuery: `sum by (service_name) (rate(http_server_request_duration_seconds_count[5m]))`,
				GridPos:   dashboards_models.GridPos{X: 0, Y: j * 4, W: 12, H: 4}}
		}
		test_utils.MakePostRequest(t, router, base, "Bearer "+owner.Token, dashboards_dto.CreateDashboardRequestDTO{
			Title: fmt.Sprintf("Dashboard %d", i),
			Tabs:  []dashboards_models.Tab{{ID: "t1", Title: "Main", Panels: panels}},
		}, http.StatusOK)
	}

	whole := test_utils.MakeGetRequest(t, router, base, "Bearer "+owner.Token, http.StatusOK)
	summary := test_utils.MakeGetRequest(t, router, base+"?view=summary", "Bearer "+owner.Token, http.StatusOK)
	t.Logf("list of 3 dashboards x 20 panels: %d bytes whole, %d bytes summary", len(whole.Body), len(summary.Body))

	var summaries dashboards_dto.ListDashboardSummariesResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, base+"?view=summary", "Bearer "+owner.Token, http.StatusOK,
		&summaries)
	require.Len(t, summaries.Dashboards, 3)
	assert.Equal(t, "Dashboard 0", summaries.Dashboards[0].Title)
	assert.NotContains(t, string(summary.Body), `"tabs"`)
	assert.Less(t, len(summary.Body)*5, len(whole.Body))
	var full dashboards_dto.ListDashboardsResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, base, "Bearer "+owner.Token, http.StatusOK, &full)
	require.Len(t, full.Dashboards, 3)
	assert.Len(t, full.Dashboards[0].Tabs[0].Panels, 20, "the whole list is unchanged")

	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)
	test_utils.MakeGetRequest(t, router, base+"?view=summary", "Bearer "+outsider.Token, http.StatusForbidden)
}
