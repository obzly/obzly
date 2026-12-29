package mcp_server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On a control plane, a missing site is filled in when the token may use one
// site only.

func Test_MissingSite_WithOneUsableSite_IsFilledInEverywhere(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	project := uuid.NewString()
	for name, test := range map[string]struct {
		sites []string
		limit []string
		args  map[string]any
	}{
		"one site":                        {sites: []string{"eu-1"}},
		"empty site":                      {sites: []string{"eu-1"}, args: map[string]any{"site": ""}},
		"token limited to one of several": {sites: []string{"us-1", "eu-1"}, limit: []string{"eu-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			records := recordCalls(t)
			site := newControlPlaneFake(t, test.sites...)
			useLinkBase(t, "https://obzly.example.com", "")
			session := connectWithGrant(t, newServer(site.handler(), true, "test"),
				grantFor(access_tokens.TokenScope{Sites: test.limit, Toolsets: []string{"all"}}))
			args := map[string]any{"project": project, "since": "7d"}
			for key, value := range test.args {
				args[key] = value
			}

			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "search_logs",
				Arguments: args})

			require.NoError(t, err)
			require.False(t, result.IsError, resultText(result))
			assert.Equal(t, "/sites/eu-1/api/v1/logs/query/jobs/"+project, site.last().URL.Path)
			var answer struct {
				QueryID string `json:"queryId"`
				Note    string `json:"note"`
				UIURL   string `json:"uiUrl"`
			}
			require.NoError(t, json.Unmarshal([]byte(resultText(result)), &answer))
			assert.Contains(t, answer.Note, "read eu-1, the only one you can use")
			assert.Contains(t, answer.Note, "Still running", "the tool's own note stays")
			assert.Equal(t, "eu-1", linkQuery(t, answer.UIURL).Get("site"))
			entries := records.audited()
			require.Len(t, entries, 1)
			assert.Equal(t, "eu-1", entries[0].details.Site)

			result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_query_result",
				Arguments: map[string]any{"queryId": answer.QueryID}})
			require.NoError(t, err)
			require.False(t, result.IsError, resultText(result))
			assert.Equal(t, "/sites/eu-1/api/v1/logs/query/jobs/"+project+"/job-1", site.last().URL.Path,
				"the queryId holds the site")
		})
	}
}

func Test_MissingSite_WithSeveral_NamesTheTokensOwn(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	site := newControlPlaneFake(t, "ap-1", "eu-1", "us-1")
	session := connectWithGrant(t, newServer(site.handler(), true, "test"),
		grantFor(access_tokens.TokenScope{Sites: []string{"eu-1", "us-1"}, Toolsets: []string{"all"}}))

	for range 3 {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "log_fields",
			Arguments: map[string]any{"project": uuid.NewString()}})

		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, resultText(result), "pass one of eu-1, us-1 (")
		assert.NotContains(t, resultText(result), "ap-1")
	}
	assert.Len(t, site.requests, 1, "the site list is kept for a minute, and no site is called")
}

func Test_MissingSite_NeverFilledInForWritesFiltersAndQueryIDs(t *testing.T) {
	useOpenLimiters(t)
	project := uuid.NewString()
	newWriteServer(http.NotFoundHandler(), true, "test")
	for _, name := range []string{"create_silence", "expire_silence", "create_dashboard", "add_dashboard_panel",
		"list_sites", "whoami", "list_monitors", "monitor_status", "get_query_result", "query_result_sql",
		"cancel_query"} {
		tool, known := toolArgumentsOf(name)
		assert.True(t, known, name)
		assert.False(t, tool.needsSite, name)
	}
	for _, name := range []string{"list_projects", "search_logs", "cost_summary", "get_asset", "rum_apps"} {
		tool, _ := toolArgumentsOf(name)
		assert.True(t, tool.needsSite, name)
	}

	// The write itself is still refused, with one site or not.
	site := newControlPlaneFake(t, "eu-1")
	tools := &toolSet{exec: &apiExecutor{engine: site.handler(), controlPlane: true}}
	server := mcp.NewServer(&mcp.Implementation{Name: "writes", Version: "1"}, nil)
	server.AddReceivingMiddleware(callMiddleware, tools.siteMiddleware)
	var writeErr error
	mcp.AddTool(server, &mcp.Tool{Name: "create_silence"}, func(ctx context.Context, request *mcp.CallToolRequest,
		args createSilenceArgs,
	) (*mcp.CallToolResult, any, error) {
		_, writeErr = tools.planCreateSilence(ctx, &users_models.User{ID: uuid.New()}, writeCaller{}, args)
		return nil, nil, writeErr
	})
	_, err := connectInMemory(t, server).CallTool(context.Background(), &mcp.CallToolParams{Name: "create_silence",
		Arguments: map[string]any{"project": project, "duration": "1h", "comment": "maintenance",
			"matchers": []any{map[string]any{"name": "alertname", "value": "HighCPU"}}}})
	require.NoError(t, err)
	require.ErrorContains(t, writeErr, `"site" is required`)
	assert.Empty(t, site.requests)
}

func Test_SiteList_FailedLookup_IsKeptAndExpires(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	now := time.Now()
	usableSites.now = func() time.Time { return now }
	t.Cleanup(func() { usableSites.now = time.Now })
	down := true
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		switch {
		case r.URL.Path != "/api/v1/control-plane/sites":
			return map[string]any{"fields": []any{}}
		case down:
			return siteError{http.StatusInternalServerError, "failed to list sites"}
		}
		return []map[string]any{{"id": "eu-1"}}
	})
	session := connectInMemory(t, newServer(site.handler(), true, "test"))
	call := func() *mcp.CallToolResult {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "log_fields",
			Arguments: map[string]any{"project": uuid.NewString()}})
		require.NoError(t, err)
		return result
	}

	assert.Contains(t, resultText(call()), "call list_sites")
	call()
	assert.Len(t, site.requests, 1)
	down, now = false, now.Add(usableSitesTTL+time.Second)
	assert.False(t, call().IsError)
}

func Test_LogContext_NamesOnlyWhatIsMissing(t *testing.T) {
	tools := &toolSet{exec: &apiExecutor{engine: http.NotFoundHandler()}}
	args := logContextArgs{projectArgs: projectArgs{Project: uuid.NewString()}}
	args.Timestamp = "2026-12-01T10:00:00Z"
	_, err := tools.logContext(context.Background(), testUser(), args)
	require.ErrorContains(t, err, "logId is missing")
	assert.NotContains(t, err.Error(), "timestamp")

	args.LogID, args.Timestamp = "a", ""
	_, err = tools.logContext(context.Background(), testUser(), args)
	require.ErrorContains(t, err, "timestamp is missing")
	assert.NotContains(t, err.Error(), "logId")

	args.LogID, args.Timestamp = "", ""
	_, err = tools.logContext(context.Background(), testUser(), args)
	require.ErrorContains(t, err, "logId and timestamp are missing")

	args.LogID, args.Timestamp = "a", "yesterday"
	_, err = tools.logContext(context.Background(), testUser(), args)
	assert.ErrorContains(t, err, "timestamp must be the log's own")
}

// The SDK used to answer first, in schema terms.
func Test_LogContext_WithoutItsTimestamp_IsAnsweredByTheTool(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	session := connectInMemory(t, newServer(http.NotFoundHandler(), false, "test"))
	for missing, args := range map[string]map[string]any{
		"timestamp is missing":            {"project": uuid.NewString(), "logId": "a"},
		"logId and timestamp are missing": {"project": uuid.NewString()},
	} {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "log_context", Arguments: args})

		require.NoError(t, err)
		assert.Contains(t, resultText(result), missing+" - pass")
	}
}

func Test_MissingSite_OverTheRateLimit_LooksUpNoSites(t *testing.T) {
	useLimiter(t, &budgetLimiter{left: 0})
	site := newControlPlaneFake(t, "eu-1")
	session := connectInMemory(t, newServer(site.handler(), true, "test"))

	for range 5 {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "log_fields",
			Arguments: map[string]any{"project": uuid.NewString()}})
		require.NoError(t, err)
		assert.Contains(t, resultText(result), "rate limit reached")
	}

	assert.Empty(t, site.requests)
}

func Test_MissingSite_EveryCallCountsOnceAgainstTheLimit(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"runs":                {"project": uuid.NewString()},
		"refused by the SDK":  {"project": uuid.NewString(), "unknown": true},
		"refused by the tool": {},
	} {
		t.Run(name, func(t *testing.T) {
			limiter := &budgetLimiter{left: 10}
			useLimiter(t, limiter)
			site := newControlPlaneFake(t, "eu-1")
			session := connectInMemory(t, newServer(site.handler(), true, "test"))

			for range 3 {
				_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "log_fields", Arguments: args})
				require.NoError(t, err)
			}

			assert.Equal(t, 7, limiter.left)
		})
	}
}

func Test_SiteLookup_ParallelAndCancelledCalls_ShareOne(t *testing.T) {
	entered, release := make(chan struct{}, 20), make(chan struct{})
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		entered <- struct{}{}
		<-release
		return []map[string]any{{"id": "eu-1"}}
	})
	tools := &toolSet{exec: &apiExecutor{engine: site.handler(), controlPlane: true}}
	call := &mcpCall{user: testUser(), info: &auth.TokenInfo{}}
	left, leave := context.WithCancel(context.Background())
	first := make(chan []string)
	go func() { first <- tools.sitesOf(left, call) }()
	<-entered
	leave()
	assert.Empty(t, <-first, "a call that ended doesn't wait")

	found := make(chan []string, 10)
	for range cap(found) {
		go func() { found <- tools.sitesOf(context.Background(), call) }()
	}
	// Without sharing, each of them would ask for the list.
	assert.Never(t, func() bool { return len(entered) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
	close(release)

	for range cap(found) {
		assert.Equal(t, []string{"eu-1"}, <-found)
	}
	assert.Len(t, site.requests, 1)
}

// newControlPlaneFake lists sites and answers query jobs as still running.
func newControlPlaneFake(t *testing.T, sites ...string) *siteFake {
	t.Helper()
	return newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		if strings.HasSuffix(r.URL.Path, "/control-plane/sites") {
			listed := make([]map[string]any, 0, len(sites))
			for _, id := range sites {
				listed = append(listed, map[string]any{"id": id, "name": strings.ToUpper(id)})
			}
			return listed
		}
		return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "running",
			ExpiresAt: time.Now().Add(time.Hour)}
	})
}
