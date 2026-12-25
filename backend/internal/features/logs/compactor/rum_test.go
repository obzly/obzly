package logs_compactor_test

import (
	"fmt"
	"testing"
	"time"

	logs_compactor "obzly/internal/features/logs/compactor"
	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Six hours of a web app at its default daily limit (2 million events),
// in flushes of 20,000. Each event's fields are unlike any other's, which took
// a merge on several threads over the compactor's memory limit.
func Test_CompactSmallSegments_BusyRUMStream_MergesInOnePass(t *testing.T) {
	defer segments.SetCompactionThreads(0)
	segments.SetCompactionThreads(4)
	const files, perFile = 25, 20_000
	dataDir, projectID := t.TempDir(), uuid.New()
	ingester, err := logs_ingester.NewLogIngesterForStream(dataDir, logs_core.StreamRUM, segments.WithMaxRows(perFile))
	require.NoError(t, err)
	defer ingester.Close()
	start := time.Now().UTC().Add(-10 * time.Hour)
	for file := range files {
		items := make([]*logs_core.LogItem, perFile)
		for i := range items {
			session := fmt.Sprintf("%x%x", uuid.New(), uuid.New())
			items[i] = &logs_core.LogItem{
				ID: uuid.New(), ProjectID: projectID, Level: logs_core.LogLevelInfo, Message: "rum.view",
				Timestamp: start.Add(time.Duration(file)*14*time.Minute + time.Duration(i)*40*time.Millisecond),
				Fields: map[string]any{
					"scope_name": logs_core.RUMScope, "event_name": "rum.view", "rum_app": projectID.String(),
					"session_id": session[:32], "view_id": session[32:48], "page": fmt.Sprintf("/products/%d", i%400),
					"browser": "Chrome", "browser_version": "143.0", "os": "Windows", "device": "desktop",
					"country": "DE", "release": "2026.12.1", "service_name": "Contoso shop",
				},
			}
		}
		require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
	}
	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithStream(logs_core.StreamRUM))
	require.NoError(t, err)
	defer compactor.Close()

	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, logs_core.StreamRUM)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.EqualValues(t, files*perFile, records[0].RowCount)
	require.Equal(t, segments.LevelCompacted, records[0].Level)
}
