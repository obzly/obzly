package logs_querier_test

import (
	"context"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ExecuteQuery_CountOutOfTime_ReturnsThePageWithoutATotal(t *testing.T) {
	now := time.Now().UTC()
	projectID, querier := seedProject(t, []*logs_core.LogItem{
		{Timestamp: now, Level: logs_core.LogLevelError, Message: "payment failed"},
		{Timestamp: now.Add(-time.Second), Level: logs_core.LogLevelError, Message: "payment failed again"},
	})
	query, err := logs_core.ParseSearchQuery("payment")
	require.NoError(t, err)

	response, err := querier.ExecuteQueryContext(context.Background(), projectID, &logs_core.LogQueryRequestDTO{
		Query: query, TimeRange: timeRangeCoveringLast24h(), Limit: 10, CountTimeout: time.Nanosecond,
	})

	require.NoError(t, err)
	assert.True(t, response.CountSkipped)
	assert.EqualValues(t, logs_core.TotalNotCounted, response.Total)
	assert.Len(t, response.Logs, 2)
}
