package audit_logs

import (
	"context"
	"testing"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only MCP activity past the retention goes; other audit entries and recent
// MCP calls stay.
func Test_DeleteExpiredMCPActivity_RemovesOnlyOldMCPEntries(t *testing.T) {
	now := time.Now().UTC()
	category := CategoryMCP
	oldMCP := &AuditLog{Message: "old call", CreatedAt: now.AddDate(0, 0, -91), Category: &category}
	recentMCP := &AuditLog{Message: "recent call", CreatedAt: now.AddDate(0, 0, -89), Category: &category}
	oldOther := &AuditLog{Message: "old sign-in", CreatedAt: now.AddDate(0, 0, -400)}
	for _, entry := range []*AuditLog{oldMCP, recentMCP, oldOther} {
		require.NoError(t, auditLogRepository.Create(entry))
	}
	t.Cleanup(func() {
		storage.GetDb().Where("id IN ?", []uuid.UUID{oldMCP.ID, recentMCP.ID, oldOther.ID}).Delete(&AuditLog{})
	})

	deleted, err := auditLogService.DeleteExpiredMCPActivity(context.Background(), now)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, deleted, int64(1))
	var left []uuid.UUID
	require.NoError(t, storage.GetDb().Model(&AuditLog{}).
		Where("id IN ?", []uuid.UUID{oldMCP.ID, recentMCP.ID, oldOther.ID}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []uuid.UUID{recentMCP.ID, oldOther.ID}, left)
}
