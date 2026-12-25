package control_plane_controllers

import (
	"net/http"
	"strconv"

	control_plane_services "obzly/internal/features/control_plane/services"
	rum_core "obzly/internal/features/rum/core"

	"github.com/gin-gonic/gin"
)

// RumRelayController takes visitors' RUM data for Sites their browsers can't reach.
// It is open to anyone and any origin, so it reads and sets no cookie, runs no session
// or auth code, and answers with a status only. Apart from IngestRelayController: the
// two share no limits.
type RumRelayController struct {
	relayService *control_plane_services.RumRelayService
}

func (c *RumRelayController) RegisterRoutes(r *gin.Engine) {
	rum := r.Group("/ingest/:siteId/v1/rum", setRumCORS)
	rum.POST("", c.receive)
	rum.OPTIONS("", preflight)
	rum.GET("/config", c.config)
	rum.OPTIONS("/config", preflight)
}

func (c *RumRelayController) receive(ctx *gin.Context) {
	answer := c.relayService.Receive(ctx.Writer, ctx.Request, ctx.Param("siteId"), ctx.Query("key"), ctx.ClientIP())
	if answer.RetryAfter > 0 {
		ctx.Header("Retry-After", strconv.Itoa(answer.RetryAfter))
	}
	if answer.Status == http.StatusNoContent {
		ctx.Status(http.StatusNoContent)
		return
	}
	ctx.JSON(answer.Status, gin.H{})
}

func (c *RumRelayController) config(ctx *gin.Context) {
	body, status := c.relayService.Config(ctx.Request.Context(), ctx.Param("siteId"), ctx.Query("key"))
	switch status {
	case http.StatusOK:
		ctx.Header("Cache-Control", "public, max-age="+strconv.Itoa(rum_core.ConfigMaxAge))
		ctx.Data(http.StatusOK, "application/json; charset=utf-8", body)
	case http.StatusNotFound:
		ctx.Header("Cache-Control", "public, max-age="+strconv.Itoa(rum_core.UnknownKeyMaxAge))
		ctx.JSON(status, gin.H{})
	default:
		ctx.Header("Cache-Control", "no-store")
		ctx.Header("Retry-After", "5")
		ctx.JSON(status, gin.H{})
	}
}

func preflight(ctx *gin.Context) {
	ctx.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	ctx.Header("Access-Control-Allow-Headers", "Content-Type")
	ctx.Header("Access-Control-Max-Age", "86400")
	ctx.Status(http.StatusNoContent)
}

// setRumCORS sets rather than adds: two Access-Control-Allow-Origin values are
// refused by browsers.
func setRumCORS(ctx *gin.Context) {
	ctx.Header("Access-Control-Allow-Origin", "*")
	ctx.Writer.Header().Del("Access-Control-Allow-Credentials")
	ctx.Header("Access-Control-Expose-Headers", "Retry-After")
	ctx.Header("Cross-Origin-Resource-Policy", "cross-origin")
}
