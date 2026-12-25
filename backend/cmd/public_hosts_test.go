package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"obzly/internal/config"
	logs_testsupport "obzly/internal/features/logs/testsupport"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	spans_testsupport "obzly/internal/features/spans/testsupport"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On a host published to visitors, every route but RUM's is refused by the router main
// builds before any other middleware runs: they would log, count or answer in their
// own way.
func Test_NewRouter_PublicHosts_RefuseEveryOtherRouteFirst(t *testing.T) {
	logs_testsupport.SetupRepository()
	spans_testsupport.SetupRepository()
	metrics_testsupport.SetupRepository()
	open := []string{
		"/v1/rum", "/v1/rum/config", "/ingest/:siteId/v1/rum", "/ingest/:siteId/v1/rum/config", "/api/v1/system/health",
	}

	for name, setUp := range map[string]func(r *gin.Engine){
		"single install": setUpRoutes,
		"control plane":  func(r *gin.Engine) { setUpControlPlaneRoutes(r, r.Group("/api/v1")) },
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			env := config.GetEnv()
			env.PublicURL, env.RumPublicHosts = "https://obzly.example.com", "rum.example.com"
			router, err := newRouter(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})), env)
			require.NoError(t, err)
			setUp(router)
			mountFrontend(router)
			logged.Reset()
			send := func(host, method, path string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(method, path, nil)
				request.Host = host
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				return recorder
			}

			routes := router.Routes()
			require.Greater(t, len(routes), 20)
			for _, route := range append(routes, gin.RouteInfo{Method: http.MethodGet, Path: "/"},
				gin.RouteInfo{Method: http.MethodGet, Path: "/index.html"}) {
				if slices.Contains(open, route.Path) {
					continue
				}
				path := strings.NewReplacer(":", "", "*", "").Replace(route.Path)
				answer := send("rum.example.com", route.Method, path)
				assert.Equal(t, http.StatusNotFound, answer.Code, route.Path)
				assert.Equal(t, "{}", answer.Body.String(), route.Path)
				assert.Len(t, answer.Header(), 3, "only the content type, nosniff and no-store: %s", route.Path)
				assert.Equal(t, "no-store", answer.Header().Get("Cache-Control"), route.Path)
			}
			assert.Empty(t, logged.String())

			// The same router on the app's own host does run them.
			send("obzly.example.com", http.MethodGet, "/no-such-page")
			assert.Contains(t, logged.String(), "/no-such-page")
			if name == "control plane" {
				assert.Equal(t, http.StatusNoContent, send("rum.example.com", http.MethodOptions, "/ingest/a/v1/rum").Code)
			} else {
				assert.Equal(t, http.StatusNoContent, send("rum.example.com", http.MethodOptions, "/v1/rum").Code)
			}
		})
	}
}
