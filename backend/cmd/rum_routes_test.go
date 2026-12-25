package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	logs_testsupport "obzly/internal/features/logs/testsupport"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	rum_apps "obzly/internal/features/rum/apps"
	spans_testsupport "obzly/internal/features/spans/testsupport"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_SetUpSiteRoutes_VisitorsNeedNoSession(t *testing.T) {
	logs_testsupport.SetupRepository()
	spans_testsupport.SetupRepository()
	metrics_testsupport.SetupRepository()
	require.NoError(t, rum_apps.Refresh(t.Context())) // main does before serving
	router := gin.New()
	v1 := router.Group("/api/v1")
	protected := v1.Group("", func(ctx *gin.Context) { ctx.AbortWithStatus(http.StatusForbidden) })
	setUpSiteRoutes(router, v1, protected)

	for _, call := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/v1/rum/config?key=obz_rum_unknown", http.StatusNotFound},
		{http.MethodPost, "/v1/rum?key=obz_rum_unknown", http.StatusUnauthorized},
		{http.MethodOptions, "/v1/rum", http.StatusNoContent},
		{http.MethodGet, "/v1/rum/registry", http.StatusUnauthorized},
		{http.MethodPost, "/v1/logs", http.StatusUnauthorized},
	} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(call.method, call.path, nil))
		assert.Equal(t, call.status, recorder.Code, call.path)
	}
}

// A visitor's slow request is cut off through its connection, which the gzip
// writer hides from the receiver.
func Test_GzipResponse_LeavesVisitorPathsAlone(t *testing.T) {
	compresses := gzipResponse(t.TempDir(), "")
	for path, want := range map[string]bool{
		"/v1/rum": false, "/v1/rum/config": false, "/ingest/site-1/v1/rum": false, "/v1/logs": true,
	} {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, path, nil)
		ctx.Request.Header.Set("Accept-Encoding", "gzip, br")
		assert.Equal(t, want, compresses(ctx), path)
	}
}
