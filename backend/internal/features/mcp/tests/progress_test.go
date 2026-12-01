package mcp_server_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	mcp_server "obzly/internal/features/mcp"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_middleware "obzly/internal/features/users/middleware"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Before protocol 2026-07-28 the SDK doesn't tie a tool call to its HTTP
// request: a client that gave up left the query running to the tool's
// timeout, holding one of the user's query slots.
func Test_MCP_ClientOnAnOlderProtocolCancels_StopsTheUnderlyingQuery(t *testing.T) {
	for _, version := range []string{"2025-06-18", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			started := make(chan struct{})
			stopped := make(chan struct{})
			router := routerWith(func(protected *gin.RouterGroup) {
				protected.POST("/logs/query/execute/:projectId", func(c *gin.Context) {
					close(started)
					<-c.Request.Context().Done()
					close(stopped)
				})
			})
			server := httptest.NewServer(router)
			defer server.Close()
			owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
			session := connectWith(t, server.URL, createToken(t, router, owner), version, nil)

			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				<-started
				cancel()
			}()
			_, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "search_logs", Arguments: map[string]any{"project": uuid.NewString(), "countTotal": true},
			})

			require.Error(t, err)
			select {
			case <-stopped:
			case <-time.After(10 * time.Second):
				t.Fatal("the query kept running after the client cancelled")
			}
		})
	}
}

func Test_MCP_CallWithAProgressToken_GetsProgressWhileTheQueryRuns(t *testing.T) {
	var polls atomic.Int32
	router := routerWith(func(protected *gin.RouterGroup) {
		protected.POST("/logs/query/jobs/:projectId", func(c *gin.Context) {
			c.JSON(http.StatusOK, logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "running",
				Phase: "searching", Rows: 120, ExpiresAt: time.Now().UTC().Add(time.Hour)})
		})
		protected.GET("/logs/query/jobs/:projectId/:jobId", func(c *gin.Context) {
			job := logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "running", Phase: "searching",
				Rows: 120 * (int(polls.Add(1)) + 1), ExpiresAt: time.Now().UTC().Add(time.Hour)}
			if polls.Load() == 2 {
				job.Status, job.Page = "done", &logs_queryjobs.PageDTO{Columns: []string{"message"},
					Rows: [][]any{{"slow line"}}}
			}
			c.JSON(http.StatusOK, job)
		})
	})
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	var mu sync.Mutex
	var notes []*mcp.ProgressNotificationParams
	session := connectWith(t, server.URL, createToken(t, router, owner), "", &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, request *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			defer mu.Unlock()
			notes = append(notes, request.Params)
		},
	})

	params := &mcp.CallToolParams{Name: "search_logs", Arguments: map[string]any{"project": uuid.NewString()}}
	params.SetProgressToken("search-1")
	result, err := session.CallTool(context.Background(), params)

	require.NoError(t, err)
	require.False(t, result.IsError, text(result))
	assert.Contains(t, text(result), "slow line")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, notes, 2)
	assert.Equal(t, "search-1", notes[0].ProgressToken)
	assert.Contains(t, notes[0].Message, "120 rows found")
	assert.Contains(t, notes[1].Message, "240 rows found")
	assert.Greater(t, notes[1].Progress, notes[0].Progress)
}

func Test_MCP_LogPatterns_RunsAsAQueryJobAndAnswersInline(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("Patterns "+uuid.NewString()[:8], owner, router)
	marker := "pattern-" + uuid.NewString()[:8]
	storeLogs(t, project.ID, marker)
	session := connect(t, server.URL, createToken(t, router, owner))

	var result struct {
		Window map[string]string `json:"window"`
		Result struct {
			Patterns []map[string]any `json:"patterns"`
		} `json:"result"`
	}
	answer := callText(t, session, "log_patterns", map[string]any{"project": project.ID.String(), "since": "1h"})
	require.NoError(t, json.Unmarshal([]byte(answer), &result), answer)

	assert.NotEmpty(t, result.Window["from"])
	require.NotEmpty(t, result.Result.Patterns, answer)
	assert.Contains(t, answer, marker)
}

func routerWith(routes func(protected *gin.RouterGroup)) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1")
	protected.Use(users_middleware.AuthMiddleware(users_services.GetUserService()))
	access_tokens.GetAccessTokenController().RegisterRoutes(protected)
	routes(protected)
	router.Any("/mcp", gin.WrapH(mcp_server.NewHandler(router, false, "test")))
	return router
}

func connectWith(
	t *testing.T, baseURL, token, version string, options *mcp.ClientOptions,
) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, options)
	var sessionOptions *mcp.ClientSessionOptions
	if version != "" {
		sessionOptions = &mcp.ClientSessionOptions{ProtocolVersion: version}
	}
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token, http.DefaultTransport}},
	}, sessionOptions)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}
