package logs_querying

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
)

// ConcurrentQueryLimiter caps one user's (maxConcurrentQueries) and one
// project's (QUERY_PROJECT_CONCURRENCY) running log queries over all replicas,
// refusing past either. Slots are leased members of Valkey sorted sets
// (querylimit.Slots), so a crashed replica's slots expire on their own.
type ConcurrentQueryLimiter struct {
	slots  *querylimit.Slots
	logger *slog.Logger
	// sql caps a project's SQL statements (QUERY_SQL_PROJECT_CONCURRENCY),
	// shared with dashboards' SQL panels (same Valkey sets).
	sql *querylimit.Limiter
}

const (
	maxConcurrentQueries = 3
	// queryKind names the log query sets (querylimit.UserKey/ProjectKey).
	queryKind = "logs"
	// SQLKind names the per-project SQL sets; dashboards' SQL panels join them too.
	SQLKind = "sql"
	// sqlSlotWait: SQL mode waits this long for one of its project's SQL
	// slots before answering 429.
	sqlSlotWait = 15 * time.Second
)

// jobRunKey marks a query job's run (ForJob).
type jobRunKey struct{}

// ForJob marks ctx as a query job's run (logs/queryjobs): jobs are admitted
// by their own per-user limit, so their insight calls take no query slot.
func ForJob(ctx context.Context) context.Context {
	return context.WithValue(ctx, jobRunKey{}, true)
}

// NewConcurrentQueryLimiter keeps slots in slots.
func NewConcurrentQueryLimiter(slots *querylimit.Slots, logger *slog.Logger) *ConcurrentQueryLimiter {
	return &ConcurrentQueryLimiter{slots, logger, NewSQLProjectLimiter(slots, sqlSlotWait)}
}

// AcquireQuerySlot takes one of userID's and one of projectID's log query
// slots; release frees them.
func (l *ConcurrentQueryLimiter) AcquireQuerySlot(userID, projectID uuid.UUID) (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	slot, full, err := l.slots.TryAcquire(ctx, []querylimit.Bound{
		{Key: querylimit.UserKey(queryKind, userID), Max: maxConcurrentQueries},
		{Key: querylimit.ProjectKey(queryKind, projectID), Max: config.GetEnv().QueryProjectConcurrency},
	})
	if err != nil {
		return nil, err
	}
	if slot == nil {
		message := fmt.Sprintf("maximum concurrent queries exceeded (%d/%d)",
			maxConcurrentQueries, maxConcurrentQueries)
		if full == 1 {
			message = fmt.Sprintf("this project is running its maximum of %d queries at once: try again shortly",
				config.GetEnv().QueryProjectConcurrency)
		}
		return nil, &ValidationError{Code: logs_core.ErrorTooManyConcurrentQueries, Message: message}
	}
	return slot.Release, nil
}

// AcquireSQLSlot waits up to sqlSlotWait for one of projectID's SQL slots.
func (l *ConcurrentQueryLimiter) AcquireSQLSlot(ctx context.Context, userID, projectID uuid.UUID) (func(), error) {
	return l.sql.AcquireFor(ctx, userID, projectID)
}

// GetActiveQueryCount is how many log queries userID is running.
func (l *ConcurrentQueryLimiter) GetActiveQueryCount(userID uuid.UUID) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	count, err := l.slots.Count(ctx, querylimit.UserKey(queryKind, userID))
	if err != nil {
		return 0, nil
	}
	return count, nil
}

// querySlot takes one of the user's and project's query slots (release frees
// them), except on a query job's run.
func (s *LogQueryService) querySlot(ctx context.Context, userID, projectID uuid.UUID) (func(), error) {
	if job, _ := ctx.Value(jobRunKey{}).(bool); job {
		return func() {}, nil
	}
	return s.concurrentQueryLimiter.AcquireQuerySlot(userID, projectID)
}

// MaxConcurrentQueries is how many log queries one user may run at once.
func MaxConcurrentQueries() int {
	return maxConcurrentQueries
}

// NewSQLProjectLimiter caps each project at QUERY_SQL_PROJECT_CONCURRENCY SQL
// statements at once, waiting up to wait for a slot. It has no per-user bound:
// the caller's own query slot is that.
func NewSQLProjectLimiter(slots *querylimit.Slots, wait time.Duration) *querylimit.Limiter {
	return querylimit.NewWithSlots(slots, SQLKind, 0, wait).WithProjectLimit(config.GetEnv().QuerySQLProjectConcurrency)
}
