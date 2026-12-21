package logs_querier

import (
	"fmt"
	"strings"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
)

// sketchAccuracy is a merged percentile's relative error bound: values fall
// in log-scale buckets this wide (DDSketch), and a bucket's value is its
// midpoint in that scale.
const sketchAccuracy = 0.01

// sketchGamma is the ratio of a sketch bucket's bounds.
const sketchGamma = (1 + sketchAccuracy) / (1 - sketchAccuracy)

// mergedPlan is an aggregation of a measure as fragments compute it and the
// final SQL (over query.ResultsPlaceholder) merges it: key columns and cnt,
// the measure's value as a DOUBLE.
type mergedPlan struct {
	fragmentSQL  string
	fragmentArgs []any
	finalSQL     string
	approximate  bool
}

// mergeablePlan is request's measure computed per fragment and merged: a
// sum, minimum, maximum or average from each fragment's value and count
// (exact), a distinct count from each fragment's distinct values (exact), and
// with sketch a percentile from each fragment's log-scale histogram (within
// sketchAccuracy). false: the measure merges no way (a percentile without
// sketch), so it must be read in one fragment.
func mergeablePlan(
	request *logs_core.AggregationRequestDTO,
	builder *whereBuilder,
	whereClause string,
	whereArgs []any,
	sketch bool,
) (mergedPlan, bool) {
	// The keys alone: a measure's plan also binds the measure's arguments.
	plan := buildAggregationPlanCounting(request, builder, "count(*)")
	keys := strings.Join(plan.keys, ", ")
	withKeys := func(rest string) string {
		if keys == "" {
			return rest
		}
		return keys + ", " + rest
	}
	groupBy := func(extra ...string) string {
		columns := append(append([]string{}, plan.keys...), extra...)
		if len(columns) == 0 {
			return ""
		}
		return " GROUP BY " + strings.Join(columns, ", ")
	}
	keySelect := func(rest string) string {
		if plan.keySelect == "" {
			return rest
		}
		return plan.keySelect + ", " + rest
	}
	from := " FROM " + query.SourcePlaceholder + " WHERE " + whereClause
	results := " FROM " + query.ResultsPlaceholder

	if merge, ok := partitionMerges[request.Measure]; ok {
		partial := partitionPlan(request, builder)
		value := merge + "(val)"
		if request.Measure == logs_core.AggregationMeasureAvg {
			value = "sum(val) / sum(cnt)"
		}
		return mergedPlan{
			fragmentSQL:  "SELECT " + partial.selectClause + from + partial.groupClause,
			fragmentArgs: append(append([]any{}, partial.selectArgs...), whereArgs...),
			finalSQL:     "SELECT " + withKeys("CAST("+value+" AS DOUBLE) AS cnt") + results + groupBy(),
		}, true
	}

	switch {
	case request.Measure == logs_core.AggregationMeasureDistinct:
		text, textArgs := builder.groupFieldExpression(request.MeasureField)
		return mergedPlan{
			fragmentSQL:  "SELECT " + keySelect(text+" AS dv") + from + groupBy("dv"),
			fragmentArgs: append(append(append([]any{}, plan.selectArgs...), textArgs...), whereArgs...),
			finalSQL:     "SELECT " + withKeys("CAST(count(DISTINCT dv) AS DOUBLE) AS cnt") + results + groupBy(),
		}, true
	case sketch:
		fraction, ok := quantiles[request.Measure]
		if !ok {
			return mergedPlan{}, false
		}
		value, valueArgs := builder.numericExpression(request.MeasureField)
		lnGamma := fmt.Sprintf("ln(%.17g)", sketchGamma)
		inner := "SELECT " + keySelect(value+" AS v") + from
		partition := ""
		if keys != "" {
			partition = "PARTITION BY " + keys + " "
		}
		return mergedPlan{
			fragmentSQL: "SELECT " + withKeys("sign(v)::INTEGER AS s, "+
				"CASE WHEN v = 0 THEN 0 ELSE ceil(ln(abs(v)) / "+lnGamma+")::BIGINT END AS k, count(*) AS n") +
				" FROM (" + inner + ")" + groupBy("s", "k"),
			fragmentArgs: append(append(append([]any{}, plan.selectArgs...), valueArgs...), whereArgs...),
			// quantile_cont interpolates between the values at ranks
			// floor(h) and ceil(h), h = q * (n - 1) from 0: each is in the
			// first bucket whose running count passes its rank.
			finalSQL: "WITH h AS (SELECT " + withKeys("s, k, sum(n) AS n") + results + groupBy("s", "k") + "), " +
				"r AS (SELECT *, sum(n) OVER (" + partition + "ORDER BY s, s * k ROWS UNBOUNDED PRECEDING) AS running, " +
				"sum(n) OVER (" + strings.TrimSpace(partition) + ") * " + fraction + " - " + fraction + " AS rank, " +
				fmt.Sprintf("CASE WHEN s = 0 THEN 0 ELSE s * 2 * pow(%.17g, k) / %.17g END AS val FROM h), ",
					sketchGamma, sketchGamma+1) +
				"b AS (SELECT " + withKeys("any_value(rank) AS rank, "+
				"arg_min(val, running) FILTER (WHERE running > floor(rank)) AS lo, "+
				"arg_min(val, running) FILTER (WHERE running > ceil(rank)) AS hi") + " FROM r" + groupBy() + ") " +
				"SELECT " + withKeys("CAST(lo + (rank - floor(rank)) * (hi - lo) AS DOUBLE) AS cnt") + " FROM b",
			approximate: true,
		}, true
	}
	return mergedPlan{}, false
}

// plannedBytes is the compressed size of records.
func plannedBytes(records []*segments.SegmentRecord) int64 {
	var total int64
	for _, record := range records {
		total += record.SizeBytes
	}
	return total
}
