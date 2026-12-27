package rum_reports

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"obzly/internal/authz"
	rum_apps "obzly/internal/features/rum/apps"
	users_middleware "obzly/internal/features/users/middleware"
	"obzly/internal/query"
	"obzly/internal/util/logger"
	"obzly/internal/util/querylimit"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type Controller struct {
	service *Service
}

func (c *Controller) RegisterRoutes(router *gin.RouterGroup) {
	reports := router.Group("/projects/:id/rum", authz.Require(authz.ProjectRead))
	reports.GET("/overview", c.GetOverview)
	reports.GET("/pages", c.GetPages)
	reports.GET("/page", c.GetPage)
	reports.GET("/errors", c.GetErrors)
	reports.GET("/errors/:group", c.GetError)
	reports.GET("/sessions", c.GetSessions)
	reports.GET("/sessions/:sid", c.GetSession)
}

// GetOverview
// @Summary How a web app does for its visitors
// @Description Page views, sessions, Core Web Vitals (75th percentile), errors and requests of one web app, compared with the time before, with the top 10 of each breakdown. Breakdowns are null with a filter over more than 24 hours. Any project member.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Success 200 {object} rum_reports.Overview
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/overview [get]
func (c *Controller) GetOverview(request *gin.Context) {
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Overview(ctx, projectID, userID, q)
	})
}

// GetPages
// @Summary A web app's pages
// @Description The 100 most viewed pages, and all others together. Both null with a filter over more than 24 hours. partial says that part of the range has no data yet, that a storage quota deleted some of its events, or that pages were left out of the list.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Success 200 {object} rum_reports.PagesResponse
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/pages [get]
func (c *Controller) GetPages(request *gin.Context) {
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Pages(ctx, projectID, userID, q)
	})
}

// GetPage
// @Summary One page of a web app
// @Description The overview of one page, the parts of its largest contentful paint and the element that was largest (up to 24 hours).
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Param page query string true "Page"
// @Success 200 {object} rum_reports.PageDetail
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/page [get]
func (c *Controller) GetPage(request *gin.Context) {
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Page(ctx, projectID, userID, q, request.Query("page"))
	})
}

// GetErrors
// @Summary A web app's errors
// @Description The 100 most frequent error groups. Null with a filter over more than 24 hours. partial says that part of the range has no data yet, that a storage quota deleted some of its events, or that errors may have been left out of the list.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Success 200 {object} rum_reports.ErrorsResponse
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/errors [get]
func (c *Controller) GetErrors(request *gin.Context) {
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Errors(ctx, projectID, userID, q)
	})
}

// GetError
// @Summary One error group of a web app
// @Description Its count in the range, with a stack trace, breakdowns and sessions from the newest day it was seen on.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Param group path string true "Error group"
// @Success 200 {object} rum_reports.ErrorDetail
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/errors/{group} [get]
func (c *Controller) GetError(request *gin.Context) {
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Error(ctx, projectID, userID, q, request.Param("group"))
	})
}

// GetSessions
// @Summary A web app's sessions
// @Description Newest first, from the last 24 hours of the range at most. A filter keeps sessions with a matching event.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Param cursor query string false "nextCursor of the page before"
// @Param limit query int false "Sessions per page, 50 by default, 100 at most"
// @Success 200 {object} rum_reports.SessionsResponse
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/sessions [get]
func (c *Controller) GetSessions(request *gin.Context) {
	limit := 0
	if text := request.Query("limit"); text != "" {
		var err error
		if limit, err = strconv.Atoi(text); err != nil || limit < 1 {
			request.JSON(http.StatusBadRequest, gin.H{"error": "Invalid limit"})
			return
		}
	}
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Sessions(ctx, projectID, userID, q, request.Query("cursor"), limit)
	})
}

// GetSession
// @Summary One session of a web app
// @Description The session's events in order, 500 at most. Looks through the range, newest day first, for 10 seconds at most: 408 says how far it got.
// @Tags rum
// @Produce json
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param app query string true "Web app ID"
// @Param range query string false "Time range ending now, 24h by default" Enums(1h, 24h, 7d, 30d)
// @Param filterType query string false "What to filter on" Enums(page, browser, device, country, release)
// @Param filterValue query string false "Its value"
// @Param sid path string true "Session ID"
// @Success 200 {object} rum_reports.SessionDetail
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 408 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /projects/{id}/rum/sessions/{sid} [get]
func (c *Controller) GetSession(request *gin.Context) {
	respond(request, func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error) {
		return c.service.Session(ctx, projectID, userID, q, request.Param("sid"))
	})
}

// respond reads what every report takes, and answers with read's result.
func respond(
	ctx *gin.Context, read func(ctx context.Context, projectID, userID uuid.UUID, q Query) (any, error),
) {
	user, ok := users_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}
	projectID, err := uuid.Parse(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid project ID"})
		return
	}
	appID, err := uuid.Parse(ctx.Query("app"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid web app ID"})
		return
	}
	q := Query{AppID: appID, Range: ctx.DefaultQuery("range", "24h")}
	filterType, filterValue := ctx.Query("filterType"), ctx.Query("filterValue")
	if filterType != "" || filterValue != "" {
		q.Filter = &Filter{filterType, filterValue}
	}
	answer, err := read(ctx.Request.Context(), projectID, user.ID, q)
	if err != nil {
		respondError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, answer)
}

func respondError(ctx *gin.Context, err error) {
	budgetMessage, overBudget := query.BudgetRefusal(err)
	var searchCut *searchCutError
	switch {
	case errors.Is(err, context.Canceled):
		// The caller left.
		ctx.Abort()
	case errors.Is(err, ErrInvalidRequest):
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid time range, filter or value"})
	case errors.Is(err, ErrFilterRange):
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Remove the filter or choose 24 hours or less"})
	case overBudget:
		ctx.JSON(http.StatusUnprocessableEntity, gin.H{"error": budgetMessage, "code": "QUERY_TOO_LARGE"})
	case errors.Is(err, rum_apps.ErrNotFound):
		ctx.JSON(http.StatusNotFound, gin.H{"error": "Web app not found"})
	case errors.Is(err, ErrNotFound):
		ctx.JSON(http.StatusNotFound, gin.H{"error": "Not found in this time range"})
	case errors.As(err, &searchCut):
		ctx.JSON(http.StatusRequestTimeout, gin.H{"error": searchCut.Error()})
	case errors.Is(err, querylimit.ErrTooManyQueries):
		ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
	case query.IsTimeout(err):
		ctx.JSON(http.StatusRequestTimeout, gin.H{"error": "This took too long. Choose a shorter time range."})
	default:
		logger.GetLogger().Error("RUM report failed", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the web app's data"})
	}
}
