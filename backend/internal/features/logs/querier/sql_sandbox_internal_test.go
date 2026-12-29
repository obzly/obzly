package logs_querier

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A streamed sandbox leaves only its own project's files readable: SQL that
// got past every check still can't read another project's segment or any
// other file, change a setting, load an extension or write a file.
func Test_StreamedSandbox_SQLPastTheChecks_ReadsNoOtherFileAndChangesNothing(t *testing.T) {
	now := time.Now().UTC()
	projectID, _ := seedLocalLogs(t, now, 20)
	_, otherRecords := seedLocalLogs(t, now, 5)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })

	sandbox, err := q.openLogsSandbox(context.Background(), projectID, now.Add(-time.Hour), now.Add(time.Hour),
		tableShape{streamed: true}, 0)
	require.NoError(t, err)
	t.Cleanup(sandbox.close)
	require.True(t, sandbox.streamed)

	var count int
	require.NoError(t, sandbox.db.QueryRow("SELECT count(*) FROM logs").Scan(&count))
	assert.Equal(t, 20, count)
	var autoload, autoinstall bool
	require.NoError(t, sandbox.db.QueryRow("SELECT current_setting('autoload_known_extensions'), "+
		"current_setting('autoinstall_known_extensions')").Scan(&autoload, &autoinstall))
	assert.False(t, autoload)
	assert.False(t, autoinstall)
	for _, statement := range []string{
		"SELECT ST_Point(1, 2)",
		"SELECT * FROM read_xlsx('/tmp/obzly-sandbox-test.xlsx')",
		"SET autoload_known_extensions = true",
		"SET autoinstall_known_extensions = true",
		"SELECT count(*) FROM read_parquet('" + otherRecords[0].Path + "')",
		"SELECT count(*) FROM '" + otherRecords[0].Path + "'",
		"SELECT * FROM read_text('/etc/hosts')",
		"SELECT * FROM glob('/*')",
		"SET memory_limit = '100GB'",
		"SET allowed_paths = ['/etc/hosts']",
		"SET enable_external_access = true",
		"RESET allowed_paths",
		"LOAD httpfs",
		"INSTALL httpfs",
		"ATTACH '/tmp/obzly-sandbox-test.db'",
		"COPY (SELECT 1) TO '/tmp/obzly-sandbox-test.parquet' (FORMAT PARQUET)",
	} {
		_, err := sandbox.db.Exec(statement)
		assert.Error(t, err, statement)
	}
}

// What user SQL reads decides the columns loaded; anything that reads
// columns without naming them loads all.
func Test_UserSQLColumns_NamedColumnsOnly_OrAllWhenUnnamed(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	for statement, want := range map[string][]string{
		"SELECT count(*) FROM logs":                                       {},
		"SELECT level, count(*) FROM logs GROUP BY level":                 {"level"},
		"SELECT l.MESSAGE FROM logs l WHERE timestamp > now()":            {"timestamp", "message"},
		"SELECT json_extract_string(fields, '$.a') FROM logs":             {"fields"},
		"WITH e AS (SELECT message AS m FROM logs) SELECT m FROM e":       {"message"},
		"SELECT count(*) FROM logs a JOIN logs b USING (trace_id)":        {"trace_id"},
		"SELECT * FROM logs":                                              nil,
		"SELECT logs.* FROM logs":                                         nil,
		"SELECT * EXCLUDE (fields) FROM logs":                             nil,
		"SELECT COLUMNS('m.*') FROM logs":                                 nil,
		"SELECT #1 FROM logs":                                             nil,
		"SELECT logs FROM logs":                                           nil,
		"SELECT to_json(x) FROM logs x":                                   nil,
		"SELECT a FROM logs AS t(a)":                                      nil,
		"SELECT count(*) FROM logs NATURAL JOIN logs b":                   nil,
		"SELECT * FROM (DESCRIBE logs)":                                   nil,
		"SELECT count(*) FROM (SELECT message FROM logs) s, (SELECT 1) x": {"message"},
	} {
		columns, err := userSQLColumns(db, statement)
		require.NoError(t, err, statement)
		if want == nil {
			assert.Nil(t, columns, statement)
		} else {
			assert.ElementsMatch(t, want, columns, statement)
		}
	}

	for _, statement := range []string{
		"SELECT * FROM histogram('pg_settings', name)",
		"SELECT * FROM summary((SELECT 1))",
		"SELECT * FROM system.main.test_all_types()",
	} {
		_, err := userSQLColumns(db, statement)
		assert.ErrorContains(t, err, "disallowed function", statement)
	}
}

// A value written into the streamed view's SQL reads back as itself, however
// much it looks like SQL.
func Test_InlineArgs_WhenValuesLookLikeSQL_DuckDBReadsThemAsValues(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for _, value := range []string{
		`x' OR 'a'='a`, `x'; CREATE TABLE pwned AS SELECT 1; --`, `\'`, `''`, `?`, `x' /*`, `$$x$$`, `"x"`,
	} {
		inlined, err := inlineArgs("SELECT ?, ? = ?", []any{value, value, value + "!"})
		require.NoError(t, err)
		var got string
		var equal bool
		require.NoError(t, db.QueryRow(inlined).Scan(&got, &equal), inlined)
		assert.Equal(t, value, got)
		assert.False(t, equal)
	}
	var tables int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM duckdb_tables()").Scan(&tables))
	assert.Zero(t, tables)
}

// Filter values become literals of the type binding gives them; '?' inside
// quotes is not a placeholder.
func Test_InlineArgs_WritesLiteralsAndLeavesQuotedMarks(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.UTC)
	inlined, err := inlineArgs(`SELECT ? WHERE a = '?' AND "b?" = ? AND c IN (?, ?) AND d > ? AND e`,
		[]any{"it's", 1.5, int64(3), true, at})
	require.NoError(t, err)
	assert.Equal(t, `SELECT 'it''s'::VARCHAR WHERE a = '?' AND "b?" = 1.5::DOUBLE AND c IN (3::BIGINT, true)`+
		` AND d > '2026-12-01 10:00:00.123456789'::TIMESTAMP_NS AND e`, inlined)

	_, err = inlineArgs("SELECT ?", []any{"a\x00b"})
	require.ErrorIs(t, err, errNotInlinable)
	_, err = inlineArgs("SELECT ?", []any{[]string{"a"}})
	require.ErrorIs(t, err, errNotInlinable)
	_, err = inlineArgs("SELECT ?, ?", []any{"a"})
	require.Error(t, err)
	_, err = inlineArgs("SELECT 1", []any{"a"})
	require.Error(t, err)
	literal, err := sqlLiteral(math.Inf(-1))
	require.NoError(t, err)
	assert.Equal(t, "'-inf'::DOUBLE", literal)
}

// A filter value with no literal form falls back to the table copy.
func Test_StreamedSandbox_FilterValueWithoutLiteral_FallsBackToATable(t *testing.T) {
	now := time.Now().UTC()
	projectID, _ := seedLocalLogs(t, now, 3)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })

	shape := tableShape{streamed: true, rawFilter: "message <> ?", rawFilterArgs: []any{"x\x00y"}}
	sandbox, err := q.openLogsSandbox(context.Background(), projectID, now.Add(-time.Hour), now.Add(time.Hour), shape, 0)
	require.NoError(t, err)
	t.Cleanup(sandbox.close)

	assert.False(t, sandbox.streamed)
	var count int
	require.NoError(t, sandbox.db.QueryRow("SELECT count(*) FROM logs").Scan(&count))
	assert.Equal(t, 3, count)
}

// A table whose rows can't fit in the sandbox's memory and spill together is
// refused from the catalog before any file is read; a streamed view isn't.
func Test_PrepareLogsTable_WindowThatCannotFit_IsRefusedBeforeReading(t *testing.T) {
	now := time.Now().UTC()
	projectID, records := seedLocalLogs(t, now, 10)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	from, to := now.Add(-time.Hour), now.Add(time.Hour)
	open := func(shape tableShape, room int64) error {
		db, err := sql.Open("duckdb", "")
		require.NoError(t, err)
		db.SetMaxOpenConns(1)
		defer func() { _ = db.Close() }()
		_, err = q.prepareLogsTable(context.Background(), db, records, projectID, from, to, shape, room)
		return err
	}

	err = open(tableShape{}, 100)
	require.ErrorIs(t, err, logs_core.ErrSQLOutOfMemory)
	assert.Contains(t, err.Error(), "narrow the time range")
	require.NoError(t, open(tableShape{}, 10*7*8))
	require.NoError(t, open(tableShape{streamed: true}, 100))
	require.NoError(t, open(tableShape{projected: true, userColumns: []string{"level"}}, 40),
		"one VARCHAR column: 4 bytes a row")
	require.NoError(t, open(tableShape{rawFilter: "level = 'info'"}, 100), "a filter makes the rows unknown")
}

// A streamed statement also does the scan a table build did before it, so
// it gets time for the planned bytes, never past the build's own deadline.
func Test_ScanAllowance_FollowsPlannedBytesWithinThePrepareDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	assert.Zero(t, (&logsSandbox{planned: 10 << 30}).scanAllowance(ctx), "a table was built already")
	assert.Equal(t, 2*time.Second, (&logsSandbox{streamed: true, planned: 100 << 20}).scanAllowance(ctx))
	huge := (&logsSandbox{streamed: true, planned: 1 << 40}).scanAllowance(ctx)
	assert.LessOrEqual(t, huge, time.Minute)
	assert.Greater(t, huge, 50*time.Second)
}

// A column the projection missed fails to bind, binds against every column,
// and the statement runs again with them all; a real typo answers with every
// column as a candidate, not only the projected ones.
func Test_RunUserSQL_ProjectionMissedAColumn_RunsWithAllColumns(t *testing.T) {
	now := time.Now().UTC()
	projectID, _ := seedLocalLogs(t, now, 4)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	run := userSQLRun{parent: context.Background(), prepareCtx: context.Background(), projectID: projectID,
		from: now.Add(-time.Hour), to: now.Add(time.Hour), statement: "SELECT count(DISTINCT message) FROM logs",
		timeout: 10 * time.Second}

	for _, streamed := range []bool{true, false} {
		sandbox, rows, cancel, err := q.runUserSQL(run,
			tableShape{projected: true, userColumns: []string{"level"}, streamed: streamed})
		require.NoError(t, err)
		require.True(t, rows.Next())
		var distinct int
		require.NoError(t, rows.Scan(&distinct))
		assert.Equal(t, 4, distinct)
		_ = rows.Close()
		cancel()
		sandbox.close()
	}

	run.statement = "SELECT mesage FROM logs"
	_, _, _, err = q.runUserSQL(run, tableShape{projected: true, userColumns: []string{}, streamed: true})
	require.ErrorContains(t, err, "invalid query")
	require.ErrorContains(t, err, `"message"`)
}

// seedLocalLogs writes n logs of a new project into one local segment.
func seedLocalLogs(t *testing.T, now time.Time, n int) (uuid.UUID, []*segments.SegmentRecord) {
	t.Helper()
	ingester, err := logs_ingester.NewLogIngester(t.TempDir(), segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	projectID := uuid.New()
	var items []*logs_core.LogItem
	for i := range n {
		items = append(items, &logs_core.LogItem{
			ID: uuid.New(), ProjectID: projectID, Timestamp: now.Add(-time.Duration(i) * time.Second),
			Level: logs_core.LogLevelInfo, Message: fmt.Sprintf("event %d", i),
		})
	}
	require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
	_, err = ingester.FlushAll()
	require.NoError(t, err)
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, logs_core.StreamLogs)
	require.NoError(t, err)
	require.Len(t, records, 1)
	return projectID, records
}

// Threads of a streamed sandbox follow its memory limit: each reads a row
// group at a time, which a view can't spill.
func Test_StreamedThreads_OnePer128MBOfTheLimit(t *testing.T) {
	assert.Equal(t, 1, streamedThreads(200<<20, 4))
	assert.Equal(t, 4, streamedThreads(1<<30, 4))
	assert.Equal(t, 1, streamedThreads(64<<20, 0))
	assert.Equal(t, 6, streamedThreads(0, 6), "no limit, no cap")
}

// NumCPU is the machine's cores: a pod limited to 2 CPUs ran 8 threads.
func Test_StreamedThreads_WhenUnset_FollowGOMAXPROCS(t *testing.T) {
	previous := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })

	assert.Equal(t, 2, streamedThreads(8<<30, 0))
}

// A Keep fast pass asks for one thread; the querier's own cap is for the rest.
func Test_ExecuteSQLQuery_ThreadsOfTheRequest_ReplaceTheQueriers(t *testing.T) {
	now := time.Now().UTC()
	projectID, _ := seedLocalLogs(t, now, 3)
	q, err := NewLogQuerier(WithThreads(3), WithMemoryLimit("1GB"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	t.Cleanup(func() { SetSQLStreaming(true) })

	for _, streamed := range []bool{true, false} {
		SetSQLStreaming(streamed)
		for requested, want := range map[int]int{0: 3, 1: 1} {
			shape := userSQLShape(projectID, &logs_core.ExecuteSQLQueryRequestDTO{Threads: requested}, nil)
			sandbox, err := q.openLogsSandbox(context.Background(), projectID, now.Add(-time.Hour),
				now.Add(time.Hour), shape, 0)
			require.NoError(t, err)
			var threads int
			require.NoError(t, sandbox.db.QueryRow("SELECT current_setting('threads')").Scan(&threads))
			assert.Equal(t, want, threads, "streamed=%v requested=%d", streamed, requested)
			sandbox.close()
		}
	}
}
