package requestlog_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"obzly/internal/util/requestlog"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func testRouter(logBuf *bytes.Buffer) *gin.Engine {
	gin.SetMode(gin.TestMode)
	log := slog.New(slog.NewTextHandler(logBuf, nil))

	router := gin.New()
	router.Use(requestlog.Middleware(log))
	router.GET("/ping", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	return router
}

// An api_key passed as a query parameter must never appear in plaintext in the log.
func Test_Middleware_RedactsApiKeyQueryParam(t *testing.T) {
	var logBuf bytes.Buffer
	router := testRouter(&logBuf)

	req, _ := http.NewRequest(http.MethodGet, "/ping?api_key=super-secret-value&service=checkout", nil)
	router.ServeHTTP(httptest.NewRecorder(), req)

	logOutput := logBuf.String()
	assert.NotContains(t, logOutput, "super-secret-value")
	assert.Contains(t, logOutput, "REDACTED")
	assert.Contains(t, logOutput, "service=checkout", "non-sensitive query params should still be logged")
}

// Invite tokens, OAuth codes and states and other secrets in the query are redacted too.
func Test_Middleware_RedactsInviteCodeStateAndTokenQueryParams(t *testing.T) {
	var logBuf bytes.Buffer
	router := testRouter(&logBuf)

	req, _ := http.NewRequest(http.MethodGet,
		"/ping?invite=invite-secret&code=code-secret&state=state-secret&Token=token-secret&page=2", nil)
	router.ServeHTTP(httptest.NewRecorder(), req)

	logOutput := logBuf.String()
	for _, secret := range []string{"invite-secret", "code-secret", "state-secret", "token-secret"} {
		assert.NotContains(t, logOutput, secret)
	}
	assert.Contains(t, logOutput, "page=2")
}

// A path containing an encoded newline must not inject a second, fake log line.
func Test_Middleware_NewlineInPathDoesNotForgeLogLines(t *testing.T) {
	var logBuf bytes.Buffer
	router := testRouter(&logBuf)

	// What gin hands the middleware after URL-decoding %0a: a literal newline.
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.URL.Path = "/ping\nlevel=ERROR msg=\"fabricated log line\""
	router.ServeHTTP(httptest.NewRecorder(), req)

	logOutput := logBuf.String()
	// slog escapes the newline inside a quoted value, so there is still one line.
	assert.Equal(t, 1, bytes.Count(logBuf.Bytes(), []byte("\n")),
		"the embedded newline must not produce an extra log line: %q", logOutput)
}

// Ingest calls and probes that succeed quickly are Debug; a failing or slow
// one, and every other request, stays visible.
func Test_Middleware_LogsRoutineRequestsAtDebugUnlessTheyFail(t *testing.T) {
	var logBuf bytes.Buffer
	gin.SetMode(gin.TestMode)
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	router := gin.New()
	router.Use(requestlog.Middleware(log))
	router.POST("/v1/logs", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.POST("/v1/traces", func(ctx *gin.Context) { ctx.Status(http.StatusServiceUnavailable) })
	router.GET("/api/v1/projects", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.GET("/", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.GET("/assets/app.js", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.POST("/ingest/:siteId/v1/:signal", func(ctx *gin.Context) {
		if ctx.Param("signal") == "traces" {
			ctx.Status(http.StatusUnauthorized)
		}
	})
	for _, path := range []string{
		"/api/v1/synthetics/probe/config", "/api/v1/shared-config/:siteId", "/api/v1/site-plans/:siteId", "/api/v1/shared-config-key",
		"/api/v1/synthetics/probe/cloud/:id/token", "/api/v1/synthetics/probe/tasks/:id/cloud-token",
	} {
		router.GET(path, func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	}

	for _, request := range []struct{ method, path, level string }{
		{http.MethodPost, "/v1/logs", "level=DEBUG"},
		{http.MethodGet, "/", "level=DEBUG"},
		{http.MethodGet, "/assets/app.js", "level=INFO"},
		{http.MethodPost, "/v1/traces", "level=WARN"},
		{http.MethodGet, "/api/v1/projects", "level=INFO"},
		{http.MethodPost, "/ingest/site-1/v1/logs", "level=DEBUG"},
		{http.MethodPost, "/ingest/site-1/v1/traces", "level=INFO"},
		{http.MethodGet, "/api/v1/synthetics/probe/config", "level=DEBUG"},
		{http.MethodGet, "/api/v1/synthetics/probe/cloud/c-1/token", "level=INFO"},
		{http.MethodGet, "/api/v1/synthetics/probe/tasks/t-1/cloud-token", "level=INFO"},
		{http.MethodGet, "/api/v1/shared-config/site-1", "level=DEBUG"},
		{http.MethodGet, "/api/v1/site-plans/site-1", "level=DEBUG"},
		{http.MethodGet, "/api/v1/shared-config-key", "level=INFO"},
	} {
		logBuf.Reset()
		req, _ := http.NewRequest(request.method, request.path, nil)
		router.ServeHTTP(httptest.NewRecorder(), req)
		assert.Contains(t, logBuf.String(), request.level, request.path)
	}
}

// The probes' long poll always takes its 25 s: that is not slow, a failed one
// is still logged, and other routine requests still count as slow after 1 s.
func Test_Middleware_LongPollIsNotLoggedAsSlow(t *testing.T) {
	const tasksPath = "/api/v1/synthetics/probe/tasks"
	for _, test := range []struct {
		path, level string
		status      int
	}{
		{tasksPath, "level=DEBUG", http.StatusNoContent},
		{tasksPath, "level=INFO", http.StatusTooManyRequests},
		{tasksPath, "level=WARN", http.StatusServiceUnavailable},
		{"/api/v1/synthetics/probe/config", "level=INFO", http.StatusOK},
	} {
		synctest.Test(t, func(t *testing.T) {
			var logBuf bytes.Buffer
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(requestlog.Middleware(
				slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
			router.GET(test.path, func(ctx *gin.Context) {
				time.Sleep(25 * time.Second)
				ctx.Status(test.status)
			})

			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, test.path, nil))

			assert.Contains(t, logBuf.String(), test.level, "%s %d", test.path, test.status)
		})
	}
}

// Visitors of other websites send these: no address, no query, and refusals
// can't fill the log.
func Test_Middleware_VisitorDataPaths_LogNoAddressAndNoQuery(t *testing.T) {
	var logBuf bytes.Buffer
	gin.SetMode(gin.TestMode)
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	router := gin.New()
	router.Use(requestlog.Middleware(log))
	router.NoRoute(func(ctx *gin.Context) {
		status, _ := strconv.Atoi(ctx.GetHeader("X-Status"))
		ctx.Status(status)
	})

	for _, test := range []struct {
		path, level string
		status      int
		visitor     bool
	}{
		{"/v1/rum", "level=DEBUG", http.StatusNoContent, true},
		{"/v1/rum/config", "level=DEBUG", http.StatusNotFound, true},
		{"/v1/rum", "level=DEBUG", http.StatusTooManyRequests, true},
		{"/v1/rum", "level=DEBUG", http.StatusServiceUnavailable, true},
		{"/v1/rum", "level=WARN", http.StatusInternalServerError, true},
		{"/ingest/site-1/v1/rum", "level=DEBUG", http.StatusUnauthorized, true},
		{"/ingest/site-1/v1/rum/config", "level=DEBUG", http.StatusOK, true},
		{"/rum/v1/obzly-rum.js", "level=DEBUG", http.StatusOK, true},
		{"/rum/v1/obzly-rum.js", "level=DEBUG", http.StatusNotModified, true},
		{"/rum/v1/missing.js", "level=DEBUG", http.StatusNotFound, true},
		{"/rum/v1", "level=DEBUG", http.StatusNotFound, true},
		{"/rum/v10/x", "level=INFO", http.StatusNotFound, false},
		{"/ingest/site-1/rum/v1/x", "level=INFO", http.StatusNotFound, false},
		{"/ingest/site-1/v1/logs", "level=DEBUG", http.StatusOK, false},
		{"/v1/rumba", "level=INFO", http.StatusNotFound, false},
	} {
		logBuf.Reset()
		req := httptest.NewRequest(http.MethodPost, test.path+"?key=obz_rum_k&page=secret-page", nil)
		req.RemoteAddr = "203.0.113.77:4711"
		req.Header.Set("X-Status", strconv.Itoa(test.status))
		router.ServeHTTP(httptest.NewRecorder(), req)

		line := logBuf.String()
		assert.Contains(t, line, test.level, "%s %d", test.path, test.status)
		if test.visitor {
			assert.NotContains(t, line, "203.0.113")
			assert.NotContains(t, line, "obz_rum_k")
			assert.NotContains(t, line, "secret-page")
		} else {
			assert.Contains(t, line, "203.0.113.77")
		}
	}
}

// A proxy aborting because the client left is not a crash: no stack, no
// header dump, and other panics still reach gin.Recovery.
func Test_AbortRecovery_EndsAbortedRequestsQuietlyAndPassesOtherPanicsOn(t *testing.T) {
	var logBuf bytes.Buffer
	gin.SetMode(gin.TestMode)
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	router := gin.New()
	router.Use(gin.CustomRecoveryWithWriter(&logBuf, func(ctx *gin.Context, _ any) {
		ctx.AbortWithStatus(http.StatusInternalServerError)
	}))
	router.Use(requestlog.AbortRecovery(log))
	router.GET("/stream", func(*gin.Context) { panic(http.ErrAbortHandler) })
	router.GET("/bug", func(*gin.Context) { panic("a real bug") })

	aborted := httptest.NewRecorder()
	router.ServeHTTP(aborted, httptest.NewRequest(http.MethodGet, "/stream", nil))
	quiet := logBuf.String()
	logBuf.Reset()
	crashed := httptest.NewRecorder()
	router.ServeHTTP(crashed, httptest.NewRequest(http.MethodGet, "/bug", nil))

	assert.Contains(t, quiet, "the client left mid-response")
	assert.NotContains(t, quiet, "panic")
	assert.Equal(t, http.StatusInternalServerError, crashed.Code)
	assert.Contains(t, logBuf.String(), "a real bug")
}
