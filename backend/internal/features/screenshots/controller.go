package screenshots

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"obzly/internal/authz"
	"obzly/internal/features/api_keys"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
	rate_limit "obzly/internal/util/rate_limit"
)

// One upload costs uploadCost tokens of a bucket refilled at 1/s: 600 an hour per project, 20 at once.
// Failed and passed runs' pictures have a bucket each.
const (
	uploadCost  = 6
	uploadBurst = 120
)

type Controller struct {
	service *Service
	limiter *rate_limit.RateLimiter
	// passedLimiter is for pictures of runs that didn't fail.
	passedLimiter *rate_limit.RateLimiter
}

// RegisterReceiver mounts the probes' upload at the root, next to OTLP: it authenticates with the
// destination project's API key and is never proxied.
func (c *Controller) RegisterReceiver(router gin.IRouter) {
	router.POST(report.ScreenshotPath, c.Receive)
}

func (c *Controller) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/projects/:id/synthetics/screenshots/:screenshotId", authz.Require(authz.ProjectRead), c.Get)
}

// Receive
// @Summary Receive a browser monitor's screenshot from a probe
// @Description obzly-probe sends the JPEG (at most 300 KB) with the X-API-Key of the destination project, then names the returned ID in the run's log line
// @Tags synthetics
// @Accept jpeg
// @Produce json
// @Param X-API-Key header string true "An API key of the destination project"
// @Param passed query bool false "The run didn't fail"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 429 {object} map[string]string
// @Router /v1/synthetics/screenshots [post]
func (c *Controller) Receive(ctx *gin.Context) {
	resolved, err := api_keys.GetApiKeyService().ResolveProjectFromApiKey(ctx.GetHeader("X-API-Key"))
	if err != nil {
		ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": api_keys.LookupUnavailableMessage})
		return
	}
	if resolved == nil || !resolved.IsValid {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
		return
	}
	if !resolved.HasScope(api_keys.ScopeIngest) {
		ctx.JSON(http.StatusForbidden, gin.H{"error": "this API key can't send telemetry"})
		return
	}
	passed := ctx.Query(report.ScreenshotPassedParam) == "true"
	limiter := c.limiter
	if passed {
		limiter = c.passedLimiter
	}
	if decision := limiter.TakeBatch(resolved.ProjectID, uploadCost, 1, uploadBurst); !decision.Allowed {
		ctx.Header("Retry-After", strconv.Itoa(max(1, int((decision.RetryAfter+time.Second-1)/time.Second))))
		ctx.JSON(http.StatusTooManyRequests, gin.H{"error": "too many screenshots for this project, retry later"})
		return
	}
	picture, err := io.ReadAll(http.MaxBytesReader(ctx.Writer, ctx.Request.Body, spec.MaxScreenshotBytes))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": ErrInvalid.Error()})
		return
	}
	id, err := c.service.Save(ctx.Request.Context(), resolved.ProjectID, picture, passed)
	switch {
	case errors.Is(err, ErrInvalid):
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case err != nil:
		c.service.log.Error("Storing a synthetic screenshot failed", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "couldn't store the screenshot"})
	default:
		ctx.JSON(http.StatusOK, gin.H{"id": id})
	}
}

// Get
// @Summary A browser monitor's screenshot
// @Description The JPEG a run's log line names; deleted after SYNTHETICS_SCREENSHOT_RETENTION_DAYS
// @Tags synthetics
// @Produce jpeg
// @Security BearerAuth
// @Param id path string true "Project ID"
// @Param screenshotId path string true "Screenshot ID"
// @Success 200 {file} file
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /projects/{id}/synthetics/screenshots/{screenshotId} [get]
func (c *Controller) Get(ctx *gin.Context) {
	projectID, projectErr := uuid.Parse(ctx.Param("id"))
	id, err := uuid.Parse(ctx.Param("screenshotId"))
	if projectErr != nil || err != nil {
		ctx.JSON(http.StatusNotFound, gin.H{"error": ErrNotFound.Error()})
		return
	}
	picture, err := c.service.Read(ctx.Request.Context(), projectID, id)
	switch {
	case errors.Is(err, ErrNotFound):
		ctx.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case err != nil:
		c.service.log.Error("Reading a synthetic screenshot failed", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "couldn't read the screenshot"})
	default:
		// The upload was decoded as a JPEG; these keep a browser from treating it as anything else.
		ctx.Header("X-Content-Type-Options", "nosniff")
		ctx.Header("Content-Security-Policy", "default-src 'none'; sandbox")
		ctx.Header("Cache-Control", "private, max-age=3600")
		ctx.Data(http.StatusOK, "image/jpeg", picture)
	}
}
