package logs_querier

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fragmentCounter counts the fragments it runs.
type fragmentCounter struct {
	*query.LocalExecutor
	runs *atomic.Int64
}

func (f fragmentCounter) Execute(ctx context.Context, fragment query.Fragment, path string) error {
	f.runs.Add(1)
	return f.LocalExecutor.Execute(ctx, fragment, path)
}

// Sums, averages, minimums, maximums and distinct counts merge exactly from
// fragments spread over executors, instead of reading whole on one.
func Test_Measures_SpreadOverExecutors_MergeExactly(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, runs := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)
	timeRange := &logs_core.TimeRangeDTO{From: &from, To: &to}

	for _, measure := range []logs_core.AggregationMeasure{
		logs_core.AggregationMeasureSum, logs_core.AggregationMeasureAvg, logs_core.AggregationMeasureMin,
		logs_core.AggregationMeasureMax, logs_core.AggregationMeasureDistinct,
	} {
		field := "latency_ms"
		if measure == logs_core.AggregationMeasureDistinct {
			field = "user"
		}
		for _, request := range []*logs_core.AggregationRequestDTO{
			{TimeRange: timeRange, Measure: measure, MeasureField: field},
			{TimeRange: timeRange, Measure: measure, MeasureField: field, GroupField: "service", Limit: 3},
			{TimeRange: timeRange, Measure: measure, MeasureField: field, BucketMs: 600_000},
		} {
			runs.Store(0)
			want, err := inProcess.ExecuteAggregation(context.Background(), projectID, request)
			require.NoError(t, err)
			got, err := spread.ExecuteAggregation(context.Background(), projectID, request)
			require.NoError(t, err)
			requireCloseBuckets(t, want, got, 1e-9, "%s %+v", measure, request)
			require.False(t, got.Approximate)
			require.Greater(t, runs.Load(), int64(1), "%s ran as several fragments", measure)
		}
	}
}

// A percentile reads whole and exactly unless it is too big for one
// fragment; then it merges from sketches, within 1%, and says so.
func Test_Percentile_OverTheFragmentBound_MergesSketchesWithinOnePercent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	projectID := seedMeasureSegments(t, now)
	inProcess, spread, runs := spreadQueriers(t, projectID)
	from, to := now.Add(-2*time.Hour), now.Add(time.Hour)
	timeRange := &logs_core.TimeRangeDTO{From: &from, To: &to}

	for _, request := range []*logs_core.AggregationRequestDTO{
		{TimeRange: timeRange, Measure: logs_core.AggregationMeasureP50, MeasureField: "latency_ms"},
		{TimeRange: timeRange, Measure: logs_core.AggregationMeasureP95, MeasureField: "latency_ms", GroupField: "service"},
		{TimeRange: timeRange, Measure: logs_core.AggregationMeasureP99, MeasureField: "latency_ms", BucketMs: 600_000},
	} {
		want, err := inProcess.ExecuteAggregation(context.Background(), projectID, request)
		require.NoError(t, err)

		runs.Store(0)
		exact, err := spread.ExecuteAggregation(context.Background(), projectID, request)
		require.NoError(t, err)
		requireCloseBuckets(t, want, exact, 0, "under the bound %+v", request)
		require.False(t, exact.Approximate)
		require.Equal(t, int64(1), runs.Load(), "one fragment")

		query.SetFragmentMaxBytes(1)
		runs.Store(0)
		sketched, err := spread.ExecuteAggregation(context.Background(), projectID, request)
		query.SetFragmentMaxBytes(query.DefaultFragmentMaxBytes)
		require.NoError(t, err)
		require.True(t, sketched.Approximate)
		require.Greater(t, runs.Load(), int64(1))
		requireCloseBuckets(t, want, sketched, 0.0101, "sketched %+v", request)
	}
}

func requireCloseBuckets(
	t *testing.T, want, got *logs_core.AggregationResponseDTO, relative float64, format string, args ...any,
) {
	t.Helper()
	message := fmt.Sprintf(format, args...)
	require.NotEmpty(t, want.Buckets, message)
	require.Len(t, got.Buckets, len(want.Buckets), message)
	for i := range want.Buckets {
		w, g := want.Buckets[i], got.Buckets[i]
		require.Equal(t, w.GroupKey, g.GroupKey, message)
		require.Equal(t, w.Timestamp, g.Timestamp, message)
		require.NotNil(t, g.Value, message)
		require.LessOrEqual(t, math.Abs(*w.Value-*g.Value), relative*math.Abs(*w.Value)+1e-9,
			"%v vs %v: %s", *w.Value, *g.Value, message)
	}
}

// spreadQueriers are an in-process querier and one whose queries spread over
// three executors (counting the fragments they run).
func spreadQueriers(t *testing.T, projectID uuid.UUID) (*LogQuerier, *LogQuerier, *atomic.Int64) {
	t.Helper()
	inProcess, err := NewLogQuerier(WithQueryDir(filepath.Join(t.TempDir(), "query")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = inProcess.Close() })
	spread, err := NewLogQuerier(WithQueryDir(filepath.Join(t.TempDir(), "query")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = spread.Close() })
	records, err := spread.segmentRepo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	runs := &atomic.Int64{}
	var executors []query.Executor
	for attempt := 0; len(query.Assign(records, executors)) < 3; attempt++ {
		executors = nil
		for i := range 3 {
			executors = append(executors, fragmentCounter{
				query.NewLocalExecutor(fmt.Sprintf("e%d-%d", i, attempt), spread.db, nil, "", nil), runs})
		}
	}
	spread.coordinator, err = query.NewCoordinator(filepath.Join(t.TempDir(), "spread"), spread.db,
		query.NewLocalExecutor("local", spread.db, nil, "", nil), func() []query.Executor { return executors },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return inProcess, spread, runs
}

// seedMeasureSegments uploads 6 segments of 200 logs over the last 100
// minutes, each with a latency (1 to ~5000 ms, skewed), a user and a service.
func seedMeasureSegments(t *testing.T, now time.Time) uuid.UUID {
	t.Helper()
	test_utils.AcquireExclusiveGlobalQueue(t, "logs-uploaded-queue")
	ingester, err := logs_ingester.NewLogIngester(t.TempDir(), segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	projectID := uuid.New()
	for segment := range 6 {
		var batch []*logs_core.LogItem
		for i := range 200 {
			n := segment*200 + i
			batch = append(batch, &logs_core.LogItem{
				ID: uuid.New(), ProjectID: projectID, Level: logs_core.LogLevelInfo,
				Timestamp: now.Add(-time.Duration(n) * 5 * time.Second),
				Message:   fmt.Sprintf("request %d", n),
				Fields: map[string]any{
					"service":    fmt.Sprintf("svc-%d", n%5),
					"user":       fmt.Sprintf("user-%d", (n*13)%97),
					"latency_ms": math.Round(math.Exp(float64((n*7919)%1000)/1000*8.5)*100) / 100,
				},
			})
		}
		require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: batch}))
		_, err = ingester.FlushAll()
		require.NoError(t, err)
	}
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, records, 6)
	for _, record := range records {
		require.NoError(t, repo.MarkUploaded(record, "logs/"+record.ID.String()+".parquet"))
	}
	return projectID
}
