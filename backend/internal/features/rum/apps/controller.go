package rum_apps

import (
	"errors"
	"net/http"

	"obzly/internal/authz"
	users_enums "obzly/internal/features/users/enums"
	users_middleware "obzly/internal/features/users/middleware"
	"obzly/internal/util/logger"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const maxRequestBytes = 64 << 10

// Controller serves a project's web apps: any member reads, project owners and
// admins change them.
type Controller struct {
	service *Service
}

func (c *Controller) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/projects/:id/rum/apps", authz.Require(authz.ProjectRead), c.ListApps)
	router.POST("/projects/:id/rum/apps", authz.Require(authz.ProjectManage), c.CreateApp)
	router.PUT("/projects/:id/rum/apps/:appId", authz.Require(authz.ProjectManage), c.UpdateApp)
	router.DELETE("/projects/:id/rum/apps/:appId", authz.Require(authz.ProjectManage), c.DeleteApp)
}

// ListApps
// @Summary Web apps that send visitor data (RUM)
// @Description A project's web apps with their public key, settings and today's events (any member)
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {object} rum_apps.RumAppsResponse
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/rum/apps [get]
func (c *Controller) ListApps(ctx *gin.Context) {
	projectID, _, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	decision, _ := authz.FromContext(ctx)
	canManage := decision.Role != nil &&
		(*decision.Role == users_enums.ProjectRoleOwner || *decision.Role == users_enums.ProjectRoleAdmin)
	apps, err := c.service.List(ctx.Request.Context(), projectID, canManage)
	respond(ctx, apps, err)
}

// CreateApp
// @Summary Add a web app
// @Description Project owners and admins; audited. Creates its public key. Settings left out get their defaults: 100 percent of sessions, rate limits on, 2,000,000 events a day, trace links on, session remembered, country on.
// @Tags rum
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param request body rum_apps.AppRequest true "Web app"
// @Success 200 {object} rum_apps.RumApp
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Router /projects/{id}/rum/apps [post]
func (c *Controller) CreateApp(ctx *gin.Context) {
	projectID, userID, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	request, ok := bind(ctx)
	if !ok {
		return
	}
	app, err := c.service.Create(ctx.Request.Context(), projectID, userID, request)
	respond(ctx, app, err)
}

// UpdateApp
// @Summary Change a web app
// @Description Project owners and admins; audited. Settings left out keep their value; the key never changes. Turning the rate limits off lifts the events per second, daily and per-address limits and gets its own audit entry; a safety ceiling of 10,000 events a second per Site stays.
// @Tags rum
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param appId path string true "Web app ID"
// @Param request body rum_apps.AppRequest true "Settings to change"
// @Success 200 {object} rum_apps.RumApp
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Router /projects/{id}/rum/apps/{appId} [put]
func (c *Controller) UpdateApp(ctx *gin.Context) {
	projectID, userID, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	appID, ok := pathAppID(ctx)
	if !ok {
		return
	}
	request, ok := bind(ctx)
	if !ok {
		return
	}
	app, err := c.service.Update(ctx.Request.Context(), projectID, appID, userID, request)
	respond(ctx, app, err)
}

// DeleteApp
// @Summary Delete a web app
// @Description Project owners and admins; audited. Its key stops working and its data can't be opened any more; stored events go when they expire.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param appId path string true "Web app ID"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /projects/{id}/rum/apps/{appId} [delete]
func (c *Controller) DeleteApp(ctx *gin.Context) {
	projectID, userID, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	appID, ok := pathAppID(ctx)
	if !ok {
		return
	}
	respond(ctx, gin.H{"message": "Web app deleted"},
		c.service.Delete(ctx.Request.Context(), projectID, appID, userID))
}

func projectAndUser(ctx *gin.Context) (projectID, userID uuid.UUID, ok bool) {
	user, ok := users_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return uuid.Nil, uuid.Nil, false
	}
	projectID, err := uuid.Parse(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid project ID"})
		return uuid.Nil, uuid.Nil, false
	}
	return projectID, user.ID, true
}

func pathAppID(ctx *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(ctx.Param("appId"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid web app ID"})
		return uuid.Nil, false
	}
	return id, true
}

func bind(ctx *gin.Context) (AppRequest, bool) {
	var request AppRequest
	ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, maxRequestBytes)
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return AppRequest{}, false
	}
	return request, true
}

func respond(ctx *gin.Context, body any, err error) {
	var invalid *InvalidError
	switch {
	case err == nil:
		ctx.JSON(http.StatusOK, body)
	case errors.As(err, &invalid):
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		ctx.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, ErrNameTaken), errors.Is(err, ErrTooMany):
		ctx.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	default:
		logger.GetLogger().Error("RUM web app request failed", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process the web app"})
	}
}
