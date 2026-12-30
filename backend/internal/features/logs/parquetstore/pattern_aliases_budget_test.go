package logs_parquetstore_test

import (
	"context"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Each unknown hash of a filter costs a lookup in the logs, and a filter may list thousands.
func Test_FilterOnManyPatternHashes_LooksThemUpWithinOneTimeLimit(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	store, err := logs_parquetstore.New(t.TempDir())
	require.NoError(t, err)
	projectID, since := uuid.New(), time.Now().UTC().Add(-2*time.Hour)
	logs_core.SetPatternVersionSinceForTest(since)
	t.Cleanup(func() { logs_core.SetPatternVersionSinceForTest(time.Time{}) })
	for hour := range 24 {
		require.NoError(t, store.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: {{
			ID: uuid.New(), ProjectID: projectID, Timestamp: since.Add(-time.Duration(hour) * time.Hour),
			Level: logs_core.LogLevelInfo, Message: "cache warmed",
		}}}))
		require.NoError(t, store.ForceFlush())
	}
	hashes := make([]any, 4000)
	for i := range hashes {
		hashes[i] = uuid.NewString()[24:]
	}
	from, to := since, time.Now().UTC()

	started := time.Now()
	_, err = store.ExecuteQueryForProjectContext(context.Background(), projectID, &logs_core.LogQueryRequestDTO{
		Query: &logs_core.QueryNode{
			Type: logs_core.QueryNodeTypeCondition,
			Condition: &logs_core.ConditionNode{
				Field: logs_core.PatternHashField, Operator: logs_core.ConditionOperatorIn, Value: hashes,
			},
		},
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Limit: 10,
	})

	require.NoError(t, err)
	require.Less(t, time.Since(started), 10*time.Second)
}
