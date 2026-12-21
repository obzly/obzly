package metrics_promql_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	metrics_promql "obzly/internal/features/metrics/promql"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Timing of the Synthetics 7-day uptime and p95 over the week
// SeedSyntheticsWeek writes (the 6 to 30 hours rollups never cover are
// uploaded but not compacted yet). Skipped unless
// OBZLY_METRICS_BENCH_SYNTHETICS is set (-run Benchmark_SyntheticsWeek -v).
func Test_Benchmark_SyntheticsWeek(t *testing.T) {
	if os.Getenv("OBZLY_METRICS_BENCH_SYNTHETICS") == "" {
		t.Skip("set OBZLY_METRICS_BENCH_SYNTHETICS to run")
	}
	const week = 7 * 24 * time.Hour
	end := time.Now().UTC().Truncate(time.Minute)
	projectID := uuid.New()
	began := time.Now()
	metrics_testsupport.SeedSyntheticsWeek(t, projectID, end)
	t.Logf("seeded 120 series x 2 metrics x 10080 runs in %s", time.Since(began).Round(time.Second))

	measure := func(label string, run func()) {
		run()
		var timings []time.Duration
		for range 5 {
			started := time.Now()
			run()
			timings = append(timings, time.Since(started))
		}
		sort.Slice(timings, func(i, j int) bool { return timings[i] < timings[j] })
		t.Logf("%-58s p50 %7s  max %7s", label, timings[2].Round(time.Millisecond), timings[4].Round(time.Millisecond))
	}
	at := time.Now().UTC()
	uptime := func(function string) *metrics_core.RangeFunctionRequestDTO {
		return &metrics_core.RangeFunctionRequestDTO{
			Matchers: []metrics_core.MatcherDTO{
				{Name: "__name__", Type: metrics_core.MatchEqual, Value: "synthetics_up"},
			},
			Function: function, RangeMs: week.Milliseconds(), Aggregation: "sum", By: []string{"check_id"},
			StartMs: at.UnixMilli(), EndMs: at.UnixMilli(),
		}
	}
	measure("uptime: sum + count over the week, pushed down", func() {
		for _, function := range []string{"sum_over_time", "count_over_time"} {
			response, ok, err := metrics_core.GetMetricCoreRepository().
				EvaluateRangeFunction(context.Background(), projectID, uptime(function))
			require.NoError(t, err)
			require.True(t, ok)
			require.Len(t, response.Series, 40)
		}
	})
	p95 := func(resolution int) string {
		return fmt.Sprintf(`max by (check_id) (quantile_over_time(0.95, (max by (check_id, location) `+
			`(max_over_time(synthetics_duration_seconds{phase="total"}[%ds])))[604800s:%ds]))`, resolution, resolution)
	}
	engine := metrics_promql.GetEngine()
	measure("p95 at 30 s, engine over every sample (v1.3.4)", func() {
		query, err := engine.NewInstantQuery(context.Background(), metrics_promql.NewQueryable(projectID), nil,
			p95(30), at)
		require.NoError(t, err)
		defer query.Close()
		result := query.Exec(context.Background())
		require.NoError(t, result.Err)
	})
	for _, resolution := range []int{30, 300} {
		measure(fmt.Sprintf("p95 at %d s, v1.3.5 (whole minutes pushed down)", resolution), func() {
			query, err := metrics_promql.NewInstantQuery(context.Background(), projectID, p95(resolution), at)
			require.NoError(t, err)
			defer query.Close()
			result := query.Exec(context.Background())
			require.NoError(t, result.Err)
			vector, err := result.Vector()
			require.NoError(t, err)
			require.Len(t, vector, 40)
		})
	}
	require.NoError(t, metrics_core.GetMetricCoreRepository().DeleteMetricsByProject(projectID))
}
