package metrics_promapi_tests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	api_keys "obzly/internal/features/api_keys"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/util/publicurl"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var readPaths = []string{
	"query?query=up",
	"query_range?query=up&start=0&end=60&step=15",
	"series?match[]=up",
	"labels",
	"label/service/values",
}

// Project API keys only ingest: every read refuses them, wherever the key is
// put, while the same key still sends metrics.
func Test_PromapiReads_WithAnIngestKey_AreRefusedAndTheKeyStillIngests(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Ingest Key Refused")

	for _, path := range readPaths {
		for placement, place := range keyPlacements(fixture.apiKey) {
			recorder := promapiGet(t, fixture, path, place)
			require.Equal(t, http.StatusUnauthorized, recorder.Code, "%s with the key in the %s", path, placement)
			assert.Contains(t, recorder.Body.String(), "can only send data", "%s, %s", path, placement)
			assert.Contains(t, recorder.Body.String(), "Read metrics and traces", "%s, %s", path, placement)
		}
	}

	ingest, err := http.NewRequest(http.MethodPost, "/v1/metrics", strings.NewReader("{}"))
	require.NoError(t, err)
	ingest.Header.Set("Content-Type", "application/json")
	ingest.Header.Set("X-API-Key", fixture.apiKey)
	recorder := httptest.NewRecorder()
	fixture.router.ServeHTTP(recorder, ingest)
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

// A key with the read scope reads its own project, wherever the key is put,
// and nothing else.
func Test_PromapiReads_WithAReadScopedKey_ReadItsOwnProjectOnly(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Read Key")
	readKey := api_keys.CreateTestApiKeyWithScopes("grafana", fixture.projectID, fixture.owner.Token,
		fixture.router, api_keys.ScopeRead).Token
	other := setUpFixtureWithKey(t, "Promapi Read Key Other")

	for _, path := range readPaths {
		for placement, place := range keyPlacements(readKey) {
			recorder := promapiGet(t, fixture, path, place)
			assert.Equal(t, http.StatusOK, recorder.Code, "%s, key in the %s: %s", path, placement, recorder.Body.String())

			recorder = promapiGet(t, other, path, place)
			assert.Equal(t, http.StatusForbidden, recorder.Code, "%s on another project, key in the %s", path, placement)
		}
	}
}

// Turning the read scope on or off applies to the key's next request.
func Test_PromapiReads_AfterTheReadScopeIsEdited_FollowTheKeysScopes(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Read Scope Edit")
	key := api_keys.CreateTestApiKey("grafana", fixture.projectID, fixture.owner.Token, fixture.router)
	query := func(status int) {
		recorder := promapiGet(t, fixture, "query?query=up", func(r *http.Request) { r.Header.Set("X-API-Key", key.Token) })
		require.Equal(t, status, recorder.Code, recorder.Body.String())
	}
	setScopes := func(scopes []string) {
		test_utils.MakeRequest(t, fixture.router, test_utils.RequestOptions{
			Method: http.MethodPut, URL: "/api/v1/projects/api-keys/" + fixture.projectID.String() + "/" + key.ID.String(),
			AuthToken: "Bearer " + fixture.owner.Token,
			Body: api_keys.UpdateApiKeyRequestDTO{
				Scopes: &scopes, MFACode: users_testing.StepUpCodeForToken(fixture.owner.Token),
			},
			ExpectedStatus: http.StatusOK,
		})
	}

	query(http.StatusUnauthorized)
	setScopes([]string{api_keys.ScopeRead})
	query(http.StatusOK)
	setScopes([]string{})
	query(http.StatusUnauthorized)
}

func Test_PromapiReads_WithAPersonalAccessToken_Succeed(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi PAT")
	token := createAdminAccessToken(t, true)

	for _, path := range readPaths {
		recorder := promapiGet(t, fixture, path, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+token)
		})
		assert.Equal(t, http.StatusOK, recorder.Code, "%s: %s", path, recorder.Body.String())
	}

	recorder := promapiGet(t, fixture, "query?query=up", func(r *http.Request) {
		r.SetBasicAuth("grafana", token)
	})
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

// A token limited to some projects reads only those, though its owner (an
// admin) could read every project.
func Test_PromapiReads_WithATokenLimitedToAnotherProject_ReturnsForbidden(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi PAT Scope")
	other := setUpFixtureWithKey(t, "Promapi PAT Scope Other")
	token := createAdminAccessTokenWithProjects(t, []string{other.projectID.String()})
	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }

	recorder := promapiGet(t, fixture, "query?query=up", bearer)
	assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	recorder = promapiGet(t, other, "query?query=up", bearer)
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func Test_PromapiReads_ByAUserWithoutProjectAccess_ReturnsForbidden(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Outsider")
	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)

	recorder := promapiGet(t, fixture, "query?query=up", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+outsider.Token)
	})
	assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
}

// The rule every signed-in route has: no MFA on the account, and none
// verified by the token's creator, means no data.
func Test_PromapiReads_WithATokenOfAnAccountWithoutMFA_ReturnsForbidden(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi No MFA")
	token := createAdminAccessToken(t, false)

	recorder := promapiGet(t, fixture, "query?query=up", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	})
	require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	assert.Contains(t, recorder.Body.String(), "two-factor")
}

// An MCP OAuth token reads too, but only one issued for this server.
func Test_PromapiReads_WithAnMCPOAuthToken_NeedItsAudienceToBeThisServer(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi OAuth")
	owner, err := (&users_repositories.UserRepository{}).GetUserByID(fixture.owner.UserID)
	require.NoError(t, err)
	issue := func(audience string) string {
		token, _, err := access_tokens.GetAccessTokenService().IssueOAuth(owner.ID, "client-1", "Contoso agent",
			audience, access_tokens.ScopeMCPRead, uuid.New(), time.Hour, true, access_tokens.TokenScope{})
		require.NoError(t, err)
		return token
	}

	recorder := promapiGet(t, fixture, "query?query=up", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+issue(publicurl.MCPResource(r)))
	})
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	recorder = promapiGet(t, fixture, "query?query=up", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+issue("https://obzly.example.com/mcp"))
	})
	assert.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())
}

// Grafana probes buildinfo when a datasource is saved; it holds no data.
func Test_PromapiBuildInfo_WithoutCredentials_Succeeds(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Buildinfo")
	recorder := promapiGet(t, fixture, "status/buildinfo", func(*http.Request) {})
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func keyPlacements(key string) map[string]func(*http.Request) {
	return map[string]func(*http.Request){
		"header":      func(r *http.Request) { r.Header.Set("X-API-Key", key) },
		"query param": func(r *http.Request) { r.URL.RawQuery += "&api_key=" + key },
		"bearer":      func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) },
		"basic auth":  func(r *http.Request) { r.SetBasicAuth("grafana", key) },
	}
}

// createAdminAccessToken is a site admin's token (no MFA on the account);
// mfaVerified is whether the session that created it had passed MFA.
func createAdminAccessToken(t *testing.T, mfaVerified bool) string {
	t.Helper()
	return createAdminAccessTokenFor(t, mfaVerified, nil)
}

func createAdminAccessTokenWithProjects(t *testing.T, projects []string) string {
	t.Helper()
	return createAdminAccessTokenFor(t, true, projects)
}

func createAdminAccessTokenFor(t *testing.T, mfaVerified bool, projects []string) string {
	t.Helper()
	now := time.Now().UTC()
	user := &users_models.User{
		ID: uuid.New(), Email: "promapi-" + uuid.NewString()[:8] + "@example.com", Name: "Reader",
		PasswordCreationTime: now, Role: users_enums.UserRoleAdmin,
		Status: users_enums.UserStatusActive, CreatedAt: now,
	}
	require.NoError(t, (&users_repositories.UserRepository{}).CreateUser(user))
	created, err := access_tokens.GetAccessTokenService().Create(user,
		&access_tokens.CreateAccessTokenRequestDTO{Name: "grafana", ExpiresInDays: 30, Projects: projects}, mfaVerified)
	require.NoError(t, err)
	return created.Token
}

func promapiGet(t *testing.T, fixture *promapiFixture, path string, authorize func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	url := fmt.Sprintf("/api/v1/metrics/%s/api/v1/%s", fixture.projectID, path)
	if !strings.Contains(url, "?") {
		url += "?"
	}
	request, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	authorize(request)
	recorder := httptest.NewRecorder()
	fixture.router.ServeHTTP(recorder, request)
	return recorder
}
