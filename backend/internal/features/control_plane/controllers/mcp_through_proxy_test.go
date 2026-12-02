package control_plane_controllers

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	control_plane_models "obzly/internal/features/control_plane/models"
	control_plane_repositories "obzly/internal/features/control_plane/repositories"
	control_plane_services "obzly/internal/features/control_plane/services"
	mcp_server "obzly/internal/features/mcp"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression: MCP GET calls through the in-process Site proxy had a nil body and a
// writer without CloseNotify, and panicked.
func Test_MCP_OnControlPlane_ListsProjectsThroughTheSiteProxy(t *testing.T) {
	session, siteID := connectThroughControlPlane(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/projects" {
			return false
		}
		_, _ = w.Write([]byte(`{"projects":[{"id":"11111111-1111-1111-1111-111111111111","name":"Payments"}]}`))
		return true
	})

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_projects", Arguments: map[string]any{"site": siteID},
	})
	require.NoError(t, err)
	text := result.Content[0].(*mcp.TextContent).Text
	require.False(t, result.IsError, text)
	assert.True(t, strings.Contains(text, "Payments"), text)
}

func Test_MCP_OnControlPlane_ListsEveryToolAndQueriesThroughTheSiteProxy(t *testing.T) {
	projectID := "11111111-1111-1111-1111-111111111111"
	searchedThrough := time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339Nano)
	session, siteID := connectThroughControlPlane(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v1/logs/query/jobs/" + projectID, "/api/v1/logs/query/jobs/" + projectID + "/job-1":
			_, _ = w.Write([]byte(`{"id":"job-1","kind":"search","status":"done","rows":1,"truncated":true,` +
				`"searchedThrough":"` + searchedThrough + `","page":{"columns":["timestamp","level","message",` +
				`"fields","trace_id","span_id","client_ip","id"],"rows":[["2026-09-24T06:00:00Z","error","boom",` +
				`null,"","","","l1"]],"offset":0}}`))
		case "/api/v1/metrics/query/promql/" + projectID:
			_, _ = w.Write([]byte(`{"resultType":"matrix","stepSeconds":60,"series":[{"labels":{"pod":"a"},` +
				`"points":[{"timestamp":"2026-09-24T06:00:00Z","value":2}]}]}`))
		case "/api/v1/traces/query/get/" + projectID + "/abc123":
			_, _ = w.Write([]byte(`{"traceId":"abc123","spans":[{"spanId":"s1","name":"GET /"}]}`))
		default:
			return false
		}
		return true
	})

	tools, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(tools.Tools), 27)
	for _, tool := range tools.Tools {
		schema, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		assert.Contains(t, string(schema), `"site"`, tool.Name)
		if tool.Name == "cancel_query" {
			// It stops the caller's own query job: not read-only, but destroys nothing.
			assert.False(t, *tool.Annotations.DestructiveHint, tool.Name)
			continue
		}
		assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
	}

	logs := callThroughControlPlane(t, session, "search_logs", map[string]any{"site": siteID, "project": projectID})
	assert.Contains(t, logs, `"partial":true`)
	assert.Contains(t, logs, `"searchedThrough":"`+searchedThrough+`"`)
	assert.Contains(t, logs, `"totalMatches":null`)
	var started struct {
		QueryID string `json:"queryId"`
	}
	require.NoError(t, json.Unmarshal([]byte(logs), &started))
	// The queryId carries its site: polling needs no site argument.
	again := callThroughControlPlane(t, session, "get_query_result", map[string]any{"queryId": started.QueryID})
	assert.Contains(t, again, `"message":"boom"`)
	metrics := callThroughControlPlane(t, session, "query_metrics",
		map[string]any{"site": siteID, "project": projectID, "promql": "up"})
	assert.Contains(t, metrics, `"points":[[1790229600,2]]`)
	trace := callThroughControlPlane(t, session, "get_trace",
		map[string]any{"site": siteID, "project": projectID, "traceId": "abc123"})
	assert.Contains(t, trace, `"spanId":"s1"`)
	assert.Contains(t, trace, `"untrustedData"`)
}

// A slow insight runs as a Site query job through the proxy; its short
// queryId names the site, so get_query_result needs none.
func Test_MCP_OnControlPlane_SlowInsightRunsAsAJobThroughTheSiteProxy(t *testing.T) {
	projectID := "11111111-1111-1111-1111-111111111111"
	expires := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	session, siteID := connectThroughControlPlane(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/logs/query/jobs/"+projectID:
			var started struct {
				Kind    string          `json:"kind"`
				Request json.RawMessage `json:"request"`
			}
			if json.NewDecoder(r.Body).Decode(&started) != nil || started.Kind != "volume" {
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			_, _ = w.Write([]byte(`{"id":"job-v","kind":"volume","status":"running","expiresAt":"` + expires + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/logs/query/jobs/"+projectID+"/job-v":
			_, _ = w.Write([]byte(`{"id":"job-v","kind":"volume","status":"done","result":{"services":` +
				`[{"name":"checkout","total":42}],"days":[]}}`))
		default:
			return false
		}
		return true
	})

	running := callThroughControlPlane(t, session, "log_volume", map[string]any{"site": siteID, "project": projectID})
	var started struct {
		Status  string `json:"status"`
		QueryID string `json:"queryId"`
	}
	require.NoError(t, json.Unmarshal([]byte(running), &started))
	assert.Equal(t, "running", started.Status)
	assert.Len(t, started.QueryID, 14)
	done := callThroughControlPlane(t, session, "get_query_result", map[string]any{"queryId": started.QueryID})
	assert.Contains(t, done, `"checkout"`)
}

// A token limited to one Site and one project: lists show only those, and a
// call to another Site or project is refused before the proxy forwards it.
func Test_MCP_OnControlPlane_ATokenLimitedToASiteAndProject_ReachesNothingElse(t *testing.T) {
	allowed, other := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	var paths []string
	session, siteID := connectThroughControlPlaneWith(t, func(w http.ResponseWriter, r *http.Request) bool {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"` + allowed + `","name":"Payments"},` +
				`{"id":"` + other + `","name":"Payroll"}]}`))
		case "/api/v1/metrics/query/promql/" + allowed, "/api/v1/metrics/query/promql/" + other:
			_, _ = w.Write([]byte(`{"resultType":"vector","series":[]}`))
		default:
			return false
		}
		return true
	}, func(siteID string) access_tokens.CreateAccessTokenRequestDTO {
		return access_tokens.CreateAccessTokenRequestDTO{Sites: []string{siteID}, Projects: []string{allowed}}
	})
	secondSite := "mcp-" + uuid.NewString()[:8]
	require.NoError(t, (&control_plane_repositories.SiteRepository{}).Create(&control_plane_models.Site{
		ID: secondSite, Name: "US", ApiURL: "https://us.example.com", Enabled: true,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}))
	grants, err := (&control_plane_repositories.GrantRepository{}).ListForSite(siteID)
	require.NoError(t, err)
	require.NotEmpty(t, grants)
	require.NoError(t, (&control_plane_repositories.GrantRepository{}).Create(&control_plane_models.SiteGrant{
		UserID: grants[0].UserID, SiteID: secondSite, Role: "ADMIN", CreatedBy: grants[0].UserID,
	}))

	sites := callThroughControlPlane(t, session, "list_sites", map[string]any{})
	assert.Contains(t, sites, siteID)
	assert.NotContains(t, sites, secondSite)
	projects := callThroughControlPlane(t, session, "list_projects", map[string]any{"site": siteID})
	assert.Contains(t, projects, "Payments")
	assert.NotContains(t, projects, "Payroll")
	callThroughControlPlane(t, session, "query_metrics",
		map[string]any{"site": siteID, "project": allowed, "promql": "up"})

	for _, args := range []map[string]any{
		{"site": siteID, "project": other, "promql": "up"},
		{"site": siteID, "project": "Payroll", "promql": "up"},
		{"site": secondSite, "project": allowed, "promql": "up"},
	} {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "query_metrics", Arguments: args})
		require.NoError(t, err)
		assert.True(t, result.IsError, args)
	}
	assert.NotContains(t, paths, "/api/v1/metrics/query/promql/"+other)
}

// connectThroughControlPlane serves MCP on a control plane whose one Site is
// a fake: site answers a request (returning true) or it is a 404.
func connectThroughControlPlane(
	t *testing.T, site func(http.ResponseWriter, *http.Request) bool,
) (*mcp.ClientSession, string) {
	t.Helper()
	return connectThroughControlPlaneWith(t, site, func(string) access_tokens.CreateAccessTokenRequestDTO {
		// Every read toolset, so every read tool is listed.
		return access_tokens.CreateAccessTokenRequestDTO{Toolsets: slices.DeleteFunc(access_tokens.AllToolsets(),
			func(name string) bool { return name == access_tokens.ToolsetWrite })}
	})
}

// connectThroughControlPlaneWith is connectThroughControlPlane with a token
// created from request (given the Site's id).
func connectThroughControlPlaneWith(
	t *testing.T, site func(http.ResponseWriter, *http.Request) bool,
	request func(siteID string) access_tokens.CreateAccessTokenRequestDTO,
) (*mcp.ClientSession, string) {
	t.Helper()
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	t.Cleanup(control_plane_services.SetEgressPolicyForTests(func(net.IP) error { return nil }))

	siteServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/site/exchange" {
			_ = json.NewEncoder(w).Encode(map[string]string{"token": fakeToken(7)})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+fakeToken(7) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !site(w, r) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(siteServer.Close)

	user := &users_models.User{
		ID: uuid.New(), Email: "mcp-cp-" + uuid.NewString()[:8] + "@example.com", Name: "MCP",
		PasswordCreationTime: time.Now().UTC(), Role: users_enums.UserRoleMember,
		Status: users_enums.UserStatusActive, CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, (&users_repositories.UserRepository{}).CreateUser(user))
	siteID := "mcp-" + uuid.NewString()[:8]
	require.NoError(t, (&control_plane_repositories.SiteRepository{}).Create(&control_plane_models.Site{
		ID:        siteID,
		Name:      "EU",
		ApiURL:    siteServer.URL,
		Enabled:   true,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}))
	require.NoError(t, (&control_plane_repositories.GrantRepository{}).Create(&control_plane_models.SiteGrant{
		UserID: user.ID, SiteID: siteID, Role: "ADMIN", CreatedBy: user.ID,
	}))
	create := request(siteID)
	create.Name, create.ExpiresInDays = "cp", 30
	token, err := access_tokens.GetAccessTokenService().Create(user, &create, true)
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gin.Recovery())
	fakeAuth := func(c *gin.Context) { c.Set("user", user); c.Next() }
	GetProxyController().RegisterRoutes(router, fakeAuth, func(c *gin.Context) { c.Next() })
	GetSiteController().RegisterRoutes(router.Group("/api/v1", fakeAuth))
	router.Any("/mcp", gin.WrapH(mcp_server.NewHandler(router, true, "test")))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   server.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearerTransport(token.Token)},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session, siteID
}

func callThroughControlPlane(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	text := result.Content[0].(*mcp.TextContent).Text
	require.False(t, result.IsError, text)
	return text
}

type bearerRoundTripper string

func (b bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func bearerTransport(token string) http.RoundTripper {
	return bearerRoundTripper(token)
}
