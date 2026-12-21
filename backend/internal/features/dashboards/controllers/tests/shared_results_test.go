package dashboards_controllers_tests

import (
	"fmt"
	"net/http"
	"testing"

	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	logs_querying_tests "obzly/internal/features/logs/querying/tests"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A SQL panel asked for again within its window's step (another viewer,
// another replica) gets the result already computed: lines that arrived in
// between show at the next step. A user without access still gets a 403.
func Test_ExecutePanelQuery_SQLPanelAskedAgainWithinItsStep_GetsTheSharedResult(t *testing.T) {
	router := CreateDashboardTestRouter()
	owner, project, uniqueID := SetUpProjectWithLogs(t, router, "SQL Panel Shared")
	url := fmt.Sprintf("/api/v1/projects/dashboards/%s/query", project.ID.String())
	request := dashboards_dto.PanelQueryRequestDTO{
		Panel:     sqlPanel(dashboards_models.PanelTypeStat, "SELECT count(*) AS lines FROM logs"),
		TimeRange: timeRangeCoveringNow(),
	}

	var first dashboards_dto.PanelQueryResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token, request, http.StatusOK, &first)
	require.NotNil(t, first.Table)
	require.Equal(t, [][]any{{float64(5)}}, first.Table.Rows)

	logs_querying_tests.SubmitLogsAndProcess(t, router, project.ID, logs_querying_tests.CreateLogItemsWithMessages(
		uniqueID, []string{"one more line"}, logs_core.LogLevelInfo, nil))
	require.NoError(t, logs_core.GetLogCoreRepository().ForceFlush())

	var again dashboards_dto.PanelQueryResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token, request, http.StatusOK, &again)
	require.NotNil(t, again.Table)
	assert.Equal(t, first.Table.Rows, again.Table.Rows, "served from the shared result")

	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)
	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodPost, URL: url, Body: request,
		AuthToken: "Bearer " + outsider.Token, ExpectedStatus: http.StatusForbidden,
	})
}
