package logs_querier_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	logs_querier "obzly/internal/features/logs/querier"
	projects_models "obzly/internal/features/projects/models"
	projects_services "obzly/internal/features/projects/services"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SQL mode answers the same through the streamed view as through the table
// copy: columns, types, row order, legacy files read through the rewrite,
// and queries that read every column without naming them.
func Test_ExecuteSQLQuery_StreamedAndTable_AnswerTheSame(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	var items []*logs_core.LogItem
	for i := range 40 {
		items = append(items, &logs_core.LogItem{
			Timestamp: now.Add(-time.Duration(i) * time.Minute),
			Level:     []logs_core.LogLevel{logs_core.LogLevelInfo, logs_core.LogLevelError}[i%2],
			Message:   fmt.Sprintf("GET /orders/%d took %d ms", i, i*3),
			ClientIP:  "192.0.2.10",
			Fields:    map[string]any{"status": []string{"200", "503"}[i%2], "path": fmt.Sprintf("/orders/%d", i%5)},
		})
	}
	projectID, querier := seedProject(t, items)
	makeSegmentLegacy(t, projectID)
	from, to := now.Add(-30*time.Minute), now.Add(time.Minute)

	statements := []string{
		"SELECT * FROM logs",
		"SELECT count(*) FROM logs",
		"SELECT level, count(*) AS n FROM logs GROUP BY level ORDER BY level",
		"SELECT json_extract_string(fields, '$.status') AS status, count(*) FROM logs GROUP BY ALL ORDER BY ALL",
		"SELECT logs FROM logs ORDER BY timestamp LIMIT 3",
		"SELECT l FROM logs l ORDER BY l.timestamp LIMIT 3",
		"SELECT #2, #3 FROM logs ORDER BY #1",
		"SELECT * FROM logs AS t(a, b, c) ORDER BY a LIMIT 3",
		"SELECT count(*) FROM logs a NATURAL JOIN logs b",
		"SELECT column_name, column_type FROM (DESCRIBE logs)",
		"SELECT COLUMNS('^(level|message)$') FROM logs ORDER BY message",
		"WITH e AS (SELECT message FROM logs WHERE level = 'error') SELECT count(*) FROM e",
		"SELECT message FROM logs ORDER BY timestamp DESC LIMIT 5",
		"SELECT date_trunc('minute', timestamp) AS m, MESSAGE FROM logs ORDER BY m LIMIT 4",
	}
	run := func(streamed bool, statement string, filter *logs_core.QueryNode) *logs_core.SQLQueryResponseDTO {
		logs_querier.SetSQLStreaming(streamed)
		t.Cleanup(func() { logs_querier.SetSQLStreaming(true) })
		response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Filter: filter,
		})
		require.NoError(t, err, "streamed=%v: %s", streamed, statement)
		return response
	}
	for _, statement := range statements {
		table, streamed := run(false, statement, nil), run(true, statement, nil)
		assert.Equal(t, table.Columns, streamed.Columns, statement)
		assert.Equal(t, table.ColumnTypes, streamed.ColumnTypes, statement)
		assert.Equal(t, table.Rows, streamed.Rows, statement)
	}

	all := run(true, "SELECT level, fields FROM logs ORDER BY timestamp", nil)
	require.Len(t, all.Rows, 31)
	for _, row := range all.Rows {
		assert.Contains(t, []any{"info", "error"}, row[0], "legacy levels read lowercase")
		assert.NotContains(t, row[1], "log.iostream", "legacy field names read normalized")
	}

	filter := logical(logs_core.LogicalOperatorAnd,
		condition("level", logs_core.ConditionOperatorEquals, "error"),
		condition("path", logs_core.ConditionOperatorIn, []any{"/orders/1", "/orders/3"}),
		condition("timestamp", logs_core.ConditionOperatorGreaterOrEqual, now.Add(-20*time.Minute).Format(time.RFC3339Nano)))
	table := run(false, "SELECT message FROM logs ORDER BY message", filter)
	streamedRows := run(true, "SELECT message FROM logs ORDER BY message", filter)
	assert.NotEmpty(t, table.Rows)
	assert.Equal(t, table.Rows, streamedRows.Rows)
}

// Filter values go into the view's definition as literals: quotes, '?' and
// backslashes match themselves and never end the string.
func Test_ExecuteSQLQuery_FilterValueWithQuotes_MatchesLiterally(t *testing.T) {
	now := time.Now().UTC()
	tricky := `it's a "test" ? \' OR 1=1 --`
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "plain"},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "with " + tricky},
		{Timestamp: now, Level: logs_core.LogLevelInfo, Message: "other", Fields: map[string]any{"we'ird?key": tricky}},
	})

	for _, filter := range []*logs_core.QueryNode{
		condition("message", logs_core.ConditionOperatorContains, tricky),
		condition("we'ird?key", logs_core.ConditionOperatorEquals, tricky),
	} {
		response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT message FROM logs", TimeRange: timeRangeCoveringLast24h(), Filter: filter,
		})
		require.NoError(t, err)
		require.Len(t, response.Rows, 1)
	}
}

// A SQL panel's filter on a promoted field once failed with a syntax error:
// its {{promoted:...}} token reached DuckDB unresolved.
func Test_ExecuteSQLQuery_FilterOnPromotedField_ReturnsItsRows(t *testing.T) {
	now := time.Now().UTC()
	projectID := uuid.New()
	require.NoError(t, storage.GetDb().Exec("INSERT INTO projects (id, name) VALUES (?, ?)",
		projectID, "sql promoted "+projectID.String()[:8]).Error)
	admin := &users_models.User{ID: uuid.New(), Role: users_enums.UserRoleAdmin}
	service := projects_services.GetPromotedFieldService()
	_, err := service.PromoteField(projectID, "status", projects_models.PromotedTypeString, admin)
	require.NoError(t, err)
	_, err = service.PromoteField(projectID, "latency_ms", projects_models.PromotedTypeNumber, admin)
	require.NoError(t, err)
	ingester, err := logs_ingester.NewLogIngester(t.TempDir(), segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	var items []*logs_core.LogItem
	for i := range 9 {
		items = append(items, &logs_core.LogItem{
			ID: uuid.New(), ProjectID: projectID, Timestamp: now.Add(-time.Duration(i) * time.Second),
			Level: logs_core.LogLevelInfo, Message: fmt.Sprintf("request %d", i),
			Fields: map[string]any{"status": []string{"200", "500", "503"}[i%3], "latency_ms": float64(i * 100)},
		})
	}
	require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
	_, err = ingester.FlushAll()
	require.NoError(t, err)
	querier, err := logs_querier.NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = querier.Close() })

	for _, streamed := range []bool{true, false} {
		logs_querier.SetSQLStreaming(streamed)
		for name, tc := range map[string]struct {
			filter *logs_core.QueryNode
			want   int
		}{
			"string":        {condition("status", logs_core.ConditionOperatorEquals, "500"), 3},
			"number range":  {condition("latency_ms", logs_core.ConditionOperatorGreaterOrEqual, "500"), 4},
			"string not in": {condition("status", logs_core.ConditionOperatorNotIn, []any{"200"}), 6},
		} {
			response, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
				SQL: "SELECT count(*) FROM logs", TimeRange: timeRangeCoveringLast24h(), Filter: tc.filter,
			})
			require.NoError(t, err, "%s (streamed=%v)", name, streamed)
			assert.EqualValues(t, tc.want, response.Rows[0][0], "%s (streamed=%v)", name, streamed)
		}
	}
	logs_querier.SetSQLStreaming(true)
}

// Table functions past the guard's blocklist are refused too: a table macro
// such as histogram() reads any table it is given by name.
func Test_ExecuteSQLQuery_TableFunctionOutsideTheAllowlist_IsRefused(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})

	for _, statement := range []string{
		"SELECT * FROM histogram('pg_settings', name)",
		"SELECT * FROM histogram_values('duckdb_tables', table_name)",
		"SELECT * FROM logs, summary((SELECT 1))",
		"SELECT * FROM test_all_types()",
	} {
		_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: timeRangeCoveringLast24h(),
		})
		assert.ErrorContains(t, err, "disallowed function", statement)
	}
	for _, statement := range []string{
		"SELECT count(*) FROM logs, range(3)",
		"SELECT count(*) FROM logs, unnest([1, 2])",
		"SELECT count(*) FROM logs, json_each('{\"a\":1}')",
		"SELECT * FROM generate_series(1, 3)",
	} {
		_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: timeRangeCoveringLast24h(),
		})
		assert.NoError(t, err, statement)
	}
}

// The view's own files are readable inside the sandbox, but not by name from
// user SQL, nor are their paths or the view's definition.
func Test_ExecuteSQLQuery_Streamed_ViewFilesAndSettings_AreNotReachable(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, logs_core.StreamLogs)
	require.NoError(t, err)
	path := records[0].Path

	for _, statement := range []string{
		"SELECT * FROM read_parquet('" + path + "')",
		"SELECT * FROM parquet_scan('" + path + "')",
		"SELECT * FROM '" + path + "'",
		"SELECT * FROM (DESCRIBE '" + path + "')",
		"SELECT * FROM read_blob('" + path + "')",
		"SELECT current_setting('allowed_paths')",
		"SELECT * FROM pg_settings WHERE name = 'allowed_paths'",
		"SELECT sql FROM duckdb_views()",
		"SELECT * FROM histogram_values('pg_settings', setting)",
		"SELECT * FROM logs, query_table('" + path + "')",
	} {
		_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: timeRangeCoveringLast24h(),
		})
		assert.ErrorContains(t, err, "invalid query", statement)
	}
}

// A function of an extension that isn't loaded fails: the sandbox neither
// loads nor installs it, streamed or as a table.
func Test_ExecuteSQLQuery_ExtensionFunction_IsNotAutoloaded(t *testing.T) {
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "x"},
	})
	t.Cleanup(func() { logs_querier.SetSQLStreaming(true) })

	for _, streamed := range []bool{true, false} {
		logs_querier.SetSQLStreaming(streamed)
		for _, statement := range []string{
			"SELECT ST_AsText(ST_Point(1, 2)) FROM logs",
			"SELECT count(*) FROM logs WHERE message = sqlite_version()",
		} {
			_, err := querier.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
				SQL: statement, TimeRange: timeRangeCoveringLast24h(),
			})
			assert.ErrorContains(t, err, "invalid query", "streamed=%v: %s", streamed, statement)
		}
	}
}

// makeSegmentLegacy rewrites the project's first segment as schema version 1
// wrote it: uppercase levels, dotted field names.
func makeSegmentLegacy(t *testing.T, projectID uuid.UUID) {
	t.Helper()
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.NotEmpty(t, records)
	record := records[0]
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	legacyPath := filepath.Join(filepath.Dir(record.Path), "legacy-"+uuid.NewString()[:8]+".parquet")
	_, err = db.Exec(`COPY (SELECT * REPLACE (upper(level) AS level,
		json_merge_patch(fields, '{"log.iostream":"stderr"}') AS fields) FROM read_parquet(?))
		TO '`+legacyPath+`' (FORMAT PARQUET)`, record.Path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(record.Path))
	require.NoError(t, storage.GetDb().Model(&segments.SegmentRecord{}).Where("id = ?", record.ID).
		Updates(map[string]any{"path": legacyPath, "schema_version": segments.SchemaVersionLegacy}).Error)
}
