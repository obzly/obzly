// Package publichosts keeps the hosts published to website visitors
// (RUM_PUBLIC_HOSTS) to what a visitor's browser needs: the RUM script, its data
// paths and the health check. Sign-in, the API and the UI don't exist there.
package publichosts

import (
	"net/http"
	"slices"
	"strings"

	"obzly/internal/config"

	"github.com/gin-gonic/gin"
)

const (
	healthPath   = "/api/v1/system/health"
	scriptPrefix = "/rum/v1/"
	relayPrefix  = "/ingest/"
)

// Middleware answers 404 for everything else on hosts (config.ParseRumPublicHosts).
// It must be the first middleware, before any session, auth or logging code.
func Middleware(hosts []string) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if len(hosts) > 0 && isPublic(ctx.Request, hosts) && !served(ctx.Request.URL.Path) {
			ctx.Header("X-Content-Type-Options", "nosniff")
			// Never kept by a cache in front of the app's own host (isPublic).
			ctx.Header("Cache-Control", "no-store")
			ctx.AbortWithStatusJSON(http.StatusNotFound, gin.H{})
			return
		}
		ctx.Next()
	}
}

// isPublic also looks at X-Forwarded-Host, for a proxy that rewrites Host. Anyone
// can send it, on the app's own host too: it only takes paths away from the sender,
// as long as no cache keeps that 404 for others.
func isPublic(r *http.Request, hosts []string) bool {
	if slices.Contains(hosts, config.HostName(r.Host)) {
		return true
	}
	for _, forwarded := range r.Header["X-Forwarded-Host"] {
		for host := range strings.SplitSeq(forwarded, ",") {
			if slices.Contains(hosts, config.HostName(strings.TrimSpace(host))) {
				return true
			}
		}
	}
	return false
}

// served compares the same decoded path gin routes on.
func served(path string) bool {
	switch path {
	case "/v1/rum", "/v1/rum/config", healthPath:
		return true
	}
	if file, ok := strings.CutPrefix(path, scriptPrefix); ok {
		// One plain file name: the UI's file handler cleans "..", so
		// /rum/v1/../../index.html would be the app.
		return file != "" && !strings.Contains(file, "/") && !strings.Contains(file, "..")
	}
	if rest, ok := strings.CutPrefix(path, relayPrefix); ok {
		siteID, tail, _ := strings.Cut(rest, "/")
		return siteID != "" && (tail == "v1/rum" || tail == "v1/rum/config")
	}
	return false
}
