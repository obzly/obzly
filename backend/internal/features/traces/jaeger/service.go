package traces_jaeger

import (
	"context"
	"errors"
	"time"

	"obzly/internal/config"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
)

// maxLookupRange: how far back the service and operation lookups read, the
// trace query API's own limit (traces_querying's maxLookupRange).
const maxLookupRange = 31 * 24 * time.Hour

var errTraceNotFound = errors.New("trace not found")

// JaegerService reshapes span DTOs into Jaeger's JSON schema; the controller
// has authenticated the reader (readauth).
type JaegerService struct {
	// lookupLimiter bounds the service and operation lookups running at once
	// per project.
	lookupLimiter *querylimit.Limiter
}

// ListServices is the services seen in the last maxLookupRange, the range
// open at its end (a span stamped a little ahead of this clock is still
// found). Jaeger's API has no range here, so it read from 1970 on, with no
// scan budget, limiter or way to stop when the client left.
func (s *JaegerService) ListServices(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	release, err := s.lookupLimiter.Acquire(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer release()

	response, err := spans_core.GetSpanCoreRepository().
		ListServices(ctx, projectID, lookupRange(time.Now().UTC()), config.GetEnv().QueryMaxScanBytes)
	if err != nil {
		return nil, err
	}
	return response.Services, nil
}

// ListOperations is serviceName's operations, bounded as ListServices is.
func (s *JaegerService) ListOperations(
	ctx context.Context, projectID uuid.UUID, serviceName string,
) ([]string, error) {
	release, err := s.lookupLimiter.Acquire(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer release()

	response, err := spans_core.GetSpanCoreRepository().
		ListOperations(ctx, projectID, serviceName, lookupRange(time.Now().UTC()), config.GetEnv().QueryMaxScanBytes)
	if err != nil {
		return nil, err
	}
	return response.Operations, nil
}

// Jaeger search bounds: a search answers with whole traces, so each result
// costs its spans; Jaeger's own UI looks back an hour by default. The
// default range reaches searchClockSkew past now, for spans stamped by a
// clock a little ahead of this one.
const (
	maxSearchTraces     = 50
	defaultSearchWindow = time.Hour
	searchClockSkew     = 5 * time.Minute
)

// SearchTraces answers GET /api/traces: find matching traces, then fetch
// their spans in one scan (Jaeger search returns whole traces).
func (s *JaegerService) SearchTraces(
	ctx context.Context,
	projectID uuid.UUID,
	request *spans_core.ListTracesRequestDTO,
) ([]Trace, error) {
	if request.Limit <= 0 || request.Limit > maxSearchTraces {
		request.Limit = maxSearchTraces
	}
	if request.TimeRange == nil {
		now := time.Now().UTC()
		from, to := now.Add(-defaultSearchWindow), now.Add(searchClockSkew)
		request.TimeRange = &spans_core.TimeRangeDTO{From: &from, To: &to}
	}
	request.ScanBudget = config.GetEnv().QueryMaxScanBytes
	summaries, err := spans_core.GetSpanCoreRepository().ListTraces(ctx, projectID, request)
	if err != nil {
		return nil, err
	}

	traceIDs := make([]string, len(summaries.Traces))
	for i, summary := range summaries.Traces {
		traceIDs[i] = summary.TraceID
	}
	spansByTrace, err := spans_core.GetSpanCoreRepository().GetTraces(
		ctx, projectID, traceIDs, request.TimeRange, request.ScanBudget,
	)
	if err != nil {
		return nil, err
	}

	traces := make([]Trace, 0, len(traceIDs))
	for _, traceID := range traceIDs {
		traces = append(traces, ConvertTrace(&spans_core.GetTraceResponseDTO{
			TraceID: traceID, Spans: spansByTrace[traceID],
		}))
	}
	return traces, nil
}

func (s *JaegerService) GetTrace(ctx context.Context, projectID uuid.UUID, traceID string) (*Trace, error) {
	full, err := spans_core.GetSpanCoreRepository().GetTrace(ctx, projectID, traceID, nil)
	if err != nil {
		return nil, err
	}
	if len(full.Spans) == 0 {
		return nil, errTraceNotFound
	}

	trace := ConvertTrace(full)
	return &trace, nil
}

func lookupRange(now time.Time) *spans_core.TimeRangeDTO {
	from := now.Add(-maxLookupRange)
	return &spans_core.TimeRangeDTO{From: &from}
}
