package cloudstaging

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_Admit_PastRequestBurst_ReturnsThrottled(t *testing.T) {
	projectID := uuid.New()

	// Past the burst, with room for the refill a slow (loaded) run earns.
	var err error
	calls := 0
	for ; calls < 2*requestBurst && err == nil; calls++ {
		_, err = Admit(context.Background(), CostTable, projectID)
	}

	require.ErrorIs(t, err, ErrThrottled)
	require.Greater(t, calls, requestBurst, "the burst itself is admitted")
}
