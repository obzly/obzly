package spans_compactor

import (
	"os"
	"testing"
	"time"

	spans_core "obzly/internal/features/spans/core"
	spans_ingester "obzly/internal/features/spans/ingester"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The legacy rewrite replaces a file and deletes it at once: its spans are in
// the new one, so a merge that listed the old one must not go on without it.
func Test_Siblings_OneWasReplacedSinceTheDayWasListed_IsNotTakenForLost(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	ingester, err := spans_ingester.NewSpanIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: {{
		ID: uuid.New(), ProjectID: projectID, TraceID: "t", SpanID: "s", Name: "op", ServiceName: "svc",
		StartTime: day, EndTime: day.Add(time.Millisecond), StatusCode: spans_core.StatusCodeOK,
	}}}))
	compactor, err := NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	siblings, err := compactor.daySiblings(projectID, day)
	require.NoError(t, err)
	require.Len(t, siblings, 1)
	require.NoError(t, compactor.segmentRepo.DeleteRecords(siblings))
	require.NoError(t, os.Remove(siblings[0].Path))
	unreadable := map[uuid.UUID]bool{}

	ready, err := compactor.ensureSiblings(siblings, unreadable)
	require.NoError(t, err)
	require.False(t, ready)
	found, err := compactor.findUnreadable(siblings, nil, unreadable)
	require.Error(t, err)
	require.False(t, found)
	require.Empty(t, unreadable)
}
