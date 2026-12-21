package segments

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func createBacklog(t *testing.T, projectID uuid.UUID, files int) {
	t.Helper()
	repo := &SegmentRepository{}
	base := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
	for i := range files {
		require.NoError(t, repo.Create(&SegmentRecord{
			ProjectID: projectID, Stream: "logs", Path: "/data/logs/" + uuid.NewString() + ".parquet",
			RowCount: 10, SizeBytes: 1024, MinTime: base.Add(time.Duration(i) * time.Minute),
			MaxTime: base.Add(time.Duration(i+1) * time.Minute), SchemaVersion: CurrentSchemaVersion,
		}))
	}
}

// The biggest backlog goes first; a project a pass had no time left for
// goes first in the next, so busy projects can't starve it.
func Test_CompactionQueue_OrdersByBacklog_AndRunsDeferredProjectsFirst(t *testing.T) {
	small, large, medium := uuid.New(), uuid.New(), uuid.New()
	createBacklog(t, small, 1)
	createBacklog(t, large, 3)
	createBacklog(t, medium, 2)
	clock := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	queue := NewCompactionQueue(2*time.Minute, "logs")
	queue.now = func() time.Time { return clock }
	var order []uuid.UUID
	compact := func(projectID uuid.UUID) {
		order = append(order, projectID)
		clock = clock.Add(time.Minute)
	}

	ran := queue.Run([]uuid.UUID{small, large, medium}, compact)

	require.Equal(t, 2, ran)
	require.Equal(t, []uuid.UUID{large, medium}, order, "the pass stops starting projects after its budget")

	order = nil
	queue.Run([]uuid.UUID{small, large, medium}, compact)

	require.Equal(t, []uuid.UUID{small, large}, order)
}
