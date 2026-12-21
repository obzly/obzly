package spans_querier

import (
	"context"
	"database/sql"
	"fmt"

	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// ErrorSpans is the range's error spans, oldest first (ties by trace and
// span id, so a cut at limit is stable), at most limit; each fragment
// returns its own first limit and the merge keeps the overall first.
func (q *SpanQuerier) ErrorSpans(
	ctx context.Context,
	projectID uuid.UUID,
	timeRange *spans_core.TimeRangeDTO,
	limit int,
) ([]spans_core.SpanDTO, error) {
	from, to := resolveTimeRange(timeRange)
	tail, records, err := q.inputs(ctx, projectID, from, to, segments.PruningHints{})
	if err != nil {
		return nil, err
	}
	columns := "trace_id, span_id, COALESCE(service_name, '') AS service_name, start_time"
	where := " WHERE project_id = ? AND start_time >= ? AND start_time <= ? AND status_code = 'ERROR'"
	order := " ORDER BY start_time, trace_id, span_id LIMIT ?"
	args := []any{projectID.String(), from, to, limit}
	spans := make([]spans_core.SpanDTO, 0)
	_, err = q.runContext(ctx, query.Request{
		Segments:     records,
		LocalFiles:   tail,
		FragmentSQL:  "SELECT " + columns + " FROM " + query.SourcePlaceholder + where + order,
		FragmentArgs: args,
		FinalSQL: "SELECT trace_id, span_id, service_name, start_time FROM " + query.ResultsPlaceholder +
			order,
		FinalArgs:  []any{limit},
		SingleSQL:  "SELECT " + columns + " FROM " + query.SourcePlaceholder + where + order,
		SingleArgs: args,
	}, func(rows *sql.Rows) error {
		for rows.Next() {
			span := spans_core.SpanDTO{StatusCode: string(spans_core.StatusCodeError)}
			if err := rows.Scan(&span.TraceID, &span.SpanID, &span.ServiceName, &span.StartTime); err != nil {
				return fmt.Errorf("failed to scan error span row: %w", err)
			}
			span.StartTime = span.StartTime.UTC()
			spans = append(spans, span)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to execute error-spans query: %w", err)
	}
	return spans, nil
}
