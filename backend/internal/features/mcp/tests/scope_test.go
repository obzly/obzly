package mcp_server_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	"obzly/internal/features/oauth"
	projects_testing "obzly/internal/features/projects/testing"
	users_dto "obzly/internal/features/users/dto"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Token scope (sites, projects, toolsets) and MCP activity, end to end.

func Test_MCP_NewToken_ServesCore_AndATokenFromBeforeToolsetsServesEverything(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	token, tokenID := createScopedToken(t, router, owner, access_tokens.CreateAccessTokenRequestDTO{})

	names := toolNames(t, connect(t, server.URL, token))
	assert.Contains(t, names, "whoami")
	assert.Contains(t, names, "search_logs")
	assert.NotContains(t, names, "cost_summary")
	assert.NotContains(t, names, "list_dashboards")
	result := callTool(t, connect(t, server.URL, token), "cost_summary", map[string]any{})
	assert.True(t, result.IsError)
	assert.Contains(t, text(result), "cost_summary is in the cost toolset")

	// What the migration stores on every token created before this release.
	require.NoError(t, storage.GetDb().Exec("UPDATE access_tokens SET toolsets = 'all' WHERE id = ?", tokenID).Error)
	everything := toolNames(t, connect(t, server.URL, token))
	assert.Contains(t, everything, "cost_summary")
	assert.Contains(t, everything, "list_dashboards")
	assert.Contains(t, everything, "web_analytics_report")

	// The toolsets parameter narrows a connection to core plus the sets named.
	narrowed := toolNames(t, connectTo(t, server.URL+"/mcp?toolsets=cost", token))
	assert.Contains(t, narrowed, "cost_summary")
	assert.Contains(t, narrowed, "search_logs")
	assert.NotContains(t, narrowed, "posture_scores")
	assert.Equal(t, http.StatusBadRequest, postMCPTo(t, server.URL+"/mcp?toolsets=billing", token))
}

func Test_MCP_TokenLimitedToAProject_ReachesOnlyThatProject(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	allowed := projects_testing.CreateTestProject("Scoped "+uuid.NewString()[:8], owner, router)
	other := projects_testing.CreateTestProject("Unscoped "+uuid.NewString()[:8], owner, router)
	marker := "scope-" + uuid.NewString()[:8]
	storeLogs(t, allowed.ID, marker)
	storeLogs(t, other.ID, marker)
	token, _ := createScopedToken(t, router, owner, access_tokens.CreateAccessTokenRequestDTO{
		Projects: []string{allowed.ID.String()}, Toolsets: []string{"cost", "dashboards"},
	})
	session := connect(t, server.URL, token)

	projects := callText(t, session, "list_projects", map[string]any{})
	assert.Contains(t, projects, allowed.ID.String())
	assert.NotContains(t, projects, other.ID.String())

	found := callText(t, session, "search_logs", map[string]any{
		"project": allowed.ID.String(), "query": marker, "since": "2h",
	})
	assert.Contains(t, found, marker)
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"search_logs", map[string]any{"project": other.ID.String(), "query": marker, "since": "2h"}},
		{"search_logs", map[string]any{"project": other.Name, "query": marker, "since": "2h"}},
		{"query_logs_sql", map[string]any{"project": other.ID.String(), "sql": "SELECT count(*) FROM logs"}},
		{"list_dashboards", map[string]any{"project": other.ID.String()}},
		{"cost_summary", map[string]any{}},
	} {
		result := callTool(t, session, call.tool, call.args)
		assert.True(t, result.IsError, "%s %v: %s", call.tool, call.args, text(result))
		assert.NotContains(t, text(result), marker)
	}
	assert.Contains(t, callText(t, session, "cost_summary", map[string]any{"project": allowed.ID.String()}),
		"currencies")

	_, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{
		URI: "obzly://projects/" + other.ID.String() + "/alert-rules",
	})
	assert.Error(t, err)
}

func Test_MCP_Activity_IsListedPerTokenForItsOwnerOnly(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	token, tokenID := createScopedToken(t, router, owner, access_tokens.CreateAccessTokenRequestDTO{})
	session := connect(t, server.URL, token)

	callText(t, session, "list_projects", map[string]any{})
	assert.True(t, callTool(t, session, "cost_summary", map[string]any{}).IsError)

	var activity access_tokens.TokenActivityResponseDTO
	require.Eventually(t, func() bool {
		test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/access-tokens/"+tokenID.String()+"/activity",
			"Bearer "+owner.Token, http.StatusOK, &activity)
		return len(activity.Calls) == 2
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, "cost_summary", activity.Calls[0].Name)
	assert.Equal(t, "refused", activity.Calls[0].Outcome)
	assert.Equal(t, "list_projects", activity.Calls[1].Name)
	assert.Equal(t, "ok", activity.Calls[1].Outcome)
	assert.Equal(t, "tool", activity.Calls[1].Kind)
	assert.Positive(t, activity.Calls[1].Bytes)

	var listed access_tokens.ListAccessTokensResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/access-tokens", "Bearer "+owner.Token,
		http.StatusOK, &listed)
	require.Len(t, listed.AccessTokens, 1)
	require.NotNil(t, listed.AccessTokens[0].Activity)
	assert.EqualValues(t, 2, listed.AccessTokens[0].Activity.Calls)
	assert.EqualValues(t, 1, listed.AccessTokens[0].Activity.Failed)
	assert.Equal(t, []string{"core"}, listed.AccessTokens[0].Scope.Toolsets)
	assert.NotEmpty(t, listed.Toolsets)

	outsider := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	var theirs access_tokens.TokenActivityResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/access-tokens/"+tokenID.String()+"/activity",
		"Bearer "+outsider.Token, http.StatusOK, &theirs)
	assert.Empty(t, theirs.Calls)
}

func Test_UpdateAccessToken_ChangesItsScope_AndWriteNeedsAWriteToken(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	token, tokenID := createScopedToken(t, router, owner, access_tokens.CreateAccessTokenRequestDTO{})
	code := users_testing.EnableRealMFAForTestUser(owner.UserID, owner.Email)
	path := "/api/v1/access-tokens/" + tokenID.String()

	resp := test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodPatch, URL: path, AuthToken: "Bearer " + owner.Token,
		Body: access_tokens.UpdateAccessTokenRequestDTO{Toolsets: []string{"cost"}}, ExpectedStatus: http.StatusBadRequest,
	})
	assert.Contains(t, string(resp.Body), "mfaRequired")

	var updated access_tokens.AccessTokenDTO
	resp = test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodPatch, URL: path, AuthToken: "Bearer " + owner.Token,
		Body:           access_tokens.UpdateAccessTokenRequestDTO{Toolsets: []string{"cost"}, MFACode: &code},
		ExpectedStatus: http.StatusOK,
	})
	require.NoError(t, json.Unmarshal(resp.Body, &updated))
	assert.Equal(t, []string{"core", "cost"}, updated.Scope.Toolsets)
	assert.Contains(t, toolNames(t, connect(t, server.URL, token)), "cost_summary")

	code = users_testing.EnableRealMFAForTestUser(owner.UserID, owner.Email)
	resp = test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodPatch, URL: path, AuthToken: "Bearer " + owner.Token,
		Body:           access_tokens.UpdateAccessTokenRequestDTO{Toolsets: []string{"write"}, MFACode: &code},
		ExpectedStatus: http.StatusBadRequest,
	})
	assert.Contains(t, string(resp.Body), "write access")

	outsider := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	outsiderCode := users_testing.EnableRealMFAForTestUser(outsider.UserID, outsider.Email)
	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodPatch, URL: path, AuthToken: "Bearer " + outsider.Token,
		Body:           access_tokens.UpdateAccessTokenRequestDTO{Toolsets: []string{"cost"}, MFACode: &outsiderCode},
		ExpectedStatus: http.StatusNotFound,
	})
}

func Test_OAuth_Consent_GrantsTheChosenScope_AndAGrantFromBeforeToolsetsKeepsEverything(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("Consent "+uuid.NewString()[:8], user, router)
	clientID := registerClient(t, server.URL)
	verifier := strings.Repeat("s", 50)

	var info oauth.ConsentInfo
	params := scopedParams(server.URL, clientID, verifier, "mcp:read")
	postJSON(t, server.URL+"/api/v1/oauth/authorize/validate", user.Token, params, http.StatusOK, &info)
	assert.NotEmpty(t, info.Toolsets)

	params["projects"] = []string{project.ID.String()}
	params["toolsets"] = []string{"posture"}
	tokens := decideAndExchange(t, server.URL, user, clientID, verifier, params, false)
	names := toolNames(t, connect(t, server.URL, tokens["access_token"].(string)))
	assert.Contains(t, names, "posture_scores")
	assert.NotContains(t, names, "cost_summary")
	refreshed := exchange(t, server.URL, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {tokens["refresh_token"].(string)},
	}, http.StatusOK)
	session := connect(t, server.URL, refreshed["access_token"].(string))
	projects := callText(t, session, "list_projects", map[string]any{})
	assert.Contains(t, projects, project.ID.String(), "the scope survives a refresh")
	assert.NotContains(t, toolNames(t, session), "cost_summary")

	// What the migration stores on every grant from before this release.
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE oauth_refresh_tokens SET toolsets = 'all', scope_projects = '' WHERE client_id = ?", clientID).Error)
	again := exchange(t, server.URL, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refreshed["refresh_token"].(string)},
	}, http.StatusOK)
	assert.Contains(t, toolNames(t, connect(t, server.URL, again["access_token"].(string))), "cost_summary")

	var apps struct {
		Apps []oauth.ConnectedAppDTO `json:"apps"`
	}
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/oauth/connected-apps", "Bearer "+user.Token,
		http.StatusOK, &apps)
	require.Len(t, apps.Apps, 1)
	assert.Equal(t, []string{"all"}, apps.Apps[0].Scope.Toolsets)
}

// A write token connecting with a toolsets parameter that leaves write out is
// served read-only: no write tools, and a call says which toolset it needs.
func Test_MCP_WriteToken_WithWriteLeftOut_ListsNoWriteToolsAndRefusesThem(t *testing.T) {
	env := newWriteEnv(t)
	session := connectTo(t, env.baseURL+"/mcp?toolsets=core", env.token)

	names := toolNames(t, session)
	assert.Contains(t, names, "search_logs")
	for _, name := range writeTools {
		assert.NotContains(t, names, name)
	}
	result := callTool(t, session, "create_silence", silenceArgs(env, true))
	assert.True(t, result.IsError)
	assert.Contains(t, text(result), "create_silence is in the write toolset")
	assert.Empty(t, listSilences(t, env))

	assert.Contains(t, toolNames(t, connect(t, env.baseURL, env.token)), "create_silence")
}

// createScopedToken creates a token through the API (MFA code filled in),
// returning its value and id.
func createScopedToken(
	t *testing.T, router *gin.Engine, user *users_dto.SignInResponseDTO, request access_tokens.CreateAccessTokenRequestDTO,
) (string, uuid.UUID) {
	t.Helper()
	code := users_testing.EnableRealMFAForTestUser(user.UserID, user.Email)
	request.Name, request.ExpiresInDays, request.MFACode = "scoped agent", 30, &code
	var created access_tokens.CreateAccessTokenResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/access-tokens", "Bearer "+user.Token, request,
		http.StatusOK, &created)
	return created.Token, created.AccessToken.ID
}

func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	tools, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	return result
}

func connectTo(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: &http.Client{Transport: bearer{token, http.DefaultTransport}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func postMCPTo(t *testing.T, endpoint, token string) int {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25",` +
		`"capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}
