package users_middleware

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"obzly/internal/config"
	users_services "obzly/internal/features/users/services"
	env_utils "obzly/internal/util/env"
	"obzly/internal/util/publicurl"

	"github.com/gin-gonic/gin"
)

const (
	// SessionModeHeader: the web UI sends "cookie" to get a browser session (a
	// short access token plus the refresh cookie) instead of a long-lived token.
	// Required on the refresh endpoint, where it doubles as a CSRF check: a
	// cross-site form can't set it, and a cross-origin fetch with it needs a
	// CORS preflight this server doesn't grant.
	SessionModeHeader = "X-Obzly-Session"
	sessionModeCookie = "cookie"

	// RefreshCookieName holds the browser session's refresh token, sent only to
	// RefreshCookiePath.
	RefreshCookieName = "obzly_session"
	RefreshCookiePath = "/api/v1/users/session"
)

const sessionExtraClaimsContextKey = "session_extra_claims"

// WantsBrowserSession reports whether the client asked for a browser session.
func WantsBrowserSession(ctx *gin.Context) bool {
	return ctx.GetHeader(SessionModeHeader) == sessionModeCookie
}

// DeliverSession returns the token to answer a sign-in with: token itself for
// API clients, or for the web UI a short access token, with the refresh
// token set in its cookie.
func DeliverSession(ctx *gin.Context, userService *users_services.UserService, token string) (string, error) {
	if token == "" || !WantsBrowserSession(ctx) {
		return token, nil
	}
	session, err := userService.StartBrowserSession(token, false)
	if err != nil {
		return "", err
	}
	SetRefreshCookie(ctx, session)
	return session.AccessToken, nil
}

// SetRefreshCookie stores the session's refresh token: HttpOnly so scripts
// can't read it, SameSite=Strict, Secure over https.
func SetRefreshCookie(ctx *gin.Context, session *users_services.BrowserSession) {
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     RefreshCookieName,
		Value:    session.RefreshToken,
		Path:     RefreshCookiePath,
		Expires:  session.RefreshExpiresAt,
		MaxAge:   int(time.Until(session.RefreshExpiresAt).Seconds()),
		HttpOnly: true,
		Secure:   servedOverHTTPS(ctx),
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearRefreshCookie removes the refresh cookie (sign-out, a dead session).
func ClearRefreshCookie(ctx *gin.Context) {
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     RefreshCookieName,
		Value:    "",
		Path:     RefreshCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   servedOverHTTPS(ctx),
		SameSite: http.SameSiteStrictMode,
	})
}

// RefreshCookie is the presented refresh token, or "".
func RefreshCookie(ctx *gin.Context) string {
	value, err := ctx.Cookie(RefreshCookieName)
	if err != nil {
		return ""
	}
	return value
}

// SameOriginRequest is the refresh endpoint's CSRF check besides the header
// and SameSite: a browser's Origin, when sent, must be this server's.
func SameOriginRequest(ctx *gin.Context) bool {
	// The dev UI runs on its own port and calls the API cross-origin.
	dev := config.GetEnv().EnvMode == env_utils.EnvModeDevelopment
	return sameOrigin(ctx.GetHeader("Origin"), ctx.Request.Host, publicurl.BaseURL(ctx.Request), dev)
}

func sameOrigin(origin, requestHost, baseURL string, dev bool) bool {
	if origin == "" || dev {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	if strings.EqualFold(parsed.Host, requestHost) {
		return true
	}
	base, err := url.Parse(baseURL)
	return err == nil && base.Host != "" && strings.EqualFold(parsed.Host, base.Host)
}

// SessionExtraClaims are the current session's claims that say how MFA was
// satisfied, to carry into a token re-issued for the same session.
func SessionExtraClaims(ctx *gin.Context) map[string]any {
	value, _ := ctx.Get(sessionExtraClaimsContextKey)
	claims, _ := value.(map[string]any)
	return claims
}

func servedOverHTTPS(ctx *gin.Context) bool {
	return ctx.Request.TLS != nil || strings.HasPrefix(publicurl.BaseURL(ctx.Request), "https://")
}
