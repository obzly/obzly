package aiusage

import (
	"errors"
	"io"
	"net/http"
	"time"

	"obzly/internal/authz"
	"obzly/internal/features/aicontent"
	users_middleware "obzly/internal/features/users/middleware"
	users_models "obzly/internal/features/users/models"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// BudgetController serves AI budgets and model prices: any member reads,
// project owners and admins change them.
type BudgetController struct {
	service *AIUsageService
}

func (c *BudgetController) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/projects/:id/ai-budgets", authz.Require(authz.ProjectRead), c.ListBudgets)
	router.GET("/projects/:id/ai-budgets/status", authz.Require(authz.ProjectRead), c.GetBudgetStatus)
	router.POST("/projects/:id/ai-budgets", authz.Require(authz.ProjectManage), c.CreateBudget)
	router.PUT("/projects/:id/ai-budgets/:budgetId", authz.Require(authz.ProjectManage), c.UpdateBudget)
	router.DELETE("/projects/:id/ai-budgets/:budgetId", authz.Require(authz.ProjectManage), c.DeleteBudget)
	router.GET("/projects/:id/ai-model-prices", authz.Require(authz.ProjectRead), c.ListModelPrices)
	router.POST("/projects/:id/ai-model-prices", authz.Require(authz.ProjectManage), c.CreateModelPrice)
	router.GET("/projects/:id/ai-model-prices/suggested", authz.Require(authz.ProjectRead), c.SuggestedPrices)
	router.POST("/projects/:id/ai-model-prices/fill-common", authz.Require(authz.ProjectManage), c.FillCommonPrices)
	router.PUT("/projects/:id/ai-model-prices/:priceId", authz.Require(authz.ProjectManage), c.UpdateModelPrice)
	router.DELETE("/projects/:id/ai-model-prices/:priceId", authz.Require(authz.ProjectManage), c.DeleteModelPrice)
	router.GET("/projects/:id/ai-settings", authz.Require(authz.ProjectRead), c.GetAISettings)
	router.PUT("/projects/:id/ai-settings", authz.Require(authz.ProjectManage), c.SaveAISettings)
	router.GET("/projects/:id/ai-content", authz.Require(authz.ProjectManage), c.GetAIContent)
	router.DELETE("/projects/:id/ai-content", authz.Require(authz.ProjectManage), c.DeleteAIContent)
}

// GetAISettings
// @Summary AI observability settings
// @Description Prompt and response capture (off by default), its sample, retention and redaction, and the span attributes that name a call's customer and feature (any member)
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {object} aicontent.Settings
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-settings [get]
func (c *BudgetController) GetAISettings(ctx *gin.Context) {
	projectID, _, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	settings, err := c.service.GetAISettings(projectID)
	respondBudget(ctx, settings, err)
}

// SaveAISettings
// @Summary Save AI observability settings
// @Description Project owners and admins. Prompts and responses are kept only when capture is on: sampled per trace, redacted unless turned off, and deleted after the retention (1-30 days).
// @Tags ai-usage
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param request body aicontent.SettingsRequest true "Settings"
// @Success 200 {object} aicontent.Settings
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-settings [put]
func (c *BudgetController) SaveAISettings(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	var request aicontent.SettingsRequest
	if !bindJSON(ctx, &request) {
		return
	}
	settings, err := c.service.SaveAISettings(projectID, request, user.ID)
	respondBudget(ctx, settings, err)
}

// GetAIContent
// @Summary Kept prompts and responses of a trace
// @Description Project owners and admins; every read is audited. Only calls captured while capture was on, within the retention.
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param traceId query string true "Trace ID (hex)"
// @Param from query string true "Range start, RFC3339"
// @Param to query string true "Range end, RFC3339"
// @Success 200 {object} aiusage.ContentResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-content [get]
func (c *BudgetController) GetAIContent(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	from, errFrom := time.Parse(time.RFC3339, ctx.Query("from"))
	to, errTo := time.Parse(time.RFC3339, ctx.Query("to"))
	if errFrom != nil || errTo != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "from and to must be RFC3339 times"})
		return
	}
	response, err := c.service.GetAIContent(projectID, ctx.Query("traceId"), from.UTC(), to.UTC(), user.ID)
	respondBudget(ctx, response, err)
}

// DeleteAIContent
// @Summary Delete kept prompts and responses
// @Description Project owners and admins. Deletes every kept prompt and response of the project now.
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-content [delete]
func (c *BudgetController) DeleteAIContent(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	err := c.service.DeleteAIContent(projectID, user.ID)
	respondBudget(ctx, gin.H{"message": "AI content deleted"}, err)
}

// ListBudgets
// @Summary List AI budgets
// @Description A project's AI spending budgets (any member)
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {array} aiusage.Budget
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-budgets [get]
func (c *BudgetController) ListBudgets(ctx *gin.Context) {
	projectID, _, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	budgets, err := c.service.ListBudgets(projectID)
	respondBudget(ctx, budgets, err)
}

// GetBudgetStatus
// @Summary AI budget status
// @Description Each budget's spend this period, forecast at the current rate and top five users or models (any member)
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {array} aiusage.BudgetStatusDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-budgets/status [get]
func (c *BudgetController) GetBudgetStatus(ctx *gin.Context) {
	projectID, _, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	statuses, err := c.service.BudgetStatuses(ctx.Request.Context(), projectID)
	respondBudget(ctx, statuses, err)
}

// CreateBudget
// @Summary Create an AI budget
// @Description Project owners and admins. Keeps a read-only alert rule (source ai_cost).
// @Tags ai-usage
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param request body aiusage.BudgetRequest true "Budget"
// @Success 200 {object} aiusage.Budget
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-budgets [post]
func (c *BudgetController) CreateBudget(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	var request BudgetRequest
	if !bindJSON(ctx, &request) {
		return
	}
	budget, err := c.service.CreateBudget(projectID, request, user.ID)
	respondBudget(ctx, budget, err)
}

// UpdateBudget
// @Summary Update an AI budget
// @Description Project owners and admins
// @Tags ai-usage
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param budgetId path string true "Budget ID"
// @Param request body aiusage.BudgetRequest true "Budget"
// @Success 200 {object} aiusage.Budget
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /projects/{id}/ai-budgets/{budgetId} [put]
func (c *BudgetController) UpdateBudget(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	budgetID, ok := pathUUID(ctx, "budgetId")
	if !ok {
		return
	}
	var request BudgetRequest
	if !bindJSON(ctx, &request) {
		return
	}
	budget, err := c.service.UpdateBudget(projectID, budgetID, request, user.ID)
	respondBudget(ctx, budget, err)
}

// DeleteBudget
// @Summary Delete an AI budget
// @Description Project owners and admins; its alert rule goes too
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param budgetId path string true "Budget ID"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /projects/{id}/ai-budgets/{budgetId} [delete]
func (c *BudgetController) DeleteBudget(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	budgetID, ok := pathUUID(ctx, "budgetId")
	if !ok {
		return
	}
	respondBudget(ctx, gin.H{"message": "Budget deleted"}, c.service.DeleteBudget(projectID, budgetID, user.ID))
}

// ListModelPrices
// @Summary List AI model prices
// @Description USD per million tokens for LLM apps' cost estimates, with the calls each price applied to in the last 24 hours and the models seen without a price (any member)
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {object} aiusage.ModelPricesResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-model-prices [get]
func (c *BudgetController) ListModelPrices(ctx *gin.Context) {
	projectID, _, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	prices, err := c.service.ListModelPrices(ctx.Request.Context(), projectID)
	respondBudget(ctx, prices, err)
}

// CreateModelPrice
// @Summary Add an AI model price
// @Description Project owners and admins. The model is an exact name or a prefix ending in *.
// @Tags ai-usage
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param request body aiusage.ModelPriceRequest true "Price"
// @Success 200 {object} aiusage.ModelPrice
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-model-prices [post]
func (c *BudgetController) CreateModelPrice(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	var request ModelPriceRequest
	if !bindJSON(ctx, &request) {
		return
	}
	price, err := c.service.CreateModelPrice(projectID, request, user.ID)
	respondBudget(ctx, price, err)
}

// SuggestedPrices
// @Summary Suggested model prices
// @Description A dated starting list of list prices beside the project's own: missing, same or different (any member)
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Success 200 {object} aiusage.SuggestedPricesResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-model-prices/suggested [get]
func (c *BudgetController) SuggestedPrices(ctx *gin.Context) {
	projectID, _, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	response, err := c.service.SuggestedPrices(projectID)
	respondBudget(ctx, response, err)
}

// FillCommonPrices
// @Summary Add common model prices
// @Description Project owners and admins. Adds the chosen models of the dated starting list (all without a price when no body is sent); with update, also replaces the chosen prices that differ.
// @Tags ai-usage
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param request body aiusage.FillCommonPricesRequest false "Models to add or update"
// @Success 200 {object} aiusage.FillCommonPricesResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /projects/{id}/ai-model-prices/fill-common [post]
func (c *BudgetController) FillCommonPrices(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	request := FillCommonPricesRequest{}
	if ctx.Request.ContentLength != 0 {
		if err := ctx.ShouldBindJSON(&request); err != nil && !errors.Is(err, io.EOF) {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
			return
		}
	}
	response, err := c.service.FillCommonPrices(projectID, request, user.ID)
	respondBudget(ctx, response, err)
}

// UpdateModelPrice
// @Summary Update an AI model price
// @Description Project owners and admins
// @Tags ai-usage
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param priceId path string true "Price ID"
// @Param request body aiusage.ModelPriceRequest true "Price"
// @Success 200 {object} aiusage.ModelPrice
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /projects/{id}/ai-model-prices/{priceId} [put]
func (c *BudgetController) UpdateModelPrice(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	priceID, ok := pathUUID(ctx, "priceId")
	if !ok {
		return
	}
	var request ModelPriceRequest
	if !bindJSON(ctx, &request) {
		return
	}
	price, err := c.service.UpdateModelPrice(projectID, priceID, request, user.ID)
	respondBudget(ctx, price, err)
}

// DeleteModelPrice
// @Summary Delete an AI model price
// @Description Project owners and admins
// @Tags ai-usage
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param priceId path string true "Price ID"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /projects/{id}/ai-model-prices/{priceId} [delete]
func (c *BudgetController) DeleteModelPrice(ctx *gin.Context) {
	projectID, user, ok := projectAndUser(ctx)
	if !ok {
		return
	}
	priceID, ok := pathUUID(ctx, "priceId")
	if !ok {
		return
	}
	respondBudget(ctx, gin.H{"message": "Price deleted"}, c.service.DeleteModelPrice(projectID, priceID, user.ID))
}

func projectAndUser(ctx *gin.Context) (uuid.UUID, *users_models.User, bool) {
	user, ok := users_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return uuid.Nil, nil, false
	}
	projectID, ok := pathUUID(ctx, "id")
	return projectID, user, ok
}

func pathUUID(ctx *gin.Context, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(ctx.Param(name))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid " + name})
		return uuid.Nil, false
	}
	return id, true
}

func bindJSON(ctx *gin.Context, target any) bool {
	if err := ctx.ShouldBindJSON(target); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return false
	}
	return true
}

func respondBudget(ctx *gin.Context, body any, err error) {
	switch {
	case err == nil:
		ctx.JSON(http.StatusOK, body)
	case errors.Is(err, ErrInvalidRequest):
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		ctx.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
	default:
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process the request"})
	}
}
