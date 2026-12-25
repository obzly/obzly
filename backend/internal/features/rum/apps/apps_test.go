package rum_apps

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"obzly/internal/features/audit_logs"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_models "obzly/internal/features/projects/models"
	projects_testing "obzly/internal/features/projects/testing"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type body map[string]any

type testProject struct {
	*projects_models.Project
	router *gin.Engine
	owner  string
}

func newTestProject(t *testing.T) testProject {
	t.Helper()
	users_testing.CleanupPlans()
	router := projects_testing.CreateTestRouter(GetController(),
		projects_controllers.GetProjectController(), projects_controllers.GetMembershipController())
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("RUM "+uuid.NewString()[:8], owner.Token, router)
	return testProject{project, router, owner.Token}
}

func (p testProject) addMember(role users_enums.ProjectRole) string {
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	projects_testing.AddMemberToProject(p.Project, member, role, p.owner, p.router)
	return "Bearer " + member.Token
}

func (p testProject) url(parts ...string) string {
	return strings.Join(append([]string{"/api/v1/projects/" + p.ID.String() + "/rum/apps"}, parts...), "/")
}

func (p testProject) create(t *testing.T, request body) RumApp {
	t.Helper()
	var app RumApp
	test_utils.MakePostRequestAndUnmarshal(t, p.router, p.url(), "Bearer "+p.owner, request, http.StatusOK, &app)
	return app
}

func (p testProject) update(t *testing.T, app RumApp, request body) RumApp {
	t.Helper()
	var updated RumApp
	test_utils.MakePutRequestAndUnmarshal(t, p.router, p.url(app.ID.String()), "Bearer "+p.owner, request,
		http.StatusOK, &updated)
	return updated
}

func (p testProject) list(t *testing.T, token string) RumAppsResponse {
	t.Helper()
	var response RumAppsResponse
	test_utils.MakeGetRequestAndUnmarshal(t, p.router, p.url(), token, http.StatusOK, &response)
	return response
}

// auditEntries are the project's RUM entries, oldest first.
func (p testProject) auditEntries(t *testing.T) []string {
	t.Helper()
	var messages []string
	require.NoError(t, storage.GetDb().Model(&audit_logs.AuditLog{}).
		Where("project_id = ? AND message LIKE 'RUM %'", p.ID).Order("created_at").Pluck("message", &messages).Error)
	return messages
}

func Test_CreateApp_WithOnlyNameAndSite_GetsDefaultsAndAPublicKey(t *testing.T) {
	project := newTestProject(t)

	app := project.create(t, body{"name": " Storefront ", "allowedOrigins": []string{
		"https://WWW.example.com:443", "https://www.example.com", "https://*.example.com", "http://localhost:3000",
	}})

	assert.Equal(t, "Storefront", app.Name)
	assert.Equal(t, []string{"https://www.example.com", "https://*.example.com", "http://localhost:3000"},
		app.AllowedOrigins, "lower-cased, default port removed, repeats dropped")
	assert.Regexp(t, regexp.MustCompile(`^obz_rum_[0-9a-f]{32}$`), app.PublicKey)
	assert.Equal(t, 100, app.SampleRate)
	assert.True(t, app.RateLimitsEnabled)
	assert.EqualValues(t, 2_000_000, app.DailyLimit)
	assert.False(t, app.TraceEnabled, "a traceparent header can break redirected requests")
	assert.Equal(t, []string{}, app.TraceOrigins)
	assert.False(t, app.WaitForConsent)
	assert.True(t, app.RememberSession)
	assert.True(t, app.CountryEnabled)
	assert.True(t, app.Enabled)
	assert.Nil(t, app.LastEventAt)

	other := project.create(t, body{"name": "Checkout", "allowedOrigins": []string{"https://pay.example.com"}})
	assert.NotEqual(t, app.PublicKey, other.PublicKey)
	listed := project.list(t, "Bearer "+project.owner)
	require.Len(t, listed.Apps, 2)
	assert.Equal(t, "Checkout", listed.Apps[0].Name, "by name")
	assert.Equal(t, app.PublicKey, listed.Apps[1].PublicKey)
	assert.Equal(t, []string{
		`RUM web app "Storefront" created: allowed sites ` +
			`https://www.example.com, https://*.example.com, http://localhost:3000`,
		`RUM web app "Checkout" created: allowed sites https://pay.example.com`,
	}, project.auditEntries(t))
}

func Test_CreateApp_WithRiskySettings_AuditsEveryOneThatIsNotTheDefault(t *testing.T) {
	project := newTestProject(t)

	project.create(t, body{
		"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}, "dailyLimit": 1_000_000_000,
		"traceEnabled": true, "traceOrigins": []string{"https://api.example.com"}, "sampleRate": 100,
	})

	assert.Equal(t, []string{
		`RUM web app "Storefront" created: allowed sites https://www.example.com; ` +
			`daily limit 2000000 -> 1000000000; trace links false -> true; ` +
			`trace link addresses none -> https://api.example.com`,
	}, project.auditEntries(t))
}

func Test_Apps_ByRole_MembersReadAndOnlyAdminsChange(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})
	valid := body{"name": "Other", "allowedOrigins": []string{"https://www.example.com"}}

	for _, role := range []users_enums.ProjectRole{users_enums.ProjectRoleViewer, users_enums.ProjectRoleMember} {
		token := project.addMember(role)
		response := project.list(t, token)
		assert.Len(t, response.Apps, 1, role)
		assert.False(t, response.CanManage, role)
		assert.Nil(t, response.ClientIPWarning, role)
		test_utils.MakePostRequest(t, project.router, project.url(), token, valid, http.StatusForbidden)
		test_utils.MakePutRequest(t, project.router, project.url(app.ID.String()), token, valid, http.StatusForbidden)
		test_utils.MakeDeleteRequest(t, project.router, project.url(app.ID.String()), token, http.StatusForbidden)
	}

	admin := project.addMember(users_enums.ProjectRoleAdmin)
	assert.True(t, project.list(t, admin).CanManage)
	assert.True(t, project.list(t, "Bearer "+project.owner).CanManage)
	test_utils.MakePostRequest(t, project.router, project.url(), admin, valid, http.StatusOK)

	stranger := "Bearer " + users_testing.CreateTestUser(users_enums.UserRoleMember).Token
	test_utils.MakeGetRequest(t, project.router, project.url(), stranger, http.StatusForbidden)
	test_utils.MakePostRequest(t, project.router, project.url(), stranger, valid, http.StatusForbidden)
	test_utils.MakeGetRequest(t, project.router, project.url(), "", http.StatusUnauthorized)
}

func Test_Apps_OfAnotherProject_AreNotFound(t *testing.T) {
	mine, theirs := newTestProject(t), newTestProject(t)
	app := theirs.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})

	test_utils.MakePutRequest(t, mine.router, mine.url(app.ID.String()), "Bearer "+mine.owner,
		body{"enabled": false}, http.StatusNotFound)
	test_utils.MakeDeleteRequest(t, mine.router, mine.url(app.ID.String()), "Bearer "+mine.owner, http.StatusNotFound)

	assert.True(t, theirs.list(t, "Bearer "+theirs.owner).Apps[0].Enabled)
	_, err := GetApp(mine.ID, app.ID)
	require.ErrorIs(t, err, ErrNotFound)
	found, err := GetApp(theirs.ID, app.ID)
	require.NoError(t, err)
	assert.Equal(t, app.PublicKey, found.PublicKey)
}

func Test_CreateApp_WithInvalidSettings_IsRefusedAndNothingIsSaved(t *testing.T) {
	project := newTestProject(t)
	sites := func(count int) []string {
		var list []string
		for i := range count {
			list = append(list, fmt.Sprintf("https://site-%d.example.com", i))
		}
		return list
	}
	tests := []struct {
		name string
		set  body
	}{
		{"no name", body{"name": "  "}},
		{"name too long", body{"name": strings.Repeat("a", 65)}},
		{"control character in the name", body{"name": "a\nb"}},
		{"no site", body{"allowedOrigins": []string{}}},
		{"too many sites", body{"allowedOrigins": sites(21)}},
		{"any site", body{"allowedOrigins": []string{"*"}}},
		{"site with a path", body{"allowedOrigins": []string{"https://www.example.com/shop"}}},
		{"plain http", body{"allowedOrigins": []string{"http://www.example.com"}}},
		{"two sites in one", body{"allowedOrigins": []string{"https://a.example.com,https://b.example.com"}}},
		{"script site", body{"allowedOrigins": []string{"javascript:alert(1)"}}},
		{"trace address with a wildcard", body{"traceOrigins": []string{"https://*.example.com"}}},
		{"too many trace addresses", body{"traceOrigins": sites(21)}},
		{"no sessions kept", body{"sampleRate": 0}},
		{"over 100 percent", body{"sampleRate": 101}},
		{"daily limit too low", body{"dailyLimit": 999}},
		{"daily limit too high", body{"dailyLimit": 1_000_000_001}},
		{"wrong type", body{"sampleRate": "all"}},
		{"huge request", body{"name": strings.Repeat("a", 70<<10)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}}
			for key, value := range test.set {
				request[key] = value
			}
			response := test_utils.MakePostRequest(t, project.router, project.url(), "Bearer "+project.owner,
				request, http.StatusBadRequest)
			assert.Contains(t, string(response.Body), `"error"`)
			assert.Less(t, len(response.Body), 400, "the refused text is not echoed whole")
		})
	}
	assert.Empty(t, project.list(t, "Bearer "+project.owner).Apps)
	assert.Empty(t, project.auditEntries(t))
}

func Test_Apps_NameTaken_ConflictsWhateverTheCase(t *testing.T) {
	project := newTestProject(t)
	project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})
	second := project.create(t, body{"name": "Checkout", "allowedOrigins": []string{"https://www.example.com"}})

	test_utils.MakePostRequest(t, project.router, project.url(), "Bearer "+project.owner,
		body{"name": "STOREFRONT", "allowedOrigins": []string{"https://www.example.com"}}, http.StatusConflict)
	test_utils.MakePutRequest(t, project.router, project.url(second.ID.String()), "Bearer "+project.owner,
		body{"name": "storefront"}, http.StatusConflict)
}

func Test_CreateApp_ManyAtOnce_StopsAtTheProjectLimit(t *testing.T) {
	project := newTestProject(t)
	results := make(chan error)
	const attempts = rum_core.MaxAppsPerProj + 5
	for i := range attempts {
		go func() {
			name := fmt.Sprintf("Site %d", i)
			_, err := service.Create(context.Background(), project.ID, uuid.New(),
				AppRequest{Name: &name, AllowedOrigins: []string{"https://www.example.com"}})
			results <- err
		}()
	}
	refused := 0
	for range attempts {
		if err := <-results; err != nil {
			require.ErrorIs(t, err, ErrTooMany)
			refused++
		}
	}

	assert.Equal(t, 5, refused)
	assert.Len(t, project.list(t, "Bearer "+project.owner).Apps, rum_core.MaxAppsPerProj)
	test_utils.MakePostRequest(t, project.router, project.url(), "Bearer "+project.owner,
		body{"name": "One more", "allowedOrigins": []string{"https://www.example.com"}}, http.StatusConflict)
}

func Test_UpdateApp_WithSomeSettings_KeepsTheRestAndAuditsWhatChanged(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})

	updated := project.update(t, app, body{
		"sampleRate": 25, "traceOrigins": []string{"https://api.example.com"}, "waitForConsent": true,
		"publicKey": "obz_rum_00000000000000000000000000000000",
	})

	assert.Equal(t, app.PublicKey, updated.PublicKey, "the key can't be set")
	assert.Equal(t, 25, updated.SampleRate)
	assert.Equal(t, []string{"https://api.example.com"}, updated.TraceOrigins)
	assert.True(t, updated.WaitForConsent)
	assert.Equal(t, app.AllowedOrigins, updated.AllowedOrigins)
	assert.True(t, updated.RateLimitsEnabled)
	entries := project.auditEntries(t)
	require.Len(t, entries, 2)
	assert.Equal(t, `RUM web app "Storefront" changed: sessions kept (percent) 100 -> 25; `+
		`trace link addresses none -> https://api.example.com; wait for consent false -> true`, entries[1])

	project.update(t, app, body{"sampleRate": 25})
	assert.Len(t, project.auditEntries(t), 2, "nothing changed, nothing to audit")
}

func Test_RateLimits_TurnedOffAndOn_HaveTheirOwnAuditEntries(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})

	assert.False(t, project.update(t, app, body{"rateLimitsEnabled": false}).RateLimitsEnabled)
	project.update(t, app, body{"rateLimitsEnabled": true})
	project.create(t, body{"name": "Checkout", "allowedOrigins": []string{"https://www.example.com"},
		"rateLimitsEnabled": false})

	entries := project.auditEntries(t)
	require.Len(t, entries, 5)
	assert.Contains(t, entries[1], `RUM rate limits turned off for web app "Storefront"`)
	assert.Equal(t, `RUM rate limits turned on for web app "Storefront"`, entries[2])
	assert.Contains(t, entries[4], `RUM rate limits turned off for web app "Checkout"`)
}

func Test_ActiveApps_FollowCreateDisableAndDelete(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})

	active, ok := ActiveByKey(app.PublicKey)
	require.True(t, ok, "active at once on this replica")
	assert.Equal(t, app.ID, active.ID)
	assert.Equal(t, project.ID, active.ProjectID)
	_, ok = ActiveByKey(app.PublicKey[:20])
	assert.False(t, ok)

	project.update(t, app, body{"enabled": false})
	_, ok = ActiveByKey(app.PublicKey)
	assert.False(t, ok, "a disabled app takes no events")
	for _, listed := range ActiveApps() {
		assert.NotEqual(t, app.ID, listed.ID)
	}
	projects, err := ProjectsWithApps(t.Context())
	require.NoError(t, err)
	assert.Contains(t, projects, project.ID, "a disabled app's events still get summaries")

	project.update(t, app, body{"enabled": true})
	test_utils.MakeDeleteRequest(t, project.router, project.url(app.ID.String()), "Bearer "+project.owner, http.StatusOK)
	_, ok = ActiveByKey(app.PublicKey)
	assert.False(t, ok)
	test_utils.MakeDeleteRequest(t, project.router, project.url(app.ID.String()), "Bearer "+project.owner,
		http.StatusNotFound)
	entries := project.auditEntries(t)
	assert.Equal(t, `RUM web app "Storefront" deleted`, entries[len(entries)-1])
}

func Test_StartRefresh_PicksUpAnotherReplicasChange(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	StartRefresh(ctx)

	require.NoError(t, storage.GetDb().Exec("UPDATE rum_apps SET enabled = false WHERE id = ?", app.ID).Error)

	require.Eventually(t, func() bool { _, ok := ActiveByKey(app.PublicKey); return !ok },
		10*time.Second, 100*time.Millisecond)
}

func Test_Refresh_WhenPostgresFails_KeepsTheLastList(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})
	restore := test_utils.FailQueriesOn(t, "rum_apps")

	require.Error(t, Refresh(t.Context()))
	_, ok := ActiveByKey(app.PublicKey)
	assert.True(t, ok)

	restore()
	require.NoError(t, Refresh(t.Context()))
}

func Test_Loaded_WhenPostgresIsDownAtStart_IsFalseUntilTheFirstList(t *testing.T) {
	restore := test_utils.FailQueriesOn(t, "rum_apps")
	starting := &registry{}
	running := active
	active = starting
	defer func() { active = running }()

	require.Error(t, Refresh(t.Context()))
	assert.False(t, Loaded())

	restore()
	require.NoError(t, Refresh(t.Context()))
	assert.True(t, Loaded(), "also without any web app")
}

func Test_ListApps_WithEvents_ShowsTodaysCounts(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})
	counter := rum_usage.NewCounter()
	counter.Accepted(app.ID, 12)
	counter.AcceptedBytes(app.ID, 6000)
	counter.Refused(app.ID, 3)
	counter.Flush()

	listed := project.list(t, "Bearer "+project.owner).Apps[0]

	assert.EqualValues(t, 12, listed.EventsToday)
	assert.EqualValues(t, 6000, listed.BytesToday)
	assert.EqualValues(t, 3, listed.RefusedToday)
	require.NotNil(t, listed.LastEventAt)
	assert.WithinDuration(t, time.Now(), *listed.LastEventAt, time.Minute)
}

func Test_DeleteProject_RemovesItsAppsAndTheirKeysStopWorking(t *testing.T) {
	project := newTestProject(t)
	app := project.create(t, body{"name": "Storefront", "allowedOrigins": []string{"https://www.example.com"}})

	projects_testing.DeleteProject(project.Project, project.owner, project.router)

	require.NoError(t, Refresh(t.Context()))
	_, ok := ActiveByKey(app.PublicKey)
	assert.False(t, ok)
	_, err := GetApp(project.ID, app.ID)
	require.ErrorIs(t, err, ErrNotFound)
}
