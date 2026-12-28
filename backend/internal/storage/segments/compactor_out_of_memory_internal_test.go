package segments

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// On several threads DuckDB buffers whole row groups of 262,144 rows and
// ignores ROW_GROUP_SIZE_BYTES, so rows unlike each other took a merge over
// the memory limit every time. Rows of a known size get smaller groups; these
// records have no raw size, so the merge has to end on one thread.
func Test_MergeSegmentsAt_OutOfMemoryOnSeveralThreads_MergesOnOne(t *testing.T) {
	defer SetCompactionThreads(0)
	SetCompactionThreads(4)
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()
	dir := t.TempDir()
	records := writeWideMergeInputs(t, compactor, dir)
	for _, setting := range []string{"SET memory_limit = '500MB'", "SET threads = 4"} {
		_, err = compactor.db.Exec(setting)
		require.NoError(t, err)
	}
	source, args := ParquetFilesExpr([]string{records[0].Path, records[1].Path, records[2].Path})
	_, err = compactor.db.Exec(compactionCopySQL("SELECT * FROM "+source+" ORDER BY timestamp",
		filepath.Join(dir, "direct.parquet")), args...)
	require.True(t, isOutOfMemory(err), "the inputs must not fit on four threads: %v", err)

	merged, err := compactor.MergeSegmentsAt(records, dir, LevelCompacted)

	require.NoError(t, err)
	var rows, ids int
	require.NoError(t, compactor.db.QueryRow("SELECT count(*), count(DISTINCT id) FROM read_parquet(?)", merged.Path).
		Scan(&rows, &ids))
	require.Equal(t, 240_000, rows)
	require.Equal(t, 240_000, ids)
	leftovers, err := filepath.Glob(filepath.Join(dir, "logs", "*", "*.tmp"))
	require.NoError(t, err)
	require.Empty(t, leftovers)
	var threads int
	require.NoError(t, compactor.db.QueryRow("SELECT current_setting('threads')::INT").Scan(&threads))
	require.Equal(t, compactorBaseThreads, threads)
}

// writeWideMergeInputs writes 3 files of 80,000 rows of ~700 B, no two alike.
func writeWideMergeInputs(t *testing.T, compactor *Compactor, dir string) []*SegmentRecord {
	t.Helper()
	projectID := uuid.New()
	var records []*SegmentRecord
	for i := range 3 {
		path := filepath.Join(dir, fmt.Sprintf("wide_%d.parquet", i))
		_, err := compactor.db.Exec(fmt.Sprintf(`COPY (
			SELECT uuid()::VARCHAR AS id, 'svc' AS service_name,
			       (TIMESTAMP '2026-10-01' + to_seconds((random() * 3600)::BIGINT))::TIMESTAMP_NS AS timestamp,
			       array_to_string([md5(random()::VARCHAR || n) FOR n IN range(20)], '') AS fields
			FROM range(80000)) TO '%s' (FORMAT PARQUET)`, path))
		require.NoError(t, err)
		records = append(records, &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs",
			Path: path, RowCount: 80_000, SchemaVersion: CurrentSchemaVersion, Level: LevelFlush})
	}
	return records
}
