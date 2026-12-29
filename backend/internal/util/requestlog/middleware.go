// Package requestlog replaces gin's default access log with structured slog entries.
// Gin's logger writes the raw query string (leaking ?api_key=... values) and
// concatenates the path into one line (an encoded newline could forge log lines);
// slog fields avoid both, and sensitive query params are redacted.
package requestlog

import (
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// sensitiveQueryParams (lower case, matched case-insensitively) are redacted
// before the query string is logged: credentials, invite tokens and OAuth codes.
var sensitiveQueryParams = map[string]struct{}{
	"api_key": {}, "apikey": {}, "key": {},
	"invite": {}, "code": {}, "state": {}, "token": {},
	"access_token": {}, "refresh_token": {}, "id_token": {}, "mfatoken": {}, "mfa_token": {},
	"password": {}, "secret": {}, "client_secret": {}, "code_verifier": {},
	"assertion": {}, "signature": {}, "sig": {},
}

// slowRequest: a routine request this slow is logged at Info anyway.
const slowRequest = time.Second

// routinePrefixes are frequent requests (OTLP ingest, direct or relayed, health
// checks, and what probes and Sites poll a control plane for) logged at Debug
// when they succeed in time: a busy Site's API pod logged ~1,150 ingest calls a
// minute, rotating everything else out of its log within minutes.
var routinePrefixes = []string{
	"/v1/", "/ingest/",
	"/api/v1/system/live", "/api/v1/system/ready", "/api/v1/system/health",
	"/api/v1/synthetics/probe/", "/api/v1/shared-config/", "/api/v1/site-plans/",
}

// probeTasksPath is a long poll: an answer after 25 s is one with no task, not
// a slow one.
const probeTasksPath = "/api/v1/synthetics/probe/tasks"

// routinePaths are routine as a whole path only: "/" is the load balancer's
// health check, half of a control plane's log lines.
var routinePaths = []string{"/"}

// Middleware logs one structured entry per request, replacing gin.Logger(). Use it with
// gin.New() plus gin.Recovery(). A visitor's request (IsVisitorPath) is logged
// without its address and query.
func Middleware(log *slog.Logger) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		start := time.Now()
		path := ctx.Request.URL.Path
		query := redactedQuery(ctx.Request.URL.Query())

		ctx.Next()

		took := time.Since(start)
		if IsVisitorPath(path) {
			log.Log(ctx.Request.Context(), visitorLevel(ctx.Writer.Status()), "request",
				slog.String("method", ctx.Request.Method),
				slog.String("path", path),
				slog.Int("status", ctx.Writer.Status()),
				slog.Duration("duration", took),
			)
			return
		}
		log.Log(ctx.Request.Context(), requestLevel(path, ctx.Writer.Status(), took), "request",
			slog.String("method", ctx.Request.Method),
			slog.String("path", path),
			slog.String("query", query),
			slog.Int("status", ctx.Writer.Status()),
			slog.Duration("duration", took),
			slog.String("clientIP", ctx.ClientIP()),
		)
	}
}

// IsVisitorPath: real user monitoring's script (/rum/v1/) and data, on a Site
// (/v1/rum) or through a control plane's relay (/ingest/<siteId>/v1/rum). Its
// clients are visitors of other websites, whose addresses Obzly promises not to keep.
func IsVisitorPath(path string) bool {
	if path == "/rum/v1" || strings.HasPrefix(path, "/rum/v1/") {
		return true
	}
	if rest, relayed := strings.CutPrefix(path, "/ingest/"); relayed {
		_, afterSite, _ := strings.Cut(rest, "/")
		path = "/" + afterSite
	}
	return path == "/v1/rum" || strings.HasPrefix(path, "/v1/rum/")
}

// AbortRecovery ends a request quietly when its handler panics with
// http.ErrAbortHandler: a reverse proxy does that when the client leaves
// mid-response, and gin.Recovery logged each one with the request's headers
// (client IPs, referrers) and a stack trace. Use it inside gin.Recovery().
func AbortRecovery(log *slog.Logger) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered != http.ErrAbortHandler { //nolint:errorlint // recover() returns the panic value itself
					panic(recovered)
				}
				log.Debug("request aborted: the client left mid-response", "path", ctx.Request.URL.Path)
				ctx.Abort()
			}
		}()
		ctx.Next()
	}
}

// requestLevel is Warn for a server error, Debug for a routine request that
// succeeded in time, else Info.
func requestLevel(path string, status int, took time.Duration) slog.Level {
	switch {
	case status >= http.StatusInternalServerError:
		return slog.LevelWarn
	case status < http.StatusBadRequest && (took < slowRequest || path == probeTasksPath) && isRoutine(path):
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

// isRoutine: a path of routinePrefixes or routinePaths, except where a probe
// gets a token for a cloud account: its request line is the only record of that.
func isRoutine(path string) bool {
	if strings.HasPrefix(path, "/api/v1/synthetics/probe/") && strings.HasSuffix(path, "token") {
		return false
	}
	return slices.Contains(routinePaths, path) ||
		slices.ContainsFunc(routinePrefixes, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
}

// visitorLevel: anyone can send these requests, so refusals (4xx, and 503
// while busy) would let strangers rotate everything else out of the log; they
// are counted instead (obzly_rum_requests_total).
func visitorLevel(status int) slog.Level {
	if status == http.StatusInternalServerError {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

// redactedQuery re-encodes values with every sensitiveQueryParams value replaced.
func redactedQuery(values url.Values) string {
	if len(values) == 0 {
		return ""
	}

	redacted := make(url.Values, len(values))
	for key, vals := range values {
		if _, sensitive := sensitiveQueryParams[strings.ToLower(key)]; sensitive {
			redacted[key] = []string{"[REDACTED]"}
			continue
		}
		redacted[key] = vals
	}
	return redacted.Encode()
}
