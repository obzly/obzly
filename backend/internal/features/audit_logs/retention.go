package audit_logs

import (
	"context"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"
)

const (
	retentionCheckEvery = time.Hour
	retentionRunEvery   = 24 * time.Hour
	retentionBatch      = 5000
)

// StartMCPActivityRetention deletes MCP activity entries older than
// MCP_ACTIVITY_RETENTION_DAYS once a day across replicas: an agent writes one
// per tool call, so without it the audit log only grows.
func (s *AuditLogService) StartMCPActivityRetention(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(retentionCheckEvery)
		defer ticker.Stop()
		for {
			_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), "mcp-activity-retention",
				retentionRunEvery, 2*time.Hour, func(ctx context.Context) error {
					_, err := s.DeleteExpiredMCPActivity(ctx, time.Now().UTC())
					return err
				})
			if err != nil {
				logger.GetLogger().Warn("MCP activity retention failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// DeleteExpiredMCPActivity deletes MCP entries older than the retention at
// now, batch by batch, and returns how many went.
func (s *AuditLogService) DeleteExpiredMCPActivity(ctx context.Context, now time.Time) (int64, error) {
	cutoff := now.AddDate(0, 0, -config.GetEnv().McpActivityRetentionDays)
	var total int64
	for ctx.Err() == nil {
		deleted, err := s.auditLogRepository.DeleteCategoryBefore(CategoryMCP, cutoff, retentionBatch)
		total += deleted
		if err != nil || deleted < retentionBatch {
			return total, err
		}
	}
	return total, ctx.Err()
}
