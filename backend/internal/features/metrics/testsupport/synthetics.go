package metrics_testsupport

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	metrics_compactor "obzly/internal/features/metrics/compactor"
	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// SyntheticsWeekChecks is how many monitors SeedSyntheticsWeek writes, each
// from SyntheticsWeekLocations locations.
const (
	SyntheticsWeekChecks    = 40
	SyntheticsWeekLocations = 3
)

// SeedSyntheticsWeek stores a week of Synthetics results for projectID, as
// the benchmarks read them: 40 checks x 3 locations, a run a minute
// (synthetics_up, 1 in 50 failing, and synthetics_duration_seconds with
// phase="total"), in 28 six-hour segments: the 23 oldest cold and rolled
// up, the 4 after them uploaded but not compacted yet, the newest not
// uploaded; partials folded for every closed hour. The week ends at end.
func SeedSyntheticsWeek(t *testing.T, projectID uuid.UUID, end time.Time) {
	t.Helper()
	const week = 7 * 24 * time.Hour
	const files = 28
	random := rand.New(rand.NewSource(5))
	for file := range files {
		var batch []*metrics_core.MetricSample
		for minute := file * 10080 / files; minute < (file+1)*10080/files; minute++ {
			at := end.Add(-week + time.Duration(minute)*time.Minute)
			for check := range SyntheticsWeekChecks {
				for location := range SyntheticsWeekLocations {
					labels := map[string]string{
						"check_id": fmt.Sprintf("check-%02d", check), "location": fmt.Sprintf("loc-%d", location),
					}
					sampledAt := at.Add(time.Duration(random.Intn(20_000)) * time.Millisecond)
					up := 1.0
					if random.Intn(50) == 0 {
						up = 0
					}
					batch = append(batch,
						&metrics_core.MetricSample{ID: uuid.New(), ProjectID: projectID, MetricName: "synthetics_up",
							Labels: labels, Value: up, Timestamp: sampledAt, Type: metrics_core.MetricTypeGauge},
						&metrics_core.MetricSample{
							ID:         uuid.New(),
							ProjectID:  projectID,
							MetricName: "synthetics_duration_seconds",
							Labels: map[string]string{"check_id": labels["check_id"], "location": labels["location"],
								"phase": "total"},
							Value:     0.05 + random.ExpFloat64()*0.2,
							Timestamp: sampledAt,
							Type:      metrics_core.MetricTypeGauge,
						})
				}
			}
		}
		require.NoError(t, metrics_core.GetMetricCoreRepository().StoreSamplesBatch(
			map[uuid.UUID][]*metrics_core.MetricSample{projectID: batch}))
		require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())
	}
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	sort.Slice(records, func(i, j int) bool { return records[i].MinTime.Before(records[j].MinTime) })
	require.GreaterOrEqual(t, len(records), files)
	// Hold the lock the uploader tests take before resetting every uploaded
	// metrics segment.
	test_utils.AcquireExclusiveGlobalQueue(t, "metrics-uploaded-queue")
	for _, record := range records[:len(records)-1] {
		require.NoError(t, repo.MarkUploaded(record, "metrics/"+record.ID.String()+".parquet"))
	}
	require.NoError(t, repo.SetLevel(records[:len(records)-5], segments.LevelCold))
	compactor, err := metrics_compactor.NewMetricCompactor(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	for range files {
		require.NoError(t, compactor.RollupColdSegments(projectID))
	}
	for range 8 {
		require.NoError(t, compactor.BuildPartials(projectID))
	}
}
