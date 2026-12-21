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
