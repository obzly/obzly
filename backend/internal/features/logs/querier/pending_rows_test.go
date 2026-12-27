package logs_querier_test

import (
	"context"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_querier "obzly/internal/features/logs/querier"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// tailOf is a tail with no files that read all pending rows, or not.
type tailOf struct{ complete bool }

func (t tailOf) MayHoldRows(context.Context, uuid.UUID, time.Time) bool { return true }

func (t tailOf) TailFiles(context.Context, uuid.UUID, string, time.Time, []uint64) ([]segments.TailFile, bool) {
	return nil, t.complete
}

// Logs still waiting for a segment that couldn't be read in time used to be
// missing from a search without a word.
func Test_ExecuteQuery_WhenPendingLogsCouldNotBeRead_SaysItIsPartial(t *testing.T) {
	now := time.Now().UTC()
	projectID, _ := seedProject(t, []*logs_core.LogItem{{Timestamp: now.Add(-time.Minute),
		Level: logs_core.LogLevelInfo, Message: "order placed"}})
	search := func(tail tailOf, projectID uuid.UUID, from, to time.Time) *logs_core.LogQueryResponseDTO {
		querier, err := logs_querier.NewLogQuerier(logs_querier.WithTail(tail))
		require.NoError(t, err)
		defer func() { _ = querier.Close() }()
		response, err := querier.ExecuteQuery(projectID, &logs_core.LogQueryRequestDTO{
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
		})
		require.NoError(t, err)
		return response
	}

	got := search(tailOf{complete: false}, projectID, now.Add(-time.Hour), now)
	require.Len(t, got.Logs, 1)
	require.True(t, got.Partial)
	require.Nil(t, got.SearchedThrough)
	require.True(t, search(tailOf{complete: false}, uuid.New(), now.Add(-time.Hour), now).Partial, "nothing found")

	require.False(t, search(tailOf{complete: true}, projectID, now.Add(-time.Hour), now).Partial)
	require.False(t, search(tailOf{complete: false}, projectID, now.Add(-72*time.Hour), now.Add(-48*time.Hour)).Partial,
		"rows of two days ago don't wait any more")
}
