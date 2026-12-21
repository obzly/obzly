package metrics_querier

import (
	"fmt"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// rollupFunctions are the range functions a rollup's per-bucket count, sum
// and min answer exactly. Not max (a bucket's max is NaN when any sample
// is, where the function skips NaN) nor rate/increase (resets inside a
// bucket are lost).
var rollupFunctions = map[string]bool{
	"sum_over_time": true, "count_over_time": true, "avg_over_time": true, "min_over_time": true,
}

// minRollupBuckets: a window reads a rollup only when it spans this many of
// its buckets; shorter ones gain little over the raw samples.
const minRollupBuckets = 12

// pushdownRollupSQL is one partial (the columns of pushdownFragmentSQL) per
// series from rollup buckets: counts and sums add, the earliest first and
// latest last sample win. Duplicate timestamps can't be seen in buckets, so
// dup is false. %[1]d: the step's time; %[2]s: WHERE clause.
const pushdownRollupSQL = `SELECT labels, %[1]d::BIGINT AS t, sum("count")::BIGINT AS n,
	epoch_ms(min(first_ts)) AS first_t, arg_min(first_value, first_ts) AS first_v,
	epoch_ms(max(last_ts)) AS last_t, arg_max(last_value, last_ts) AS last_v,
	0::DOUBLE AS resets, sum("sum") AS sum, min(min_value) AS min,
	max(CASE WHEN isnan(max_value) THEN NULL ELSE max_value END) AS max, false AS dup,
	NULL::BIGINT AS stale_t
FROM ` + query.SourcePlaceholder + ` WHERE %[2]s GROUP BY labels`

// rollupWindowStream is the coarsest rollup whose buckets fit
// minRollupBuckets times in rangeMs ("" for none).
func rollupWindowStream(rangeMs int64) (string, int64) {
	for _, stream := range []string{"metrics_1h", "metrics_5m"} {
		width := segments.RollupStreams[stream].Milliseconds()
		if rangeMs >= minRollupBuckets*width {
			return stream, width
		}
	}
	return "", 0
}

// rollupPlan answers a one-step request over a long window (the Synthetics
// 7-day uptime) from pre-aggregated data where it can: the whole buckets
// inside the window that the cold segments' rollups cover, then the whole
// hours after them whose 5-minute partials are current (the newest 6 to 30
// hours are never rolled up: they aren't cold yet), and only the rest -
// under a bucket at the start, hours not folded yet or changed since, the
// newest samples - from samples. Read raw, a week is every sample of every
// segment, which on executors with a cold cache (after a deploy) took
// ~30 s. All parts are partials the coordinator merges
// (pushdownMergeSQL); they never share a millisecond. nil when there is no
// such plan: more steps, another function, too short a window, or neither
// rollups nor partials to read.
func (q *MetricQuerier) rollupPlan(
	projectID uuid.UUID,
	request *metrics_core.RangeFunctionRequestDTO,
	stepMs, lastStep int64,
	source sampleSource,
	name string,
) (*pushdownPlan, error) {
	if lastStep != 0 || !rollupFunctions[request.Function] {
		return nil, nil
	}
	stream, width := rollupWindowStream(request.RangeMs)
	if stream == "" {
		return nil, nil
	}
	recent, known := recentBoundary(source)
	if !known {
		return nil, nil
	}
	fromMs, toMs := request.StartMs-request.RangeMs+1, request.StartMs
	rollups, err := q.segmentRepo.PlanSegments(projectID, stream,
		time.UnixMilli(fromMs).UTC(), time.UnixMilli(toMs).UTC(), segments.PruningHints{MetricNames: []string{name}})
	if err != nil {
		return nil, fmt.Errorf("failed to list rollup segments for project: %w", err)
	}
	firstBucket, endBucket := rollupSpan(source, rollups, fromMs, min(toMs+1, recent), width)
	rolledUp := endBucket-firstBucket >= 2*width
	restFrom := fromMs
	if rolledUp {
		restFrom = endBucket
	}
	var hours map[int64]*segments.SegmentRecord
	if restFrom <= toMs {
		if hours, err = q.currentPartialHours(projectID, source, name, msWindow{restFrom, toMs}); err != nil {
			return nil, err
		}
	}
	if !rolledUp && len(hours) == 0 {
		return nil, nil
	}

	builder := planBuilder{q: q, projectID: projectID, request: request, source: source, stepMs: stepMs}
	plan := &pushdownPlan{}
	if rolledUp {
		if firstBucket > fromMs {
			if err := builder.add(plan, msWindow{fromMs, firstBucket - 1}, 0, 0, true); err != nil {
				return nil, err
			}
		}
		err = q.addRollupSlice(plan, projectID, request, source, rollups, msWindow{firstBucket, endBucket - 1})
		if err != nil {
			return nil, err
		}
		if endBucket > toMs {
			return plan, nil
		}
	}
	executors := int64(max(q.coordinator.RemoteExecutors(), 1))
	for _, part := range partialHourParts(msWindow{restFrom, toMs}, hours) {
		if part.records != nil {
			if err := q.addPartialHoursSlices(plan, projectID, request, stepMs, part, executors); err != nil {
				return nil, err
			}
			continue
		}
		if err := builder.addSamples(plan, part.window, recent, executors); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// partialHoursPart is a stretch of a rollup plan's window after the
// rollups: whole hours answered by their partials (records), or samples
// (records nil).
type partialHoursPart struct {
	window  msWindow
	records []*segments.SegmentRecord
}

// currentPartialHours maps the end of every hour wholly inside window to
// its 5-minute partials, for the hours whose partials are current
// (currentPeriods).
func (q *MetricQuerier) currentPartialHours(
	projectID uuid.UUID, source sampleSource, name string, window msWindow,
) (map[int64]*segments.SegmentRecord, error) {
	period := segments.MetricPartialsPeriod.Milliseconds()
	firstEnd := segments.MetricPartialsPeriodEnd(window.fromMs)
	if firstEnd-period+1 < window.fromMs {
		firstEnd += period
	}
	lastEnd := segments.MetricPartialsPeriodEnd(window.toMs)
	if lastEnd > window.toMs {
		lastEnd -= period
	}
	if lastEnd < firstEnd {
		return nil, nil
	}
	spanFrom, spanTo := time.UnixMilli(firstEnd-period+1).UTC(), time.UnixMilli(lastEnd).UTC()
	hints := segments.PruningHints{MetricNames: []string{name}}
	partials, err := q.segmentRepo.PlanSegments(projectID, segments.MetricPartialsStream, spanFrom, spanTo, hints)
	if err != nil {
		return nil, fmt.Errorf("failed to list metric partials for project: %w", err)
	}
	if len(partials) == 0 {
		return nil, nil
	}
	// Every segment of those hours, not only of the source: an hour's
	// partials are current only if none of its segments is missing from them.
	records, err := q.segmentRepo.PlanSegments(projectID, "metrics", spanFrom, spanTo, hints)
	if err != nil {
		return nil, fmt.Errorf("failed to list segments for project: %w", err)
	}
	covered := currentPeriods(partials, records, source.tail)
	for end := range covered {
		if end < firstEnd || end > lastEnd {
			delete(covered, end)
		}
	}
	return covered, nil
}

// partialHourParts cuts window into runs of consecutive covered hours and
// the stretches between them, in time order.
func partialHourParts(window msWindow, covered map[int64]*segments.SegmentRecord) []partialHoursPart {
	if len(covered) == 0 {
		return []partialHoursPart{{window: window}}
	}
	period := segments.MetricPartialsPeriod.Milliseconds()
	var parts []partialHoursPart
	add := func(fromMs, toMs int64, record *segments.SegmentRecord) {
		if n := len(parts); n > 0 && parts[n-1].window.toMs+1 == fromMs &&
			(parts[n-1].records == nil) == (record == nil) {
			parts[n-1].window.toMs = toMs
			if record != nil {
				parts[n-1].records = append(parts[n-1].records, record)
			}
			return
		}
		part := partialHoursPart{window: msWindow{fromMs, toMs}}
		if record != nil {
			part.records = []*segments.SegmentRecord{record}
		}
		parts = append(parts, part)
	}
	for end := segments.MetricPartialsPeriodEnd(window.fromMs); end-period < window.toMs; end += period {
		if record := covered[end]; record != nil {
			add(end-period+1, end, record)
			continue
		}
		add(max(window.fromMs, end-period+1), min(window.toMs, end), nil)
	}
	return parts
}

// addPartialHoursSlices plans part's hours from their partial buckets, as
// partials, over up to executors slices of whole hours.
func (q *MetricQuerier) addPartialHoursSlices(
	plan *pushdownPlan,
	projectID uuid.UUID,
	request *metrics_core.RangeFunctionRequestDTO,
	stepMs int64,
	part partialHoursPart,
	executors int64,
) error {
	clause, matcherArgs, err := matcherSQL(request.Matchers)
	if err != nil {
		return err
	}
	where := "project_id = ? AND timestamp >= ? AND timestamp <= ?"
	if clause != "" {
		where += " AND " + clause
	}
	width := segments.MetricPartialsWidth.Milliseconds()
	fragmentSQL := fmt.Sprintf(pushdownPartialsSQL, where, request.StartMs, stepMs, 0, request.RangeMs-width, 0)
	period := segments.MetricPartialsPeriod.Milliseconds()
	hours := int64(len(part.records))
	slices := min(executors, hours)
	for i := range slices {
		first, last := hours*i/slices, hours*(i+1)/slices-1
		window := msWindow{part.window.fromMs + first*period, part.window.fromMs + (last+1)*period - 1}
		from, to := time.UnixMilli(window.fromMs).UTC(), time.UnixMilli(window.toMs).UTC()
		plan.planned = append(plan.planned, plannedSlice{
			slice: query.Slice{
				Segments: part.records[first : last+1],
				SQL:      fragmentSQL,
				Args:     append([]any{projectID.String(), from, to}, matcherArgs...),
			},
			window:  window,
			partial: true,
		})
	}
	return nil
}

// addSamples plans window from samples as partials: cut in time over the
// executors before recent, in process from it. Nothing when no file holds
// samples there.
func (b planBuilder) addSamples(plan *pushdownPlan, window msWindow, recent, executors int64) error {
	if _, _, files := filesSpan(b.source, window.fromMs, window.toMs); files == 0 {
		return nil
	}
	var windows []msWindow
	if recent > window.fromMs && recent <= window.toMs {
		windows = append(timeChunks(window.fromMs, recent-1, executors, b.source), msWindow{recent, window.toMs})
	} else {
		windows = timeChunks(window.fromMs, window.toMs, executors, b.source)
	}
	for _, chunk := range windows {
		if err := b.add(plan, chunk, 0, 0, true); err != nil {
			return err
		}
	}
	return nil
}

// rollupSpan is the buckets [first, end) the rollups can answer inside
// [fromMs, limitMs): whole buckets only, and none holding samples of a
// segment without a rollup (not rolled up yet, or replaced by compaction
// since) - those and everything after come from samples. Each segment's
// rollup is read once, so an extra copy of one can't count twice.
func rollupSpan(source sampleSource, rollups []*segments.SegmentRecord, fromMs, limitMs, width int64) (int64, int64) {
	first := (fromMs + width - 1) / width * width
	end := limitMs / width * width
	rolled := map[string]bool{}
	for _, rollup := range rollups {
		if rollup.Stats != nil && rollup.Stats.Source != "" {
			rolled[rollup.Stats.Source] = true
		}
	}
	for _, record := range source.records {
		if rolled[record.ID.String()] || record.MaxTime.UnixMilli() < first {
			continue
		}
		end = min(end, record.MinTime.UnixMilli()/width*width)
	}
	return first, end
}

// addRollupSlice plans one partial over the buckets in window, from one
// rollup per planned segment (a rollup whose segment compaction replaced
// would count its samples twice).
func (q *MetricQuerier) addRollupSlice(
	plan *pushdownPlan,
	projectID uuid.UUID,
	request *metrics_core.RangeFunctionRequestDTO,
	source sampleSource,
	rollups []*segments.SegmentRecord,
	window msWindow,
) error {
	clause, args, err := matcherSQL(request.Matchers)
	if err != nil {
		return err
	}
	where := "project_id = ? AND epoch_ms(bucket) >= ? AND epoch_ms(bucket) <= ?"
	if clause != "" {
		where += " AND " + clause
	}
	slice := query.Slice{
		SQL:  fmt.Sprintf(pushdownRollupSQL, request.StartMs, where),
		Args: append([]any{projectID.String(), window.fromMs, window.toMs}, args...),
	}
	from, to := time.UnixMilli(window.fromMs).UTC(), time.UnixMilli(window.toMs).UTC()
	planned := make(map[string]bool, len(source.records))
	for _, record := range source.records {
		planned[record.ID.String()] = true
	}
	seen := map[string]bool{}
	for _, rollup := range rollups {
		if rollup.Stats == nil || !planned[rollup.Stats.Source] || seen[rollup.Stats.Source] ||
			rollup.MaxTime.Before(from) || rollup.MinTime.After(to) {
			continue
		}
		seen[rollup.Stats.Source] = true
		slice.Segments = append(slice.Segments, rollup)
	}
	if len(slice.Segments) > 0 {
		plan.planned = append(plan.planned, plannedSlice{slice: slice, window: window, partial: true})
	}
	return nil
}
