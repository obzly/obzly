package correlation_repository

import (
	"context"
	"time"

	correlation_core "obzly/internal/features/correlation/core"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"

	"github.com/google/uuid"
)

// signalWindows: how far around a signal's time its row is looked for, the
// tight one first, then the wide one for what it missed. A signal's time is
// its log's timestamp or its span's start, so the first nearly always
// finds it; a row gone with retention isn't searched for over the whole
// history (each signal used to read every segment of the retention).
var signalWindows = []time.Duration{time.Minute, 24 * time.Hour}

// maxIDsPerLookup bounds the ids one log lookup ORs together.
const maxIDsPerLookup = 100

// rehydrateSignals is every signal's detail, best-effort: a row that is gone
// (e.g. retention) comes back with Available false. Logs are looked up
// together, by id within the window around their times; spans by trace,
// in one scan.
func rehydrateSignals(ctx context.Context, projectID uuid.UUID, rows []signalRow) []correlation_core.SignalDetailDTO {
	details := make([]correlation_core.SignalDetailDTO, len(rows))
	logAt := map[string][]int{}
	spanAt := map[spanKey][]int{}
	for i, row := range rows {
		details[i] = correlation_core.SignalDetailDTO{
			SignalType: correlation_core.SignalType(row.SignalType),
			OccurredAt: row.OccurredAt,
		}
		switch correlation_core.SignalType(row.SignalType) {
		case correlation_core.SignalTypeLog:
			if logID, _ := row.SignalRef["logId"].(string); logID != "" {
				logAt[logID] = append(logAt[logID], i)
			}
		case correlation_core.SignalTypeSpan:
			traceID, _ := row.SignalRef["traceId"].(string)
			spanID, _ := row.SignalRef["spanId"].(string)
			if traceID != "" && spanID != "" {
				key := spanKey{traceID: traceID, spanID: spanID}
				spanAt[key] = append(spanAt[key], i)
			}
		}
	}

	for _, margin := range signalWindows {
		if len(logAt) > 0 {
			for logID, content := range lookupLogs(ctx, projectID, rows, logAt, margin) {
				for _, i := range logAt[logID] {
					details[i].Available, details[i].Log = true, content
				}
				delete(logAt, logID)
			}
		}
		if len(spanAt) > 0 {
			for key, content := range lookupSpans(ctx, projectID, rows, spanAt, margin) {
				for _, i := range spanAt[key] {
					details[i].Available, details[i].Span = true, content
				}
				delete(spanAt, key)
			}
		}
	}
	return details
}

type spanKey struct {
	traceID, spanID string
}

// lookupLogs finds the logs by id between the earliest and latest of their
// signals' times, widened by margin.
func lookupLogs(
	ctx context.Context, projectID uuid.UUID, rows []signalRow, logAt map[string][]int, margin time.Duration,
) map[string]*correlation_core.LogSignalContentDTO {
	found := map[string]*correlation_core.LogSignalContentDTO{}
	ids := make([]string, 0, len(logAt))
	for logID := range logAt {
		ids = append(ids, logID)
	}
	for start := 0; start < len(ids); start += maxIDsPerLookup {
		chunk := ids[start:min(start+maxIDsPerLookup, len(ids))]
		var indexes []int
		children := make([]logs_core.QueryNode, 0, len(chunk))
		for _, logID := range chunk {
			indexes = append(indexes, logAt[logID]...)
			children = append(children, logs_core.QueryNode{
				Type: logs_core.QueryNodeTypeCondition,
				Condition: &logs_core.ConditionNode{
					Field: "id", Operator: logs_core.ConditionOperatorEquals, Value: logID,
				},
			})
		}
		from, to := spanOf(rows, indexes, margin)
		trackTotal := false
		response, err := logs_core.GetLogCoreRepository().ExecuteQueryForProjectContext(ctx, projectID,
			&logs_core.LogQueryRequestDTO{
				Query: &logs_core.QueryNode{
					Type:  logs_core.QueryNodeTypeLogical,
					Logic: &logs_core.LogicalNode{Operator: logs_core.LogicalOperatorOr, Children: children},
				},
				TimeRange:  &logs_core.TimeRangeDTO{From: &from, To: &to},
				Limit:      len(chunk),
				TrackTotal: &trackTotal,
			})
		if err != nil || response == nil {
			continue
		}
		for _, log := range response.Logs {
			found[log.ID] = &correlation_core.LogSignalContentDTO{
				Level:     log.Level,
				Message:   log.Message,
				Timestamp: log.Timestamp,
			}
		}
	}
	return found
}

// lookupSpans reads the spans' traces in one scan between the earliest and
// latest of their signals' times, widened by margin.
func lookupSpans(
	ctx context.Context, projectID uuid.UUID, rows []signalRow, spanAt map[spanKey][]int, margin time.Duration,
) map[spanKey]*correlation_core.SpanSignalContentDTO {
	found := map[spanKey]*correlation_core.SpanSignalContentDTO{}
	traces := map[string]bool{}
	var traceIDs []string
	var indexes []int
	for key, at := range spanAt {
		indexes = append(indexes, at...)
		if !traces[key.traceID] {
			traces[key.traceID] = true
			traceIDs = append(traceIDs, key.traceID)
		}
	}
	from, to := spanOf(rows, indexes, margin)
	spansByTrace, err := spans_core.GetSpanCoreRepository().GetTraces(ctx, projectID, traceIDs,
		&spans_core.TimeRangeDTO{From: &from, To: &to}, 0)
	if err != nil {
		return found
	}
	for traceID, spans := range spansByTrace {
		for _, span := range spans {
			key := spanKey{traceID: traceID, spanID: span.SpanID}
			if _, wanted := spanAt[key]; !wanted {
				continue
			}
			found[key] = &correlation_core.SpanSignalContentDTO{
				Name:        span.Name,
				ServiceName: span.ServiceName,
				StatusCode:  span.StatusCode,
				TraceID:     span.TraceID,
				SpanID:      span.SpanID,
				StartTime:   span.StartTime,
			}
		}
	}
	return found
}

// spanOf is the earliest and latest time of rows[indexes], widened by
// margin.
func spanOf(rows []signalRow, indexes []int, margin time.Duration) (time.Time, time.Time) {
	from, to := rows[indexes[0]].OccurredAt, rows[indexes[0]].OccurredAt
	for _, i := range indexes[1:] {
		if rows[i].OccurredAt.Before(from) {
			from = rows[i].OccurredAt
		}
		if rows[i].OccurredAt.After(to) {
			to = rows[i].OccurredAt
		}
	}
	return from.Add(-margin).UTC(), to.Add(margin).UTC()
}
