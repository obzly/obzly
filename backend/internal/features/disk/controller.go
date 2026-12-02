package disk

import (
	"net/http"

	users_enums "obzly/internal/features/users/enums"
	users_middleware "obzly/internal/features/users/middleware"

	"github.com/gin-gonic/gin"
)

type DiskController struct {
	diskService *DiskService
}

func (c *DiskController) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/disk/usage", users_middleware.RequireRole(users_enums.UserRoleAdmin), c.GetDiskUsage)
}

// GetDiskUsage
// @Summary Get disk usage information
// @Description Returns information about disk space usage (administrators only)
// @Tags disk
// @Produce json
// @Security BearerAuth
// @Success 200 {object} DiskUsage
// @Failure 403 {object} map[string]string
// @Failure 500
// @Router /disk/usage [get]
func (c *DiskController) GetDiskUsage(ctx *gin.Context) {
	diskUsage, err := c.diskService.GetDiskUsage()
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, diskUsage)
}
