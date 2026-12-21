package spans_querier_test

import (
	"context"
	"os"
	"testing"
	"time"

	spans_core "obzly/internal/features/spans/core"
	spans_ingester "obzly/internal/features/spans/ingester"
	spans_querier "obzly/internal/features/spans/querier"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A trace id lookup reads newest first and stops at the window holding the
// trace's root: a recent trace never opens days-old segments (with their
// file gone the lookup still answers), and an old one is found by widening.
func Test_GetTrace_WithoutARange_ReadsNewestWindowsFirstAndStopsAtTheRoot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := now.Add(-72 * time.Hour)
	projectID, querier := seedSegments(t,
		append(oneTrace("trace-old", old), oneTrace("trace-old-neighbour", old.Add(time.Second))...),
		oneTrace("trace-new", now.Add(-time.Minute)),
	)

	response, err := querier.GetTrace(context.Background(), projectID, "trace-old", nil)
	require.NoError(t, err)
	require.Len(t, response.Spans, 3, "found by widening to three days back")
	assert.Equal(t, "s1", response.Spans[0].SpanID)

	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	removed := 0
	for _, record := range records {
		if record.MaxTime.Before(now.Add(-time.Hour)) {
			require.NoError(t, os.Remove(record.Path))
			removed++
		}
	}
	require.Equal(t, 1, removed)

	response, err = querier.GetTrace(context.Background(), projectID, "trace-new", nil)
	require.NoError(t, err, "the old segment isn't read")
	require.Len(t, response.Spans, 3)
	assert.Equal(t, []string{"s1", "s2", "s3"},
		[]string{response.Spans[0].SpanID, response.Spans[1].SpanID, response.Spans[2].SpanID})
}

// seedSegments stores each batch as its own segment of one fresh project.
func seedSegments(t *testing.T, batches ...[]*spans_core.Span) (uuid.UUID, *spans_querier.SpanQuerier) {
	t.Helper()
	ingester, err := spans_ingester.NewSpanIngester(t.TempDir(), segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	projectID := uuid.New()
	for _, batch := range batches {
		for _, span := range batch {
			span.ProjectID = projectID
			span.ID = uuid.New()
		}
		require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: batch}))
		_, err = ingester.FlushAll()
		require.NoError(t, err)
	}
	querier, err := spans_querier.NewSpanQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = querier.Close() })
	return projectID, querier
}
