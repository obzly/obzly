package logs_core

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// stoppedPatternSource fails every read, first cancelling its caller.
type stoppedPatternSource struct {
	PatternSource
	reads  int
	cancel context.CancelFunc
}

func (s *stoppedPatternSource) ExecuteGroupWindows(
	ctx context.Context, _ uuid.UUID, _ *GroupWindowsRequestDTO,
) (*GroupWindowsResponseDTO, error) {
	s.reads++
	if s.cancel != nil {
		s.cancel()
		return nil, ctx.Err()
	}
	return nil, errors.New("too slow")
}

// Leaving the page must not switch off everyone's history lookup.
func Test_PatternHistoryOf_WhenTheCallerLeaves_LooksUpAgain(t *testing.T) {
	projectID := uuid.New()
	ctx, cancel := context.WithCancel(t.Context())
	left := &stoppedPatternSource{cancel: cancel}
	_, err := PatternHistoryOf(ctx, left, projectID, &PatternHistoryRequest{})
	require.ErrorIs(t, err, context.Canceled)

	failing := &stoppedPatternSource{}
	for range 2 {
		_, err = PatternHistoryOf(t.Context(), failing, projectID, &PatternHistoryRequest{})
		require.Error(t, err)
	}
	require.Equal(t, 1, failing.reads, "a failed lookup is not repeated at once")
}
