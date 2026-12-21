package metrics_promapi

import (
	"context"
	"time"

	metrics_promql "obzly/internal/features/metrics/promql"
	"obzly/internal/util/attrnames"

	"github.com/google/uuid"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"
)

// MetricsQueryService answers the Prometheus API; the controller has
// authenticated the reader (readauth) and taken a query slot. timeout bounds
// every call: metadata lookups bypass the engine's Timeout, which also only
// fires between evaluation steps, so a hung storage read would outlive it.
type MetricsQueryService struct {
	timeout func() time.Duration
}

func (s *MetricsQueryService) InstantQuery(
	ctx context.Context, projectID uuid.UUID, query string, ts time.Time,
) (parser.Value, annotations.Annotations, error) {

	// The request's context: a client that leaves stops its query.
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	q, err := metrics_promql.NewInstantQuery(ctx, projectID, metrics_promql.NormalizePromQL(query), ts)
	if err != nil {
		return nil, nil, err
	}
	defer q.Close()

	result := q.Exec(ctx)
	if result.Err != nil {
		return nil, nil, result.Err
	}
	return result.Value, result.Warnings, nil
}

func (s *MetricsQueryService) RangeQuery(
	ctx context.Context, projectID uuid.UUID, query string, start, end time.Time, step time.Duration,
) (parser.Value, annotations.Annotations, error) {

	if err := metrics_promql.ValidateRangeQueryResolution(start, end, step); err != nil {
		return nil, nil, err
	}

	// The request's context: a client that leaves stops its query.
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	q, err := metrics_promql.NewRangeQuery(ctx, projectID, metrics_promql.NormalizePromQL(query), start, end, step)
	if err != nil {
		return nil, nil, err
	}
	defer q.Close()

	result := q.Exec(ctx)
	if result.Err != nil {
		return nil, nil, result.Err
	}
	return result.Value, result.Warnings, nil
}

// Series answers /api/v1/series with match[] semantics: a union across
// matcherSets, an intersection within one.
func (s *MetricsQueryService) Series(
	ctx context.Context, projectID uuid.UUID, matcherSets [][]*labels.Matcher, start, end time.Time,
) ([]map[string]string, error) {

	// The request's context: a client that leaves stops its query.
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	querier, err := metrics_promql.NewQueryable(projectID).Querier(start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = querier.Close() }()

	seen := map[string]map[string]string{}
	var order []string

	for _, matchers := range matcherSets {
		seriesSet := querier.Select(ctx, false, nil, metrics_promql.NormalizeMatchers(matchers)...)
		for seriesSet.Next() {
			lbls := seriesSet.At().Labels()
			key := lbls.String()
			if _, ok := seen[key]; !ok {
				seen[key] = lbls.Map()
				order = append(order, key)
			}
		}
		if err := seriesSet.Err(); err != nil {
			return nil, err
		}
	}

	result := make([]map[string]string, len(order))
	for i, key := range order {
		result[i] = seen[key]
	}
	return result, nil
}

func (s *MetricsQueryService) LabelNames(
	ctx context.Context, projectID uuid.UUID, matchers []*labels.Matcher, start, end time.Time,
) ([]string, error) {

	// The request's context: a client that leaves stops its query.
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	querier, err := metrics_promql.NewQueryable(projectID).Querier(start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = querier.Close() }()

	names, _, err := querier.LabelNames(ctx, nil, metrics_promql.NormalizeMatchers(matchers)...)
	return names, err
}

func (s *MetricsQueryService) LabelValues(
	ctx context.Context, projectID uuid.UUID, labelName string, matchers []*labels.Matcher, start, end time.Time,
) ([]string, error) {

	// The request's context: a client that leaves stops its query.
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	querier, err := metrics_promql.NewQueryable(projectID).Querier(start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = querier.Close() }()

	values, _, err := querier.LabelValues(
		ctx, attrnames.Normalize(labelName), nil, metrics_promql.NormalizeMatchers(matchers)...,
	)
	return values, err
}
