package metrics_promql

import (
	"context"
	"strings"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"

	"github.com/google/uuid"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Synthetics p95 is a quantile over a subquery: its inner aggregation
// is evaluated in storage at the subquery's own steps (aligned to its step,
// after the window start), not from every raw sample in the engine.
func Test_PushDown_SubqueryExpression_IsEvaluatedInStorageAtTheSubquerySteps(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Minute).Add(-7*time.Second - 123*time.Millisecond)
	var samples []*metrics_core.MetricSample
	for offset := 40 * time.Minute; offset >= 0; offset -= 30 * time.Second {
		for _, location := range []string{"loc-a", "loc-b"} {
			samples = append(samples, &metrics_core.MetricSample{
				ID: uuid.New(), MetricName: "synthetics_duration_seconds",
				Labels: map[string]string{"check_id": "c1", "location": location, "phase": "total"},
				Value:  float64(offset / time.Second), Timestamp: at.Add(-offset),
				Type: metrics_core.MetricTypeGauge,
			})
		}
	}
	projectID := uuid.New()
	for _, sample := range samples {
		sample.ProjectID = projectID
	}
	require.NoError(t, metrics_core.GetMetricCoreRepository().StoreSamplesBatch(
		map[uuid.UUID][]*metrics_core.MetricSample{projectID: samples}))
	require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())

	const expression = `max by (check_id) (quantile_over_time(0.95, ` +
		`(max by (check_id, location) (max_over_time(synthetics_duration_seconds{phase="total"}[2m])))[30m:2m]))`
	queryable, rewritten, err := pushDown(context.Background(), projectID, expression, at.UnixMilli(), at.UnixMilli(), 0)
	require.NoError(t, err)

	pushed, ok := queryable.(*pushdownQueryable)
	require.True(t, ok, "the subquery's expression was pushed down: %s", rewritten)
	require.Len(t, pushed.results, 1)
	assert.True(t, strings.Contains(rewritten, pushdownPrefix+"0__"), rewritten)
	result := pushed.results[pushdownPrefix+"0__"]
	step := (2 * time.Minute).Milliseconds()
	first := (at.UnixMilli() - (30 * time.Minute).Milliseconds()) / step * step
	if first <= at.UnixMilli()-(30*time.Minute).Milliseconds() {
		first += step
	}
	assert.Equal(t, evalWindow{startMs: first, endMs: at.UnixMilli(), stepMs: step}, result.at)
	require.Len(t, result.response.Series, 2, "one series per location")
	assert.Len(t, result.response.Series[0].Points, 15, "a value at every 2-minute step of the 30 minutes")

	// And the engine answers the same through it as from every sample.
	engine := GetEngine()
	reference, err := engine.NewInstantQuery(context.Background(), NewQueryable(projectID), nil, expression, at)
	require.NoError(t, err)
	defer reference.Close()
	want := reference.Exec(context.Background())
	require.NoError(t, want.Err)
	query, err := NewInstantQuery(context.Background(), projectID, expression, at)
	require.NoError(t, err)
	defer query.Close()
	got := query.Exec(context.Background())
	require.NoError(t, got.Err)
	assert.Equal(t, want.Value.String(), got.Value.String())
}

// Subquery steps follow promql's subqueryEvaluationTimes: the parent's end
// cut to its last step, from the first multiple of the subquery step after
// the parent's start minus the range; offsets, @, default steps and steps
// that aren't whole minutes are left to the engine.
func Test_SubqueryWindow_FollowsTheEngine(t *testing.T) {
	parse := func(text string) *parser.SubqueryExpr {
		expr, err := queryParser.ParseExpr(text)
		require.NoError(t, err)
		call := expr.(*parser.Call)
		return call.Args[len(call.Args)-1].(*parser.SubqueryExpr)
	}
	subquery := parse(`max_over_time((sum(up))[10m:1m])`)

	window, ok := subqueryWindow(subquery, evalWindow{startMs: 1_000_030_500, endMs: 1_000_030_500})
	require.True(t, ok)
	assert.Equal(t, evalWindow{startMs: 999_480_000, endMs: 1_000_030_500, stepMs: 60_000}, window)

	window, ok = subqueryWindow(subquery, evalWindow{startMs: 1_000_200_000, endMs: 1_000_500_000, stepMs: 70_000})
	require.True(t, ok)
	assert.Equal(t, evalWindow{startMs: 999_660_000, endMs: 1_000_480_000, stepMs: 60_000}, window,
		"exactly on a step: that step is outside the left-open window")

	for _, text := range []string{
		`max_over_time((sum(up))[10m:1m] offset 5m)`,
		`max_over_time((sum(up))[10m:1m] @ 1000)`,
		`max_over_time((sum(up))[10m:])`,
		`max_over_time((sum(up))[10m:30s])`,
	} {
		_, ok := subqueryWindow(parse(text), evalWindow{startMs: 1_000_000_000, endMs: 1_000_000_000})
		assert.False(t, ok, text)
	}
}
