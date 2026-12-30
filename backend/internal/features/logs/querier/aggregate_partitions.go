package logs_querier

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/query/partcache"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// Aggregations whose partitions merge (counts, sums, minimums, maximums and
// averages) are computed per time partition so finished partitions come from
// the partition cache. Partitions lie on a fixed epoch grid; a bucket split
// across two is merged back. One without buckets (a stat, a top N) reads
// hourly partitions and merges them into one value per group.
const (
	aggregationPartition = time.Hour
	// maxCachedPartitionRows: a partition grouped by a high-cardinality
	// field isn't worth Valkey memory.
	maxCachedPartitionRows = 20_000
	// maxAggregationPartitions: past it a bucketed aggregation runs as one
	// unpartitioned query. Each partition is a cache key and an OR clause;
	// a range open from 1970 made about 2M of them and stalled Valkey.
	maxAggregationPartitions = 2000
	// maxFutureSkew: how far ahead of now receiving accepts a timestamp.
	maxFutureSkew = 5 * time.Minute
)

// WithPartitionCache caches time-bucketed aggregations per partition.
func WithPartitionCache(cache *partcache.Cache) QuerierOption {
	return func(q *LogQuerier) {
		q.partitionCache = cache
	}
}

type aggregationPart struct {
	id         int64
	start, end time.Time
}

// partitionMerges is how a measure's partition values merge: an average
// keeps its sum (and the count) and divides at the end. A distinct count or
// a percentile doesn't merge and is never partitioned.
var partitionMerges = map[logs_core.AggregationMeasure]string{
	logs_core.AggregationMeasureSum: "sum",
	logs_core.AggregationMeasureAvg: "sum",
	logs_core.AggregationMeasureMin: "min",
	logs_core.AggregationMeasureMax: "max",
}

// partitionCount is one (bucket, group) count within a partition, and for a
// measure its value (Count is then how many values it has).
type partitionCount struct {
	Bucket int64   `json:"b"` // unix ms
	Group  string  `json:"g,omitempty"`
	Count  int64   `json:"c"`
	Value  float64 `json:"v,omitempty"`
}

// partitionKey is a (bucket, group) across partitions.
type partitionKey struct {
	bucket int64
	group  string
}

// partitionTotal is a partitionKey's merged count and value.
type partitionTotal struct {
	count int64
	value float64
	seen  bool
}

// partitionable reports whether measure's partitions merge.
func partitionable(measure logs_core.AggregationMeasure) bool {
	_, merges := partitionMerges[measure]
	return measure.IsCount() || merges
}

// aggregateByPartition answers a bucketed aggregation from cached partitions
// plus one query for the rest (partial, too recent, or missed). With emit a
// count's rest is read in growing groups of partitions, newest first; another
// measure is emitted once, as the browser sums what it is sent.
func (q *LogQuerier) aggregateByPartition(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	from, to time.Time,
	tail []segments.ResolvedFile,
	complete bool,
	ordered []*segments.SegmentRecord,
	whereClause string,
	whereArgs []any,
	plan aggregationPlan,
	limit int,
	emit logs_core.AggregationEmitter,
) (*logs_core.AggregationResponseDTO, error) {
	progressive := emit
	if !request.Measure.IsCount() {
		progressive = nil
	}
	totals, err := q.partitionTotals(ctx, projectID, request, from, to, tail, complete, ordered, whereClause,
		whereArgs, plan, limit, progressive)
	if err != nil {
		return nil, err
	}
	buckets := mergedBuckets(totals, request.GroupField != "", request.Measure, limit)
	if emit != nil && progressive == nil && len(buckets) > 0 {
		if err := emit(buckets); err != nil {
			return nil, err
		}
	}
	return &logs_core.AggregationResponseDTO{Buckets: buckets}, nil
}

// aggregateWholeByPartition answers an aggregation without buckets (a stat,
// a top N) from hourly partitions merged into one value per group, so its
// finished hours come from the partition cache too.
func (q *LogQuerier) aggregateWholeByPartition(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	from, to time.Time,
	tail []segments.ResolvedFile,
	complete bool,
	ordered []*segments.SegmentRecord,
	whereClause string,
	whereArgs []any,
	builder *whereBuilder,
	limit int,
	emit logs_core.AggregationEmitter,
) (*logs_core.AggregationResponseDTO, error) {
	hourly := *request
	hourly.BucketMs = aggregationPartition.Milliseconds()
	totals, err := q.partitionTotals(ctx, projectID, &hourly, from, to, tail, complete, ordered, whereClause,
		whereArgs, partitionPlan(&hourly, builder), math.MaxInt, nil)
	if err != nil {
		return nil, err
	}
	byGroup := map[partitionKey]*partitionTotal{}
	for key, total := range totals {
		whole := partitionKey{group: key.group}
		if byGroup[whole] == nil {
			byGroup[whole] = &partitionTotal{}
		}
		byGroup[whole].merge(request.Measure, *total)
	}
	buckets := wholeBuckets(byGroup, request.GroupField != "", request.Measure, limit)
	if emit != nil && len(buckets) > 0 {
		if err := emit(buckets); err != nil {
			return nil, err
		}
	}
	return &logs_core.AggregationResponseDTO{Buckets: buckets}, nil
}

// partitionTotals merges the aggregation's partitions, cached or computed,
// by (bucket, group). With emit each group of partitions read is emitted.
// Without complete (rows may be missing: segments.AppendTailNoting) nothing is
// cached: dashboards read the same partitions for hours.
func (q *LogQuerier) partitionTotals(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	from, to time.Time,
	tail []segments.ResolvedFile,
	complete bool,
	ordered []*segments.SegmentRecord,
	whereClause string,
	whereArgs []any,
	plan aggregationPlan,
	limit int,
	emit logs_core.AggregationEmitter,
) (map[partitionKey]*partitionTotal, error) {
	size := max(aggregationPartition, time.Duration(request.BucketMs)*time.Millisecond)
	grouped := request.GroupField != ""
	now := time.Now().UTC()
	if read := segments.TailReadOf(ctx); read != nil {
		now = read.At // rows accepted since may be missing
	}
	keyBase := partitionKeyBase(projectID, q.stream, request, size)

	var cacheable []aggregationPart
	var toCompute []aggregationPart
	gridFrom, gridTo := dataSpan(from, to, tail, ordered, now)
	for _, part := range partitionGrid(gridFrom, gridTo, size) {
		whole := !part.start.Before(from) && !part.end.After(to)
		if whole && q.partitionCache != nil && q.partitionCache.Cacheable(part.end, now) {
			cacheable = append(cacheable, part)
		} else {
			toCompute = append(toCompute, part)
		}
	}
	keys := make([]string, len(cacheable))
	for i, part := range cacheable {
		keys[i] = keyBase + strconv.FormatInt(part.id, 10)
	}
	cached := q.partitionCache.Get(ctx, keys)

	measure := request.Measure
	totals := map[partitionKey]*partitionTotal{}
	add := func(into map[partitionKey]*partitionTotal, counts []partitionCount) {
		for _, count := range counts {
			key := partitionKey{bucket: count.Bucket, group: count.Group}
			if into[key] == nil {
				into[key] = &partitionTotal{}
			}
			into[key].merge(measure, partitionTotal{count: count.Count, value: count.Value, seen: true})
		}
	}
	var missing []aggregationPart
	for i, part := range cacheable {
		var counts []partitionCount
		if raw, ok := cached[keys[i]]; ok && json.Unmarshal(raw, &counts) == nil {
			add(totals, counts)
			continue
		}
		missing = append(missing, part)
	}
	toCompute = append(toCompute, missing...)
	if emit != nil && len(totals) > 0 {
		if err := emit(mergedBuckets(totals, grouped, measure, limit)); err != nil {
			return nil, err
		}
	}

	isMissing := make(map[int64]bool, len(missing))
	for _, part := range missing {
		isMissing[part.id] = true
	}
	groups := [][]aggregationPart{toCompute}
	if emit != nil {
		groups = newestFirstGroups(toCompute)
	}
	for _, group := range groups {
		if len(group) == 0 {
			continue
		}
		computed, err := q.computePartitions(ctx, projectID, request, from, to, tail, ordered, whereClause,
			whereArgs, plan, size, group)
		if err != nil {
			return nil, err
		}
		groupTotals := map[partitionKey]*partitionTotal{}
		for _, counts := range computed {
			add(totals, counts)
			add(groupTotals, counts)
		}
		for _, part := range group {
			if !complete || !isMissing[part.id] {
				continue
			}
			counts := computed[part.id]
			if len(counts) > maxCachedPartitionRows {
				continue
			}
			if counts == nil {
				counts = []partitionCount{}
			}
			if raw, err := json.Marshal(counts); err == nil {
				q.partitionCache.Put(ctx, keyBase+strconv.FormatInt(part.id, 10), raw,
					segments.CacheTTL(to, now, q.partitionCache.TTL()))
			}
		}
		if emit != nil && len(groupTotals) > 0 {
			if err := emit(mergedBuckets(groupTotals, grouped, measure, limit)); err != nil {
				return nil, err
			}
		}
	}

	return totals, nil
}

// partitionPlan is the aggregation's plan as partitions read it: a measure
// keeps how many values it merged (cnt) beside its partial value (val).
func partitionPlan(request *logs_core.AggregationRequestDTO, builder *whereBuilder) aggregationPlan {
	if request.Measure.IsCount() {
		return buildAggregationPlan(request, builder)
	}
	merge := partitionMerges[request.Measure]
	// requiredValue already keeps only lines with a value, so count(*) counts values.
	plan := buildAggregationPlanCounting(request, builder, "count(*)")
	value, args := builder.numericExpression(request.MeasureField)
	plan.selectClause += ", CAST(" + merge + "(" + value + ") AS DOUBLE) AS val"
	plan.selectArgs = append(plan.selectArgs, args...)
	plan.mergeClause += ", " + merge + "(val) AS val"
	return plan
}

// merge adds other's count and value to t as measure merges them.
func (t *partitionTotal) merge(measure logs_core.AggregationMeasure, other partitionTotal) {
	if !other.seen {
		return
	}
	switch {
	case !t.seen:
		t.value = other.value
	case measure == logs_core.AggregationMeasureMin:
		t.value = math.Min(t.value, other.value)
	case measure == logs_core.AggregationMeasureMax:
		t.value = math.Max(t.value, other.value)
	default:
		t.value += other.value
	}
	t.count += other.count
	t.seen = true
}

// bucket is t as a response bucket: a measure's value (an average divided
// out) with Count rounded from it, as the unpartitioned plan scans it.
func (t partitionTotal) bucket(measure logs_core.AggregationMeasure) logs_core.AggregationBucketDTO {
	if measure.IsCount() {
		return logs_core.AggregationBucketDTO{Count: t.count}
	}
	value := t.value
	if measure == logs_core.AggregationMeasureAvg {
		value /= float64(t.count)
	}
	return logs_core.AggregationBucketDTO{Count: int64(math.Round(value)), Value: &value}
}

// wholeBuckets orders merged groups as the unpartitioned plan does (highest
// value first, ties by group) and applies limit. Without a group it is one
// bucket, zero when nothing matched.
func wholeBuckets(
	totals map[partitionKey]*partitionTotal, grouped bool, measure logs_core.AggregationMeasure, limit int,
) []logs_core.AggregationBucketDTO {
	if !grouped {
		total := totals[partitionKey{}]
		if total == nil {
			return []logs_core.AggregationBucketDTO{{}}
		}
		return []logs_core.AggregationBucketDTO{total.bucket(measure)}
	}
	buckets := make([]logs_core.AggregationBucketDTO, 0, len(totals))
	for key, total := range totals {
		bucket := total.bucket(measure)
		bucket.GroupKey = key.group
		buckets = append(buckets, bucket)
	}
	sort.Slice(buckets, func(i, j int) bool {
		a, b := bucketValue(buckets[i]), bucketValue(buckets[j])
		if a != b {
			return a > b
		}
		return buckets[i].GroupKey < buckets[j].GroupKey
	})
	return buckets[:min(len(buckets), limit)]
}

func bucketValue(bucket logs_core.AggregationBucketDTO) float64 {
	if bucket.Value != nil {
		return *bucket.Value
	}
	return float64(bucket.Count)
}

// computePartitions runs the aggregation over parts only, returning each
// part's counts by part id - from per-minute counts where they can answer
// (aggregate_rollups.go), else from the raw logs.
func (q *LogQuerier) computePartitions(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	from, to time.Time,
	tail []segments.ResolvedFile,
	ordered []*segments.SegmentRecord,
	whereClause string,
	whereArgs []any,
	plan aggregationPlan,
	size time.Duration,
	parts []aggregationPart,
) (map[int64][]partitionCount, error) {
	ranges := make([]timeRange, 0, len(parts))
	for _, part := range parts {
		end := minTime(part.end, to)
		ranges = append(ranges, timeRange{start: maxTime(part.start, from), end: end, includeEnd: end.Equal(to)})
	}
	if q.rollupsApply(request) {
		return q.computeWithRollups(ctx, projectID, request, from, to, tail, ordered, whereClause, whereArgs, plan,
			size, ranges)
	}
	return q.queryRanges(ctx, q.stream, request.GroupField != "", !request.Measure.IsCount(), tail, ordered,
		whereClause, whereArgs, plan, size, ranges, request.ScanBudget, requiredSkips(request.Query))
}

// timeRange is [start, end), or [start, end] when includeEnd.
type timeRange struct {
	start, end time.Time
	includeEnd bool
}

// queryRanges runs plan over the rows of stream's records (and tail) that
// fall in ranges, returning each part's counts (and values, when measured)
// by part id.
func (q *LogQuerier) queryRanges(
	ctx context.Context,
	stream string,
	grouped bool,
	measured bool,
	tail []segments.ResolvedFile,
	ordered []*segments.SegmentRecord,
	whereClause string,
	whereArgs []any,
	plan aggregationPlan,
	size time.Duration,
	ranges []timeRange,
	scanBudget int64,
	skips segmentSkips,
) (map[int64][]partitionCount, error) {
	result := map[int64][]partitionCount{}
	var clauses []string
	var rangeArgs []any
	var inRanges []*segments.SegmentRecord
	seen := map[*segments.SegmentRecord]bool{}
	for _, r := range mergeRanges(ranges) {
		clauses = append(clauses, "(timestamp >= ? AND timestamp "+ternary(r.includeEnd, "<=", "<")+" ?)")
		rangeArgs = append(rangeArgs, r.start, r.end)
		for _, record := range overlapping(ordered, searchWindow{From: r.start, To: r.end, IncludeTo: r.includeEnd}) {
			if !seen[record] {
				seen[record] = true
				inRanges = append(inRanges, record)
			}
		}
	}
	if len(clauses) == 0 || (len(inRanges) == 0 && len(tail) == 0) {
		return result, nil
	}
	where := whereClause + " AND (" + strings.Join(clauses, " OR ") + ")"
	args := append(append([]any{}, whereArgs...), rangeArgs...)
	// Fragments keep the part next to each bucket; the merge sums per part.
	partSelect := "floor(epoch(timestamp) / ?)::BIGINT AS part_id, " + plan.selectClause
	selectArgs := append([]any{size.Seconds()}, plan.selectArgs...)
	groupBy := plan.groupClause + ", part_id"
	fromWhere := " FROM " + query.SourcePlaceholder + " WHERE " + where + groupBy

	err := q.coordinator.Query(ctx, query.Request{
		Stream:       stream,
		Segments:     inRanges,
		LocalFiles:   tail,
		FragmentSQL:  "SELECT " + partSelect + fromWhere,
		FragmentArgs: append(append([]any{}, selectArgs...), args...),
		FinalSQL:     "SELECT part_id, " + plan.mergeClause + " FROM " + query.ResultsPlaceholder + groupBy,
		SingleSQL:    "SELECT " + partSelect + fromWhere,
		SingleArgs:   append(append([]any{}, selectArgs...), args...),
		ScanBudget:   scanBudget,
		Tokens:       skips.tokens,
		TraceIDs:     skips.traceIDs,
	}, func(rows *sql.Rows) error {
		for rows.Next() {
			var partID int64
			var bucket time.Time
			var count partitionCount
			dest := []any{&partID, &bucket}
			if grouped {
				dest = append(dest, &count.Group)
			}
			dest = append(dest, &count.Count)
			var value sql.NullFloat64
			if measured {
				dest = append(dest, &value)
			}
			if err := rows.Scan(dest...); err != nil {
				return fmt.Errorf("failed to scan aggregation row: %w", err)
			}
			count.Bucket = bucket.UnixMilli()
			count.Value = value.Float64
			result[partID] = append(result[partID], count)
			q.mergedRows.Add(1)
		}
		return nil
	})
	if errors.Is(err, query.ErrNoData) {
		return result, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to execute aggregation query: %w", err)
	}
	return result, nil
}

// newestFirstGroups splits parts into groups read one after another:
// the newest partition alone, then 4, 16, ... - the first counts come
// fast, and a long range still takes few rounds.
func newestFirstGroups(parts []aggregationPart) [][]aggregationPart {
	sorted := append([]aggregationPart{}, parts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].id > sorted[j].id })
	var groups [][]aggregationPart
	for size := 1; len(sorted) > 0; size *= searchWindowGrowth {
		n := min(size, len(sorted))
		groups = append(groups, sorted[:n])
		sorted = sorted[n:]
	}
	return groups
}

// partitionedAggregationFits reports whether a bucketed aggregation over
// [from, to] stays within maxAggregationPartitions partitions.
func partitionedAggregationFits(
	request *logs_core.AggregationRequestDTO,
	from, to time.Time,
	tail []segments.ResolvedFile,
	ordered []*segments.SegmentRecord,
) bool {
	size := max(aggregationPartition, time.Duration(request.BucketMs)*time.Millisecond)
	gridFrom, gridTo := dataSpan(from, to, tail, ordered, time.Now().UTC())
	step := int64(size / time.Second)
	return floorDiv(gridTo.Unix(), step)-floorDiv(gridFrom.Unix(), step)+1 <= maxAggregationPartitions
}

// dataSpan narrows [from, to] to where planned rows can be: from the oldest
// segment to the newest one's end or a little past now. Pending tail rows
// have no known span, so with any the range is kept as asked.
func dataSpan(
	from, to time.Time, tail []segments.ResolvedFile, ordered []*segments.SegmentRecord, now time.Time,
) (time.Time, time.Time) {
	if len(tail) > 0 || len(ordered) == 0 {
		return from, to
	}
	oldest, newest := ordered[0].MinTime, ordered[0].MaxTime
	for _, record := range ordered[1:] {
		oldest, newest = minTime(oldest, record.MinTime), maxTime(newest, record.MaxTime)
	}
	from = maxTime(from, oldest)
	to = minTime(to, maxTime(newest, now.Add(maxFutureSkew)))
	if to.Before(from) {
		to = from
	}
	return from, to
}

// mergeRanges sorts ranges and joins touching or overlapping ones, so
// adjacent partitions cost one predicate instead of one each.
func mergeRanges(ranges []timeRange) []timeRange {
	sorted := append([]timeRange{}, ranges...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start.Before(sorted[j].start) })
	merged := make([]timeRange, 0, len(sorted))
	for _, r := range sorted {
		if n := len(merged); n > 0 && !r.start.After(merged[n-1].end) {
			last := &merged[n-1]
			switch {
			case r.end.After(last.end):
				last.end, last.includeEnd = r.end, r.includeEnd
			case r.end.Equal(last.end):
				last.includeEnd = last.includeEnd || r.includeEnd
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

// partitionGrid is the grid partitions of size that [from, to] touches.
func partitionGrid(from, to time.Time, size time.Duration) []aggregationPart {
	step := int64(size / time.Second)
	first, last := floorDiv(from.Unix(), step), floorDiv(to.Unix(), step)
	parts := make([]aggregationPart, 0, last-first+1)
	for id := first; id <= last; id++ {
		parts = append(parts, aggregationPart{
			id:    id,
			start: time.Unix(id*step, 0).UTC(),
			end:   time.Unix((id+1)*step, 0).UTC(),
		})
	}
	return parts
}

// partitionKeyBase identifies an aggregation (everything but the part).
func partitionKeyBase(
	projectID uuid.UUID,
	stream string,
	request *logs_core.AggregationRequestDTO,
	size time.Duration,
) string {
	queryJSON, _ := json.Marshal(request.Query)
	identity := fmt.Sprintf("%s|%s|%s|%d|%d|%s", stream, queryJSON, request.GroupField,
		request.BucketMs, int64(size/time.Second), request.GroupBands)
	// Only a measure adds to the key, so counts cached before measures were keep their keys.
	if !request.Measure.IsCount() {
		identity += "|" + string(request.Measure) + "|" + request.MeasureField
	}
	sum := sha256.Sum256([]byte(identity))
	return "logs:" + projectID.String() + ":" + hex.EncodeToString(sum[:16]) + ":"
}

// mergedBuckets orders the merged partitions as the plan's ORDER BY does
// (bucket, then group) and applies limit.
func mergedBuckets(
	totals map[partitionKey]*partitionTotal, grouped bool, measure logs_core.AggregationMeasure, limit int,
) []logs_core.AggregationBucketDTO {
	keys := make([]partitionKey, 0, len(totals))
	for key := range totals {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].bucket != keys[j].bucket {
			return keys[i].bucket < keys[j].bucket
		}
		return keys[i].group < keys[j].group
	})
	buckets := make([]logs_core.AggregationBucketDTO, 0, min(len(keys), limit))
	for _, key := range keys[:min(len(keys), limit)] {
		ts := time.UnixMilli(key.bucket).UTC()
		bucket := totals[key].bucket(measure)
		bucket.Timestamp = &ts
		if grouped {
			bucket.GroupKey = key.group
		}
		buckets = append(buckets, bucket)
	}
	return buckets
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func ternary(condition bool, yes, no string) string {
	if condition {
		return yes
	}
	return no
}
