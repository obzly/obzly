package proxytrust

import (
	"bytes"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/telemetry"
)

// X-Forwarded-For from a peer outside TRUSTED_PROXIES is counted (Site health)
// and logged once; trusted proxies and direct clients are not.
func Test_Middleware_CountsForwardedRequestsFromUntrustedPeersOnly(t *testing.T) {
	_, trustedNet, err := net.ParseCIDR("192.0.2.0/24")
	require.NoError(t, err)
	var logs bytes.Buffer
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(Middleware(slog.New(slog.NewTextHandler(&logs, nil)), []*net.IPNet{trustedNet}))
	router.GET("/", func(ctx *gin.Context) { ctx.Status(http.StatusNoContent) })
	send := func(peer, forwarded string) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = peer
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		router.ServeHTTP(httptest.NewRecorder(), req)
	}
	before := telemetry.Sum(telemetry.UntrustedForwardedFor, nil)

	send("192.0.2.10:443", "198.51.100.7")
	send("203.0.113.5:443", "")
	assert.Zero(t, telemetry.Sum(telemetry.UntrustedForwardedFor, nil)-before)

	send("203.0.113.5:443", "198.51.100.7")
	send("203.0.113.5:443", "198.51.100.8")
	assert.Equal(t, 2.0, telemetry.Sum(telemetry.UntrustedForwardedFor, nil)-before)
	assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("not in TRUSTED_PROXIES")), "one warning per hour")
	assert.Contains(t, logs.String(), "203.0.113.5")
}

// On a visitor's path the unlisted "proxy" may be the visitor.
func Test_Middleware_OnVisitorPaths_LogsOnlyTheNetwork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct{ path, peer, logged string }{
		{"/v1/rum", "203.0.113.77:443", "proxy=203.0.113.0/24"},
		{"/ingest/x/v1/rum", "[2001:db8:1:2:3::4]:443", "proxy=2001:db8:1::/48"},
		{"/rum/v1/obzly-rum.js", "[::ffff:203.0.113.77]:443", "proxy=203.0.113.0/24"},
		{"/api/v1/x", "203.0.113.77:443", "proxy=203.0.113.77"},
	} {
		var logs bytes.Buffer
		router := gin.New()
		router.Use(Middleware(slog.New(slog.NewTextHandler(&logs, nil)), nil))
		before := telemetry.Sum(telemetry.UntrustedForwardedFor, nil)
		req := httptest.NewRequest(http.MethodPost, test.path, nil)
		req.RemoteAddr = test.peer
		req.Header.Set("X-Forwarded-For", "198.51.100.7")

		router.ServeHTTP(httptest.NewRecorder(), req)

		assert.Equal(t, 1.0, telemetry.Sum(telemetry.UntrustedForwardedFor, nil)-before, test.path)
		assert.Contains(t, logs.String(), test.logged+"\n", test.path)
	}
}
