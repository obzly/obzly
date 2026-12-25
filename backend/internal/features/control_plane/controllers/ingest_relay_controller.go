package control_plane_controllers

import (
	"net/http"

	control_plane_services "obzly/internal/features/control_plane/services"

	"github.com/gin-gonic/gin"
)

// IngestRelayController is the OTLP/HTTP relay for Sites the senders can't reach
// (Claude Code, LLM apps, an AI provider's export): senders set
// OTEL_EXPORTER_OTLP_ENDPOINT to <control plane>/ingest/<siteId>. Unauthenticated
// here: the project key is the credential, and only the Site can check it.
type IngestRelayController struct {
	relayService *control_plane_services.IngestRelayService
}

func (c *IngestRelayController) RegisterRoutes(r *gin.Engine) {
	relay := r.Group("/ingest/:siteId/v1")
	for _, signal := range []string{"logs", "metrics", "traces"} {
		relay.POST("/"+signal, c.handle(signal))
	}
}

func (c *IngestRelayController) handle(signal string) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		siteID := ctx.Param("siteId")
		if !proxySiteIDPattern.MatchString(siteID) {
			control_plane_services.WriteRelayError(ctx.Writer, "", &control_plane_services.RelayRejection{
				Status: http.StatusNotFound, Message: "this Site doesn't take telemetry through the control plane",
			})
			return
		}
		site, err := c.relayService.Site(ctx.Request.Context(), siteID)
		if err != nil {
			control_plane_services.WriteRelayError(ctx.Writer, siteID, err)
			return
		}

		clientIP := ctx.ClientIP()
		apiKey := ctx.GetHeader("X-API-Key")
		if err := c.relayService.Admit(site, apiKey, clientIP, ctx.Request.ContentLength); err != nil {
			control_plane_services.WriteRelayError(ctx.Writer, siteID, err)
			return
		}

		ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, c.relayService.MaxBodyBytes())
		if err := c.relayService.Forward(ctx.Writer, ctx.Request, site, signal, clientIP); err != nil {
			control_plane_services.WriteRelayError(ctx.Writer, siteID, err)
		}
	}
}
