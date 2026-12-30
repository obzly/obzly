package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"obzly/internal/config"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Through a real server and client, as main serves every mode: a crash must never
// look like an empty or complete answer, with and without gzip.
func Test_NewRouter_WhenAHandlerPanics_TheClientSeesAFailure(t *testing.T) {
	for name, test := range map[string]struct {
		handler gin.HandlerFunc
		// broken: the response had started, so the connection is cut instead of a 500.
		broken bool
		logged string
	}{
		"before writing": {func(*gin.Context) { panic("a real bug") }, false, "a real bug"},
		"with headers set": {func(ctx *gin.Context) {
			ctx.Header("Content-Type", "text/csv")
			ctx.Header("Content-Length", "5000")
			ctx.Header("Content-Disposition", "attachment")
			ctx.Status(http.StatusAccepted)
			panic("a real bug")
		}, false, "a real bug"},
		"after part of the body": {func(ctx *gin.Context) {
			ctx.String(http.StatusOK, `{"logs":[`)
			panic("a real bug")
		}, true, "a real bug"},
		"in an event stream": {func(ctx *gin.Context) {
			ctx.Header("Content-Type", "text/event-stream")
			_, _ = ctx.Writer.WriteString("data: 1\n\n")
			ctx.Writer.Flush()
			panic("a real bug")
		}, true, "a real bug"},
		"in an event stream before its first event": {func(ctx *gin.Context) {
			ctx.Header("Content-Type", "text/event-stream")
			ctx.Writer.Flush()
			panic("a real bug")
		}, true, "a real bug"},
		"a proxied answer that stops halfway": {func(ctx *gin.Context) {
			ctx.String(http.StatusOK, `{"logs":[`)
			ctx.Writer.Flush()
			panic(http.ErrAbortHandler)
		}, true, "left mid-response"},
	} {
		for _, encoding := range []string{"gzip", "identity"} {
			t.Run(name+", "+encoding, func(t *testing.T) {
				var logged bytes.Buffer
				log := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
				router, err := newRouter(log, config.GetEnv())
				require.NoError(t, err)
				router.GET("/api/v1/crash", test.handler)
				server := httptest.NewServer(router)
				defer server.Close()
				request, err := http.NewRequest(http.MethodGet, server.URL+"/api/v1/crash?api_key=secret-value", nil)
				require.NoError(t, err)
				request.Header.Set("Accept-Encoding", encoding)

				response, err := server.Client().Do(request)
				var body []byte
				if err == nil {
					body, err = io.ReadAll(response.Body)
					_ = response.Body.Close()
				}
				server.Close()

				if test.broken {
					require.Error(t, err, "the client must notice that the answer isn't complete")
				} else {
					require.NoError(t, err)
					assert.Equal(t, http.StatusInternalServerError, response.StatusCode)
					assert.JSONEq(t, `{"error":"Internal server error"}`, string(body))
					assert.Empty(t, response.Header.Get("Content-Encoding"))
					assert.Empty(t, response.Header.Get("Content-Disposition"))
					assert.Contains(t, response.Header.Get("Content-Type"), "application/json")
				}
				assert.Contains(t, logged.String(), test.logged)
				assert.NotContains(t, logged.String(), "secret-value")
				if test.logged == "a real bug" {
					assert.Equal(t, 1, strings.Count(logged.String(), "request handler panicked"))
					assert.Contains(t, logged.String(), "status=500", "the request line and metrics count a failure")
				} else {
					assert.NotContains(t, logged.String(), "level=ERROR")
				}
			})
		}
	}
}

func Test_NewRouter_WhenNothingPanics_StillCompresses(t *testing.T) {
	router, err := newRouter(slog.New(slog.DiscardHandler), config.GetEnv())
	require.NoError(t, err)
	router.GET("/api/v1/fine", func(ctx *gin.Context) { ctx.String(http.StatusOK, "fine") })
	request := httptest.NewRequest(http.MethodGet, "/api/v1/fine", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, request)

	assert.Equal(t, "gzip", recorder.Header().Get("Content-Encoding"))
	reader, err := gzip.NewReader(recorder.Body)
	require.NoError(t, err)
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "fine", string(body))
}
