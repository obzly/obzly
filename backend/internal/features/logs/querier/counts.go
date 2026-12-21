package logs_querier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// ExecuteCounts counts each query's matching logs in one scan of the range:
// count(*) FILTER per query over rows matching any of them. Alert rules of a
// project that share a window ran one scan each.
func (q *LogQuerier) ExecuteCounts(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.CountsRequestDTO,
) ([]int64, error) {
	counts, err := q.executeCounts(ctx, projectID, request)
	if segmentVanished(err) {
		return q.executeCounts(ctx, projectID, request)
	}
	return counts, err
}

func (q *LogQuerier) executeCounts(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.CountsRequestDTO,
) ([]int64, error) {
	counts := make([]int64, len(request.Queries))
	if len(request.Queries) == 0 {
		return counts, nil
	}
	from, to := resolveTimeRange(request.TimeRange)
	records, err := q.segmentRepo.PlanSegments(projectID, q.stream, from, to, segments.PruningHints{})
	if err != nil {
		return nil, fmt.Errorf("failed to list segments for project: %w", err)
	}
	tail, ordered := q.searchInputs(ctx, projectID, records, from, to, false)
	if len(tail) == 0 && len(ordered) == 0 {
		return counts, nil
	}

	var filters, merges, matches []string
	var filterArgs, matchArgs []any
	matchAll := false
	for i, node := range request.Queries {
		condition, args := newWhereBuilder(projectID).Build(node)
		if condition == "" {
			condition, matchAll = "TRUE", true
		}
		column := "c" + strconv.Itoa(i)
		filters = append(filters, "count(*) FILTER (WHERE "+condition+") AS "+column)
		merges = append(merges, "sum("+column+")::BIGINT")
		filterArgs = append(filterArgs, args...)
		matches = append(matches, "("+condition+")")
		matchArgs = append(matchArgs, args...)
	}
	where := "project_id = ? AND timestamp >= ? AND timestamp <= ?"
	whereArgs := []any{projectID.String(), from, to}
	if !matchAll {
		where += " AND (" + strings.Join(matches, " OR ") + ")"
		whereArgs = append(whereArgs, matchArgs...)
	}
	selectSQL := "SELECT " + strings.Join(filters, ", ") + " FROM " + query.SourcePlaceholder + " WHERE " + where
	args := append(append([]any{}, filterArgs...), whereArgs...)
	err = q.coordinator.Query(ctx, query.Request{
		Stream:       q.stream,
		Segments:     ordered,
		LocalFiles:   tail,
		FragmentSQL:  selectSQL,
		FragmentArgs: args,
		FinalSQL:     "SELECT " + strings.Join(merges, ", ") + " FROM " + query.ResultsPlaceholder,
		SingleSQL:    selectSQL,
		SingleArgs:   args,
		ScanBudget:   request.ScanBudget,
	}, func(rows *sql.Rows) error {
		for rows.Next() {
			values := make([]sql.NullInt64, len(counts))
			targets := make([]any, len(values))
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				return fmt.Errorf("failed to scan counts row: %w", err)
			}
			for i, value := range values {
				counts[i] = value.Int64
			}
		}
		return nil
	})
	if errors.Is(err, query.ErrNoData) {
		return counts, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to execute counts query: %w", err)
	}
	return counts, nil
}
