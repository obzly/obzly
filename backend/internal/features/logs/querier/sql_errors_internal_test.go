package logs_querier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	"obzly/internal/query"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	duckdb "github.com/marcboeker/go-duckdb/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// storedMarker is what every seeded log holds: no error may show it.
const storedMarker = "jane@example.com"

// A window whose segments don't fit on the scratch disk is answered like one
// that doesn't fit in memory (narrow it), and splits a fragment the same way,
// also when it comes back from an executor as text.
func Test_OutOfMemoryError_WhenTheScratchDiskIsFull_AsksForANarrowerQuery(t *testing.T) {
	err := fmt.Errorf("fragment x: %w", segments.ErrScratchFull)
	assert.ErrorIs(t, outOfMemoryError(err), logs_core.ErrSQLOutOfMemory)
	assert.True(t, query.IsOutOfMemory(errors.New(err.Error())))

	other := errors.New("no such file")
	assert.Equal(t, other, outOfMemoryError(other))
}

// Each class of mistake says how to fix the query, keeps the column's name
// and place, and never holds what the logs hold.
func Test_ExecuteSQLQuery_MistakeInTheSQL_SaysHowToFixItWithoutStoredValues(t *testing.T) {
	projectID, now := seedMarkedLog(t)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	from, to := now.Add(-time.Hour), now.Add(time.Hour)

	for statement, want := range map[string][]string{
		"SELECT level end FROM logs": {
			`Parser Error: syntax error at or near "end" (line 1, column 14)`, "double quotes", "LINE 1: SELECT level end"},
		"SELECT service_name FROM logs": {
			`"service_name" not found`, "json_extract_string(fields, '$.name')", "LINE 1: SELECT service_name"},
		"SELECT l.service_name FROM logs l": {"service_name", "json_extract_string(fields, '$.name')"},
		"SELECT level FROM logs WHERE service.name = 'x'": {
			`"service"`, "json_extract_string(fields, '$.name')"},
		"SELECT level FROM logs WHERE level = 'error' AND fields->>'note' = 'x'": {
			"(fields->>'name') = 'value'", "column fields to BOOL", "AND fields->>'note'"},
		"SELECT level FROM logs WHERE NOT fields->>'note' = 'x'": {"(fields->>'name') = 'value'"},
		"SELECT CAST(message AS INTEGER) FROM logs": {
			"Conversion Error: Could not convert a value of column message to INT32", "TRY_CAST",
			"\n\nLINE 1: SELECT CAST(message AS INTEGER) FROM logs\n               ^"},
		"SELECT 'é日本', CAST(message AS DOUBLE) FROM logs": {"column message to DOUBLE", "TRY_CAST", "'é日本'"},
		"SELECT CAST(message AS TIMESTAMP) FROM logs":     {"column message to a timestamp", "TRY_CAST"},
		"SELECT sum(CAST(json_extract_string(fields, '$.note') AS DOUBLE)) FROM logs": {
			"Could not convert a value to DOUBLE", "TRY_CAST"},
		"SELECT (fields::JSON->'note')::INT FROM logs":             {"to a number", "TRY_CAST"},
		"SELECT json_extract(message, '$.a') FROM logs":            {"Malformed JSON", "json_valid(message)"},
		"SELECT CAST(message AS JSON) FROM logs":                   {"Malformed JSON", "json_valid(message)"},
		"SELECT sum(message) FROM logs":                            {"No function matches", "'sum(VARCHAR)'", "LINE 1"},
		"SELECT to_char(timestamp, 'x') FROM logs":                 {"to_char does not exist", "LINE 1"},
		"SELECT error(message) FROM logs":                          {"Invalid Input Error: a function was given a value it can't use"},
		"SELECT regexp_matches(level, message || '(') FROM logs":   {"missing )"},
		"SELECT strptime(message, '%Y') FROM logs":                 {"Could not parse string"},
		"SELECT timezone(message, timestamp::TIMESTAMP) FROM logs": {"Unknown TimeZone"},
		"SELECT strftime(timestamp, message) FROM logs":            {"must be a constant", "LINE 1"},
		"SELECT * FROM logs, json_tree(fields, '$[' || message)":   {"Binder Error: JSON path error"},
		"SELECT * FROM logs, json_each(fields, '$[' || message)":   {"Binder Error: JSON path error"},
		"SELECT json_extract(fields, '$.a[b') FROM logs":           {"Binder Error: JSON path error near '[b'"},
	} {
		_, err := q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.ErrorContains(t, err, "invalid query: ", statement)
		for _, part := range want {
			assert.ErrorContains(t, err, part, statement)
		}
		assert.NotContains(t, err.Error(), storedMarker, statement)
		assert.NotContains(t, err.Error(), "Candidate functions", statement)
	}
}

// The driver's own errors, which aren't DuckDB's, are the statement's mistake too.
func Test_ExecuteSQLQuery_WhatTheDriverCannotDo_IsAnInvalidQuery(t *testing.T) {
	projectID, now := seedMarkedLog(t)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	from, to := now.Add(-time.Hour), now.Add(time.Hour)

	for statement, want := range map[string]string{
		"SELECT level FROM logs WHERE level = ?":               "parameters (?) aren't supported",
		"SELECT level, count(*) FROM logs GROUP BY 1 LIMIT ?":  "parameters (?) aren't supported",
		"SELECT bitstring_agg(length(level), 0, 10) FROM logs": "type BIT, which can't be returned: cast it to VARCHAR",
		"SELECT [1::UHUGEINT] FROM logs":                       "type UHUGEINT, which",
		"SELECT 1::BIGNUM FROM logs":                           "type BIGNUM, which",
		"SELECT '10:00:00'::TIME_NS FROM logs":                 "has a type, which can't be returned",
		"SELECT MAP {[message]: 2} FROM logs":                  "MAP with keys that aren't plain values",
		"SELECT MAP {message::BLOB: 1} FROM logs":              "MAP with keys that aren't plain values",
		"SELECT [histogram(message::BLOB)] FROM logs":          "MAP with keys that aren't plain values",
		`SELECT MAP {'{"a": 1}'::JSON: 1} FROM logs`:           "MAP with keys that aren't plain values",
		`SELECT histogram('["a"]'::JSON) FROM logs`:            "MAP with keys that aren't plain values",
		"SELECT MAP {uuid(): 1} FROM logs":                     "MAP with keys that aren't plain values",
		"SELECT (message, 2) FROM logs":                        "struct without field names",
	} {
		_, err := q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.ErrorContains(t, err, "invalid query: ", statement)
		assert.ErrorContains(t, err, want, statement)
		assert.NotContains(t, err.Error(), storedMarker, statement)
	}
}

// An error rate over nothing is NaN, which failed the whole query.
func Test_ExecuteSQLQuery_ValuesJSONDoesNotHave_AreNull(t *testing.T) {
	projectID, now := seedMarkedLog(t)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	from, to := now.Add(-time.Hour), now.Add(time.Hour)

	for expression, want := range map[string]string{
		"count(*) FILTER (WHERE level = 'none') * 100.0 / count(*) FILTER (WHERE level = 'none')": "null",
		"count(*) * 100.0 / 0":                                    "null",
		"count(*) * 1.5":                                          "1.5",
		"['nan'::DOUBLE, 2]":                                      "[null,2]",
		"{'a': 'inf'::FLOAT, 'b': 1}":                             `{"a":null,"b":1}`,
		"MAP {'a': '-inf'::DOUBLE}":                               `{"a":null}`,
		"MAP {'nan'::DOUBLE: 1}":                                  `{"NaN":1}`,
		"MAP {1.50::DECIMAL(4,2): 1}":                             `{"1.5":1}`,
		"MAP {TIMESTAMP '2026-12-01 10:00:00': 1}":                `{"2026-12-01T10:00:00Z":1}`,
		`MAP {'200'::JSON: 1, '"200"'::JSON: 3, 'null'::JSON: 2}`: `{"200":3,"200 (not text)":1,"null":2}`,
		"[MAP {7: {'x': ['nan'::DOUBLE]}}]":                       `[{"7":{"x":[null]}}]`,
		"union_value(ratio := 'nan'::DOUBLE)":                     `{"tag":"ratio","value":null}`,
	} {
		result, err := q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT " + expression + " FROM logs", TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.NoError(t, err, expression)
		value, err := json.Marshal(result.Rows[0][0])
		require.NoError(t, err, expression)
		assert.JSONEq(t, want, string(value), expression)
	}
}

func Test_UserSQLError_OtherDriverFailure_IsNotTheUsers(t *testing.T) {
	err := UserSQLError("SELECT 1", errors.New("database/sql/driver: API error: closed connection"), true)

	assert.NotContains(t, err.Error(), "invalid query")
}

// TRY_CAST around a wrong time in the statement keeps no row, which reads as
// "no logs".
func Test_ExecuteSQLQuery_WrongTextInTheStatement_IsNotToldToUseTryCast(t *testing.T) {
	projectID, now := seedMarkedLog(t)
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	run := func(where string) (*logs_core.SQLQueryResponseDTO, error) {
		from, to := now.Add(-time.Hour), now.Add(time.Hour)
		return q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT count(*) FROM logs WHERE " + where, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
	}

	for where, hint := range map[string]string{
		"timestamp > '1 hour ago'":                             timeLiteralHint,
		"level <> 'é' AND timestamp > '29/12/2026'":            timeLiteralHint,
		"timestamp > '2026-12-29 99:00:00'":                    timeLiteralHint,
		"timestamp > '2026-12-29 99:00:00'::TIMESTAMP":         timeLiteralHint,
		"timestamp > TIMESTAMP '1 hour ago'":                   timeLiteralHint,
		"timestamp > CAST('it''s now' AS TIMESTAMP)":           timeLiteralHint,
		"timestamp::DATE = '29/12/2026'":                       timeLiteralHint,
		"timestamp::TIME > '99:00'":                            literalHint,
		"CAST('abc' AS INTEGER) > 1":                           literalHint,
		"CAST(lower(message) AS INTEGER) > 1":                  tryCastHint,
		"CAST(lower(level) AS INTEGER) > 1 OR 'error' = level": tryCastHint,
		"CAST(message AS TIMESTAMP) > timestamp":               tryCastHint,
	} {
		_, err := run(where)
		require.ErrorContains(t, err, "invalid query: Conversion Error: ", where)
		assert.ErrorContains(t, err, hint, where)
		assert.Equal(t, hint == tryCastHint, strings.Contains(err.Error(), "use TRY_CAST"), where)
	}

	for _, advised := range []string{"'2026-01-31 10:00:00'", "now() AT TIME ZONE 'UTC' - INTERVAL 1 HOUR"} {
		require.Contains(t, timeLiteralHint, advised)
		response, err := run("timestamp > " + advised)
		require.NoError(t, err)
		assert.EqualValues(t, 1, response.Rows[0][0])
	}
}

// A stored value written like DuckDB's own words can't get into the answer.
func Test_UserSQLError_ValueThatLooksLikeTheErrorsEnd_IsLeftOut(t *testing.T) {
	statement := "SELECT CAST(message AS INT) FROM logs"
	for _, message := range []string{
		"Conversion Error: Could not convert string 'x' to INT32 when casting from source column " + storedMarker,
		"Conversion Error: Could not convert string 'x\n\nLINE 1: " + storedMarker + "\n  ^",
		"Conversion Error: Could not convert string '" + storedMarker + " to INT32 when casting from source column message",
		"Invalid Input Error: " + storedMarker + " must be a constant",
		storedMarker + " Error: x",
	} {
		err := UserSQLError(statement, &duckdb.Error{Type: duckdb.ErrorTypeConversion, Msg: message}, true)
		require.ErrorContains(t, err, "invalid query: ")
		assert.NotContains(t, err.Error(), storedMarker)
	}
}

func Test_UserSQLError_LongMessage_IsCutBeforeTheHint(t *testing.T) {
	err := UserSQLError("SELECT x", &duckdb.Error{Type: duckdb.ErrorTypeBinder,
		Msg: `Binder Error: Referenced column "` + strings.Repeat("é", 5000) + `" not found in FROM clause!`}, true)

	require.LessOrEqual(t, len(err.Error()), len("invalid query: ...")+maxSQLErrorBytes+len(customFieldHint))
	assert.ErrorContains(t, err, customFieldHint)
	assert.True(t, strings.HasPrefix(err.Error(), `invalid query: Binder Error: Referenced column "éé`))
}

func Test_UserSQLError_TableWithoutFields_DoesNotSuggestThem(t *testing.T) {
	err := UserSQLError("SELECT x", &duckdb.Error{Type: duckdb.ErrorTypeBinder,
		Msg: `Binder Error: Referenced column "x" not found in FROM clause!`}, false)

	assert.NotContains(t, err.Error(), "fields")
}

func Test_UserSQLError_DuckDBOutOfMemory_IsErrSQLOutOfMemory(t *testing.T) {
	err := UserSQLError("SELECT 1",
		&duckdb.Error{Type: duckdb.ErrorTypeOutOfMemory, Msg: "Out of Memory Error: failed to allocate"}, true)

	require.ErrorIs(t, err, logs_core.ErrSQLOutOfMemory)
}

// With queriers and without: a statement naming what doesn't exist is
// refused before the catalog is asked for segments.
func Test_ExecuteSQLQuery_UnknownColumn_IsRefusedBeforeSegmentsAreListed(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, _ := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)
	listed := countSegmentLists(t)

	for name, q := range map[string]*LogQuerier{"no queriers": inProcess, "queriers": spread} {
		tail := &countingTail{}
		q.tail = tail
		for _, statement := range []string{
			"SELECT service_name, count(*) FROM logs GROUP BY 1", "SELECT to_char(timestamp, 'x') FROM logs",
		} {
			_, err := q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
				SQL: statement, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
			require.ErrorContains(t, err, "invalid query: ", name)
		}
		assert.Zero(t, *listed, name)
		assert.Zero(t, tail.calls, name)

		_, err := q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT level, count(*) FROM logs GROUP BY 1", TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.NoError(t, err, name)
		assert.NotZero(t, *listed, "the counter works")
		*listed = 0
	}
}

// These fail on an empty table only, so the check before the read must let
// them through.
func Test_ExecuteSQLQuery_StatementThatFailsOnlyWithoutRows_StillRuns(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, _ := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)

	for _, q := range []*LogQuerier{inProcess, spread} {
		response, err := q.ExecuteSQLQuery(projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL:       "SELECT * FROM range(0, 10, (SELECT count(*) FROM logs))",
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.NoError(t, err)
		assert.Len(t, response.Rows, 1)
	}
}

// The refusal comes before the newest rows are fetched, and the start it
// names is accepted.
func Test_ExecuteSQLQuery_WindowOverTheScanBudget_NamesAStartThatFits(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, _ := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)
	records, err := inProcess.segmentRepo.ListByTimeRange(projectID, "logs", from, to)
	require.NoError(t, err)
	budget := plannedBytes(records) / 2

	for name, q := range map[string]*LogQuerier{"no queriers": inProcess, "queriers": spread} {
		tail := &countingTail{}
		q.tail = tail
		request := &logs_core.ExecuteSQLQueryRequestDTO{SQL: "SELECT level, count(*) FROM logs GROUP BY 1",
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, ScanBudget: budget}
		_, err := q.ExecuteSQLQuery(projectID, request)
		var refused *query.ScanBudgetError
		require.ErrorAs(t, err, &refused, name)
		assert.Zero(t, tail.calls, name)
		assert.NotContains(t, err.Error(), "filter")

		_, named, found := strings.Cut(err.Error(), "for example start it at ")
		require.True(t, found, err)
		start, parseErr := time.Parse(time.RFC3339, named)
		require.NoError(t, parseErr)
		require.True(t, start.After(from) && start.Before(now))
		request.TimeRange = &logs_core.TimeRangeDTO{From: &start, To: &to}
		response, err := q.ExecuteSQLQuery(projectID, request)
		require.NoError(t, err, name)
		assert.NotEmpty(t, response.Rows, name)
	}
}

func Test_StartWithinBudget_NothingUsefulFits_NamesNoStart(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	segment := func(minutesAgo int, size int64) *segments.SegmentRecord {
		return &segments.SegmentRecord{MaxTime: now.Add(-time.Duration(minutesAgo) * time.Minute), SizeBytes: size}
	}

	from, ok := startWithinBudget([]*segments.SegmentRecord{segment(30, 5), segment(20, 5), segment(10, 5)}, now, 10)
	require.True(t, ok)
	assert.Equal(t, now.Add(-30*time.Minute+time.Second), from)

	_, ok = startWithinBudget([]*segments.SegmentRecord{segment(30, 5), segment(10, 50)}, now, 10)
	assert.False(t, ok, "the newest segment alone is too large")
	_, ok = startWithinBudget([]*segments.SegmentRecord{segment(10, 6), segment(10, 6)}, now, 10)
	assert.False(t, ok, "the start would leave every segment out")
}

// countingTail is a tail without rows that counts how often it is asked.
type countingTail struct{ calls int }

func (c *countingTail) MayHoldRows(context.Context, uuid.UUID, time.Time) bool {
	c.calls++
	return true
}

func (c *countingTail) TailFiles(
	context.Context, uuid.UUID, string, time.Time, []uint64,
) ([]segments.TailFile, bool) {
	c.calls++
	return nil, true
}

// countSegmentLists counts reads of the segment catalog until the test ends.
func countSegmentLists(t *testing.T) *int {
	t.Helper()
	count := 0
	name := "count_segment_lists"
	require.NoError(t, storage.GetDb().Callback().Query().After("gorm:query").Register(name, func(db *gorm.DB) {
		if db.Statement.Table == "stream_segments" {
			count++
		}
	}))
	t.Cleanup(func() { _ = storage.GetDb().Callback().Query().Remove(name) })
	return &count
}

// seedMarkedLog writes one log whose message and field hold storedMarker.
func seedMarkedLog(t *testing.T) (uuid.UUID, time.Time) {
	t.Helper()
	ingester, err := logs_ingester.NewLogIngester(t.TempDir(), segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	projectID, now := uuid.New(), time.Now().UTC()
	require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: {{
		ID: uuid.New(), ProjectID: projectID, Timestamp: now, Level: logs_core.LogLevelError,
		Message: "mail to " + storedMarker, Fields: map[string]any{"note": storedMarker},
	}}}))
	_, err = ingester.FlushAll()
	require.NoError(t, err)
	return projectID, now
}
