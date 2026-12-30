package logs_parquetstore_test

import (
	"context"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A saved search or alert on a pattern stored under version 3 keeps matching
// the pattern's logs after version 4 gave it another hash, also once the old
// logs expired and the process restarted.
func Test_FilterOnAnOlderPatternHash_AlsoMatchesThePatternsNewLogs(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	store, err := logs_parquetstore.New(t.TempDir())
	require.NoError(t, err)
	projectID, otherProject := uuid.New(), uuid.New()
	since := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Hour)
	logs_core.SetPatternVersionSinceForTest(since)
	t.Cleanup(func() {
		logs_core.SetPatternVersionSinceForTest(time.Time{})
		_ = storage.GetDb().Exec("DELETE FROM log_pattern_aliases WHERE project_id = ?", projectID).Error
	})
	add := func(project uuid.UUID, at time.Time, messages ...string) {
		var items []*logs_core.LogItem
		for _, message := range messages {
			items = append(items, &logs_core.LogItem{
				ID: uuid.New(), ProjectID: project, Timestamp: at, Level: logs_core.LogLevelInfo, Message: message,
			})
		}
		require.NoError(t, store.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{project: items}))
		require.NoError(t, store.ForceFlush())
	}
	login := "{\n  \"level\": \"info\",\n  \"msg\": \"user login\"\n}"
	updated := "{\n  \"level\": \"info\",\n  \"msg\": \"cart updated\"\n}"
	logs_core.StoreUnderPatternVersionForTest(3, func() {
		add(projectID, since.Add(-3*time.Hour), login, updated, "cache warmed")
	})
	add(projectID, since.Add(time.Hour), login, updated, "cache warmed", "other line")
	add(otherProject, since.Add(time.Hour), login)

	old := logs_core.PatternHashOf(logs_core.MessagePatternOf(login, 3))
	require.NotEqual(t, old, logs_core.PatternHash(login))
	matched := func(store *logs_parquetstore.LogParquetStore, project uuid.UUID,
		operator logs_core.ConditionOperator, value any, from time.Time,
	) int {
		to := time.Now().UTC()
		response, err := store.ExecuteQueryForProjectContext(
			context.Background(),
			project,
			&logs_core.LogQueryRequestDTO{
				Query: &logs_core.QueryNode{Type: logs_core.QueryNodeTypeLogical, Logic: &logs_core.LogicalNode{
					Operator: logs_core.LogicalOperatorAnd,
					Children: []logs_core.QueryNode{{
						Type:      logs_core.QueryNodeTypeCondition,
						Condition: &logs_core.ConditionNode{Field: "pattern.hash", Operator: operator, Value: value},
					}},
				}},
				TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Limit: 100,
			},
		)
		require.NoError(t, err)
		return len(response.Logs)
	}

	all := since.Add(-24 * time.Hour)
	assert.Equal(t, 4, matched(store, projectID, logs_core.ConditionOperatorEquals, old, all))
	assert.Equal(t, 2, matched(store, projectID, logs_core.ConditionOperatorEquals, old, since), "an alert's window")
	assert.Equal(t, 4, matched(store, projectID, logs_core.ConditionOperatorIn, []any{old}, all))
	assert.Equal(t, 3, matched(store, projectID, logs_core.ConditionOperatorNotEquals, old, all), "hide logs like this")
	assert.Equal(t, 2, matched(store, projectID, logs_core.ConditionOperatorEquals,
		logs_core.PatternHash("cache warmed"), all), "the same hash in both versions")
	assert.Equal(t, 0, matched(store, otherProject, logs_core.ConditionOperatorEquals, old, all),
		"another project's logs say nothing about this one")

	// The old logs are gone, and another process answers.
	_, err = store.DeleteOldLogs(projectID, since.Add(-time.Hour))
	require.NoError(t, err)
	restarted, err := logs_parquetstore.New(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, 2, matched(restarted, projectID, logs_core.ConditionOperatorEquals, old, all))

	require.NoError(t, restarted.DeleteLogsByProject(projectID))
	var left int64
	require.NoError(t, storage.GetDb().Table("log_pattern_aliases").
		Where("project_id = ?", projectID).Count(&left).Error)
	assert.Zero(t, left, "deleted with the project's logs")
}
