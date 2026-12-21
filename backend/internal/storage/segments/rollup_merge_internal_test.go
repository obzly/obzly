package segments

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	testRollupSelect = `project_id, time_bucket(INTERVAL '1 minute', timestamp::TIMESTAMP) AS timestamp, level,
		service_name, pattern_hash, count(*) AS cnt`
	testRollupMerge   = `project_id, timestamp, level, service_name, pattern_hash, sum(cnt)::BIGINT AS cnt`
	testRollupGroupBy = "1, 2, 3, 4, 5 ORDER BY 2"
)

// Re-adding the sources' rollups gives the rollup of their cold merge, read
// from files a fraction of its size. OBZLY_MEASURE=1 logs the timings.
func Test_MergeGroupedRollups_EqualsTheRollupOfTheColdMerge(t *testing.T) {
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()
	dir := t.TempDir()
	projectID := uuid.New()
	rowsPerFile := 20_000
	if os.Getenv("OBZLY_MEASURE") != "" {
		rowsPerFile = 1_000_000
	}
	var sources, rollups []*SegmentRecord
	for i := range 3 {
		path := filepath.Join(dir, fmt.Sprintf("l1_%d.parquet", i))
		_, err := compactor.db.Exec(fmt.Sprintf(`COPY (
			SELECT uuid()::VARCHAR AS id, '%s'::UUID AS project_id, 'svc' || (random() * 20)::INT AS service_name,
			       ['info', 'warn', 'error'][1 + (random() * 2)::INT] AS level, (random() * 50)::INT AS pattern_hash,
			       (TIMESTAMP '2026-10-01' + to_microseconds((random() * 3600e6)::BIGINT))::TIMESTAMP_NS AS timestamp,
			       md5(random()::VARCHAR) || md5(random()::VARCHAR) AS message
			FROM range(%d)) TO '%s' (FORMAT PARQUET)`, projectID, rowsPerFile, path))
		require.NoError(t, err)
		source := &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", Path: path,
			RowCount: int64(rowsPerFile), SchemaVersion: CurrentSchemaVersion, Level: LevelCompacted,
			Stats: &SegmentStats{}}
		sources = append(sources, source)
		rollup, err := compactor.BuildGroupedRollup(source, "logs", "logs_1m", testRollupSelect, testRollupGroupBy, dir)
		require.NoError(t, err)
		rollups = append(rollups, FromSegment(*rollup))
	}
	cold, err := compactor.MergeSegmentsAt(sources, dir, LevelCold)
	require.NoError(t, err)
	merged := FromSegment(*cold)

	started := time.Now()
	fromRaw, err := compactor.BuildGroupedRollup(merged, "logs", "logs_1m", testRollupSelect, testRollupGroupBy, dir)
	require.NoError(t, err)
	rawTook := time.Since(started)
	started = time.Now()
	fromRollups, err := compactor.MergeGroupedRollups(merged, rollups, "logs_1m", testRollupMerge, testRollupGroupBy, dir)
	require.NoError(t, err)
	mergeTook := time.Since(started)

	var rollupBytes int64
	for _, rollup := range rollups {
		rollupBytes += rollup.SizeBytes
	}
	t.Logf("cold segment of %d rows (%d bytes): rollup from it %s, from %d bytes of source rollups %s",
		cold.RowCount, cold.SizeBytes, rawTook, rollupBytes, mergeTook)
	require.Equal(t, merged.ID.String(), fromRollups.Stats.Source)
	var differing int64
	require.NoError(t, compactor.db.QueryRow(`SELECT count(*) FROM (
		(SELECT * FROM read_parquet(?) EXCEPT ALL SELECT * FROM read_parquet(?))
		UNION ALL (SELECT * FROM read_parquet(?) EXCEPT ALL SELECT * FROM read_parquet(?)))`,
		fromRaw.Path, fromRollups.Path, fromRollups.Path, fromRaw.Path).Scan(&differing))
	require.Zero(t, differing)
	require.Equal(t, fromRaw.RowCount, fromRollups.RowCount)
}
