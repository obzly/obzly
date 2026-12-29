package ingestion

import (
	"errors"
	"net/http"

	users_middleware "obzly/internal/features/users/middleware"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type Controller struct {
	service *Service
}

func (c *Controller) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/projects/:id/ingestion-status", c.GetIngestionStatus)
	router.GET("/projects/:id/ingestion-refusals", c.GetRefusalDetail)
}

// GetIngestionStatus
// @Summary List the sources sending to a project
// @Description Each source (identified by obzly_source, else Kubernetes workload, else service and host) with its signals, last seen, recent rate and health. Sources seen in the last 7 days, at most 200 of each health state (totals counts them all); refreshed about every 30 seconds.
// @Tags ingestion
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID (UUID format)"
// @Success 200 {object} ingestion.IngestionStatusDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /projects/{id}/ingestion-status [get]
func (c *Controller) GetIngestionStatus(ctx *gin.Context) {
	user, ok := users_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}
	projectID, err := uuid.Parse(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid project ID format"})
		return
	}
	status, err := c.service.GetStatus(ctx.Request.Context(), user, projectID)
	switch {
	case errors.Is(err, ErrForbidden):
		ctx.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
	case err != nil:
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get ingestion status"})
	default:
		ctx.JSON(http.StatusOK, status)
	}
}

// GetRefusalDetail
// @Summary Who sent a project's refused records
// @Description The sources of the records refused for one signal and reason in the last 24 hours, most first, each with samples of its newest refused records (time, level, the start of the message or what a blank one was made of, and up to 20 fields). Refusals of a whole request don't know their source.
// @Tags ingestion
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID (UUID format)"
// @Param signal query string true "logs, traces, metrics or rum"
// @Param reason query string true "Refusal reason, e.g. MESSAGE_EMPTY"
// @Success 200 {object} ingestion.RefusalDetailDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /projects/{id}/ingestion-refusals [get]
func (c *Controller) GetRefusalDetail(ctx *gin.Context) {
	user, ok := users_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}
	projectID, err := uuid.Parse(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid project ID format"})
		return
	}
	signal, reason := ctx.Query("signal"), ctx.Query("reason")
	if _, known := signalOrder[signal]; !known || !reasonPattern.MatchString(reason) {
		ctx.JSON(
			http.StatusBadRequest,
			gin.H{"error": "signal must be logs, traces, metrics or rum, and reason an error code"},
		)
		return
	}
	detail, err := c.service.RefusalDetail(ctx.Request.Context(), user, projectID, signal, reason)
	switch {
	case errors.Is(err, ErrForbidden):
		ctx.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
	case err != nil:
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get refused records"})
	default:
		ctx.JSON(http.StatusOK, detail)
	}
}
