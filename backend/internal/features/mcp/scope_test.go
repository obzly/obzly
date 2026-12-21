package mcp_server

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
	audit_logs "obzly/internal/features/audit_logs"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Toolsets: a tool outside the token's toolsets is neither listed nor callable;
// sites and projects: no tool, resource or query id reaches past them.

func Test_EveryTool_HasAToolset(t *testing.T) {
	session := connectWithGrant(t, newWriteServer(http.NotFoundHandler(), true, "test"), nil)
	tools, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)

	for _, tool := range tools.Tools {
		toolset, ok := toolToolsets[tool.Name]
		assert.True(t, ok, "%s needs a toolset in toolToolsets", tool.Name)
		assert.True(t, access_tokens.IsToolset(toolset), "%s: unknown toolset %q", tool.Name, toolset)
	}
	for _, toolset := range resourceToolsets {
		assert.True(t, access_tokens.IsToolset(toolset), toolset)
	}
}

func Test_ToolList_NewTokenGetsCore_OldTokenGetsEverything(t *testing.T) {
	everything := listToolsOf(t, newServer(http.NotFoundHandler(), false, "test"))

	core := connectWithGrant(t, newServer(http.NotFoundHandler(), false, "test"),
		grantFor(access_tokens.TokenScope{Toolsets: []string{access_tokens.ToolsetCore}}))
	tools, err := core.ListTools(context.Background(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		assert.Equal(t, "core", toolsetOfTool(tool.Name), tool.Name)
	}
	assert.Contains(t, names, "whoami")
	assert.Contains(t, names, "search_logs")
	assert.NotContains(t, names, "cost_summary")
	assert.Less(t, len(names), len(everything))

	old := connectWithGrant(t, newServer(http.NotFoundHandler(), false, "test"),
		grantFor(access_tokens.TokenScope{Toolsets: []string{access_tokens.ToolsetAll}}))
	tools, err = old.ListTools(context.Background(), nil)
	require.NoError(t, err)
	assert.Len(t, tools.Tools, len(everything))
}

func Test_CallTool_OutsideTheTokensToolsets_IsAnErrorNamingTheToolset(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	called := false
	engine := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	session := connectWithGrant(t, newServer(engine, false, "test"),
		grantFor(access_tokens.TokenScope{Toolsets: []string{"core", "posture"}}))

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "cost_summary",
		Arguments: map[string]any{}})

	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, resultText(result), "cost_summary is in the cost toolset")
	assert.Contains(t, resultText(result), "Profile")
	assert.False(t, called)
}

func Test_Resources_OfToolsetsOff_AreHiddenAndRefused(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	session := connectWithGrant(t, newServer(http.NotFoundHandler(), false, "test"),
		grantFor(access_tokens.TokenScope{Toolsets: []string{"core"}}))

	resources, err := session.ListResources(context.Background(), nil)
	require.NoError(t, err)
	for _, resource := range resources.Resources {
		assert.NotContains(t, resource.URI, "saved-views", resource.URI)
	}
	templates, err := session.ListResourceTemplates(context.Background(), nil)
	require.NoError(t, err)
	for _, template := range templates.ResourceTemplates {
		assert.NotContains(t, template.URITemplate, "/dashboards", template.URITemplate)
	}

	_, err = session.ReadResource(context.Background(), &mcp.ReadResourceParams{
		URI: "obzly://projects/" + uuid.NewString() + "/dashboards",
	})
	assert.ErrorContains(t, err, "dashboards toolset")
	_, err = session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "obzly://saved-views/cost"})
	assert.ErrorContains(t, err, "cost toolset")
}

func Test_NewTokenGrant_ToolsetsParameter_NarrowsToCorePlusThoseTheTokenAllows(t *testing.T) {
	token := &access_tokens.AccessToken{ID: uuid.New(), Kind: access_tokens.KindPersonal, Toolsets: "all"}
	request := httptest.NewRequest(http.MethodPost, "/mcp?toolsets=cost,posture", nil)

	grant, err := newTokenGrant(token, request)
	require.NoError(t, err)
	assert.Equal(t, []string{"core", "cost", "posture"}, grant.enabled)
	assert.Equal(t, access_tokens.AllToolsets(), grant.allowed)

	token.Toolsets = "core cost"
	grant, err = newTokenGrant(token, request)
	require.NoError(t, err)
	assert.Equal(t, []string{"core", "cost"}, grant.enabled, "posture is not the token's to ask for")

	grant, err = newTokenGrant(token, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	require.NoError(t, err)
	assert.Equal(t, []string{"core", "cost"}, grant.enabled)

	_, err = newTokenGrant(token, httptest.NewRequest(http.MethodPost, "/mcp?toolsets=billing", nil))
	assert.ErrorContains(t, err, `unknown toolset "billing"`)
}

func Test_SiteCall_OutsideTheTokensProjects_IsRefusedBeforeTheCall(t *testing.T) {
	allowed, other := uuid.NewString(), uuid.NewString()
	var paths []string
	engine := jsonEngine(t, func(r *http.Request) any {
		paths = append(paths, r.URL.RequestURI())
		return map[string]any{}
	})
	exec := &apiExecutor{engine: engine}
	ctx := withGrant(access_tokens.TokenScope{Projects: []string{allowed}, Toolsets: []string{"all"}})
	user := &users_models.User{ID: uuid.New()}

	refused := []struct {
		method, path string
		query        url.Values
		body         any
	}{
		{http.MethodPost, "/logs/query/execute/" + other, nil, nil},
		{http.MethodGet, "/logs/query/jobs/" + other + "/job-1", nil, nil},
		{http.MethodDelete, "/logs/query/jobs/" + other + "/job-1", nil, nil},
		{http.MethodGet, "/projects/" + other + "/alerts", nil, nil},
		{http.MethodGet, "/cloud-cost/summary", url.Values{"projectId": {other}}, nil},
		{http.MethodGet, "/cloud-cost/summary", nil, nil},
		{http.MethodPost, "/cloud-cost/explore", nil, map[string]any{"projectId": ""}},
		{http.MethodPost, "/cloud-cost/explore", nil, map[string]any{"projectId": other}},
		{http.MethodGet, "/inventory/summary", nil, nil},
	}
	for _, call := range refused {
		err := exec.siteCall(ctx, user, "", call.method, call.path, call.query, call.body, nil)
		assert.True(t, isScopeError(err), "%s %s %v: %v", call.method, call.path, call.query, err)
	}
	writing := context.WithValue(ctx, writeAccessKey{}, true)
	err := exec.siteCall(writing, user, "", http.MethodPost, "/projects/"+other+"/silences", nil, map[string]any{}, nil)
	assert.True(t, isScopeError(err), "a write tool's call too: %v", err)
	assert.Empty(t, paths)

	require.NoError(t, exec.siteCall(ctx, user, "", http.MethodGet, "/logs/query/jobs/"+allowed+"/job-1", nil,
		nil, nil))
	require.NoError(t, exec.siteCall(ctx, user, "", http.MethodGet, "/cloud-cost/summary",
		url.Values{"projectId": {strings.ToUpper(allowed)}}, nil, nil))
	require.NoError(t, exec.siteCall(ctx, user, "", http.MethodGet, "/users/me", nil, nil, nil))
	assert.Len(t, paths, 3)
}

func Test_SiteCall_OnAControlPlane_OutsideTheTokensSites_IsRefused(t *testing.T) {
	var paths []string
	engine := jsonEngine(t, func(r *http.Request) any {
		paths = append(paths, r.URL.Path)
		return []map[string]any{{"id": "eu-1", "name": "EU"}, {"id": "us-1", "name": "US"}}
	})
	exec := &apiExecutor{engine: engine, controlPlane: true}
	ctx := withGrant(access_tokens.TokenScope{Sites: []string{"eu-1"}, Toolsets: []string{"all"}})
	user := &users_models.User{ID: uuid.New()}

	err := exec.siteCall(ctx, user, "us-1", http.MethodGet, "/projects", nil, nil, nil)
	assert.True(t, isScopeError(err), err)
	assert.ErrorContains(t, err, `site "us-1" is outside this token's scope`)
	assert.Empty(t, paths)

	var sites []map[string]any
	require.NoError(t, exec.centralCall(ctx, user, http.MethodGet, "/control-plane/sites", nil, &sites))
	require.Len(t, sites, 1)
	assert.Equal(t, "eu-1", sites[0]["id"])
}

// Saved views span every site and project, so a limited token can't read
// them; central endpoints are closed to limited tokens unless narrowed.
func Test_CentralCall_ForALimitedToken_IsRefusedUnlessNarrowedOrSiteFree(t *testing.T) {
	var paths []string
	engine := jsonEngine(t, func(r *http.Request) any {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/api/v1/saved-views" {
			return map[string]any{"views": []map[string]any{{"name": "Azure spend"}}}
		}
		return []map[string]any{{"id": "eu-1"}}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine, controlPlane: true}}
	user := &users_models.User{ID: uuid.New()}

	for _, scope := range []access_tokens.TokenScope{
		{Projects: []string{uuid.NewString()}, Toolsets: []string{"all"}},
		{Sites: []string{"eu-1"}, Toolsets: []string{"all"}},
	} {
		ctx := withGrant(scope)
		_, err := tools.readSavedViews("cost")(ctx, user, "", []string{"saved-views", "cost"})
		assert.True(t, isScopeError(err), err)
		assert.ErrorContains(t, err, "limited to some sites or projects")

		var sites []map[string]any
		require.NoError(t, tools.exec.centralCall(ctx, user, http.MethodGet, "/control-plane/sites", nil, &sites))
		require.NoError(t, tools.exec.centralCall(ctx, user, http.MethodGet, "/site/info", nil, &sites))
	}
	assert.NotContains(t, paths, "/api/v1/saved-views")

	views, err := tools.readSavedViews("cost")(withGrant(access_tokens.TokenScope{Toolsets: []string{"all"}}),
		user, "", []string{"saved-views", "cost"})
	require.NoError(t, err)
	encoded, _ := json.Marshal(views)
	assert.Contains(t, string(encoded), "Azure spend", "a token without limits still reads them")
}

func Test_Lists_ForAProjectLimitedToken_OnlyShowItsProjects(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	allowed, other := uuid.NewString(), uuid.NewString()
	engine := jsonEngine(t, func(r *http.Request) any {
		switch r.URL.Path {
		case "/api/v1/projects":
			return map[string]any{"projects": []map[string]any{
				{"id": allowed, "name": "Checkout"}, {"id": other, "name": "Payroll"},
			}}
		case "/api/v1/synthetics/checks":
			return []map[string]any{
				{"id": uuid.NewString(), "name": "Shop", "destination": map[string]any{"siteId": "eu-1", "projectId": allowed}},
				{"id": uuid.NewString(), "name": "HR", "destination": map[string]any{"siteId": "eu-1", "projectId": other}},
			}
		case "/api/v1/inventory/assets/" + other:
			return map[string]any{"asset": map[string]any{"id": other, "projectId": other}}
		}
		return map[string]any{}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	ctx := withGrant(access_tokens.TokenScope{Projects: []string{allowed}, Toolsets: []string{"all"}})
	user := &users_models.User{ID: uuid.New()}

	listed, err := tools.listProjects(ctx, user, listProjectsArgs{})
	require.NoError(t, err)
	encoded, _ := json.Marshal(listed)
	assert.Contains(t, string(encoded), "Checkout")
	assert.NotContains(t, string(encoded), "Payroll")

	_, err = tools.resolveProject(ctx, user, projectArgs{Project: "Payroll"})
	assert.ErrorContains(t, err, `no project named "Payroll"`)

	_, err = tools.getAsset(ctx, user, getAssetArgs{ID: other})
	assert.True(t, isScopeError(err), err)

	tools.exec.controlPlane = true
	monitors, err := tools.monitors(ctx, user)
	require.NoError(t, err)
	require.Len(t, monitors, 1)
	assert.Equal(t, "Shop", monitors[0].Name)
}

func Test_Whoami_ReportsTheUserScopeLimitsAndVersion(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	engine := jsonEngine(t, func(*http.Request) any { return map[string]any{"role": "MEMBER"} })
	grant := grantFor(access_tokens.TokenScope{Projects: []string{uuid.NewString()}, Toolsets: []string{"core", "cost"}})
	session := connectWithGrant(t, newServer(engine, false, "1.2.5"), grant)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami",
		Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))

	var whoami struct {
		User   map[string]any `json:"user"`
		Token  map[string]any `json:"token"`
		Scope  map[string]any `json:"scope"`
		Writes map[string]any `json:"writes"`
		Limits map[string]any `json:"limits"`
		Server map[string]any `json:"server"`
		Role   string         `json:"siteRole"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(result)), &whoami))
	assert.Equal(t, "Contoso agent", whoami.Token["name"])
	assert.Equal(t, "personal access token", whoami.Token["kind"])
	assert.NotEmpty(t, whoami.Token["expiresAt"])
	assert.Equal(t, "all", whoami.Scope["sites"])
	assert.Len(t, whoami.Scope["projects"], 1)
	assert.Equal(t, []any{"core", "cost"}, whoami.Scope["toolsets"])
	assert.Equal(t, false, whoami.Writes["enabled"])
	assert.Equal(t, "this token was created read-only", whoami.Writes["reason"])
	assert.EqualValues(t, rateLimitBurst, whoami.Limits["burstPerUser"])
	assert.Contains(t, whoami.Limits, "queryJobs")
	assert.Contains(t, whoami.Limits, "logQueriesAtOnce")
	assert.Equal(t, "1.2.5", whoami.Server["version"])
	assert.Equal(t, "MEMBER", whoami.Role)
	assert.NotContains(t, resultText(result), "obz_pat_")
}

func Test_CallDetails_RecordSiteProjectOutcomeDurationAndClient_NeverArguments(t *testing.T) {
	project := uuid.NewString()
	meta := callMeta{duration: 1500 * time.Millisecond, client: " claude-code "}
	ok := callDetails("tool", "search_logs", map[string]any{"site": "eu-1", "project": project,
		"query": "secret"}, 120, nil, meta)
	assert.Equal(t, audit_logs.MCPCallDetails{Kind: "tool", Name: "search_logs", Site: "eu-1", Project: project,
		Outcome: "ok", Bytes: 120, DurationMs: 1500, Client: "claude-code"}, ok)

	resource := callDetails("resource", "dashboards", map[string]any{"uri": "obzly://sites/eu-1/projects/" +
		project + "/dashboards", "site": "eu-1"}, 10, nil, callMeta{})
	assert.Equal(t, project, resource.Project)

	refused := callDetails("tool", "x", nil, 0, &scopeError{"no"}, callMeta{})
	assert.Equal(t, "refused", refused.Outcome)
	failed := callDetails("tool", "x", nil, 0, &apiError{status: http.StatusForbidden, message: "access denied"},
		callMeta{})
	assert.Equal(t, "failed", failed.Outcome)
	assert.Equal(t, http.StatusForbidden, failed.Status)
	assert.Equal(t, "site_403", failed.Failure)
	timedOut := callDetails("tool", "x", nil, 0, context.DeadlineExceeded, callMeta{})
	assert.Equal(t, "timeout", timedOut.Failure)
}

// grantFor is a personal token's grant with scope (toolsets as stored).
func grantFor(scope access_tokens.TokenScope) *tokenGrant {
	sites, projects, toolsets := scope.Columns()
	token := &access_tokens.AccessToken{
		ID: uuid.New(), Kind: access_tokens.KindPersonal, Name: "Contoso agent", Scopes: access_tokens.ScopeMCPRead,
		ExpiresAt: time.Now().UTC().Add(time.Hour), ScopeSites: sites, ScopeProjects: projects, Toolsets: toolsets,
	}
	grant, err := newTokenGrant(token, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if err != nil {
		panic(err)
	}
	return grant
}

func withGrant(scope access_tokens.TokenScope) context.Context {
	return context.WithValue(context.Background(), grantKey{}, grantFor(scope))
}

// connectWithGrant is connectInMemory for every request type, with grant
// (nil: none) as verifyToken would store it.
func connectWithGrant(t *testing.T, server *mcp.Server, grant *tokenGrant) *mcp.ClientSession {
	t.Helper()
	info := &auth.TokenInfo{Expiration: time.Now().Add(time.Hour), Extra: map[string]any{
		userExtraKey: &users_models.User{ID: uuid.New(), Name: "Ada"}, tokenIDExtraKey: uuid.New(),
	}}
	if grant != nil {
		info.Extra[grantExtraKey] = grant
	}
	extra := &mcp.RequestExtra{TokenInfo: info}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			switch r := request.(type) {
			case *mcp.CallToolRequest:
				r.Extra = extra
			case *mcp.ReadResourceRequest:
				r.Extra = extra
			case *mcp.ListToolsRequest:
				r.Extra = extra
			case *mcp.ListResourcesRequest:
				r.Extra = extra
			case *mcp.ListResourceTemplatesRequest:
				r.Extra = extra
			}
			return next(ctx, method, request)
		}
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(context.Background(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}
