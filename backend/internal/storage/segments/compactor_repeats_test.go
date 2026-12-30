package segments_test

import (
	"database/sql"
	"testing"
	"time"

	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func Test_MergeSegments_BatchRedeliveredAfterItWasPersisted_KeepsOneRowPerID(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	base := time.Now().UTC().Truncate(time.Second)
	batch := [][]any{{"a", base, "first"}, {"b", base.Add(time.Second), "second"}}
	records := []*segments.SegmentRecord{
		writeLogsSegment(t, dataDir, projectID, batch),
		// The broker redelivered the batch: same ids, a second file.
		writeLogsSegment(t, dataDir, projectID, batch),
		// Rows without an id are never collapsed.
		writeLogsSegment(t, dataDir, projectID, [][]any{
			{"c", base.Add(2 * time.Second), "third"}, {nil, base, "no id"}, {nil, base, "no id"},
		}),
	}
	before := testutil.ToFloat64(telemetry.CompactionRepeatedRows.WithLabelValues("logs"))
	compactor, err := segments.NewCompactor()
	require.NoError(t, err)
	defer compactor.Close()

	merged, err := compactor.MergeSegmentsAt(records, dataDir, segments.LevelCompacted)

	require.NoError(t, err)
	require.Equal(t, 5, merged.RowCount)
	require.Equal(t, map[string]int64{"a": 1, "b": 1, "c": 1, "": 2}, idCounts(t, merged.Path))
	require.Equal(t, 2.0, testutil.ToFloat64(telemetry.CompactionRepeatedRows.WithLabelValues("logs"))-before)
}

func Test_MergeSegments_NoRepeatedIDs_KeepsEveryRow(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	base := time.Now().UTC().Truncate(time.Second)
	records := []*segments.SegmentRecord{
		writeLogsSegment(t, dataDir, projectID, [][]any{{"a", base, "x"}, {"b", base, "x"}}),
		writeLogsSegment(t, dataDir, projectID, [][]any{{"c", base, "x"}}),
	}
	compactor, err := segments.NewCompactor()
	require.NoError(t, err)
	defer compactor.Close()

	merged, err := compactor.MergeSegmentsAt(records, dataDir, segments.LevelCompacted)

	require.NoError(t, err)
	require.Equal(t, 3, merged.RowCount)
	require.Equal(t, map[string]int64{"a": 1, "b": 1, "c": 1}, idCounts(t, merged.Path))
}

// The copies of a batch redelivered late are in two L1 files, and meet for the
// first time in the cold merge.
func Test_MergeSegments_ColdMergeOfABatchStoredTwice_KeepsOneRowPerID(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	batch := [][]any{{"a", base, "first"}, {"b", base.Add(time.Second), "second"}}
	other := [][]any{{"c", base.Add(2 * time.Second), "third"}, {nil, base, "no id"}, {nil, base, "no id"}}
	for _, test := range []struct {
		name     string
		batches  [][][]any
		version  int
		olderOne bool
		where    string
		want     map[string]int64
		repeated int64
	}{
		{
			name: "copies in two files", batches: [][][]any{batch, batch, other},
			want: map[string]int64{"a": 1, "b": 1, "c": 1, "": 2}, repeated: 2,
		},
		{
			name: "copies in three files and one", batches: [][][]any{batch, append(batch, batch...), batch, other},
			want: map[string]int64{"a": 1, "b": 1, "c": 1, "": 2}, repeated: 6,
		},
		{
			name: "legacy files", batches: [][][]any{batch, batch, other}, version: segments.SchemaVersionLegacy,
			want: map[string]int64{"a": 1, "b": 1, "c": 1, "": 2}, repeated: 2,
		},
		{
			name: "a file without a column the others have", batches: [][][]any{batch, batch, other}, olderOne: true,
			want: map[string]int64{"a": 1, "b": 1, "c": 1, "": 2}, repeated: 2,
		},
		{
			name: "only the rows a condition keeps", batches: [][][]any{batch, batch, other}, where: "message <> ?",
			want: map[string]int64{"b": 1, "c": 1, "": 2}, repeated: 2,
		},
		{
			name: "no copies", batches: [][][]any{batch, other},
			want: map[string]int64{"a": 1, "b": 1, "c": 1, "": 2},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dataDir := t.TempDir()
			projectID := uuid.New()
			var records []*segments.SegmentRecord
			for i, rows := range test.batches {
				columns := logsColumns
				if test.olderOne && i == 0 {
					columns = logsColumns[:2]
				}
				record := writeColumnsSegment(t, dataDir, projectID, columns, rows)
				if test.version != 0 {
					record.SchemaVersion = test.version
				}
				records = append(records, record)
			}
			var whereArgs []any
			if test.where != "" {
				whereArgs = []any{"first"}
			}
			dropped := telemetry.CompactionRepeatedRows.WithLabelValues("logs")
			before := testutil.ToFloat64(dropped)
			compactor, err := segments.NewCompactor()
			require.NoError(t, err)
			defer compactor.Close()

			merged, err := compactor.MergeSegmentsWhere(records, dataDir, segments.LevelCold, test.where, whereArgs)

			require.NoError(t, err)
			require.Equal(t, test.want, idCounts(t, merged.Path))
			var rows int64
			for _, count := range test.want {
				rows += count
			}
			require.Equal(t, rows, int64(merged.RowCount))
			require.Equal(t, test.repeated, merged.RepeatedRows)
			require.Equal(t, float64(test.repeated), testutil.ToFloat64(dropped)-before)
		})
	}
}

var logsColumns = []segments.ColumnDef{
	{Name: "id", Type: "VARCHAR"},
	{Name: "timestamp", Type: "TIMESTAMP"},
	{Name: "message", Type: "VARCHAR"},
}

func writeLogsSegment(t *testing.T, dataDir string, projectID uuid.UUID, rows [][]any) *segments.SegmentRecord {
	t.Helper()
	return writeColumnsSegment(t, dataDir, projectID, logsColumns, rows)
}

// writeColumnsSegment writes the first values of rows, one for each of columns.
func writeColumnsSegment(
	t *testing.T, dataDir string, projectID uuid.UUID, columns []segments.ColumnDef, rows [][]any,
) *segments.SegmentRecord {
	t.Helper()
	schema := segments.Schema{Stream: "logs", Columns: columns}
	writer, err := segments.NewWriter(dataDir, schema, segments.WithMaxRows(len(rows)))
	require.NoError(t, err)
	defer writer.Close()
	var flushed *segments.Segment
	for _, row := range rows {
		flushed, err = writer.Append(projectID, row[:len(columns)], 16, row[1].(time.Time))
		require.NoError(t, err)
	}
	require.NotNil(t, flushed)
	return segments.FromSegment(*flushed)
}

func idCounts(t *testing.T, path string) map[string]int64 {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT coalesce(id, ''), count(*) FROM read_parquet(?) GROUP BY 1`, path)
	require.NoError(t, err)
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var id string
		var n int64
		require.NoError(t, rows.Scan(&id, &n))
		counts[id] = n
	}
	require.NoError(t, rows.Err())
	return counts
}
