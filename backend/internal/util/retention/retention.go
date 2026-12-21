// Package retention deletes old Postgres rows the way every retention job
// here should: once a day on one replica (leader-locked), in short
// statements of a few thousand rows, so a large backlog never holds a long
// transaction, bloats WAL in one burst or runs into the statement timeout.
package retention

import (
	"context"
	"fmt"
	"time"

	"obzly/internal/cache"
	"obzly/internal/storage"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

const (
	checkEvery = time.Hour
	runEvery   = 24 * time.Hour
)

// BatchRows is the most rows one DELETE statement removes; a variable so a
// test can watch the batching.
var BatchRows = 5000

// StartDaily runs fn about once a day across replicas: each replica checks
// hourly, and the first to find the day unclaimed runs it (fn gets the time
// to cut off from). A failed pass is retried a day later, as on one replica.
func StartDaily(ctx context.Context, name string, fn func(ctx context.Context, now time.Time) error) {
	go func() {
		ticker := time.NewTicker(checkEvery)
		defer ticker.Stop()
		for {
			_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), name, runEvery, 2*time.Hour,
				func(ctx context.Context) error { return fn(ctx, time.Now().UTC()) })
			if err != nil {
				logger.GetLogger().Warn("Retention pass failed", "task", name, "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// DeleteBatched deletes table's rows matching where, BatchRows per
// statement, until none match or ctx ends, and returns how many went. table
// and where come from code, never from a request. Rows are picked by ctid,
// so it works on tables without a single-column key.
func DeleteBatched(ctx context.Context, table, where string, args ...any) (int64, error) {
	statement := fmt.Sprintf(`DELETE FROM %s WHERE ctid = ANY(ARRAY(SELECT ctid FROM %s WHERE %s LIMIT %d))`,
		table, table, where, BatchRows)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		result := storage.GetDb().WithContext(ctx).Exec(statement, args...)
		total += result.RowsAffected
		if result.Error != nil {
			return total, fmt.Errorf("failed to delete old %s rows: %w", table, result.Error)
		}
		if result.RowsAffected < int64(BatchRows) {
			return total, nil
		}
	}
}

// ProjectIDs lists every project, for jobs that delete per project through
// a (project_id, ...) index instead of scanning the whole table.
func ProjectIDs(ctx context.Context) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := storage.GetDb().WithContext(ctx).Table("projects").Order("created_at").Pluck("id", &ids).Error
	return ids, err
}

// Cutoff is now less days, or zero when days is 0 (keep forever).
func Cutoff(now time.Time, days int) (time.Time, bool) {
	if days <= 0 {
		return time.Time{}, false
	}
	return now.AddDate(0, 0, -days), true
}
