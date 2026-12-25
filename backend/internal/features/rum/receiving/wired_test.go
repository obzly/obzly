package rum_receiving_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	logs_core "obzly/internal/features/logs/core"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	rum_apps "obzly/internal/features/rum/apps"
	rum_receiving "obzly/internal/features/rum/receiving"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// As cmd/main.go wires it: a web app made in the settings, a visitor's
// request, and a shutdown right after it.
func Test_WiredReceiver_TakesARealWebAppsEvents_AndKeepsThemThroughAShutdown(t *testing.T) {
	router := projects_testing.CreateTestRouter(rum_apps.GetController(), projects_controllers.GetProjectController())
	rum_receiving.GetController().RegisterReceiver(router)
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("RUM "+uuid.NewString()[:8], owner.Token, router)
	apps, token := "/api/v1/projects/"+project.ID.String()+"/rum/apps", "Bearer "+owner.Token
	var app rum_apps.RumApp
	test_utils.MakePostRequestAndUnmarshal(t, router, apps, token,
		map[string]any{"name": "Fabrikam", "allowedOrigins": []string{"https://shop.example.com"}}, http.StatusOK, &app)
	require.NoError(t, rum_apps.Refresh(context.Background()))

	rum_receiving.Start()
	req := httptest.NewRequest(http.MethodPost, "/v1/rum?key="+app.PublicKey, strings.NewReader(
		`{"v":1,"now":1700000000000,"sid":"`+strings.ReplaceAll(uuid.NewString(), "-", "")+`","events":[`+
			`{"t":"view","at":1700000000000,"vid":"0123456789abcdef","path":"/"}]}`))
	req.Header.Set("Origin", "https://shop.example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0")
	req.RemoteAddr = test_utils.RandomTestRemoteAddr()
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusNoContent, recorder.Code)
	rum_receiving.Stop()

	require.NoError(t, logs_core.GetRUMRepository().ForceFlush())
	stats, err := logs_core.GetRUMRepository().GetProjectLogStats(project.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, stats.TotalLogs)
	var listed rum_apps.RumAppsResponse
	test_utils.MakeGetRequestAndUnmarshal(t, router, apps, token, http.StatusOK, &listed)
	require.Len(t, listed.Apps, 1)
	assert.NotNil(t, listed.Apps[0].LastEventAt)
	assert.EqualValues(t, 1, listed.Apps[0].EventsToday)
}
