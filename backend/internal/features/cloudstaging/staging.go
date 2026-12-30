// Package cloudstaging bounds what probes' cloud batches (cost, advice,
// posture) may stage on a Site: chunks wait in Postgres until their batch is
// complete, and any key with the cloud scope can send them. Complete batches are
// applied one connection at a time (queue.go).
package cloudstaging

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"obzly/internal/storage"
	"obzly/internal/synthetics/report"
	rate_limit "obzly/internal/util/rate_limit"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Staging tables, each capped on its own.
const (
	CostTable    = "cloud_cost_batches"
	AdviceTable  = "cost_advice_batches"
	PostureTable = "posture_batches"
)

// A probe sends a few batches a day of at most a few dozen chunks; these
// leave room for the largest accounts and stop a key holder filling Postgres.
const (
	MaxStagedChunksPerProject = 2000
	MaxStagedBytesPerProject  = 256 << 20
	requestsPerSecond         = 10
	requestBurst              = 100
	// stagingFullRetryAfter: room comes back as soon as a waiting batch is
	// applied.
	stagingFullRetryAfter = time.Minute
)

// ErrThrottled and ErrStagingFull refuse a chunk; the sender may retry later. ErrTooLarge refuses its
// whole batch, which would never fit.
var (
	ErrThrottled   = errors.New("too many cloud batch requests for this project, retry later")
	ErrStagingFull = errors.New("too much incomplete cloud batch data is staged for this project, retry later")
	ErrTooLarge    = errors.New("the batch is larger than this Site stores at once")
)

var limiter = rate_limit.NewNamedRateLimiter("cloud-batches")

// Admit decides, before the body is read, whether the project may stage
// another chunk in table. Refused, it returns when to retry.
func Admit(ctx context.Context, table string, projectID uuid.UUID) (time.Duration, error) {
	if retryAfter, err := Allow(projectID); err != nil {
		return retryAfter, err
	}
	var staged struct {
		Chunks int64
		Bytes  int64
	}
	// table is one of this package's constants, never input.
	err := storage.GetDb().WithContext(ctx).Raw(fmt.Sprintf(
		`SELECT count(*) AS chunks, COALESCE(sum(pg_column_size(payload)), 0) AS bytes FROM %s WHERE project_id = ?`,
		table,
	), projectID).Scan(&staged).Error
	if err != nil {
		return 0, err
	}
	if staged.Chunks >= MaxStagedChunksPerProject || staged.Bytes >= MaxStagedBytesPerProject {
		return stagingFullRetryAfter, ErrStagingFull
	}
	return 0, nil
}

// Allow counts a request against the project's rate only, for the small ones that
// stage nothing.
func Allow(projectID uuid.UUID) (time.Duration, error) {
	decision := limiter.TakeBatch(projectID, 1, requestsPerSecond, requestBurst)
	if !decision.Allowed {
		return decision.RetryAfter, ErrThrottled
	}
	return 0, nil
}

// Refuse answers a refused Admit or Receive: 429 with Retry-After, 413 for a batch that would never
// fit, or 503 when the staging count couldn't be read.
func Refuse(ctx *gin.Context, retryAfter time.Duration, err error) {
	if errors.Is(err, ErrTooLarge) {
		ctx.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": err.Error(), "code": report.BatchTooLargeCode})
		return
	}
	if errors.Is(err, ErrStagingFull) && retryAfter <= 0 {
		retryAfter = stagingFullRetryAfter
	}
	if !errors.Is(err, ErrThrottled) && !errors.Is(err, ErrStagingFull) {
		ctx.JSON(
			http.StatusServiceUnavailable,
			gin.H{"error": "couldn't check the project's staged cloud batches, retry later"},
		)
		return
	}
	ctx.Header("Retry-After", strconv.Itoa(max(1, int((retryAfter+time.Second-1)/time.Second))))
	ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
}
