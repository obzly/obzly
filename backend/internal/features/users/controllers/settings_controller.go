package users_controllers

import (
	"net/http"

	"obzly/internal/config"
	user_dto "obzly/internal/features/users/dto"
	user_enums "obzly/internal/features/users/enums"
	user_middleware "obzly/internal/features/users/middleware"
	users_services "obzly/internal/features/users/services"

	"github.com/gin-gonic/gin"
)

type SettingsController struct {
	settingsService *users_services.SettingsService
	env             func() config.EnvVariables
}

func (c *SettingsController) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/users/settings", c.GetUsersSettings)
	router.PUT("/users/settings", user_middleware.RequireRole(user_enums.UserRoleAdmin), c.UpdateUsersSettings)
}

// GetUsersSettings
// @Summary Get users settings
// @Description Get global users settings - readable by any authenticated
// user, since the UI's Invite/Create Project buttons depend on them; nothing here is sensitive.
// rumPublicHost is the first of RUM_PUBLIC_HOSTS, for the script websites add for RUM.
// @Tags settings
// @Produce json
// @Security BearerAuth
// @Success 200 {object} users_dto.UsersSettingsResponseDTO
// @Failure 401 {object} map[string]string "Unauthorized"
// @Failure 500 {object} map[string]string "Internal server error"
// @Router /users/settings [get]
func (c *SettingsController) GetUsersSettings(ctx *gin.Context) {
	if _, ok := user_middleware.GetUserFromContext(ctx); !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	settings, err := c.settingsService.GetSettings()
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get settings"})
		return
	}

	response := user_dto.UsersSettingsResponseDTO{UsersSettings: settings}
	env := c.env()
	// Startup has validated RUM_PUBLIC_HOSTS.
	if hosts, _ := config.ParseRumPublicHosts(env.RumPublicHosts, env.PublicURL); len(hosts) > 0 {
		response.RumPublicHost = hosts[0]
	}
	ctx.JSON(http.StatusOK, response)
}

// UpdateUsersSettings
// @Summary Update users settings
// @Description Update global users settings (admin only). Theme defaults are validated against the
// known theme ids; an empty theme field or a missing isUserThemeChoiceAllowed keeps the stored value.
// @Tags settings
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body users_dto.UpdateUsersSettingsRequestDTO true "Settings update data"
// @Success 200 {object} users_models.UsersSettings
// @Failure 400 {object} map[string]string "Bad request"
// @Failure 401 {object} map[string]string "Unauthorized"
// @Failure 403 {object} map[string]string "Forbidden"
// @Router /users/settings [put]
func (c *SettingsController) UpdateUsersSettings(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var request user_dto.UpdateUsersSettingsRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	settings, err := c.settingsService.UpdateSettings(request, user)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, settings)
}
