package logs_compactor_test

import (
	"database/sql"
	"testing"
	"time"

	logs_compactor "obzly/internal/features/logs/compactor"
	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A cold merge's per-minute counts are its sources' counts re-added, written
// as the merge commits: RollupSegments then doesn't read the merged file
// (often a download of up to 1 GB) to build them again.
func Test_CompactSmallSegments_ColdMerge_RecordsItsCountsFromTheSourcesRollups(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3).Add(10 * time.Hour)
	// Two batches over the same three minutes: six L1 files, three minutes.
	seedTinySegments(t, dataDir, projectID, 3, day)
	seedTinySegments(t, dataDir, projectID, 3, day)
	repo := &segments.SegmentRepository{}
	flushed, err := repo.ListByProject(projectID, logs_core.StreamLogs)
	require.NoError(t, err)
	require.Len(t, flushed, 6)
	require.NoError(t, repo.SetLevel(flushed, segments.LevelCompacted))
	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	require.NoError(t, compactor.RollupSegments(projectID))

	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	cold, err := repo.ListByProject(projectID, logs_core.StreamLogs)
	require.NoError(t, err)
	require.Len(t, cold, 1)
	require.Equal(t, segments.LevelCold, cold[0].Level)
	rollups, err := repo.ListByProject(projectID, logs_core.StreamLogsRollup)
	require.NoError(t, err)
	var merged *segments.SegmentRecord
	for _, rollup := range rollups {
		if rollup.Stats != nil && rollup.Stats.Source == cold[0].ID.String() {
			merged = rollup
		}
	}
	require.NotNil(t, merged, "the cold segment has its counts before RollupSegments runs")

	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	var minutes, total, most int64
	require.NoError(t, db.QueryRow("SELECT count(*), sum(cnt), max(cnt) FROM read_parquet(?)", merged.Path).
		Scan(&minutes, &total, &most))
	require.Equal(t, int64(3), minutes)
	require.Equal(t, int64(6), total)
	require.Equal(t, int64(2), most, "each minute's counts from both batches added up")

	require.NoError(t, compactor.RollupSegments(projectID))
	after, err := repo.ListByProject(projectID, logs_core.StreamLogsRollup)
	require.NoError(t, err)
	require.Len(t, after, 1, "the sources' rollups are orphans, and no second rollup is built")
	require.Equal(t, merged.ID, after[0].ID)
}

// The sources' counts include the copies a merge leaves out, so the merged
// file is counted instead.
func Test_CompactSmallSegments_ColdMergeOfABatchStoredTwice_CountsEachLogOnce(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3).Add(10 * time.Hour)
	batch := make([]*logs_core.LogItem, 5)
	for i := range batch {
		batch[i] = &logs_core.LogItem{
			ID: uuid.New(), ProjectID: projectID, Timestamp: day.Add(time.Duration(i) * time.Second),
			Level: logs_core.LogLevelInfo, Message: "msg",
		}
	}
	ingester, err := logs_ingester.NewLogIngester(dataDir, segments.WithMaxRows(len(batch)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	for range 2 {
		require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: batch}))
	}
	repo := &segments.SegmentRepository{}
	flushed, err := repo.ListByProject(projectID, logs_core.StreamLogs)
	require.NoError(t, err)
	require.Len(t, flushed, 2)
	require.NoError(t, repo.SetLevel(flushed, segments.LevelCompacted))
	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	require.NoError(t, compactor.RollupSegments(projectID))

	_, err = compactor.CompactSmallSegments(projectID)
	require.NoError(t, err)
	require.NoError(t, compactor.RollupSegments(projectID))

	cold, err := repo.ListByProject(projectID, logs_core.StreamLogs)
	require.NoError(t, err)
	require.Len(t, cold, 1)
	require.Equal(t, segments.LevelCold, cold[0].Level)
	require.Equal(t, int64(len(batch)), cold[0].RowCount)
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for _, stream := range logs_core.LogRollupStreams {
		rollups, err := repo.ListByProject(projectID, stream)
		require.NoError(t, err)
		require.Len(t, rollups, 1, stream)
		require.Equal(t, cold[0].ID.String(), rollups[0].Stats.Source)
		var counted int64
		require.NoError(t, db.QueryRow("SELECT sum(cnt)::BIGINT FROM read_parquet(?)", rollups[0].Path).Scan(&counted))
		require.Equal(t, int64(len(batch)), counted, stream)
	}
}
