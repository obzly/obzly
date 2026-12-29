package segments

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_RowGroupRows_KeepsTheGroupsOfAllThreadsWithinTheBound(t *testing.T) {
	tests := []struct {
		name     string
		threads  int
		rowBytes int64
		want     int64
	}{
		{"one thread bounds the bytes itself", 1, 1_127, 262_144},
		{"unknown row size", 4, 0, 262_144},
		{"a full group of 256-byte rows is 64 MB", 4, 256, 262_144},
		{"one byte more, two threads", 2, 257, 129_024},
		{"one byte more, four threads", 4, 257, 63_488},
		{"1.1 KB logs, two threads", 2, 1_127, 28_672},
		{"1.1 KB logs, four threads", 4, 1_127, 14_336},
		{"8 KB rows, four threads", 4, 8_192, 2_048},
		{"never under one vector", 4, 10 << 20, 2_048},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, rowGroupRows(tt.threads, tt.rowBytes))
		})
	}

	for _, threads := range []int{2, 3, 4} {
		for rowBytes := int64(257); rowBytes <= 8_192; rowBytes += 61 {
			rows := rowGroupRows(threads, rowBytes)
			require.Zero(t, rows%rowGroupRowStep)
			require.GreaterOrEqual(t, rows, int64(rowGroupRowStep))
			require.LessOrEqual(t, rows, int64(maxRowGroupRows))
			require.LessOrEqual(t, rows*rowBytes*int64(threads), int64(compactionRowGroupMB<<20))
		}
	}
}

func Test_AverageRowBytes_WithoutRowsOrRawSize_IsUnknown(t *testing.T) {
	require.Equal(t, int64(1_127), averageRowBytes(1_127_900, 1_000))
	require.Zero(t, averageRowBytes(0, 1_000))
	require.Zero(t, averageRowBytes(1_000, 0))
	require.Zero(t, averageRowBytes(0, 0))
}

// ~1.1 KB rows, no two alike, ran out of memory on 2 and 4 threads every
// time, and every such merge was then done again on one.
func Test_MergeSegmentsAt_WideRowsOnSeveralThreads_FitWithoutTheRetry(t *testing.T) {
	defer SetCompactionThreads(0)
	const files, rowsPerFile = 4, 60_000
	inputDir := t.TempDir()
	records := writeSizedMergeInputs(t, inputDir, files, rowsPerFile)
	rowBytes := records[0].RawSizeBytes / records[0].RowCount
	require.Greater(t, rowBytes, int64(1_000))

	for _, threads := range []int{2, 4} {
		t.Run(fmt.Sprintf("threads=%d", threads), func(t *testing.T) {
			SetCompactionThreads(threads)
			compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
			require.NoError(t, err)
			defer func() { _ = compactor.Close() }()

			merged, err := compactor.MergeSegmentsAt(records, t.TempDir(), LevelCompacted)

			require.NoError(t, err)
			// The retry's row groups hold up to 64 MB, 2 to 4 times these.
			require.Equal(t, rowGroupRows(threads, rowBytes), largestRowGroup(t, compactor, merged.Path),
				"written by the first attempt")
			var rows, ids, outOfOrder int
			require.NoError(t, compactor.db.QueryRow(`
				SELECT count(*), count(DISTINCT id), count(*) FILTER (WHERE previous > this) FROM (
					SELECT id, this, lag(this) OVER (ORDER BY file_row_number) AS previous FROM (
						SELECT id, file_row_number, (time_bucket(INTERVAL '10 minutes', timestamp::TIMESTAMP),
							service_name, timestamp) AS this
						FROM read_parquet(?, file_row_number = true)))`, merged.Path).Scan(&rows, &ids, &outOfOrder))
			require.Equal(t, files*rowsPerFile, rows)
			require.Equal(t, files*rowsPerFile, ids)
			require.Equal(t, files*rowsPerFile, merged.RowCount)
			require.Zero(t, outOfOrder)
		})
	}
}

func Test_RewriteLegacySegment_WideRowsOnSeveralThreads_WritesSmallerRowGroups(t *testing.T) {
	defer SetCompactionThreads(0)
	SetCompactionThreads(4)
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.parquet")
	_, err = compactor.db.Exec(fmt.Sprintf(`COPY (
		SELECT uuid()::VARCHAR AS id, (TIMESTAMP '2026-10-01' + to_seconds(range))::TIMESTAMP_NS AS timestamp,
		       'INFO' AS level, 'm' AS message, '{"k8s.pod.name":"api-1"}' AS fields
		FROM range(20000)) TO '%s' (FORMAT PARQUET)`, path))
	require.NoError(t, err)
	record := &SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "logs", Path: path,
		RowCount: 20_000, RawSizeBytes: 20_000 * 4_096, SchemaVersion: 1}

	rewritten, err := compactor.RewriteLegacySegment(record, path, dir)

	require.NoError(t, err)
	require.Equal(t, int64(4_096), rowGroupRows(4, 4_096))
	require.Equal(t, int64(4_096), largestRowGroup(t, compactor, rewritten.Path))
}

func largestRowGroup(t *testing.T, compactor *Compactor, path string) int64 {
	t.Helper()
	var rows int64
	require.NoError(t, compactor.db.QueryRow("SELECT max(row_group_num_rows) FROM parquet_metadata(?)", path).Scan(&rows))
	return rows
}

// writeSizedMergeInputs writes files of ~1.1 KB rows over one hour, recorded
// with their raw size as the writer does.
func writeSizedMergeInputs(t *testing.T, dir string, files, rows int) []*SegmentRecord {
	t.Helper()
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()
	projectID := uuid.New()
	var records []*SegmentRecord
	for i := range files {
		path := filepath.Join(dir, fmt.Sprintf("sized_%d.parquet", i))
		_, err := compactor.db.Exec(fmt.Sprintf(`COPY (
			SELECT uuid()::VARCHAR AS id, 'svc-' || (random() * 5)::INT AS service_name,
			       (TIMESTAMP '2026-10-01' + to_microseconds((random() * 3600e6)::BIGINT))::TIMESTAMP_NS AS timestamp,
			       array_to_string([md5(random()::VARCHAR || n) FOR n IN range(33)], ' ') AS fields
			FROM range(%d)) TO '%s' (FORMAT PARQUET, COMPRESSION ZSTD)`, rows, path))
		require.NoError(t, err)
		var raw int64
		require.NoError(t, compactor.db.QueryRow(
			"SELECT sum(length(id) + length(service_name) + length(fields) + 8)::BIGINT FROM read_parquet(?)", path).Scan(&raw))
		records = append(records, &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", Path: path,
			RowCount: int64(rows), RawSizeBytes: raw, SchemaVersion: CurrentSchemaVersion, Level: LevelFlush,
			MinTime: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), MaxTime: time.Date(2026, 10, 1, 1, 0, 0, 0, time.UTC)})
	}
	return records
}
