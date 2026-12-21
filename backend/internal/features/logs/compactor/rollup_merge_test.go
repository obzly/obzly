package logs_compactor_test

import (
	"database/sql"
	"testing"
	"time"

	logs_compactor "obzly/internal/features/logs/compactor"
	logs_core "obzly/internal/features/logs/core"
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
