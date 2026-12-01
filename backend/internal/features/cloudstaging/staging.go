// Package cloudstaging bounds what probes' cloud batches (cost, advice,
// posture) may stage on a Site: chunks wait in Postgres until their batch is
// complete, for up to 24 hours, and any project ingest key can send them.
package cloudstaging

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"obzly/internal/storage"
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
	// stagingFullRetryAfter: incomplete batches clear only when they complete
	// or expire, so a refused sender waits a while.
	stagingFullRetryAfter = 5 * time.Minute
)

// ErrThrottled and ErrStagingFull refuse a chunk; the sender may retry later.
var (
	ErrThrottled   = errors.New("too many cloud batch requests for this project, retry later")
	ErrStagingFull = errors.New("too much incomplete cloud batch data is staged for this project, retry later")
)

var limiter = rate_limit.NewNamedRateLimiter("cloud-batches")

// Admit decides, before the body is read, whether the project may stage
// another chunk in table. Refused, it returns when to retry.
func Admit(ctx context.Context, table string, projectID uuid.UUID) (time.Duration, error) {
	decision := limiter.TakeBatch(projectID, 1, requestsPerSecond, requestBurst)
	if !decision.Allowed {
		return decision.RetryAfter, ErrThrottled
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

// Refuse answers a refused Admit: 429 with Retry-After, or 503 when the
// staging count couldn't be read.
func Refuse(ctx *gin.Context, retryAfter time.Duration, err error) {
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
