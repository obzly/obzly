package publichosts

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

const publicHost = "rum.example.com"

// serve reports the status and whether anything behind the middleware ran.
func serve(method, host, target string, headers map[string]string) (int, bool) {
	gin.SetMode(gin.TestMode)
	reached := false
	r := gin.New()
	r.Use(Middleware([]string{publicHost}))
	r.Use(func(*gin.Context) { reached = true }) // stands for session, auth and logging
	r.NoRoute(func(ctx *gin.Context) { ctx.Status(http.StatusOK) })

	req := httptest.NewRequest(method, "/", nil)
	req.URL.Path, req.Host = target, host
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, reached
}

func Test_Middleware_OnAPublicHost_ServesOnlyTheVisitorPaths(t *testing.T) {
	for _, path := range []string{
		"/rum/v1/obzly-rum.js", "/v1/rum", "/v1/rum/config", "/ingest/prod-eu/v1/rum", "/ingest/prod-eu/v1/rum/config",
		"/api/v1/system/health",
	} {
		_, reached := serve(http.MethodGet, publicHost, path, nil)
		assert.True(t, reached, path)
	}
	for _, path := range []string{
		"/", "/index.html", "/login", "/runtime-config.js", "/assets/index.js",
		"/api/v1/users/signin", "/api/v1/projects", "/api/v1/system/info", "/api/v1/system/health/",
		"/sites/prod-eu/api/v1/projects", "/mcp", "/oauth/token", "/oauth/register", "/.well-known/jwks.json", "/scim/v2/Users",
		"/v1/logs", "/v1/traces", "/v1/rum/registry", "/v1/rum/", "/v1/RUM",
		"/ingest/prod-eu/v1/logs", "/ingest/prod-eu/v1/rum/registry", "/ingest//v1/rum", "/ingest/a/b/v1/rum",
		"/rum/v1/", "/rum/v1/../../index.html", "/rum/v1/..", "/rum/v1/a/b.js", "/rum/v2/obzly-rum.js",
		"//v1/rum", "/ingest/x/../../api/v1/projects/v1/rum",
	} {
		status, reached := serve(http.MethodGet, publicHost, path, nil)
		assert.Equal(t, http.StatusNotFound, status, path)
		assert.False(t, reached, "%s got past the middleware", path)
	}
	status, reached := serve(http.MethodPost, publicHost, "/api/v1/users/signin", nil)
	assert.Equal(t, http.StatusNotFound, status)
	assert.False(t, reached, "sign-in")
}

func Test_Middleware_MatchesTheHostHoweverItIsWritten(t *testing.T) {
	for _, host := range []string{
		"rum.example.com", "RUM.Example.com", "rum.example.com:8443", "rum.example.com.", "rum.example.com.:443",
		"rum.example.com:1:2",
	} {
		_, reached := serve(http.MethodGet, host, "/api/v1/projects", nil)
		assert.False(t, reached, host)
	}
	for _, host := range []string{"obzly.example.com", "a.rum.example.com", "rum.example.com.evil.example", "", "[::1]:80"} {
		_, reached := serve(http.MethodGet, host, "/api/v1/projects", nil)
		assert.True(t, reached, host)
	}
}

// A proxy may rewrite Host and keep the real one here.
func Test_Middleware_AForwardedPublicHost_IsPublicToo(t *testing.T) {
	_, forwarded := serve(http.MethodGet, "obzly:4005", "/api/v1/projects",
		map[string]string{"X-Forwarded-Host": "cdn.example.com, rum.example.com"})
	_, claimed := serve(http.MethodGet, publicHost, "/api/v1/projects",
		map[string]string{"X-Forwarded-Host": "obzly.example.com"})

	assert.False(t, forwarded)
	assert.False(t, claimed, "a header can't lift the restriction")
}

// Anyone can send X-Forwarded-Host to the app's own host. A cache in front of it must
// not keep the answer, or everyone's UI files would be missing.
func Test_Middleware_TheRefusal_IsNeverCached(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Middleware([]string{publicHost}))
	req := httptest.NewRequest(http.MethodGet, "https://obzly.example.com/assets/index.js", nil)
	req.Header.Set("X-Forwarded-Host", publicHost)
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
}

func Benchmark_Middleware_OnTheAppsOwnHost(b *testing.B) {
	hosts := []string{publicHost}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	req.Host = "obzly.example.com"
	b.ReportAllocs()
	for b.Loop() {
		if isPublic(req, hosts) {
			b.Fatal("not a public host")
		}
	}
}
