package control_plane_controllers

import (
	"net/http"
	"sync"
	"time"

	control_plane_models "obzly/internal/features/control_plane/models"
	control_plane_services "obzly/internal/features/control_plane/services"

	"github.com/gin-gonic/gin"
)

// relaySiteTTL bounds how stale a cached Site is for the relay: turning the relay off
// takes effect within this long.
const relaySiteTTL = 10 * time.Second

type relaySite struct {
	site    *control_plane_models.Site
	expires time.Time
}

// IngestRelayController is the OTLP/HTTP relay for Sites the senders can't reach
// (Claude Code, LLM apps, an AI provider's export): senders set
// OTEL_EXPORTER_OTLP_ENDPOINT to <control plane>/ingest/<siteId>. Unauthenticated
// here: the project key is the credential, and only the Site can check it.
type IngestRelayController struct {
	siteService  *control_plane_services.SiteService
	relayService *control_plane_services.IngestRelayService
	sites        sync.Map // siteID -> relaySite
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
		site, err := c.site(siteID)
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

func (c *IngestRelayController) site(siteID string) (*control_plane_models.Site, error) {
	now := time.Now()
	if cached, ok := c.sites.Load(siteID); ok {
		if entry, ok := cached.(relaySite); ok && now.Before(entry.expires) {
			return entry.site, nil
		}
	}
	site, err := c.siteService.GetSite(siteID)
	if err != nil {
		return nil, err
	}
	// Only registered Sites are cached, so unknown ids can't grow the map.
	if site != nil {
		c.sites.Store(siteID, relaySite{site: site, expires: now.Add(relaySiteTTL)})
	}
	return site, nil
}
