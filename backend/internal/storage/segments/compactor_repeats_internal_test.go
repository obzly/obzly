package segments

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// repeatedRows is a file of 1,000 rows, a second apart, from the given one on.
const repeatedRows = `SELECT 'id' || i AS id, (TIMESTAMP '2026-10-01' + to_seconds(i))::TIMESTAMP_NS AS timestamp,
	'svc' AS service_name FROM range(%[1]d, %[1]d + 1000) t(i)`

// Ids are compared in parts that hold both copies of a row, however the rows
// are spread over time.
func Test_ColdMerge_ComparedInParts_DropsEveryCopyAndNothingElse(t *testing.T) {
	for _, test := range []struct {
		name string
		// at is the time of row i, of 6,000 rows with an id; the last 1,000
		// are the first ones again.
		at        string
		wantParts int
	}{
		{"spread evenly", "to_seconds(i * 10)", 7},
		{"all in a few seconds", "to_milliseconds(i)", 6},
		{"an hour apart", "to_hours(i)", 6},
	} {
		t.Run(test.name, func(t *testing.T) {
			setRepeatCheckRows(t, 1_000)
			compactor, dir := newRepeatsCompactor(t)
			query := `SELECT CASE WHEN i % 100 > 0 THEN 'id' || i END AS id,
				(TIMESTAMP '2026-10-01' + ` + test.at + `)::TIMESTAMP_NS AS timestamp, 'svc' AS service_name`
			records := writeRepeatInputs(t, compactor, dir,
				query+" FROM range(0, 2500) t(i)", query+" FROM range(2500, 5000) t(i)", query+" FROM range(0, 1000) t(i)")

			source, args := ParquetFilesExpr([]string{records[0].Path, records[1].Path, records[2].Path})
			parts, err := compactor.repeatSlices("id", "timestamp", source, args, 6_000)
			require.NoError(t, err)
			require.InDelta(t, test.wantParts, len(parts), 1, "their number follows the rows, not the time they cover")

			merged, err := compactor.MergeSegmentsAt(records, dir, LevelCold)

			require.NoError(t, err)
			require.Equal(t, int64(990), merged.RepeatedRows)
			require.Equal(t, 5_010, merged.RowCount)
			var ids, distinct, without int
			require.NoError(t, compactor.db.QueryRow(`SELECT count(id), count(DISTINCT id), count(*) - count(id)
				FROM read_parquet(?)`, merged.Path).Scan(&ids, &distinct, &without))
			require.Equal(t, []int{4_950, 4_950, 60}, []int{ids, distinct, without})
		})
	}
}

// Queries skip row groups by time, so what is left stays in the inputs' order.
func Test_ColdMerge_WithoutCopies_KeepsTheOrderOfItsInputs(t *testing.T) {
	defer SetCompactionThreads(0)
	SetCompactionThreads(4)
	compactor, dir := newRepeatsCompactor(t)
	wide := `SELECT id, timestamp, service_name, repeat(md5(id), 20) AS fields FROM (` + repeatedRows + `)`
	var queries []string
	for from := range 40 {
		queries = append(queries, fmt.Sprintf(wide, from*1_000))
	}
	records := writeRepeatInputs(t, compactor, dir, append(queries, fmt.Sprintf(wide, 39_000))...)

	merged, err := compactor.MergeSegmentsAt(records, dir, LevelCold)

	require.NoError(t, err)
	require.Equal(t, int64(1_000), merged.RepeatedRows)
	var backwards int
	require.NoError(t, compactor.db.QueryRow(`SELECT count(*) FILTER (timestamp < before) FROM (SELECT timestamp,
		lag(timestamp) OVER (ORDER BY file_row_number) AS before FROM read_parquet(?))`, merged.Path).Scan(&backwards))
	require.Zero(t, backwards)
}

// A row without a time is in no part of a large merge: it is kept, even twice.
func Test_ColdMerge_RowsWithoutATime_AreAllKept(t *testing.T) {
	setRepeatCheckRows(t, 100)
	compactor, dir := newRepeatsCompactor(t)
	untimed := `SELECT 'untimed' AS id, NULL::TIMESTAMP_NS AS timestamp, 'svc' AS service_name`
	rows := fmt.Sprintf(repeatedRows, 0) + " UNION ALL " + untimed
	records := writeRepeatInputs(t, compactor, dir, rows, rows)

	merged, err := compactor.MergeSegmentsAt(records, dir, LevelCold)

	require.NoError(t, err)
	require.Equal(t, 1_002, merged.RowCount)
	require.Equal(t, int64(1_000), merged.RepeatedRows)
}

// A day whose rows can't be compared, or not left out, still goes cold.
func Test_ColdMerge_LeavingCopiesOutFails_MergesEveryRow(t *testing.T) {
	t.Run("the check fails", func(t *testing.T) {
		setRepeatCheckRows(t, 100)
		compactor, dir := newRepeatsCompactor(t)
		rows := `SELECT id, 'no time' AS timestamp, service_name FROM (` + fmt.Sprintf(repeatedRows, 0) + `)`
		records := writeRepeatInputs(t, compactor, dir, rows, rows)

		merged, err := compactor.MergeSegmentsAt(records, dir, LevelCold)

		require.NoError(t, err)
		require.Equal(t, 2_000, merged.RowCount)
		require.Zero(t, merged.RepeatedRows)
	})
	t.Run("the merge without them fails", func(t *testing.T) {
		compactor, dir := newRepeatsCompactor(t)
		rows := fmt.Sprintf(repeatedRows, 0)
		records := writeRepeatInputs(t, compactor, dir, rows, rows)
		attempts := 0
		placeSegmentFile = func(from, to string) error {
			if attempts++; attempts == 1 {
				return errors.New("disk error")
			}
			return os.Rename(from, to)
		}
		defer func() { placeSegmentFile = os.Rename }()

		merged, err := compactor.MergeSegmentsAt(records, dir, LevelCold)

		require.NoError(t, err)
		require.Equal(t, 2, attempts)
		require.Equal(t, 2_000, merged.RowCount)
		require.Zero(t, merged.RepeatedRows)
		files, err := filepath.Glob(filepath.Join(dir, "logs", "*", "*"))
		require.NoError(t, err)
		require.Equal(t, []string{merged.Path}, files)
		var tables int
		require.NoError(t, compactor.db.QueryRow("SELECT count(*) FROM duckdb_tables()").Scan(&tables))
		require.Zero(t, tables, "the list of copies is dropped")
	})
}

// Two ids can share a hash, on which both would look like copies: DuckDB hashes
// a UUID as the XOR of its halves' hashes, so swapped halves have the same one.
func Test_ColdMerge_IDsThatShareAHash_AreBothKept(t *testing.T) {
	const first = "'80000000-0000-0005-0000-000000000009'::UUID"
	const second = "'80000000-0000-0009-0000-000000000005'::UUID"
	compactor, dir := newRepeatsCompactor(t)
	var sameHash bool
	require.NoError(t, compactor.db.QueryRow("SELECT hash("+first+") = hash("+second+")").Scan(&sameHash))
	require.True(t, sameHash, "this DuckDB hashes differently: find two other ids that share a hash")
	row := "SELECT %s AS id, TIMESTAMP_NS '2026-10-01' AS timestamp, 'svc' AS service_name"
	records := writeRepeatInputs(t, compactor, dir,
		fmt.Sprintf(row, first), fmt.Sprintf(row, second), fmt.Sprintf(row, first))

	merged, err := compactor.MergeSegmentsAt(records, dir, LevelCold)

	require.NoError(t, err)
	require.Equal(t, int64(1), merged.RepeatedRows)
	var rows, ids int
	require.NoError(t, compactor.db.QueryRow("SELECT count(*), count(DISTINCT id::VARCHAR) FROM read_parquet(?)",
		merged.Path).Scan(&rows, &ids))
	require.Equal(t, []int{2, 2}, []int{rows, ids})
}

// Millions of ids of one minute are compared in less memory than the merge
// itself may need, without spilling.
func Test_ColdMerge_ManyRowsInOneMinute_FitsASmallMemoryLimit(t *testing.T) {
	compactor, dir := newRepeatsCompactor(t)
	rows := `SELECT uuid()::VARCHAR AS id, TIMESTAMP_NS '2026-10-01' AS timestamp, 'svc' AS service_name
		FROM range(4000000)`
	records := writeRepeatInputs(t, compactor, dir, rows, rows)
	_, err := compactor.db.Exec("SET memory_limit = '256MB'")
	require.NoError(t, err)
	_, err = compactor.db.Exec("SET max_temp_directory_size = '0KB'")
	require.NoError(t, err)

	id, repeating, err := compactor.slicesWithRepeats("logs", "read_parquet([?, ?], union_by_name=true)",
		[]any{records[0].Path, records[1].Path}, 8_000_000)

	require.NoError(t, err, "without spilling")
	require.Equal(t, `"id"`, id)
	require.Empty(t, repeating)
}

func setRepeatCheckRows(t *testing.T, rows int64) {
	t.Helper()
	before := repeatCheckRows
	repeatCheckRows = rows
	t.Cleanup(func() { repeatCheckRows = before })
}

func newRepeatsCompactor(t *testing.T) (compactor *Compactor, dir string) {
	t.Helper()
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	return compactor, t.TempDir()
}

// writeRepeatInputs writes each query's rows as an L1 logs file.
func writeRepeatInputs(t *testing.T, compactor *Compactor, dir string, queries ...string) []*SegmentRecord {
	t.Helper()
	projectID := uuid.New()
	records := make([]*SegmentRecord, len(queries))
	for i, query := range queries {
		path := filepath.Join(dir, fmt.Sprintf("in_%d.parquet", i))
		_, err := compactor.db.Exec(copyToParquetSQL(query, path))
		require.NoError(t, err)
		var rows int64
		require.NoError(t, compactor.db.QueryRow("SELECT count(*) FROM read_parquet(?)", path).Scan(&rows))
		records[i] = &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", Path: path, RowCount: rows,
			SchemaVersion: CurrentSchemaVersion, Level: LevelCompacted}
	}
	return records
}
