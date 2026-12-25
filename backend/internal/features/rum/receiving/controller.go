package rum_receiving

import (
	"fmt"
	"net/http"
	"strconv"

	"obzly/internal/features/ingestrelay"
	rum_core "obzly/internal/features/rum/core"

	"github.com/gin-gonic/gin"
)

// Controller serves /v1/rum. Visitors of other websites call it without a
// session, so it reads no cookies and says nothing but a status; why a request
// was refused is in the metrics.
type Controller struct {
	service *Service
}

// RegisterReceiver mounts the routes at the root, outside auth and the OTLP
// group, whose relay check needs an API key.
func (c *Controller) RegisterReceiver(router gin.IRouter) {
	public := router.Group("/v1/rum", crossOrigin)
	public.POST("", c.Receive)
	public.OPTIONS("", preflight)
	public.GET("/config", c.GetConfig)
	public.OPTIONS("/config", preflight)
	router.GET("/v1/rum/registry", c.GetRegistry)
}

// Receive
// @Summary Take visitor data (RUM)
// @Description Events of a web app's visitors, sent by obzly-rum.js as text/plain JSON (at most 64 KB and 50 events, not compressed). 204 also when events were dropped. Refusals carry no reason.
// @Tags rum
// @Accept plain
// @Param key query string true "The web app's public key"
// @Param Origin header string true "One of the web app's allowed sites"
// @Success 204
// @Failure 400 "Site not allowed, or not a RUM request"
// @Failure 401 "Unknown or disabled key"
// @Failure 413 "Too large"
// @Failure 415 "Compressed"
// @Failure 429 "Over a limit, see Retry-After"
// @Failure 503 "Busy, see Retry-After"
// @Router /v1/rum [post]
func (c *Controller) Receive(ctx *gin.Context) {
	result := c.service.Receive(ctx.Writer, ctx.Request, ctx.ClientIP())
	if result.retryAfter > 0 {
		ctx.Header("Retry-After", strconv.Itoa(result.retryAfter))
	}
	if result.status == http.StatusNoContent {
		ctx.Status(http.StatusNoContent)
		return
	}
	ctx.JSON(result.status, gin.H{})
}

// GetConfig
// @Summary Settings for the RUM browser script
// @Description What obzly-rum.js needs to know about its web app. Public, so nothing else about the app is in it.
// @Tags rum
// @Produce json
// @Param key query string true "The web app's public key"
// @Success 200 {object} rum_core.ClientConfig
// @Failure 404 "Unknown or disabled key"
// @Failure 503 "Not ready, see Retry-After"
// @Router /v1/rum/config [get]
func (c *Controller) GetConfig(ctx *gin.Context) {
	app, refusal := c.service.App(ctx.Request.URL.RawQuery)
	if refusal.retryAfter > 0 {
		ctx.Header("Cache-Control", "no-store")
		ctx.Header("Retry-After", strconv.Itoa(refusal.retryAfter))
		ctx.JSON(refusal.status, gin.H{})
		return
	}
	if app == nil {
		ctx.Header("Cache-Control", fmt.Sprintf("public, max-age=%d", rum_core.UnknownKeyMaxAge))
		ctx.JSON(http.StatusNotFound, gin.H{})
		return
	}
	ctx.Header("Cache-Control", fmt.Sprintf("public, max-age=%d", rum_core.ConfigMaxAge))
	ctx.JSON(http.StatusOK, app.Registry().ClientConfig())
}

// GetRegistry
// @Summary Web apps, for the control plane
// @Description What the control plane checks before it passes visitor data on. Needs its signed token (rum_registry).
// @Tags rum
// @Produce json
// @Success 200 {object} rum_core.Registry
// @Failure 401 "No token"
// @Failure 503 "The token can't be verified, or the web apps aren't loaded yet"
// @Router /v1/rum/registry [get]
func (c *Controller) GetRegistry(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	registry, ok := c.service.Registry(ctx.Request)
	switch {
	case ok:
		ctx.JSON(http.StatusOK, registry)
	case ctx.GetHeader(ingestrelay.Header) == "":
		ctx.JSON(http.StatusUnauthorized, gin.H{})
	default:
		ctx.Header("Retry-After", strconv.Itoa(retryBusy))
		ctx.JSON(http.StatusServiceUnavailable, gin.H{})
	}
}

// crossOrigin lets any page read the answer; which sites may send is checked
// per web app. Never with credentials, which the development CORS middleware adds.
func crossOrigin(ctx *gin.Context) {
	header := ctx.Writer.Header()
	header.Set("Access-Control-Allow-Origin", "*")
	header.Del("Access-Control-Allow-Credentials")
	header.Set("Access-Control-Expose-Headers", "Retry-After")
	header.Set("Cross-Origin-Resource-Policy", "cross-origin")
	ctx.Next()
}

func preflight(ctx *gin.Context) {
	ctx.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	ctx.Header("Access-Control-Allow-Headers", "Content-Type")
	ctx.Header("Access-Control-Max-Age", "86400")
	ctx.Status(http.StatusNoContent)
}
