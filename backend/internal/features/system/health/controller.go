package system_health

import (
	"errors"
	"net/http"

	users_enums "obzly/internal/features/users/enums"
	users_middleware "obzly/internal/features/users/middleware"
	"obzly/internal/util/logger"

	"github.com/gin-gonic/gin"
)

type Controller struct {
	service *Service
}

func (c *Controller) RegisterRoutes(router *gin.RouterGroup) {
	admin := users_middleware.RequireRole(users_enums.UserRoleAdmin)
	router.GET("/system/site-health", admin, c.GetHealth)
	router.PUT("/system/site-health/alerts", admin, c.SaveAlertSettings)
}

// GetHealth
// @Summary Obzly's own health checks (admin)
// @Description Checks on this deployment (replicas, database, Valkey and, on a Site, ingest, queries, the ingest buffer, uploads, object storage, stored data, disk, memory, compaction, the metric label index and alert delivery), each ok, warning or critical, with every replica's last report. On a Site also where the Site health alert goes. At most 15 seconds old.
// @Tags system
// @Produce json
// @Security BearerAuth
// @Success 200 {object} Response
// @Failure 403 {object} map[string]string
// @Router /system/site-health [get]
func (c *Controller) GetHealth(ctx *gin.Context) {
	response, err := c.service.Health()
	if err != nil {
		logger.GetLogger().Error("failed to check health", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check health"})
		return
	}
	ctx.JSON(http.StatusOK, response)
}

// SaveAlertSettings
// @Summary Choose the channels the Site health alert goes to (admin)
// @Description mode "all" (the default) sends to every channel available to all projects, ones added later included; "custom" to channelIds; "none" keeps the alert in Alerts only. Sites only.
// @Tags system
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body AlertSettingsRequest true "Where the alert goes"
// @Success 200 {object} AlertSettings
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /system/site-health/alerts [put]
func (c *Controller) SaveAlertSettings(ctx *gin.Context) {
	user, ok := users_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}
	var request AlertSettingsRequest
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	saved, err := c.service.SaveAlertSettings(user, request)
	switch {
	case errors.Is(err, ErrInvalidAlertMode), errors.Is(err, ErrUnusableChannel), errors.Is(err, ErrNoAlerts):
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case err != nil:
		logger.GetLogger().Error("failed to save Site health alerts", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save Site health alerts"})
	default:
		ctx.JSON(http.StatusOK, saved)
	}
}
