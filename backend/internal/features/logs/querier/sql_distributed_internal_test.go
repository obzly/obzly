package logs_querier

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// Grouped counts, sums, minimums, maximums and averages run as fragments on
// the queriers and answer exactly what the sandbox over the window answers,
// column names and HAVING, ORDER BY and LIMIT included.
func Test_ExecuteSQLQuery_DecomposableStatement_RunsOnTheQueriersAndMatchesTheSandbox(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, runs := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)
	latency := "TRY_CAST(json_extract_string(fields, '$.latency_ms') AS DOUBLE)"

	for _, statement := range []string{
		"SELECT count(*) FROM logs",
		"SELECT count(*) AS n, round(sum(" + latency + "), 3) AS total FROM logs WHERE level = 'info'",
		"SELECT json_extract_string(fields, '$.service') AS service, count(*) AS n, round(avg(" + latency +
			"), 6) AS mean, min(" + latency + ") AS lo, max(" + latency + ") FROM logs GROUP BY 1 ORDER BY service",
		"SELECT l.level, count(*) FILTER (WHERE " + latency + " > 100) AS slow FROM logs AS l GROUP BY l.level",
		"SELECT date_trunc('minute', timestamp) AS minute, count(*) AS n FROM logs GROUP BY minute " +
			"HAVING count(*) > 5 ORDER BY n DESC, minute LIMIT 7",
		"SELECT json_extract_string(fields, '$.service') AS service, round(count(*) * 100.0 / sum(" + latency +
			"), 6) AS ratio FROM logs GROUP BY service ORDER BY ratio DESC",
	} {
		request := &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}}
		SetSQLDistributed(false)
		want, err := spread.ExecuteSQLQueryContext(context.Background(), projectID, request)
		SetSQLDistributed(true)
		require.NoError(t, err, statement)
		runs.Store(0)
		got, err := spread.ExecuteSQLQueryContext(context.Background(), projectID, request)
		require.NoError(t, err, statement)
		require.Greater(t, runs.Load(), int64(1), "ran as fragments: %s", statement)
		require.Equal(t, want.Columns, got.Columns, statement)
		require.Equal(t, jsonOf(t, want.Rows), jsonOf(t, got.Rows), statement)
		require.NotEmpty(t, got.Rows)

		inWindow, err := inProcess.ExecuteSQLQueryContext(context.Background(), projectID, request)
		require.NoError(t, err)
		require.Equal(t, jsonOf(t, want.Rows), jsonOf(t, inWindow.Rows), "no queriers: the sandbox, %s", statement)
	}
}

// Anything the planner can't prove decomposable runs in the sandbox, as before.
func Test_ExecuteSQLQuery_StatementNotDecomposable_RunsInTheSandbox(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	_, spread, runs := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)

	for _, statement := range []string{
		"SELECT message FROM logs ORDER BY timestamp DESC LIMIT 3",
		"SELECT count(DISTINCT level) FROM logs",
		"SELECT median(length(message)) FROM logs",
		"WITH x AS (SELECT level FROM logs) SELECT level, count(*) FROM x GROUP BY level",
		"SELECT level, count(*) FROM logs WHERE message IN (SELECT message FROM logs LIMIT 1) GROUP BY level",
		"SELECT level, count(*), row_number() OVER () FROM logs GROUP BY level",
		"SELECT count(*) FROM logs WHERE message <> '{{promoted:a:1:eA==}}'",
	} {
		runs.Store(0)
		_, err := spread.ExecuteSQLQueryContext(context.Background(), projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: statement, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.NoError(t, err, statement)
		require.Zero(t, runs.Load(), "not on the queriers: %s", statement)
	}
}

// An alert rule can be judged as of a while ago: the current time in its SQL is
// that time, with the type and column name it has by the clock.
func Test_ExecuteSQLQuery_CurrentTimeInAnAlertRule_IsTheTimeItIsJudgedAt(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	_, spread, runs := spreadQueriers(t, projectID)
	from, at := now.Add(-2*time.Hour), now.Add(-50*time.Hour).Add(123456*time.Microsecond)
	run := func(ctx context.Context, sql string) *logs_core.SQLQueryResponseDTO {
		response, err := spread.ExecuteSQLQueryContext(ctx, projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: sql, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &now}})
		require.NoError(t, err, sql)
		return response
	}
	rule := segments.WithTailRead(context.Background(), &segments.TailRead{At: at})
	utc := "strftime(CAST(%s AS TIMESTAMPTZ) AT TIME ZONE 'UTC', '%%Y-%%m-%%d %%H:%%M:%%S.%%f')"

	for expression, want := range map[string]string{
		"now()": utc, "NOW()": utc, "current_timestamp": utc, "get_current_timestamp()": utc,
		"transaction_timestamp()": utc, "localtimestamp": utc, "current_localtimestamp()": utc,
		"today()": "", "current_date": "", "current_date()": "", "localtime": "", "current_localtime()": "",
		"current_time": "", "get_current_time()": "",
	} {
		clock, pinned := run(context.Background(), "SELECT "+expression), run(rule, "SELECT "+expression)
		require.Equal(t, clock.Columns, pinned.Columns, expression)
		require.Equal(t, clock.ColumnTypes, pinned.ColumnTypes, expression)
		require.NotEqual(t, clock.Rows, pinned.Rows, expression)
		if want != "" {
			require.Equal(t, at.Format("2006-01-02 15:04:05.000000"),
				run(rule, "SELECT "+fmt.Sprintf(want, expression)).Rows[0][0], expression)
		}
	}

	// The queriers' clock is the real one.
	recent := "SELECT count(*) AS value FROM logs WHERE timestamp > CAST(now() AS TIMESTAMP) + to_days(1)"
	runs.Store(0)
	require.EqualValues(t, 0, run(context.Background(), recent).Rows[0][0])
	require.Positive(t, runs.Load())
	runs.Store(0)
	require.Positive(t, run(rule, recent).Rows[0][0])
	require.Zero(t, runs.Load())
	run(rule, "SELECT count(*) AS value FROM logs")
	require.Positive(t, runs.Load(), "other statements still run there")
}

func Test_DecomposeSQL_UnlistedFunction_IsNotDecomposable(t *testing.T) {
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	for _, statement := range []string{
		"SELECT count(*) FROM logs WHERE current_setting('threads') = '1'",
		"SELECT getenv('HOME'), count(*) FROM logs GROUP BY 1",
		"SELECT count(*) FROM logs, read_text('/etc/hosts')",
		"SELECT sum(?::INTEGER) FROM logs",
	} {
		_, err := decomposeSQL(q.db, statement, []string{"x"})
		require.ErrorIs(t, err, errNotDecomposable, statement)
	}
	decomposed, err := decomposeSQL(q.db, "SELECT level, avg(length(message)) AS m FROM logs GROUP BY level",
		[]string{"level", "m"})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(decomposed.final, "WITH __merged AS"))
	require.Contains(t, decomposed.fragment, "GROUP BY")
}

func jsonOf(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}
