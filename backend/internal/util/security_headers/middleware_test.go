package security_headers_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"obzly/internal/util/security_headers"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func testRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(security_headers.Middleware())
	router.GET("/ping", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	return router
}

func Test_Middleware_SetsBaselineHeaders(t *testing.T) {
	router := testRouter()

	req, _ := http.NewRequest(http.MethodGet, "/ping", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", recorder.Header().Get("X-Frame-Options"))
	assert.Equal(t, security_headers.ContentSecurityPolicy, recorder.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "strict-origin-when-cross-origin", recorder.Header().Get("Referrer-Policy"))
}

func Test_Middleware_SPAResponse_SendsScriptRestrictingCSP(t *testing.T) {
	router := testRouter()
	router.NoRoute(func(ctx *gin.Context) { ctx.String(http.StatusOK, "<html></html>") })

	req, _ := http.NewRequest(http.MethodGet, "/projects/123", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	csp := recorder.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "script-src 'self';")
	assert.NotContains(t, csp, "'unsafe-eval'")
	assert.NotContains(t, strings.Split(strings.Split(csp, "script-src")[1], ";")[0], "unsafe-inline")
	assert.Contains(t, csp, "object-src 'none'")
	assert.Contains(t, csp, "base-uri 'self'")
	assert.Contains(t, csp, "frame-ancestors 'none'")
	assert.Contains(t, csp, "form-action 'self'", "injected markup must not post a form to another origin")
	assert.NotContains(t, csp, "https:", "fonts are self-hosted; nothing third-party is allowed")
}

func Test_Middleware_APIResponse_IsNotStored(t *testing.T) {
	router := testRouter()
	router.GET("/api/v1/users/me", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.GET("/sites/eu/api/v1/projects", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.GET("/api/v1/own", func(ctx *gin.Context) {
		ctx.Header("Cache-Control", "public, max-age=60")
		ctx.Status(http.StatusOK)
	})
	router.GET("/assets/index-abc.js", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	cacheControl := func(path string) string {
		req, _ := http.NewRequest(http.MethodGet, path, nil)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder.Header().Get("Cache-Control")
	}

	assert.Equal(t, "no-store", cacheControl("/api/v1/users/me"))
	assert.Equal(t, "no-store", cacheControl("/sites/eu/api/v1/projects"))
	assert.Equal(t, "public, max-age=60", cacheControl("/api/v1/own"), "a handler's own value wins")
	assert.Empty(t, cacheControl("/assets/index-abc.js"), "static assets keep their own caching")
}

// The Swagger UI bundle (swaggo/files v2) has no inline script, so it runs
// under the app's policy instead of a frame-ancestors-only one.
func Test_Middleware_SwaggerUI_GetsTheAppPolicy(t *testing.T) {
	router := testRouter()
	router.GET("/api/v1/docs/swagger/*any", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })

	req, _ := http.NewRequest(http.MethodGet, "/api/v1/docs/swagger/index.html", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, security_headers.ContentSecurityPolicy, recorder.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "DENY", recorder.Header().Get("X-Frame-Options"))
}

func Test_Middleware_PlainHTTPRequest_OmitsHSTS(t *testing.T) {
	router := testRouter()

	req, _ := http.NewRequest(http.MethodGet, "/ping", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	assert.Empty(t, recorder.Header().Get("Strict-Transport-Security"),
		"a plain-HTTP-only deployment must not be told to force HTTPS")
}

func Test_Middleware_ForwardedHTTPS_SetsHSTS(t *testing.T) {
	router := testRouter()

	req, _ := http.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	assert.Contains(t, recorder.Header().Get("Strict-Transport-Security"), "max-age=31536000")
}

func Test_Middleware_ForwardedHTTP_OmitsHSTS(t *testing.T) {
	router := testRouter()

	req, _ := http.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("X-Forwarded-Proto", "http")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	assert.Empty(t, recorder.Header().Get("Strict-Transport-Security"))
}

func Test_Middleware_SetsPermissionsAndCrossOriginPolicies(t *testing.T) {
	router := testRouter()
	router.NoRoute(func(ctx *gin.Context) { ctx.String(http.StatusOK, "<html></html>") })
	headers := func(method, path string) http.Header {
		req, _ := http.NewRequest(method, path, nil)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder.Header()
	}

	page := headers(http.MethodGet, "/")
	assert.Equal(t, security_headers.PermissionsPolicy, page.Get("Permissions-Policy"))
	assert.Contains(t, page.Get("Permissions-Policy"), "camera=()")
	assert.NotContains(t, page.Get("Permissions-Policy"), "fullscreen", "dashboards go full screen")
	assert.Equal(t, "same-origin", page.Get("Cross-Origin-Opener-Policy"))
	assert.Equal(t, "same-origin", page.Get("Cross-Origin-Resource-Policy"))
	assert.Equal(t, "same-origin", headers(http.MethodGet, "/api/v1/users/me").Get("Cross-Origin-Resource-Policy"))
	assert.Equal(t, "same-origin", headers(http.MethodGet, "/api/v1/projects/1/rum/overview").Get("Cross-Origin-Resource-Policy"))
	assert.Equal(t, "same-origin", headers(http.MethodGet, "/rum").Get("Cross-Origin-Resource-Policy"), "a UI page")
}

// Browser OTLP exporters and browser-based OAuth/MCP clients on other sites
// call these, their pages load the RUM script, and an MCP client may run the consent page in a popup.
func Test_Middleware_CrossOriginEndpointsAndSignInPages_StayUsableFromOtherSites(t *testing.T) {
	router := testRouter()
	router.NoRoute(func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	headers := func(path string) http.Header {
		req, _ := http.NewRequest(http.MethodPost, path, nil)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder.Header()
	}

	for _, path := range []string{
		"/v1/traces", "/ingest/eu/v1/logs", "/rum/v1/obzly-rum.js", "/ingest/eu/v1/rum", "/.well-known/oauth-authorization-server", "/oauth/token",
		"/oauth/register", "/mcp",
	} {
		assert.Equal(t, "cross-origin", headers(path).Get("Cross-Origin-Resource-Policy"), path)
	}
	for _, path := range []string{"/oauth/authorize", "/auth/callback", "/api/v1/users/sso/callback"} {
		assert.Empty(t, headers(path).Get("Cross-Origin-Opener-Policy"), path)
	}
}
