package logs_queryjobs

import (
	"errors"
	"net/http"
	"strconv"

	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// QueryJobController serves query jobs: long-running searches and SQL
// queries whose rows are kept for a while (docs/MCP_ASYNC_QUERIES.md).
type QueryJobController struct {
	service *QueryJobService
}

func (c *QueryJobController) RegisterRoutes(router *gin.RouterGroup) {
	routes := router.Group("/logs/query/jobs/:projectId")
	routes.POST("", c.StartJob)
	routes.GET("/:jobId", c.GetJob)
	routes.POST("/:jobId/sql", c.QueryJobResult)
	routes.DELETE("/:jobId", c.CancelJob)
}

// StartJob
// @Summary Start a long-running log search, SQL query or insight
// @Description Runs a search or a SQL query in the background (up to QUERY_JOB_TIMEOUT_SECONDS) and keeps up to 100,000 rows, at most QUERY_JOB_RESULT_MAX_MB, for QUERY_JOB_RESULT_TTL_MINUTES. The kinds patterns, pattern_trends, explain, volume, health_map, trace_summary, service_errors, service_map, promql and web_analytics run that route's query with request as its body (service_map: from, to; web_analytics: from, to, sources, host) and keep its answer as result (at most 16 MiB). Waits up to waitSeconds (at most 20) and returns the job: its rows' first page (limit) or its result when it finished, else its status and progress. The same request (same kind and dedupKey, or the same request without dedupKey) while the user's job for it is queued or running returns that job (reused), as does one done at most reuseSeconds ago. A job nobody read within QUERY_JOB_ORPHAN_SECONDS of its start is stopped. 429 when the user already has QUERY_JOBS_PER_USER queries queued or running (code TOO_MANY_QUERY_JOBS), or their kept results reach QUERY_JOB_RESULTS_PER_USER_MB (code QUERY_RESULT_QUOTA); 503 when this server is restarting (code SERVER_RESTARTING) or its kept results reach QUERY_JOB_RESULTS_TOTAL_MB.
// @Tags logs-query
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param projectId path string true "Project ID"
// @Param request body StartJobRequestDTO true "What to run"
// @Success 200 {object} JobDTO
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Failure 503 {object} map[string]string
// @Router /logs/query/jobs/{projectId} [post]
func (c *QueryJobController) StartJob(ctx *gin.Context) {
	user, projectID, ok := c.userAndProject(ctx)
	if !ok {
		return
	}
	var request StartJobRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format: kind is required"})
		return
	}
	job, err := c.service.Start(ctx.Request.Context(), projectID, &request, user)
	if err != nil {
		c.fail(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, job)
}

// GetJob
// @Summary Get a query job's status, or a page of its rows
// @Description Waits up to waitSeconds (at most 20) for the job to finish, then returns its status and progress, or rows [offset, offset+limit) once it is done (limit at most 1,000), or a document kind's result. Only the user who started the job can read it.
// @Tags logs-query
// @Produce json
// @Security BearerAuth
// @Param projectId path string true "Project ID"
// @Param jobId path string true "Job ID"
// @Param waitSeconds query int false "Seconds to wait for the job to finish (at most 20)"
// @Param offset query int false "First row of the page"
// @Param limit query int false "Rows in the page (0: none)"
// @Success 200 {object} JobDTO
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 410 {object} map[string]string
// @Failure 503 {object} map[string]string "The result is still being saved: retry in a few seconds"
// @Router /logs/query/jobs/{projectId}/{jobId} [get]
func (c *QueryJobController) GetJob(ctx *gin.Context) {
	user, projectID, ok := c.userAndProject(ctx)
	if !ok {
		return
	}
	waitSeconds, _ := strconv.Atoi(ctx.Query("waitSeconds"))
	offset, _ := strconv.Atoi(ctx.Query("offset"))
	limit, _ := strconv.Atoi(ctx.Query("limit"))
	job, err := c.service.Get(ctx.Request.Context(), projectID, ctx.Param("jobId"), user, waitSeconds, offset, limit)
	if err != nil {
		c.fail(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, job)
}

// QueryJobResult
// @Summary Run a SQL SELECT over a finished query job's rows
// @Description Runs one read-only DuckDB SELECT over the job's rows as table "result" (60 s, at most 10,000 rows returned). Only the user who started the job can query it.
// @Tags logs-query
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param projectId path string true "Project ID"
// @Param jobId path string true "Job ID"
// @Param request body ResultSQLRequestDTO true "The SELECT"
// @Success 200 {object} logs_core.SQLQueryResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Failure 410 {object} map[string]string
// @Failure 503 {object} map[string]string "The result is still being saved: retry in a few seconds"
// @Router /logs/query/jobs/{projectId}/{jobId}/sql [post]
func (c *QueryJobController) QueryJobResult(ctx *gin.Context) {
	user, projectID, ok := c.userAndProject(ctx)
	if !ok {
		return
	}
	var request ResultSQLRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format: sql is required"})
		return
	}
	result, err := c.service.QueryResult(ctx.Request.Context(), projectID, ctx.Param("jobId"), request.SQL, user)
	if err != nil {
		c.fail(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, result)
}

// CancelJob
// @Summary Cancel a query job and delete its rows
// @Tags logs-query
// @Produce json
// @Security BearerAuth
// @Param projectId path string true "Project ID"
// @Param jobId path string true "Job ID"
// @Success 200 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /logs/query/jobs/{projectId}/{jobId} [delete]
func (c *QueryJobController) CancelJob(ctx *gin.Context) {
	user, projectID, ok := c.userAndProject(ctx)
	if !ok {
		return
	}
	if err := c.service.Cancel(ctx.Request.Context(), projectID, ctx.Param("jobId"), user); err != nil {
		c.fail(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"status": StatusCancelled})
}

func (c *QueryJobController) userAndProject(ctx *gin.Context) (*users_models.User, uuid.UUID, bool) {
	user, ok := ctx.MustGet("user").(*users_models.User)
	if !ok {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Invalid user type in context"})
		return nil, uuid.Nil, false
	}
	projectID, err := uuid.Parse(ctx.Param("projectId"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid project ID format"})
		return nil, uuid.Nil, false
	}
	return user, projectID, true
}

func (c *QueryJobController) fail(ctx *gin.Context, err error) {
	status := http.StatusInternalServerError
	message := "Query job failed"
	code := ""
	switch {
	case errors.Is(err, ErrNotFound):
		status, message = http.StatusNotFound, err.Error()
	case errors.Is(err, ErrForbidden):
		status, message = http.StatusForbidden, err.Error()
	case errors.Is(err, ErrStopping):
		status, message, code = http.StatusServiceUnavailable, err.Error(), logs_core.ErrorServerRestarting
	case errors.Is(err, ErrDiskQuota), errors.Is(err, errResultSaving):
		status, message = http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, ErrTooManyJobs):
		status, message, code = http.StatusTooManyRequests, err.Error(), logs_core.ErrorTooManyQueryJobs
	case errors.Is(err, ErrUserQuota):
		status, message, code = http.StatusTooManyRequests, err.Error(), logs_core.ErrorQueryResultQuota
	case errors.Is(err, ErrNotDone):
		status, message = http.StatusConflict, err.Error()
	case errors.Is(err, errResultGone):
		status, message = http.StatusGone, errResultGone.Error()
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrNotRows), isInvalidQuery(err):
		status, message = http.StatusBadRequest, err.Error()
	default:
		if text, described := describe(err, false, false); described != http.StatusInternalServerError {
			status, message = described, text
		} else {
			c.service.logger.Error("query job request failed", "error", err)
		}
	}
	body := gin.H{"error": message}
	if code != "" {
		body["code"] = code
	}
	ctx.JSON(status, body)
}
