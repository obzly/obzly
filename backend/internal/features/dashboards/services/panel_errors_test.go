package dashboards_services

import (
	"fmt"
	"testing"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// SQL mode wraps a full scratch disk in its memory error, and the panel kept
// only that: a 400 instead of the 422 that says to narrow the range.
func Test_PanelQueryError_ScratchDiskFull_StaysARefusal(t *testing.T) {
	err := panelQueryError(fmt.Errorf("%w: %w", logs_core.ErrSQLOutOfMemory, segments.ErrResultsFull))

	_, refused := query.BudgetRefusal(err)
	require.True(t, refused)
	require.ErrorIs(t, err, ErrPanelQueryFailed)
}
