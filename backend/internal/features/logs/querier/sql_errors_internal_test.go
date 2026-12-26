package logs_querier

import (
	"errors"
	"fmt"
	"testing"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/assert"
)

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
