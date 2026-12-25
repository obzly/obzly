package otlp

import (
	"net"
	"net/http"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/api_keys"
	"obzly/internal/features/ingestrelay"

	"github.com/gin-gonic/gin"
)

// relayEnv is the Site's control plane settings; tests point it at a fake one.
var relayEnv = config.GetEnv

// SetRelayEnvForTests makes relayed requests verify against env until restore.
func SetRelayEnvForTests(env config.EnvVariables) (restore func()) {
	previous := relayEnv
	relayEnv = func() config.EnvVariables { return env }
	return func() { relayEnv = previous }
}

// RelayMiddleware lets a request with no relay token through unchanged. A relayed one
// needs a valid token and a key with the relay scope, and is then judged on the
// sender's address (the project's allowed IPs) instead of the control plane's.
func RelayMiddleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		raw := ctx.GetHeader(ingestrelay.Header)
		if raw == "" {
			ctx.Next()
			return
		}
		claims, err := ingestrelay.Verify(ctx.Request.Context(), relayEnv(), raw, time.Now().UTC())
		if err != nil {
			// Not 401: that is the answer to a bad key, which the control plane then
			// refuses for minutes. A failed JWKS fetch or a clock says nothing about it.
			ctx.Header("Retry-After", "5")
			ctx.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": ingestrelay.TokenRefusedMessage})
			return
		}

		resolved, err := api_keys.GetApiKeyService().ResolveProjectFromApiKey(ctx.GetHeader("X-API-Key"))
		if err != nil {
			ctx.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": api_keys.LookupUnavailableMessage})
			return
		}
		if resolved == nil || !resolved.IsValid {
			ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
			return
		}
		if !resolved.HasScope(api_keys.ScopeRelay) {
			ctx.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": api_keys.MissingRelayScopeMessage})
			return
		}

		// gin's ClientIP reads X-Forwarded-For/X-Real-IP only from trusted
		// proxies, else RemoteAddr: with both gone it is the signed address.
		if ip := net.ParseIP(claims.ClientIP); ip != nil {
			ctx.Request.Header.Del("X-Forwarded-For")
			ctx.Request.Header.Del("X-Real-Ip")
			ctx.Request.RemoteAddr = net.JoinHostPort(ip.String(), "0")
		}
		ctx.Next()
	}
}
