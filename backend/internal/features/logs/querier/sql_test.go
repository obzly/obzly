package logs_querier_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_querier "obzly/internal/features/logs/querier"
	"obzly/internal/query"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func timeRangeCoveringLast24h() *logs_core.TimeRangeDTO {
	from := time.Now().UTC().Add(-24 * time.Hour)
	to := time.Now().UTC().Add(time.Hour)
	return &logs_core.TimeRangeDTO{From: &from, To: &to}
}

func Test_ExecuteSQLQuery_PlainSelect_ReturnsRows(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "user logged in"},
		{Timestamp: now.Add(time.Second), Level: logs_core.LogLevelError, Message: "connection refused"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT level, message FROM logs ORDER BY message",
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"level", "message"}, response.Columns)
	require.Len(t, response.Rows, 2)
	assert.Equal(t, []any{"error", "connection refused"}, response.Rows[0])
	assert.Equal(t, []any{"info", "user logged in"}, response.Rows[1])
	assert.Equal(t, 2, response.RowCount)
	assert.False(t, response.Truncated)
}

func Test_ExecuteSQLQuery_Aggregation_ReturnsGroupedResult(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "a"},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "b"},
		{Timestamp: now, Level: logs_core.LogLevelError, Message: "c"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT level, count(*) AS cnt FROM logs GROUP BY level ORDER BY level",
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"level", "cnt"}, response.Columns)
	require.Len(t, response.Rows, 2)
	assert.Equal(t, "error", response.Rows[0][0])
	assert.EqualValues(t, 1, response.Rows[0][1])
	assert.Equal(t, "info", response.Rows[1][0])
	assert.EqualValues(t, 2, response.Rows[1][1])
}

func Test_ExecuteSQLQuery_QueriesIntoJSONFields(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{
			Timestamp: now, Level: logs_core.LogLevelInfo, Message: "request handled",
			Fields: map[string]any{"status_code": float64(200), "path": "/api/v1/logs"},
		},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       `SELECT json_extract_string(fields, '$.path') AS path FROM logs`,
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.Equal(t, "/api/v1/logs", response.Rows[0][0])
}

func Test_ExecuteSQLQuery_TimeRangeFiltersOutOfRangeRows(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now.Add(-48 * time.Hour), Level: logs_core.LogLevelInfo, Message: "old"},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "recent"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT message FROM logs",
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.Equal(t, "recent", response.Rows[0][0])
}

func Test_ExecuteSQLQuery_NoSegments_ReturnsEmptyNotError(t *testing.T) {
	projectID, querier := seedProject(t, nil)

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT * FROM logs",
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)
	assert.Empty(t, response.Rows)
	assert.Equal(
		t,
		[]string{"timestamp", "level", "message", "client_ip", "trace_id", "span_id", "fields"},
		response.Columns,
	)
}

func Test_ExecuteSQLQuery_InvalidSQL_ReturnsError(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	for _, badSQL := range []string{
		"DROP TABLE logs",
		"SELECT 1; DROP TABLE logs",
		"SELECT * FROM read_parquet('/etc/passwd')",
	} {
		_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL:       badSQL,
			TimeRange: timeRangeCoveringLast24h(),
		})
		assert.Error(t, err, "expected %q to be rejected", badSQL)
	}
}

func Test_ExecuteSQLQuery_ServerSettingOrFileFunction_IsRefused(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	for _, statement := range []string{
		"SELECT * FROM read_csv_auto('/etc/passwd')",
		"SELECT current_setting('lock_configuration') AS locked",
		"SELECT * FROM duckdb_settings()",
	} {
		_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL:       statement,
			TimeRange: timeRangeCoveringLast24h(),
		})
		assert.ErrorContains(t, err, "disallowed function", statement)
	}
}

// pg_settings and friends are table names, not calls: they read the
// sandbox's settings, its spill path among them.
func Test_ExecuteSQLQuery_CatalogView_IsRefused(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	for _, statement := range []string{
		"SELECT name, setting FROM pg_settings WHERE name = 'temp_directory'",
		"SELECT * FROM information_schema.tables",
		"SELECT * FROM duckdb_tables",
	} {
		_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL:       statement,
			TimeRange: timeRangeCoveringLast24h(),
		})
		assert.ErrorContains(t, err, "only table logs can be queried", statement)
	}
}

func Test_ExecuteSQLQuery_RangeOverScanBudget_RefusedBeforeReading(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:        "SELECT count(*) FROM logs",
		TimeRange:  timeRangeCoveringLast24h(),
		ScanBudget: 1,
	})
	require.ErrorIs(t, err, query.ErrScanBudget)
}

func Test_ExecuteSQLQueryContext_CancelledContext_StopsTheQuery(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "a"},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := querier.ExecuteSQLQueryContext(ctx, projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT count(*) FROM logs",
		TimeRange: timeRangeCoveringLast24h(),
	})

	require.ErrorIs(t, err, context.Canceled)
}

func Test_ExecuteScopedSQL_WithAShapedTable_FiltersOnItsDerivedColumnsAndDropsRaw(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "a", Fields: map[string]any{"status": "200"}},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "b", Fields: map[string]any{"status": "503"}},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "c", Fields: map[string]any{"other": "x"}},
	})

	// The final WHERE reads a column two projections up, as Web analytics' table does.
	table := "SELECT message, status FROM (SELECT message, TRY_CAST(fv[1] AS INTEGER) AS status FROM " +
		"(SELECT message, json_extract_string(fields, ['$.status']) AS fv FROM raw) l1) l2 WHERE status >= ?"
	results, err := querier.ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: now.Add(-time.Hour), To: now.Add(time.Hour), Table: table, TableArgs: []any{500},
		Statements: []logs_core.ScopedSQLStatement{{SQL: "SELECT message, status FROM logs"}},
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, [][]any{{"b", int32(503)}}, results[0].Rows)

	_, err = querier.ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: now.Add(-time.Hour), To: now.Add(time.Hour), Table: "SELECT message FROM raw",
		Statements: []logs_core.ScopedSQLStatement{{SQL: "SELECT count(*) FROM raw"}},
	})
	require.Error(t, err, "statements see only the shaped table")
}

func Test_ExecuteScopedSQL_WithRawColumnsRawFilterAndTableFilter_ReadsOnlyWhatTheyKeep(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "a", Fields: map[string]any{"status": "200"}},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "b", Fields: map[string]any{"status": "503"}},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "c", Fields: map[string]any{"other": "x"}},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "d", Fields: map[string]any{"status": "x"}},
	})
	// No WHERE in the table: the raw filter narrows the scan, the table filter the shaped rows.
	table := "SELECT message, TRY_CAST(json_extract_string(fields, '$.status') AS INTEGER) AS status FROM raw"
	request := &logs_core.ScopedSQLRequestDTO{
		From: now.Add(-time.Hour), To: now.Add(time.Hour), Table: table,
		RawColumns: []string{"message", "fields"}, RawFilter: `contains(fields, '"status"')`,
		TableFilter: "status >= 500",
		Statements:  []logs_core.ScopedSQLStatement{{SQL: "SELECT message, status FROM logs"}},
	}
	results, err := querier.ExecuteScopedSQL(projectID, request)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{"b", int32(503)}}, results[0].Rows)

	request.Table = "SELECT level FROM raw"
	request.TableFilter = ""
	_, err = querier.ExecuteScopedSQL(projectID, request)
	require.Error(t, err, "raw has only the raw columns asked for")

	request.RawColumns = []string{"message; DROP TABLE x"}
	_, err = querier.ExecuteScopedSQL(projectID, request)
	require.ErrorContains(t, err, "unknown raw column")
}

// A trusted caller (Web analytics' hour build) sizes the table's handle
// itself instead of taking the querier's search caps.
func Test_ExecuteScopedSQL_WithAMemoryLimit_SizesTheHandle(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "a"},
	})
	results, err := querier.ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: now.Add(-time.Hour), To: now.Add(time.Hour), Table: "SELECT message FROM raw",
		MemoryLimit: 700_000_000, Threads: 1,
		Statements: []logs_core.ScopedSQLStatement{
			{SQL: "SELECT current_setting('memory_limit'), current_setting('threads') FROM logs"},
		},
	})
	require.NoError(t, err)
	require.Len(t, results[0].Rows, 1)
	assert.Equal(t, "667.5 MiB", results[0].Rows[0][0])
	assert.EqualValues(t, 1, results[0].Rows[0][1])
}

func Test_ExecuteScopedSQL_WhoseCallerLeft_StopsASlowStatement(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "a"},
	})
	ctx, leave := context.WithCancel(t.Context())
	time.AfterFunc(time.Second, leave)
	started := time.Now()
	_, err := querier.ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		Context: ctx, From: started.Add(-time.Hour), To: started.Add(time.Hour), Timeout: 20 * time.Second,
		Statements: []logs_core.ScopedSQLStatement{{SQL: slowSQL}},
	})
	require.Error(t, err)
	assert.Less(t, time.Since(started), 10*time.Second)
}

// A mistake in the user's SQL is an invalid query (400), not a server error.
func Test_ExecuteSQLQuery_UnknownColumn_IsAnInvalidQuery(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT count(DISTINCT no_such_column) FROM logs",
		TimeRange: timeRangeCoveringLast24h(),
	})

	require.ErrorContains(t, err, "invalid query")
	require.ErrorContains(t, err, "no_such_column")
}

func Test_ExecuteSQLQuery_StatementTimeout_StopsASlowStatement(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "a"},
	})

	started := time.Now()
	_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:              slowSQL,
		TimeRange:        timeRangeCoveringLast24h(),
		StatementTimeout: 300 * time.Millisecond,
	})

	require.Error(t, err)
	assert.True(t, query.IsTimeout(err), err)
	assert.Less(t, time.Since(started), 10*time.Second)
}

func Test_ExecuteSQLQueryContext_RequestDeadline_CapsALongerStatementTimeout(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "a"},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	started := time.Now()
	_, err := querier.ExecuteSQLQueryContext(ctx, projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:              slowSQL,
		TimeRange:        timeRangeCoveringLast24h(),
		StatementTimeout: logs_core.InteractiveSQLStatementTimeout,
	})

	require.Error(t, err)
	assert.Less(t, time.Since(started), 15*time.Second)
}

// slowSQL runs for minutes on any machine: a cross join of the logs table with
// a large generated range.
const slowSQL = "SELECT count(*) FROM logs, range(100000000000) r(i) WHERE i % 7 = 3"

func Test_ExecuteSQLQuery_DecimalAndUUID_ComeBackAsNumberAndText(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "a"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT 12.5::DECIMAL(6,2) AS amount, '6f1c2a3b-0000-4000-8000-000000000001'::UUID AS id FROM logs",
		TimeRange: timeRangeCoveringLast24h(),
	})

	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	encoded, err := json.Marshal(response.Rows[0])
	require.NoError(t, err)
	assert.JSONEq(t, `[12.50, "6f1c2a3b-0000-4000-8000-000000000001"]`, string(encoded))
	assert.Equal(t, []string{"DECIMAL(6,2)", "UUID"}, response.ColumnTypes)
}

// A few wide values per row once brought gigabytes into Go memory under a
// 200 MB DuckDB limit: rows stop at the byte budget, values at 1 MB.
func Test_ExecuteSQLQuery_WideValues_StopAtTheByteBudget(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT repeat('x', 900000) AS wide FROM range(200)",
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)

	assert.True(t, response.Truncated)
	assert.Less(t, len(response.Rows), 200)
	assert.LessOrEqual(t, len(response.Rows)*900_000, logs_querier.MaxSQLResultBytes)
	assert.NotEmpty(t, response.Rows)
}

func Test_ExecuteSQLQuery_ValueOverOneMB_IsCut(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL: "SELECT string_agg(repeat('y', 1000000), '') AS wide, [string_agg(repeat('z', 1000000), '')] AS list " +
			"FROM range(3)",
		TimeRange: timeRangeCoveringLast24h(),
	})
	require.NoError(t, err)

	require.Len(t, response.Rows, 1)
	wide := response.Rows[0][0].(string)
	assert.Less(t, len(wide), logs_querier.MaxSQLValueBytes+100)
	assert.Contains(t, wide, "cut: value over 1 MB")
	assert.Contains(t, response.Rows[0][1], "left out")
}

func Test_ExecuteSQLQuery_JobByteBudget_ReplacesTheDefault(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL:       "SELECT repeat('x', 1000) AS v FROM range(100)",
		TimeRange: timeRangeCoveringLast24h(),
		MaxBytes:  10_000,
	})
	require.NoError(t, err)

	assert.True(t, response.Truncated)
	assert.Len(t, response.Rows, 9)
}
