package logs_querier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/util/attrnames"

	"github.com/google/uuid"
)

// defaultAggregationLimit caps rows when the caller sets no limit: the N of a
// top-N, or a safety cap for a time series.
const defaultAggregationLimit = 1000

// maxAggregationLimit bounds request.Limit, which sizes an allocation and an
// SQL LIMIT (same DoS risk as querier.go's maxLimit).
const maxAggregationLimit = 10_000

// minBucketMs floors a time bucket: a 1 ms bucket over a day is 86M
// buckets to group and return.
const minBucketMs = 1000

// ExecuteAggregation answers dashboard panel data: counts grouped by an
// optional time bucket and/or field, covering every panel shape in one query.
func (q *LogQuerier) ExecuteAggregation(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
) (*logs_core.AggregationResponseDTO, error) {
	response, err := q.executeAggregation(ctx, projectID, request, nil)
	if segmentVanished(err) {
		return q.executeAggregation(ctx, projectID, request, nil)
	}
	return response, err
}

// StreamAggregation is ExecuteAggregation emitting counts as they are read: a
// bucketed aggregation by partition group, newest first (cached partitions at
// once), any other in one call at the end. The response is the whole result.
func (q *LogQuerier) StreamAggregation(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	emit logs_core.AggregationEmitter,
) (*logs_core.AggregationResponseDTO, error) {
	emitted := false
	tracked := func(buckets []logs_core.AggregationBucketDTO) error {
		emitted = true
		return emit(buckets)
	}
	response, err := q.executeAggregation(ctx, projectID, request, tracked)
	// A retry would emit the partitions already sent a second time.
	if segmentVanished(err) && !emitted {
		return q.executeAggregation(ctx, projectID, request, tracked)
	}
	return response, err
}

func (q *LogQuerier) executeAggregation(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	emit logs_core.AggregationEmitter,
) (*logs_core.AggregationResponseDTO, error) {
	empty := &logs_core.AggregationResponseDTO{Buckets: []logs_core.AggregationBucketDTO{}}
	if err := request.ValidateOptions(); err != nil {
		return nil, err
	}
	if err := validateValueFields(request); err != nil {
		return nil, err
	}
	if request.BucketMs > 0 && request.BucketMs < minBucketMs {
		floored := *request
		floored.BucketMs = minBucketMs
		request = &floored
	}
	if request.TopGroups > 0 {
		restricted, err := q.restrictToTopGroups(ctx, projectID, request)
		if err != nil || restricted == nil {
			return empty, err
		}
		request = restricted
	}
	limit := request.Limit
	if limit <= 0 {
		limit = defaultAggregationLimit
	}
	if limit > maxAggregationLimit {
		limit = maxAggregationLimit
	}
	from, to := resolveTimeRange(request.TimeRange)
	// A top N the per-minute counts answer is picked in the merge (it plans
	// its own inputs): only its N rows reach Go.
	if topN := topNWindowsRequest(request, from, to, limit); topN != nil && q.windowRollupsApply(topN) {
		response, err := q.aggregateTopN(ctx, projectID, topN)
		if err == nil && emit != nil && len(response.Buckets) > 0 {
			err = emit(response.Buckets)
		}
		return response, err
	}
	records, err := q.segmentRepo.PlanSegments(projectID, q.stream, from, to, hintsFor(request.Query))
	if err != nil {
		return nil, fmt.Errorf("failed to list segments for project: %w", err)
	}
	tail, ordered, complete := q.searchInputsNoting(ctx, projectID, records, from, to, false)
	if len(tail) == 0 && len(ordered) == 0 {
		return empty, nil
	}

	builder := newWhereBuilder(projectID)
	querySQL, queryArgs := builder.Build(request.Query)
	whereClause := "project_id = ? AND timestamp >= ? AND timestamp <= ?"
	whereArgs := append([]any{projectID.String(), from, to}, queryArgs...)
	if querySQL != "" {
		whereClause += " AND " + querySQL
	}
	// A measure or band reads a value; lines without one are left out.
	if valueSQL, valueArgs := builder.requiredValue(request); valueSQL != "" {
		whereClause += " AND " + valueSQL
		whereArgs = append(whereArgs, valueArgs...)
	}

	plan := buildAggregationPlan(request, builder)

	// A measure whose partitions merge is read by partition: finished ones
	// from the cache. A distinct count or a percentile is read whole.
	if partitionable(request.Measure) && partitionedAggregationFits(request, from, to, tail, ordered) {
		streamed := emit != nil && request.Measure.IsCount()
		if request.BucketMs > 0 && (q.partitionCache != nil || q.rollupsApply(request) || streamed) {
			return q.aggregateByPartition(ctx, projectID, request, from, to, tail, complete, ordered,
				whereClause, whereArgs, partitionPlan(request, builder), limit, emit)
		}
		if request.BucketMs <= 0 && q.partitionCache != nil {
			return q.aggregateWholeByPartition(ctx, projectID, request, from, to, tail, complete, ordered,
				whereClause, whereArgs, builder, limit, emit)
		}
	}

	// Fragments count per bucket/group without a limit (a top-N must see
	// every group's full count); the merge sums them, then orders and limits.
	fromWhere := " FROM " + query.SourcePlaceholder + " WHERE " + whereClause + plan.groupClause
	selectArgs := append(append([]any{}, plan.selectArgs...), whereArgs...)
	fragmentSQL, fragmentArgs := "SELECT "+plan.selectClause+fromWhere, selectArgs
	finalSQL := "SELECT " + plan.mergeClause + " FROM " + query.ResultsPlaceholder + plan.groupClause +
		plan.orderClause + " LIMIT ?"
	// A measure merges from fragments in its own shape (sum and count, the
	// distinct values, a percentile's sketch); a percentile reads whole, and
	// exactly, unless it is too big for one fragment.
	approximate := false
	singleFragment := false
	if !request.Measure.IsCount() {
		sketch := q.coordinator.RemoteExecutors() > 0 && plannedBytes(ordered) > query.FragmentMaxBytes()
		merged, ok := mergeablePlan(request, builder, whereClause, whereArgs, sketch)
		if ok {
			fragmentSQL, fragmentArgs = merged.fragmentSQL, merged.fragmentArgs
			finalSQL = "SELECT * FROM (" + merged.finalSQL + ")" + plan.orderClause + " LIMIT ?"
			approximate = merged.approximate
		} else {
			singleFragment = true
		}
	}
	// Grown as rows come: limit is the caller's, and most answers are far shorter.
	buckets := []logs_core.AggregationBucketDTO{}
	skips := requiredSkips(request.Query)
	err = q.coordinator.Query(ctx, query.Request{
		Stream:       q.stream,
		Segments:     ordered,
		LocalFiles:   tail,
		FragmentSQL:  fragmentSQL,
		FragmentArgs: fragmentArgs,
		FinalSQL:     finalSQL,
		FinalArgs:    []any{limit},
		// One fragment in-process answers exactly, whatever the measure.
		SingleSQL:      "SELECT " + plan.selectClause + fromWhere + plan.orderClause + " LIMIT ?",
		SingleArgs:     append(selectArgs, limit),
		ScanBudget:     request.ScanBudget,
		Tokens:         skips.tokens,
		TraceIDs:       skips.traceIDs,
		SingleFragment: singleFragment,
	}, func(rows *sql.Rows) error {
		for rows.Next() {
			bucket, err := plan.scan(rows)
			if err != nil {
				return fmt.Errorf("failed to scan aggregation row: %w", err)
			}
			buckets = append(buckets, bucket)
			q.mergedRows.Add(1)
		}
		return nil
	})
	if errors.Is(err, query.ErrNoData) {
		return empty, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to execute aggregation query: %w", err)
	}
	if emit != nil && len(buckets) > 0 {
		if err := emit(buckets); err != nil {
			return nil, err
		}
	}

	return &logs_core.AggregationResponseDTO{Buckets: buckets, Approximate: approximate}, nil
}

// aggregationPlan is the SQL shape for a (BucketMs, GroupField) combination
// plus its scanner, kept together so SELECT columns and scan targets match.
type aggregationPlan struct {
	selectClause string
	selectArgs   []any
	// mergeClause re-aggregates fragment results (same columns).
	mergeClause string
	groupClause string
	orderClause string
	scan        func(rowScanner) (logs_core.AggregationBucketDTO, error)
	// keySelect selects the bucket and group keys (selectArgs are its
	// arguments), named keys; both empty without either.
	keySelect string
	keys      []string
}

// rowScanner is the subset of *sql.Rows the scan functions need.
type rowScanner interface {
	Scan(dest ...any) error
}

func buildAggregationPlan(request *logs_core.AggregationRequestDTO, builder *whereBuilder) aggregationPlan {
	if request.Measure.IsCount() {
		return buildAggregationPlanCounting(request, builder, "count(*)")
	}
	expr, args := builder.measureExpression(request.Measure, request.MeasureField)
	plan := buildAggregationPlanCounting(request, builder, expr)
	// The measure's own arguments come after the bucket and group ones.
	plan.selectArgs = append(plan.selectArgs, args...)
	plan.scan = measureScannerFor(request.BucketMs > 0, request.GroupField != "")
	return plan
}

// buildAggregationPlanCounting is buildAggregationPlan counting a row as
// countExpr - sum(cnt)::BIGINT over logs_1m's per-minute counts. It must be a
// BIGINT: a plain sum comes back as a float, which can't be scanned as a count
// from a million up.
func buildAggregationPlanCounting(
	request *logs_core.AggregationRequestDTO, builder *whereBuilder, countExpr string,
) aggregationPlan {
	bucketed := request.BucketMs > 0
	grouped := request.GroupField != ""

	groupFieldExpr, groupFieldArgs := builder.groupFieldExpression(request.GroupField)
	if request.GroupBands == logs_core.GroupBandsLog {
		groupFieldExpr, groupFieldArgs = builder.logBandExpression(request.GroupField)
	}

	var selectParts []string
	var selectArgs []any
	var groupParts []string
	var orderParts []string

	if bucketed {
		bucketSeconds := float64(request.BucketMs) / 1000.0
		selectParts = append(selectParts, "to_timestamp(floor(epoch(timestamp) / ?) * ?) AS bucket_ts")
		selectArgs = append(selectArgs, bucketSeconds, bucketSeconds)
		groupParts = append(groupParts, "bucket_ts")
		orderParts = append(orderParts, "bucket_ts ASC")
	}

	if grouped {
		// COALESCE to '': nullable columns and absent custom fields would fail to
		// scan into a string; NULL/absent is its own group, "".
		selectParts = append(selectParts, "COALESCE("+groupFieldExpr+", '') AS group_key")
		selectArgs = append(selectArgs, groupFieldArgs...)
		groupParts = append(groupParts, "group_key")
		if !bucketed {
			// Top-N breakdown: highest count first, ties by key so the
			// result doesn't depend on how fragments were split.
			orderParts = append(orderParts, "cnt DESC", "group_key ASC")
		} else {
			orderParts = append(orderParts, "group_key ASC")
		}
	}
	if !bucketed && !grouped {
		orderParts = append(orderParts, "cnt DESC")
	}

	selectClause := countExpr + " AS cnt"
	mergeClause := "sum(cnt)::BIGINT AS cnt"
	if len(selectParts) > 0 {
		selectClause = strings.Join(selectParts, ", ") + ", " + countExpr + " AS cnt"
		mergeClause = strings.Join(groupParts, ", ") + ", sum(cnt)::BIGINT AS cnt"
	}

	groupClause := ""
	if len(groupParts) > 0 {
		groupClause = " GROUP BY " + strings.Join(groupParts, ", ")
	}

	orderClause := " ORDER BY " + strings.Join(orderParts, ", ")

	return aggregationPlan{
		selectClause: selectClause,
		selectArgs:   selectArgs,
		mergeClause:  mergeClause,
		groupClause:  groupClause,
		orderClause:  orderClause,
		scan:         scannerFor(bucketed, grouped),
		keySelect:    strings.Join(selectParts, ", "),
		keys:         groupParts,
	}
}

func scannerFor(bucketed, grouped bool) func(rowScanner) (logs_core.AggregationBucketDTO, error) {
	switch {
	case bucketed && grouped:
		return func(row rowScanner) (logs_core.AggregationBucketDTO, error) {
			var ts time.Time
			var groupKey string
			var count int64
			if err := row.Scan(&ts, &groupKey, &count); err != nil {
				return logs_core.AggregationBucketDTO{}, err
			}
			return logs_core.AggregationBucketDTO{Timestamp: &ts, GroupKey: groupKey, Count: count}, nil
		}
	case bucketed:
		return func(row rowScanner) (logs_core.AggregationBucketDTO, error) {
			var ts time.Time
			var count int64
			if err := row.Scan(&ts, &count); err != nil {
				return logs_core.AggregationBucketDTO{}, err
			}
			return logs_core.AggregationBucketDTO{Timestamp: &ts, Count: count}, nil
		}
	case grouped:
		return func(row rowScanner) (logs_core.AggregationBucketDTO, error) {
			var groupKey string
			var count int64
			if err := row.Scan(&groupKey, &count); err != nil {
				return logs_core.AggregationBucketDTO{}, err
			}
			return logs_core.AggregationBucketDTO{GroupKey: groupKey, Count: count}, nil
		}
	default:
		return func(row rowScanner) (logs_core.AggregationBucketDTO, error) {
			var count int64
			if err := row.Scan(&count); err != nil {
				return logs_core.AggregationBucketDTO{}, err
			}
			return logs_core.AggregationBucketDTO{Count: count}, nil
		}
	}
}

// groupFieldExpression resolves a GroupField like a condition's field: a
// system column directly, else a custom field from the fields JSON. Several
// fields (logs_core.JoinGroupFields) group by their values joined.
func (b *whereBuilder) groupFieldExpression(field string) (expr string, args []any) {
	parts := strings.Split(field, logs_core.GroupFieldsSeparator)
	if len(parts) == 1 {
		return b.singleGroupFieldExpression(field)
	}
	exprs := make([]string, 0, len(parts))
	for _, part := range parts {
		partExpr, partArgs := b.singleGroupFieldExpression(strings.TrimSpace(part))
		exprs = append(exprs, "COALESCE(CAST("+partExpr+" AS VARCHAR), '')")
		args = append(args, partArgs...)
	}
	return "concat_ws(chr(31), " + strings.Join(exprs, ", ") + ")", args
}

func (b *whereBuilder) singleGroupFieldExpression(field string) (expr string, args []any) {
	field = attrnames.Normalize(field)
	if column, isSystem := b.systemColumn(field); isSystem {
		return column, nil
	}
	return b.fieldText(field)
}
