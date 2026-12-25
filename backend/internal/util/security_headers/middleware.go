// Package security_headers adds baseline security headers to every response, including
// a script-restricting Content-Security-Policy.
//
// The CSP matches what the built SPA loads: its own bundle and runtime-config.js (no
// inline scripts, no eval), antd/ECharts/CodeMirror inline styles, the self-hosted
// Jost font, same-origin and data:/blob: images, and same-origin API calls. The
// session token lives in localStorage, so injected markup must not be able to run
// script, post a form elsewhere or pull in third-party resources.
package security_headers

import (
	"strings"

	"github.com/gin-gonic/gin"
)

// ContentSecurityPolicy is sent on every response except the dev-only
// Swagger UI. Update it together with frontend/index.html when the app
// starts loading something from a new origin.
const ContentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"font-src 'self' data:; " +
	"img-src 'self' data: blob:; " +
	"connect-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// PermissionsPolicy turns off browser features the app never uses, for it and
// anything injected into it; fullscreen (dashboards) and clipboard writes
// keep their same-origin default.
const PermissionsPolicy = "accelerometer=(), browsing-topics=(), camera=(), display-capture=(), " +
	"geolocation=(), gyroscope=(), hid=(), magnetometer=(), microphone=(), midi=(), payment=(), " +
	"serial=(), usb=()"

// crossOriginPrefixes are fetched by other sites (browser OTLP exporters,
// browser-based OAuth and MCP clients) or run on them (the RUM browser
// script): every other response is same-origin only.
var crossOriginPrefixes = []string{
	"/v1/", "/ingest/", "/rum/v1/", "/.well-known/", "/oauth/token", "/oauth/register", "/mcp",
}

// openerPrefixes get no Cross-Origin-Opener-Policy: the consent page a
// browser-based OAuth client (an MCP client) may open in a popup, the SSO
// callback page and the API redirects of a sign-in on the way. Any of them
// with COOP would cut the popup off from its opener (window.opener null,
// popup.closed true), which such clients wait on.
var openerPrefixes = []string{"/oauth/", "/auth/", "/api/", "/sites/"}

// noStorePrefixes are the API paths: user data that must not land in a browser or
// shared cache. Static assets keep their own caching.
var noStorePrefixes = []string{"/api/", "/sites/", "/mcp"}

// Middleware sets a fixed set of response headers on every request:
//   - X-Content-Type-Options: nosniff - no MIME sniffing of responses into
//     HTML/JS.
//   - Content-Security-Policy (above), with frame-ancestors 'none', plus
//     X-Frame-Options: DENY for older browsers - no clickjacking.
//   - Referrer-Policy: strict-origin-when-cross-origin - cross-origin
//     requests never see paths or query strings (project IDs, searches).
//   - Cache-Control: no-store on API responses; a handler that sets its own wins.
//   - Permissions-Policy (above).
//   - Cross-Origin-Opener-Policy: same-origin - a page that opened the app,
//     or one it opened, keeps no handle on its window (except openerPrefixes).
//   - Cross-Origin-Resource-Policy: same-origin, cross-origin on
//     crossOriginPrefixes - other sites can't embed its responses.
//   - Strict-Transport-Security - only when the request arrived over HTTPS
//     (directly or per X-Forwarded-Proto). Sending it on a plain-HTTP
//     install would make the app unreachable until TLS is set up.
func Middleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Header("X-Content-Type-Options", "nosniff")
		ctx.Header("X-Frame-Options", "DENY")
		ctx.Header("Content-Security-Policy", ContentSecurityPolicy)
		ctx.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		ctx.Header("Permissions-Policy", PermissionsPolicy)
		path := ctx.Request.URL.Path
		if !hasAnyPrefix(path, openerPrefixes) {
			ctx.Header("Cross-Origin-Opener-Policy", "same-origin")
		}
		if hasAnyPrefix(path, crossOriginPrefixes) {
			ctx.Header("Cross-Origin-Resource-Policy", "cross-origin")
		} else {
			ctx.Header("Cross-Origin-Resource-Policy", "same-origin")
		}
		if hasAnyPrefix(path, noStorePrefixes) {
			ctx.Header("Cache-Control", "no-store")
		}

		// Trusting a client-supplied X-Forwarded-Proto here is safe: it
		// only decides whether HSTS goes back to the same caller.
		if ctx.Request.TLS != nil || ctx.GetHeader("X-Forwarded-Proto") == "https" {
			// 1 year, include subdomains, no preload (an operator decision).
			ctx.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}

		ctx.Next()
	}
}

func hasAnyPrefix(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
