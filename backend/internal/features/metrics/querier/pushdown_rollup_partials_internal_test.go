package metrics_querier

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The hours after the rollups - segments uploaded but not cold yet, which
// rollups never cover - come from their 5-minute partials, not samples, and
// the week still answers what the engine does over every sample. Proof the
// partials answer: with the sample files of the segments inside those
// hours removed, the answers don't change.
func Test_EvaluateRangeFunction_InstantWeek_ReadsRecentHoursFromPartials_MatchesTheEngine(t *testing.T) {
	end := time.Now().UTC().Truncate(time.Minute).Add(-17*time.Second - 345*time.Millisecond)
	projectID, reference, records := seedWeekWithRecentHours(t, end)
	queriers := map[string]*MetricQuerier{
		"one process": newParityQuerier(t, nil),
		"4 executors": newParityQuerier(t, executorsN(4)),
	}
	cases := []chunkCase{
		{function: "sum_over_time", aggregation: "sum", by: []string{"job"}},
		{function: "count_over_time", aggregation: "sum", by: []string{"job"}},
		{function: "sum_over_time"},
		{function: "avg_over_time", aggregation: "avg", by: []string{"zone"}},
		{function: "min_over_time", aggregation: "min", by: []string{"job"}},
	}

	q := queriers["4 executors"]
	source, err := q.instantWeekSource(projectID, "requests_total", end)
	require.NoError(t, err)
	plan, err := q.rollupPlan(projectID, cases[0].request(week, end, end, 0), 1, 0, source, "requests_total")
	require.NoError(t, err)
	require.NotNil(t, plan)
	requireDisjoint(t, *plan, end.Add(-week).UnixMilli()+1, end.UnixMilli())
	var partialWindows []msWindow
	streams := map[string]int{}
	for _, planned := range plan.planned {
		require.True(t, planned.partial)
		for _, record := range planned.slice.Segments {
			streams[record.Stream]++
			if record.Stream == segments.MetricPartialsStream {
				partialWindows = append(partialWindows, planned.window)
			}
		}
	}
	require.Positive(t, streams["metrics_1h"], "the cold part from rollups")
	require.GreaterOrEqual(t, streams[segments.MetricPartialsStream], 24, "a day and more of recent hours from partials")

	check := func(variant string) {
		for _, shape := range cases {
			text := shape.promQL(week)
			want := instantVector(t, reference, text, end)
			require.NotEmpty(t, want, text)
			for name, q := range queriers {
				got := evaluateChunkCase(t, q, projectID, shape, week, end, end, 0)
				requireSameSamples(t, want, got, "%s, %s %s", variant, name, text)
			}
		}
	}
	check("samples present")
	removed := 0
	for _, record := range records {
		if record.Level == segments.LevelCold {
			continue
		}
		for _, window := range partialWindows {
			if record.MinTime.UnixMilli() >= window.fromMs && record.MaxTime.UnixMilli() <= window.toMs {
				require.NoError(t, os.Remove(record.Path))
				removed++
				break
			}
		}
	}
	require.Positive(t, removed)
	check("samples of the partial hours removed")
}

// The pieces after the rollups are cut at hour edges: whole covered hours,
// and the stretches between them, in time order, sharing no millisecond.
func Test_PartialHourParts_CutsAtHourEdges(t *testing.T) {
	hour := time.Hour.Milliseconds()
	base := int64(1_800_000_000_000) / hour * hour
	record := &segments.SegmentRecord{ID: uuid.New()}
	covered := map[int64]*segments.SegmentRecord{base + 2*hour: record, base + 3*hour: record, base + 5*hour: record}

	parts := partialHourParts(msWindow{base, base + 6*hour + 123}, covered)

	require.Equal(t, []msWindow{
		{base, base + hour},
		{base + hour + 1, base + 3*hour},
		{base + 3*hour + 1, base + 4*hour},
		{base + 4*hour + 1, base + 5*hour},
		{base + 5*hour + 1, base + 6*hour + 123},
	}, windowsOf(parts))
	require.Nil(t, parts[0].records)
	require.Len(t, parts[1].records, 2)
	require.Len(t, parts[3].records, 1)
	require.Nil(t, parts[4].records)
}

func windowsOf(parts []partialHoursPart) []msWindow {
	windows := make([]msWindow, 0, len(parts))
	for _, part := range parts {
		windows = append(windows, part.window)
	}
	return windows
}

// requireDisjoint: the plan's windows cover [fromMs, toMs] without sharing
// a millisecond, wherever no file had samples to read.
func requireDisjoint(t *testing.T, plan pushdownPlan, fromMs, toMs int64) {
	t.Helper()
	windows := make([]msWindow, 0, len(plan.planned))
	for _, planned := range plan.planned {
		windows = append(windows, planned.window)
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].fromMs < windows[j].fromMs })
	require.Equal(t, fromMs, windows[0].fromMs)
	require.LessOrEqual(t, windows[len(windows)-1].toMs, toMs)
	for i := 1; i < len(windows); i++ {
		require.Greater(t, windows[i].fromMs, windows[i-1].toMs, "window %d overlaps the one before", i)
	}
}

// seedWeekWithRecentHours writes requests_total series as seedRolledUpWeek
// does into 15 half-day segments: the 10 oldest cold and rolled up, the 4
// after them uploaded but not cold, the newest not uploaded; then folds
// the closed hours' partials.
func seedWeekWithRecentHours(
	t *testing.T, end time.Time,
) (uuid.UUID, *chunkReference, []*segments.SegmentRecord) {
	t.Helper()
	random := rand.New(rand.NewSource(11))
	reference := &chunkReference{}
	projectID := uuid.New()
	begin := end.Add(-week - 2*time.Hour)
	const files = 15
	batches := make([][]*metrics_core.MetricSample, files)
	for at := begin; !at.After(end); at = at.Add(5 * time.Minute) {
		for i := range 6 {
			labelSet := map[string]string{"job": []string{"api", "web"}[i%2], "instance": fmt.Sprintf("i%d", i)}
			if i%3 != 0 {
				labelSet["zone"] = []string{"a", "b"}[i%2]
			}
			sampledAt := at.Add(-time.Duration(random.Intn(4000)) * time.Millisecond)
			value := 1.0
			switch {
			case i < 3 && random.Intn(20) == 0:
				value = 0
			case i >= 3:
				value = random.Float64() * 1000
				if i == 5 && random.Intn(50) == 0 {
					value = math.NaN()
				}
			}
			reference.add(labelSet, sampledAt.UnixMilli(), value)
			file := min(int(sampledAt.Sub(begin)*files/(end.Sub(begin)+time.Millisecond)), files-1)
			batches[file] = append(batches[file], chunkSample("requests_total", labelSet, sampledAt, value))
		}
	}
	records := storeSegments(t, projectID, batches)
	markUploaded(t, records[:len(records)-1])
	cold := records[:len(records)-5]
	repo := &segments.SegmentRepository{}
	require.NoError(t, repo.SetLevel(cold, segments.LevelCold))
	compactor := newTestMetricCompactor(t)
	for range len(cold) {
		require.NoError(t, compactor.RollupColdSegments(projectID))
	}
	require.Equal(t, len(cold), countSegments(t, repo, projectID, "metrics_1h"))
	for range 8 {
		require.NoError(t, compactor.BuildPartials(projectID))
	}
	records, err := repo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	return projectID, reference, records
}

// What the Synthetics 7-day uptime and p95 read over 40 checks x 3
// locations, a run a minute, in 28 six-hour segments (23 cold and rolled
// up, 4 uploaded but not cold, the newest local), partials folded: the
// segment bytes read from samples before (the rollups' end onwards for the
// uptime; every segment of the week for the p95 in the engine) and now.
// Skipped unless OBZLY_METRICS_BENCH_SYNTHETICS is set (-run
// Benchmark_SyntheticsWeekReads -v).
func Test_Benchmark_SyntheticsWeekReads(t *testing.T) {
	if os.Getenv("OBZLY_METRICS_BENCH_SYNTHETICS") == "" {
		t.Skip("set OBZLY_METRICS_BENCH_SYNTHETICS to run")
	}
	end := time.Now().UTC().Truncate(time.Minute)
	random := rand.New(rand.NewSource(5))
	const files = 28
	batches := make([][]*metrics_core.MetricSample, files)
	for minute := range 10080 {
		at := end.Add(-week + time.Duration(minute)*time.Minute)
		file := minute * files / 10080
		for check := range 40 {
			for location := range 3 {
				labelSet := map[string]string{
					"check_id": fmt.Sprintf("check-%02d", check), "location": fmt.Sprintf("loc-%d", location),
				}
				sampledAt := at.Add(time.Duration(random.Intn(20_000)) * time.Millisecond)
				batches[file] = append(batches[file], chunkSample("synthetics_up", labelSet, sampledAt, 1))
				duration := map[string]string{
					"check_id": labelSet["check_id"], "location": labelSet["location"], "phase": "total",
				}
				batches[file] = append(batches[file],
					chunkSample("synthetics_duration_seconds", duration, sampledAt, random.ExpFloat64()))
			}
		}
	}
	projectID := uuid.New()
	records := storeSegments(t, projectID, batches)
	markUploaded(t, records[:len(records)-1])
	repo := &segments.SegmentRepository{}
	require.NoError(t, repo.SetLevel(records[:len(records)-5], segments.LevelCold))
	compactor := newTestMetricCompactor(t)
	for range files {
		require.NoError(t, compactor.RollupColdSegments(projectID))
	}
	for range 8 {
		require.NoError(t, compactor.BuildPartials(projectID))
	}
	q := newParityQuerier(t, executorsN(4))
	kib := func(records []*segments.SegmentRecord, fromMs, toMs int64) (int64, int) {
		var bytes int64
		count := 0
		for _, record := range records {
			if record.MaxTime.UnixMilli() >= fromMs && record.MinTime.UnixMilli() <= toMs {
				bytes += record.SizeBytes
				count++
			}
		}
		return bytes / 1024, count
	}
	reads := func(plan *pushdownPlan) map[string]int64 {
		byStream := map[string]int64{}
		for _, planned := range plan.planned {
			for _, record := range planned.slice.Segments {
				byStream[record.Stream] += record.SizeBytes / 1024
			}
		}
		return byStream
	}

	at := time.Now().UTC()
	uptime := chunkCase{function: "sum_over_time", aggregation: "sum", by: []string{"check_id"},
		metric: "synthetics_up"}
	source, err := q.instantWeekSource(projectID, "synthetics_up", at)
	require.NoError(t, err)
	plan, err := q.rollupPlan(projectID, uptime.request(week, at, at, 0), 1, 0, source, "synthetics_up")
	require.NoError(t, err)
	rollupEnd := int64(0)
	for _, planned := range plan.planned {
		for _, record := range planned.slice.Segments {
			if record.Stream == "metrics_1h" {
				rollupEnd = planned.window.toMs
			}
		}
	}
	beforeKiB, beforeFiles := kib(source.records, rollupEnd+1, at.UnixMilli())
	t.Logf("uptime: before, samples after the rollups: %d KiB in %d segments; now: %v KiB by stream",
		beforeKiB, beforeFiles, reads(plan))
	started := time.Now()
	for range 5 {
		_, ok, err := q.EvaluateRangeFunction(context.Background(), projectID, uptime.request(week, at, at, 0))
		require.NoError(t, err)
		require.True(t, ok)
	}
	t.Logf("uptime sum half, 4 executors: %s a query", (time.Since(started) / 5).Round(time.Millisecond))

	step := int64(300_000)
	first := (at.UnixMilli()-week.Milliseconds())/step*step + step
	p95 := &metrics_core.RangeFunctionRequestDTO{
		Matchers: []metrics_core.MatcherDTO{
			{Name: "__name__", Type: metrics_core.MatchEqual, Value: "synthetics_duration_seconds"},
			{Name: "phase", Type: metrics_core.MatchEqual, Value: "total"},
		},
		Function: "max_over_time", RangeMs: step, Aggregation: "max", By: []string{"check_id", "location"},
		StartMs: first, EndMs: at.UnixMilli(), StepMs: step,
	}
	lastStep := (p95.EndMs - p95.StartMs) / step
	durations, err := q.instantWeekSource(projectID, "synthetics_duration_seconds", at)
	require.NoError(t, err)
	partials, err := q.partialsPlan(projectID, p95, step, lastStep, durations, "synthetics_duration_seconds")
	require.NoError(t, err)
	require.NotNil(t, partials)
	allKiB, allFiles := kib(durations.records, at.Add(-week).UnixMilli(), at.UnixMilli())
	t.Logf("p95 inner (5-minute max per location): engine read %d KiB in %d segments; now: %v KiB by stream",
		allKiB, allFiles, reads(partials))
}
