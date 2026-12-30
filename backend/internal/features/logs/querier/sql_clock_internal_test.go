package logs_querier

import (
	"context"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// The most natural way to ask for recent logs was refused: timestamp has no
// time zone and now() has one.
func Test_ExecuteSQLQuery_ComparingTimestampWithNow_CountsTheSameEverywhere(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, _ := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)
	count := func(q *LogQuerier, ctx context.Context, where string) any {
		response, err := q.ExecuteSQLQueryContext(ctx, projectID, &logs_core.ExecuteSQLQueryRequestDTO{
			SQL:       "SELECT count(*) FROM logs WHERE " + where,
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		require.NoError(t, err, where)
		return response.Rows[0][0]
	}
	// Rules are judged as of a time before most of the rows.
	judgedAt := now.Add(-50 * time.Minute)
	rule := segments.WithTailRead(context.Background(), &segments.TailRead{At: judgedAt})

	for written, explicit := range map[string]string{
		"timestamp > now() - INTERVAL 40 MINUTE": "timestamp > now() AT TIME ZONE 'UTC' - INTERVAL 40 MINUTE",
		"timestamp > NOW ( ) - to_minutes(40) AND message <> 'é now()'": "timestamp > now() AT TIME ZONE 'UTC' " +
			"- INTERVAL 40 MINUTE",
		"timestamp BETWEEN current_timestamp - INTERVAL 40 MINUTE AND now()": "timestamp >= " +
			"now() AT TIME ZONE 'UTC' - INTERVAL 40 MINUTE AND timestamp <= now() AT TIME ZONE 'UTC'",
		"now() - timestamp < INTERVAL 40 MINUTE": "now() AT TIME ZONE 'UTC' - timestamp < INTERVAL 40 MINUTE",
		"timestamp > now() - INTERVAL 40 MINUTE AND timestamp < now() AT TIME ZONE 'UTC'": "timestamp > " +
			"now() AT TIME ZONE 'UTC' - INTERVAL 40 MINUTE AND timestamp < now() AT TIME ZONE 'UTC'",
	} {
		want := count(inProcess, context.Background(), explicit)
		require.NotZero(t, want, explicit)
		require.Equal(t, want, count(inProcess, context.Background(), written), written)
		require.Equal(t, want, count(spread, context.Background(), written), "with queriers: %s", written)

		atRuleTime := count(spread, rule, explicit)
		require.NotEqual(t, want, atRuleTime, explicit)
		require.Equal(t, atRuleTime, count(spread, rule, written), "in an alert rule: %s", written)
	}
}

// A statement that works today must give the same answer, so it isn't touched.
func Test_ComparableClock_StatementThatBindsOrHasAnotherMistake_IsLeftAsWritten(t *testing.T) {
	q, err := NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })

	for _, statement := range []string{
		"SELECT now()",
		"SELECT count(*) FROM logs WHERE timestamp > CAST(now() AS TIMESTAMP) - INTERVAL 5 MINUTE",
		"SELECT count(*) FROM logs WHERE timestamp::TIMESTAMPTZ > now()",
		"SELECT count(*) FROM logs WHERE message = 'now()'",
		"SELECT now(), no_such_column FROM logs",
		"SELECT count(*) FROM logs WHERE timestamp > TIMESTAMPTZ '2026-01-01 00:00:00+00' AND message = 'now()'",
	} {
		require.Equal(t, statement, ComparableClock(q.db, statement, bindsWithAllColumns))
	}
	require.Equal(t,
		"SELECT 'é now()', (now() AT TIME ZONE 'UTC') - max(timestamp), now() AT TIME ZONE 'Asia/Tokyo' FROM logs",
		ComparableClock(q.db,
			"SELECT 'é now()', now() - max(timestamp), now() AT TIME ZONE 'Asia/Tokyo' FROM logs", bindsWithAllColumns))
}
