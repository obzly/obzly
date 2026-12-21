package metrics_promql

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

// pushdownPrefix names the series that stand in for pushed-down results.
const pushdownPrefix = "__obzly_pushdown_"

// maxConcurrentPushdowns bounds the subtrees of one expression storage
// evaluates at once: each is a distributed query, and the user's PromQL
// limiter slot covers the whole expression.
const maxConcurrentPushdowns = 4

// pushdownOutcome is storage's answer to one request: ok false when it
// declined.
type pushdownOutcome struct {
	response *metrics_core.RangeFunctionResponseDTO
	ok       bool
}

var pushdownAggregations = map[parser.ItemType]string{
	parser.SUM: "sum", parser.AVG: "avg", parser.MIN: "min", parser.MAX: "max", parser.COUNT: "count",
}

// NewRangeQuery is the engine's range query over projectID's metrics, with
// range functions pushed down to storage where it can answer them exactly.
func NewRangeQuery(
	ctx context.Context, projectID uuid.UUID, expression string, start, end time.Time, step time.Duration,
) (promql.Query, error) {
	return newReplanningQuery(func() (promql.Query, error) {
		queryable, rewritten, err := pushDown(ctx, projectID, expression,
			start.UnixMilli(), end.UnixMilli(), step.Milliseconds())
		if err != nil {
			return nil, err
		}
		return engine.NewRangeQuery(ctx, queryable, nil, rewritten, start, end, step)
	})
}

// NewInstantQuery is NewRangeQuery at one time.
func NewInstantQuery(ctx context.Context, projectID uuid.UUID, expression string, at time.Time) (promql.Query, error) {
	return newReplanningQuery(func() (promql.Query, error) {
		queryable, rewritten, err := pushDown(ctx, projectID, expression, at.UnixMilli(), at.UnixMilli(), 0)
		if err != nil {
			return nil, err
		}
		return engine.NewInstantQuery(ctx, queryable, nil, rewritten, at)
	})
}

// replanningQuery plans and runs its query once more when storage replaced
// segments its plan read (segments.ErrStaleSegments): the second plan lists
// what replaced them. Only once - a second miss is returned.
type replanningQuery struct {
	promql.Query
	build     func() (promql.Query, error)
	replanned bool
}

func newReplanningQuery(build func() (promql.Query, error)) (promql.Query, error) {
	query, err := build()
	replanned := errors.Is(err, segments.ErrStaleSegments)
	if replanned {
		telemetry.PromQLReplans.Inc()
		query, err = build()
	}
	if err != nil {
		return nil, err
	}
	return &replanningQuery{Query: query, build: build, replanned: replanned}, nil
}

func (q *replanningQuery) Exec(ctx context.Context) *promql.Result {
	result := q.Query.Exec(ctx)
	if q.replanned || !errors.Is(result.Err, segments.ErrStaleSegments) || ctx.Err() != nil {
		return result
	}
	q.replanned = true
	telemetry.PromQLReplans.Inc()
	next, err := q.build()
	if err != nil {
		return &promql.Result{Err: err}
	}
	q.Close()
	q.Query = next
	return next.Exec(ctx)
}

// pushDown evaluates each pushable subtree of expression in storage and
// replaces it with a series holding the result at every step, which the
// engine reads like any other (a stale marker where there is no value);
// "+ 0" drops that series' name, as the function would. Everything else -
// and any subtree storage declines - the engine evaluates from samples.
// Subtrees are independent, so storage evaluates them concurrently (a ratio
// of two sums no longer waits for one before starting the other).
func pushDown(
	ctx context.Context, projectID uuid.UUID, expression string, startMs, endMs, stepMs int64,
) (storage.Queryable, string, error) {
	base := NewQueryable(projectID)
	expr, err := queryParser.ParseExpr(expression)
	if err != nil {
		return base, expression, nil
	}
	var requests []*metrics_core.RangeFunctionRequestDTO
	top := evalWindow{startMs: startMs, endMs: endMs, stepMs: stepMs}
	walkPushable(
		expr,
		top,
		func(node parser.Expr, request *metrics_core.RangeFunctionRequestDTO, at evalWindow) parser.Expr {
			request.StartMs, request.EndMs, request.StepMs = at.startMs, at.endMs, at.stepMs
			requests = append(requests, request)
			return node
		},
	)
	if len(requests) == 0 {
		telemetry.PromQLPushdown.WithLabelValues("unsupported").Inc()
		return base, expression, nil
	}
	outcomes, err := evaluatePushdowns(ctx, projectID, requests)
	if err != nil {
		return nil, "", &StorageError{Err: err}
	}

	results := map[string]pushedResult{}
	next := 0
	rewritten := walkPushable(
		expr,
		top,
		func(node parser.Expr, _ *metrics_core.RangeFunctionRequestDTO, at evalWindow) parser.Expr {
			outcome := outcomes[next]
			next++
			if !outcome.ok {
				return node
			}
			name := pushdownPrefix + strconv.Itoa(len(results)) + "__"
			results[name] = pushedResult{response: outcome.response, at: at}
			return &parser.ParenExpr{Expr: &parser.BinaryExpr{
				Op: parser.ADD,
				LHS: &parser.VectorSelector{
					Name: name,
					LabelMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, name),
					},
				},
				RHS: &parser.NumberLiteral{Val: 0},
			}}
		},
	)
	if len(results) == 0 {
		telemetry.PromQLPushdown.WithLabelValues("fallback").Inc()
		return base, expression, nil
	}
	telemetry.PromQLPushdown.WithLabelValues("pushed").Inc()
	return &pushdownQueryable{base: base, results: results}, rewritten.String(), nil
}

// pushableRequest is node as a storage request, or nil: a supported range
// function over one metric's selector with no offset or @, optionally in a
// sum/avg/min/max/count by (...).
func pushableRequest(node parser.Expr) *metrics_core.RangeFunctionRequestDTO {
	if aggregate, ok := node.(*parser.AggregateExpr); ok {
		op, supported := pushdownAggregations[aggregate.Op]
		if !supported || aggregate.Without || aggregate.Param != nil ||
			slices.Contains(aggregate.Grouping, model.MetricNameLabel) {
			return nil
		}
		inner := unwrapParens(aggregate.Expr)
		request := pushableCall(inner)
		if request == nil {
			request = pushableSelector(inner)
		}
		if request == nil {
			return nil
		}
		request.Aggregation = op
		request.By = slices.Clone(aggregate.Grouping)
		return request
	}
	return pushableCall(node)
}

func pushableCall(node parser.Expr) *metrics_core.RangeFunctionRequestDTO {
	call, ok := node.(*parser.Call)
	if !ok || call.Func == nil || len(call.Args) != 1 {
		return nil
	}
	switch call.Func.Name {
	case "rate", "increase", "sum_over_time", "avg_over_time", "count_over_time", "min_over_time", "max_over_time":
	default:
		return nil
	}
	matrix, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok {
		return nil
	}
	selector, ok := matrix.VectorSelector.(*parser.VectorSelector)
	if !ok || !plainSelector(selector) || matrix.Range <= 0 {
		return nil
	}
	return &metrics_core.RangeFunctionRequestDTO{
		Matchers: toMatcherDTOs(selector.LabelMatchers),
		Function: call.Func.Name,
		RangeMs:  matrix.Range.Milliseconds(),
	}
}

// pushableSelector is an instant selector inside an aggregation as a
// storage request: each series' latest sample in the engine's lookback
// window, as the engine selects it. A bare selector keeps its name, which a
// pushed-down result can't, so only aggregated ones qualify.
func pushableSelector(node parser.Expr) *metrics_core.RangeFunctionRequestDTO {
	selector, ok := node.(*parser.VectorSelector)
	if !ok || !plainSelector(selector) {
		return nil
	}
	return &metrics_core.RangeFunctionRequestDTO{
		Matchers: toMatcherDTOs(selector.LabelMatchers),
		Function: metrics_core.FunctionInstant,
		RangeMs:  lookbackDelta.Milliseconds(),
	}
}

// plainSelector: one metric's selector, with no offset, @ or experimental
// modifier.
func plainSelector(selector *parser.VectorSelector) bool {
	if selector.OriginalOffset != 0 || selector.OriginalOffsetExpr != nil || selector.Offset != 0 ||
		selector.Timestamp != nil || selector.StartOrEnd != 0 || selector.Anchored || selector.Smoothed {
		return false
	}
	for _, matcher := range selector.LabelMatchers {
		if matcher.Name == model.MetricNameLabel && matcher.Type == labels.MatchEqual {
			return true
		}
	}
	return false
}

func unwrapParens(node parser.Expr) parser.Expr {
	for {
		paren, ok := node.(*parser.ParenExpr)
		if !ok {
			return node
		}
		node = paren.Expr
	}
}

// walkPushable passes each pushable subtree of node, in a fixed order, to
// visit with the steps the engine evaluates it at, and puts what it
// returns in its place. A subquery's expression is evaluated at the
// subquery's own steps (the Synthetics p95 over a week); one with an
// offset, @ or the engine's default step is left alone.
func walkPushable(
	node parser.Expr,
	at evalWindow,
	visit func(parser.Expr, *metrics_core.RangeFunctionRequestDTO, evalWindow) parser.Expr,
) parser.Expr {
	if request := pushableRequest(node); request != nil {
		return visit(node, request, at)
	}
	switch n := node.(type) {
	case *parser.AggregateExpr:
		n.Expr = walkPushable(n.Expr, at, visit)
		if n.Param != nil {
			n.Param = walkPushable(n.Param, at, visit)
		}
	case *parser.BinaryExpr:
		n.LHS = walkPushable(n.LHS, at, visit)
		n.RHS = walkPushable(n.RHS, at, visit)
	case *parser.Call:
		for i, arg := range n.Args {
			n.Args[i] = walkPushable(arg, at, visit)
		}
	case *parser.ParenExpr:
		n.Expr = walkPushable(n.Expr, at, visit)
	case *parser.UnaryExpr:
		n.Expr = walkPushable(n.Expr, at, visit)
	case *parser.SubqueryExpr:
		if inner, ok := subqueryWindow(n, at); ok {
			n.Expr = walkPushable(n.Expr, inner, visit)
		}
	}
	return node
}

// subqueryWindow is when the engine evaluates subquery's expression inside
// outer, as promql's subqueryEvaluationTimes: outer's end truncated to its
// last step, from the first multiple of the subquery's step after
// outer's start minus the range. false for an offset, @, no explicit step
// (its default comes from the engine's options), or a step that isn't
// whole minutes: storage answers whole-minute steps from its partials,
// while a step near the sample interval returns as many rows as the
// samples and the engine reads those faster (a week at 30 s: 1.1 s pushed
// down, 0.6 s in the engine).
func subqueryWindow(subquery *parser.SubqueryExpr, outer evalWindow) (evalWindow, bool) {
	if subquery.Step <= 0 || subquery.Step%time.Minute != 0 || subquery.Range <= 0 ||
		subquery.OriginalOffset != 0 || subquery.Offset != 0 || subquery.Timestamp != nil || subquery.StartOrEnd != 0 {
		return evalWindow{}, false
	}
	interval := subquery.Step.Milliseconds()
	rangeMs := subquery.Range.Milliseconds()
	end := outer.endMs
	if outer.stepMs > 0 {
		end = outer.startMs + (outer.endMs-outer.startMs)/outer.stepMs*outer.stepMs
	}
	start := interval * ((outer.startMs - rangeMs) / interval)
	if start <= outer.startMs-rangeMs {
		start += interval
	}
	return evalWindow{startMs: start, endMs: end, stepMs: interval}, true
}

// evaluatePushdowns asks storage for every request, at most
// maxConcurrentPushdowns at once; the first error cancels the rest.
func evaluatePushdowns(
	ctx context.Context, projectID uuid.UUID, requests []*metrics_core.RangeFunctionRequestDTO,
) ([]pushdownOutcome, error) {
	repository := metrics_core.GetMetricCoreRepository()
	outcomes := make([]pushdownOutcome, len(requests))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	slots := make(chan struct{}, maxConcurrentPushdowns)
	for i, request := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			response, ok, err := repository.EvaluateRangeFunction(ctx, projectID, request)
			if err != nil {
				once.Do(func() {
					firstErr = err
					cancel()
				})
				return
			}
			outcomes[i] = pushdownOutcome{response: response, ok: ok}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return outcomes, nil
}

// pushdownQueryable serves the pushed-down results by name and everything
// else from base.
type pushdownQueryable struct {
	base    storage.Queryable
	results map[string]pushedResult
}

// pushedResult is storage's answer for one subtree and the steps it was
// evaluated at.
type pushedResult struct {
	response *metrics_core.RangeFunctionResponseDTO
	at       evalWindow
}

// evalWindow is when the engine evaluates an expression: every stepMs from
// startMs to endMs (0: once, at startMs).
type evalWindow struct {
	startMs, endMs, stepMs int64
}

func (q *pushdownQueryable) Querier(mint, maxt int64) (storage.Querier, error) {
	base, err := q.base.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	return &pushdownQuerier{Querier: base, results: q}, nil
}

type pushdownQuerier struct {
	storage.Querier
	results *pushdownQueryable
}

func (q *pushdownQuerier) Select(
	ctx context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher,
) storage.SeriesSet {
	for _, matcher := range matchers {
		if matcher.Name != model.MetricNameLabel || matcher.Type != labels.MatchEqual {
			continue
		}
		if result, ok := q.results.results[matcher.Value]; ok {
			return result.seriesSet(matcher.Value)
		}
	}
	return q.Querier.Select(ctx, sortSeries, hints, matchers...)
}

// seriesSet is the response as series with a point at every step: the
// value, or a stale marker so the engine's lookback doesn't carry the
// previous step's value into one storage left empty.
func (r pushedResult) seriesSet(name string) storage.SeriesSet {
	response := r.response
	step := r.at.stepMs
	if step <= 0 {
		step = 1
	}
	stale := math.Float64frombits(value.StaleNaN)
	series := make([]storage.Series, 0, len(response.Series))
	for _, result := range response.Series {
		withName := make(map[string]string, len(result.Labels)+1)
		for key, label := range result.Labels {
			withName[key] = label
		}
		withName[model.MetricNameLabel] = name
		values := make([]float64, 0, (r.at.endMs-r.at.startMs)/step+1)
		next := 0
		for t := r.at.startMs; t <= r.at.endMs; t += step {
			f := stale
			for next < len(result.Points) && result.Points[next].TimestampMs < t {
				next++
			}
			if next < len(result.Points) && result.Points[next].TimestampMs == t {
				f = result.Points[next].Value
			}
			values = append(values, f)
		}
		series = append(series, newStepSeries(labels.FromMap(withName), r.at.startMs, step, values))
	}
	sortByLabels(series)
	return &sliceSeriesSet{series: series, idx: -1}
}
