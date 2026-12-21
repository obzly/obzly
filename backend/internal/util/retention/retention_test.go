package retention

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A backlog goes in statements of at most BatchRows rows, and only rows
// matching the condition go.
func Test_DeleteBatched_WithABacklog_DeletesEveryMatchingRowInBatches(t *testing.T) {
	table := "retention_test_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	db := storage.GetDb()
	require.NoError(t, db.Exec(fmt.Sprintf(`CREATE TABLE %s (n INTEGER NOT NULL)`, table)).Error)
	t.Cleanup(func() { db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s`, table)) })
	require.NoError(t, db.Exec(fmt.Sprintf(`INSERT INTO %s SELECT generate_series(1, 23)`, table)).Error)
	previous := BatchRows
	BatchRows = 5
	t.Cleanup(func() { BatchRows = previous })

	deleted, err := DeleteBatched(context.Background(), table, "n <= ?", 20)

	require.NoError(t, err)
	assert.Equal(t, int64(20), deleted)
	var left []int
	require.NoError(t, db.Table(table).Order("n").Pluck("n", &left).Error)
	assert.Equal(t, []int{21, 22, 23}, left)
}

func Test_Cutoff_ZeroDays_KeepsForever(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	_, ok := Cutoff(now, 0)
	assert.False(t, ok)

	cutoff, ok := Cutoff(now, 30)
	assert.True(t, ok)
	assert.Equal(t, now.AddDate(0, 0, -30), cutoff)
}
