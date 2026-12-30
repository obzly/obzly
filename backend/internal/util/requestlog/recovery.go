package requestlog

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/gin-gonic/gin"
)

// panickedKey and cutKey mark a request whose handler panicked, and one whose
// response had already started and can only be broken off.
const (
	panickedKey = "requestlog.panicked"
	cutKey      = "requestlog.cut"
)

// CutUnfinished breaks the connection of a response that Recovery found half
// sent: ending it normally would make it look complete. Use it first, outside
// gin.Recovery(), which would swallow the abort, and with Recovery.
func CutUnfinished() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Next()
		if ctx.GetBool(cutKey) {
			// net/http's own signal for this: it closes the connection and logs nothing.
			panic(http.ErrAbortHandler)
		}
	}
}

// Recovery answers a request whose handler panicked with a 500, or has
// CutUnfinished break off a response that has already started. Use it last, inside
// the gzip middleware: on a panic that one finishes the response while the
// panic passes through it, so a recovery outside it comes too late and the
// client gets an empty 200.
//
// A handler panicking with http.ErrAbortHandler (a reverse proxy, when the
// client leaves or the server behind it stops halfway) is broken off without an error in
// the log.
func Recovery(log *slog.Logger) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			path := ctx.Request.URL.Path
			if recovered == http.ErrAbortHandler { //nolint:errorlint // recover() returns the panic value itself
				log.Debug("request aborted: the client or the server behind it left mid-response", "path", path)
				ctx.Set(cutKey, true)
				ctx.Abort()
				return
			}
			log.Error("request handler panicked", "method", ctx.Request.Method, "path", path,
				"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
			ctx.Set(panickedKey, true)
			if ctx.Writer.Written() {
				ctx.Set(cutKey, true)
				ctx.Abort()
				return
			}
			// What the handler had announced about the body it never sent.
			for _, name := range []string{
				"Content-Type", "Content-Length", "Content-Disposition", "Content-Range", "Cache-Control", "ETag",
				"Last-Modified",
			} {
				ctx.Writer.Header().Del(name)
			}
			ctx.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Internal server error"})
		}()
		ctx.Next()
	}
}

// Status is the status to log and count for a request: 500 for one whose
// handler panicked, also after a 200 was sent.
func Status(ctx *gin.Context) int {
	if ctx.GetBool(panickedKey) {
		return http.StatusInternalServerError
	}
	return ctx.Writer.Status()
}
