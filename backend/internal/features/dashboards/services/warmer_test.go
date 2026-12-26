package dashboards_services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query/resultcache"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type keptWarm []*dashboards_models.Dashboard

func (k keptWarm) ListKeptWarm() ([]*dashboards_models.Dashboard, error) { return k, nil }

type memoryWarmCosts map[string]warmCost

func (c memoryWarmCosts) Get(context.Context, []string) map[string]warmCost {
	return maps.Clone(c)
}

func (c memoryWarmCosts) Keep(_ context.Context, id string, cost warmCost) { c[id] = cost }

// sharedWarmer warms SQL panels, each named by its SQL; run says how long
// one takes.
func sharedWarmer(
	dashboards keptWarm, costs warmCosts, budget time.Duration, run func(context.Context, string) (time.Duration, error),
) *Warmer {
	return &Warmer{
		dashboards: dashboards,
		now:        func() time.Time { return time.Date(2026, 12, 15, 10, 5, 2, 0, time.UTC) },
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		shared: func(
			ctx context.Context, _ uuid.UUID, request *dashboards_dto.PanelQueryRequestDTO,
		) (time.Duration, error) {
			return run(ctx, request.Panel.SQL)
		},
		costs: costs, sharedBudget: budget,
	}
}

func sqlDashboard(projectID uuid.UUID, queries ...string) *dashboards_models.Dashboard {
	panels := make([]dashboards_models.Panel, len(queries))
	for i, sql := range queries {
		panels[i] = dashboards_models.Panel{ID: uuid.NewString(), Type: dashboards_models.PanelTypeTable,
			Source: dashboards_models.PanelSourceLogsSQL, SQL: sql}
	}
	return &dashboards_models.Dashboard{ID: uuid.New(), ProjectID: projectID,
		Tabs: dashboards_models.Tabs{{Panels: panels}}}
}

// A pass asks for what the browser asks for over the last day (the buckets
// it picks, a trend's previous window), ending on the last hour the cache
// takes, and skips panels warming can't help.
func Test_WarmOnce_AsksForTheBrowsersAggregationsOverWholeHours(t *testing.T) {
	projectID := uuid.New()
	level := &logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition,
		Condition: &logs_core.ConditionNode{Field: "level", Operator: logs_core.ConditionOperatorEquals, Value: "error"}}
	variable := &logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition,
		Condition: &logs_core.ConditionNode{Field: "host", Operator: logs_core.ConditionOperatorEquals, Value: "${host}"}}
	panels := []dashboards_models.Panel{
		{ID: "series", Type: dashboards_models.PanelTypeLine, Query: level},
		{ID: "trend", Type: dashboards_models.PanelTypeStatTrend},
		{ID: "top", Type: dashboards_models.PanelTypeRankedList, GroupField: "host", Limit: 10},
		{ID: "fixed", Type: dashboards_models.PanelTypeBar, BucketMs: 900_000},
		{ID: "largest", Type: dashboards_models.PanelTypeStat, Measure: logs_core.AggregationMeasureMax, MeasureField: "size"},
		{ID: "distinct", Type: dashboards_models.PanelTypeStat, Measure: logs_core.AggregationMeasureDistinct, MeasureField: "ip"},
		{ID: "p95", Type: dashboards_models.PanelTypeLine, Measure: logs_core.AggregationMeasureP95, MeasureField: "size"},
		{ID: "variable", Type: dashboards_models.PanelTypeStat, Query: variable},
		{ID: "sql", Type: dashboards_models.PanelTypeTable, Source: dashboards_models.PanelSourceLogsSQL, SQL: "SELECT 1"},
		{ID: "metrics", Type: dashboards_models.PanelTypeLine, Source: dashboards_models.PanelSourceMetrics, PromQuery: "up"},
	}
	type asked struct {
		project  uuid.UUID
		bucketMs int64
		window   time.Duration
		to       time.Time
		measure  logs_core.AggregationMeasure
	}
	var requests []asked
	now := time.Date(2026, 12, 15, 10, 3, 0, 0, time.UTC)
	w := &Warmer{
		dashboards: keptWarm{{ProjectID: projectID, Tabs: dashboards_models.Tabs{{Panels: panels}}}},
		aggregate: func(_ context.Context, project uuid.UUID, request *logs_core.AggregationRequestDTO) error {
			requests = append(requests, asked{project, request.BucketMs,
				request.TimeRange.To.Sub(*request.TimeRange.From), *request.TimeRange.To, request.Measure})
			return nil
		},
		now: func() time.Time { return now },
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	require.NoError(t, w.WarmOnce(context.Background()))

	// 10:03 less the cache delay is before 10:00: the last whole cacheable hour ends at 09:00.
	end := now.Add(-config.GetEnv().QueryCacheDelay).Truncate(time.Hour)
	day := 24 * time.Hour
	assert.Equal(t, []asked{
		{projectID, 30 * 60 * 1000, day, end, ""},
		{projectID, 3_600_000, day, end, ""},
		{projectID, 0, 2 * day, end, ""},
		{projectID, 0, day, end, ""},
		{projectID, 900_000, day, end, ""},
		{projectID, 0, day, end, logs_core.AggregationMeasureMax},
	}, requests)
}

func Test_AutoBucketMs_MatchesTheBrowser(t *testing.T) {
	assert.Equal(t, int64(30*60*1000), autoBucketMs(24*time.Hour, 60))
	assert.Equal(t, int64(3_600_000), autoBucketMs(24*time.Hour, 30))
	assert.Equal(t, int64(60_000), autoBucketMs(time.Hour, 60))
	assert.Equal(t, int64(30*86_400_000), autoBucketMs(10*365*24*time.Hour, 60))
}

// Two copies of a dashboard cost as much as one; another project's doesn't
// share their results.
func Test_WarmSharedOnce_IdenticalPanels_RunOnce(t *testing.T) {
	projectID := uuid.New()
	var ran []string
	w := sharedWarmer(keptWarm{
		sqlDashboard(projectID, "a", "b"), sqlDashboard(projectID, "a", "b"), sqlDashboard(uuid.New(), "a"),
	}, memoryWarmCosts{}, time.Minute, func(_ context.Context, sql string) (time.Duration, error) {
		ran = append(ran, sql)
		return time.Second, nil
	})
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Equal(t, []string{"a", "b", "a"}, ran)
}

func Test_WarmOnce_IdenticalPanels_RunOnce(t *testing.T) {
	projectID := uuid.New()
	copyOf := func() *dashboards_models.Dashboard {
		return &dashboards_models.Dashboard{ID: uuid.New(), ProjectID: projectID,
			Tabs: dashboards_models.Tabs{{Panels: []dashboards_models.Panel{
				{ID: uuid.NewString(), Type: dashboards_models.PanelTypeRankedList, GroupField: "host", Limit: 10},
				{ID: uuid.NewString(), Type: dashboards_models.PanelTypeRankedList, GroupField: "path", Limit: 10},
			}}}}
	}
	var ran []string
	w := &Warmer{
		dashboards: keptWarm{copyOf(), copyOf()},
		aggregate: func(_ context.Context, _ uuid.UUID, request *logs_core.AggregationRequestDTO) error {
			ran = append(ran, request.GroupField)
			return nil
		},
		now: func() time.Time { return time.Date(2026, 12, 15, 10, 3, 0, 0, time.UTC) },
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	require.NoError(t, w.WarmOnce(context.Background()))
	assert.Equal(t, []string{"host", "path"}, ran)
}

// The quickest run first, one that takes longer than a pass is left out, and
// one never run waits until the known ones had their turn.
func Test_WarmSharedOnce_RunsWhatFitsQuickestFirst(t *testing.T) {
	takes := map[string]time.Duration{"slow": time.Hour, "medium": 20 * time.Second, "quick": time.Second, "new": time.Second}
	costs := memoryWarmCosts{}
	var ran []string
	run := func(_ context.Context, sql string) (time.Duration, error) {
		ran = append(ran, sql)
		return takes[sql], nil
	}
	projectID := uuid.New()
	learn := sharedWarmer(keptWarm{sqlDashboard(projectID, "slow", "medium", "quick")}, costs, time.Minute, run)
	require.NoError(t, learn.WarmSharedOnce(context.Background()))
	require.Len(t, costs, 3)

	ran = nil
	next := sharedWarmer(keptWarm{sqlDashboard(projectID, "new", "slow", "medium", "quick")}, costs, time.Minute, run)
	require.NoError(t, next.WarmSharedOnce(context.Background()))
	assert.Equal(t, []string{"quick", "medium", "new"}, ran)
}

// A panel still running when the pass ends is stopped, and left out of the
// next pass; one whose result was kept already teaches nothing.
func Test_WarmSharedOnce_WhenAPanelOutlastsThePass_StopsAndLeavesItOut(t *testing.T) {
	costs := memoryWarmCosts{}
	var ran []string
	w := sharedWarmer(keptWarm{sqlDashboard(uuid.New(), "kept", "endless", "after")}, costs, 100*time.Millisecond,
		func(ctx context.Context, sql string) (time.Duration, error) {
			ran = append(ran, sql)
			if sql != "endless" {
				return 0, nil
			}
			started := time.Now()
			<-ctx.Done()
			return time.Since(started), ctx.Err()
		})
	started := time.Now()
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, []string{"kept", "endless"}, ran, "the pass is over")
	require.Len(t, costs, 1)

	ran = nil
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Equal(t, []string{"kept", "after"}, ran)
}

// A pass that is cancelled (shutdown, a lost lock) says nothing about the
// panel it was running.
func Test_WarmSharedOnce_WhenCancelled_KeepsNoCost(t *testing.T) {
	costs := memoryWarmCosts{}
	ctx, cancel := context.WithCancel(context.Background())
	w := sharedWarmer(keptWarm{sqlDashboard(uuid.New(), "a", "b")}, costs, time.Minute,
		func(context.Context, string) (time.Duration, error) {
			cancel()
			return time.Second, errors.New("interrupted")
		})
	require.ErrorIs(t, w.WarmSharedOnce(ctx), context.Canceled)
	assert.Empty(t, costs)
}

// A panel that keeps failing well within the pass is tried less and less
// often, up to every sharedWarmRetry, and never holds up the good ones. One
// good run puts it back at once.
func Test_WarmSharedOnce_WhenAPanelKeepsFailing_BacksOff(t *testing.T) {
	costs := memoryWarmCosts{}
	now := time.Date(2026, 12, 15, 0, 0, 2, 0, time.UTC)
	broken := true
	var ran []string
	w := sharedWarmer(keptWarm{sqlDashboard(uuid.New(), "flaky", "good")}, costs, time.Minute,
		func(_ context.Context, sql string) (time.Duration, error) {
			ran = append(ran, sql)
			if sql == "flaky" && broken {
				return 5 * time.Second, errors.New("failed")
			}
			return 10 * time.Second, nil
		})
	w.now = func() time.Time { return now }
	var tried []int
	for pass := range 24 * 12 {
		ran = nil
		require.NoError(t, w.WarmSharedOnce(context.Background()))
		require.Contains(t, ran, "good")
		if slices.Contains(ran, "flaky") {
			tried = append(tried, pass*5)
			if pass > 0 {
				require.Equal(t, []string{"good", "flaky"}, ran, "after the panel known to run well")
			}
		}
		now = now.Add(resultcache.MaxStep)
	}
	assert.Equal(t, []int{0, 10, 30, 70, 150, 310, 630, 990, 1350}, tried, "minutes after the first")

	broken, now = false, now.Add(sharedWarmRetry)
	for range 3 {
		ran = nil
		require.NoError(t, w.WarmSharedOnce(context.Background()))
		assert.ElementsMatch(t, []string{"good", "flaky"}, ran)
		now = now.Add(resultcache.MaxStep)
	}
}

// One failure costs a quick panel a pass or two, not its place; a replica too
// busy to run it says nothing about the panel.
func Test_WarmSharedOnce_WhenAPanelFailsOnce_KeepsItsCost(t *testing.T) {
	costs := memoryWarmCosts{}
	var fail error
	w := sharedWarmer(keptWarm{sqlDashboard(uuid.New(), "panel")}, costs, time.Minute,
		func(context.Context, string) (time.Duration, error) { return 20 * time.Second, fail })
	cost := func() warmCost {
		require.Len(t, costs, 1)
		return slices.Collect(maps.Values(costs))[0]
	}
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	require.Equal(t, warmCost{Took: 20 * time.Second}, cost())

	fail = fmt.Errorf("busy: %w", querylimit.ErrTooManyQueries)
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	require.Equal(t, warmCost{Took: 20 * time.Second}, cost())

	fail = errors.New("a blip")
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Equal(t, warmCost{Took: 20 * time.Second, Failures: 1, RetryAt: w.now().Add(sharedWarmRetryFirst)}, cost())
}

// On a busy Site known panels fill the pass, and a new one gets only what is
// left: cut off there, it goes first in the next pass, where a quick one
// earns its place and a slow one goes last.
func Test_WarmSharedOnce_WhenANewPanelIsCutOffAtTheEnd_GetsAFullTry(t *testing.T) {
	const budget = 400 * time.Millisecond
	for name, tc := range map[string]struct {
		takes time.Duration
		want  func(warmCost) bool
	}{
		"quick": {120 * time.Millisecond, func(c warmCost) bool { return c.turn() == 0 && !c.AtLeast }},
		"slow":  {time.Hour, func(c warmCost) bool { return c.turn() == 2 && c.Failures == 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			takes := map[string]time.Duration{"known": 330 * time.Millisecond, "new": tc.takes}
			costs := memoryWarmCosts{}
			var ran []string
			run := func(ctx context.Context, sql string) (time.Duration, error) {
				ran = append(ran, sql)
				started := time.Now()
				select {
				case <-ctx.Done():
				case <-time.After(takes[sql]):
				}
				return time.Since(started), ctx.Err()
			}
			projectID := uuid.New()
			require.NoError(t, sharedWarmer(keptWarm{sqlDashboard(projectID, "known")}, costs, budget, run).
				WarmSharedOnce(context.Background()))
			known := slices.Collect(maps.Keys(costs))[0]
			w := sharedWarmer(keptWarm{sqlDashboard(projectID, "known", "new")}, costs, budget, run)

			ran = nil
			require.NoError(t, w.WarmSharedOnce(context.Background()))
			require.Equal(t, []string{"known", "new"}, ran)
			ran = nil
			require.NoError(t, w.WarmSharedOnce(context.Background()))
			require.Equal(t, "new", ran[0])
			for id, cost := range costs {
				if id != known {
					assert.True(t, tc.want(cost), "%+v", cost)
				}
			}
		})
	}
}

// One failure doesn't cost a panel that ran well its turn; two do.
func Test_WarmCostTurn_ForgivesOneFailure(t *testing.T) {
	now := time.Now().UTC()
	good := warmCost{Took: time.Second}
	assert.Equal(t, 0, good.turn())
	assert.Equal(t, 0, good.failed(now).turn())
	assert.Equal(t, 2, good.failed(now).failed(now).turn())
	assert.Equal(t, 1, warmCost{}.turn())
	assert.Equal(t, 2, warmCost{}.failed(now).turn())
	assert.Equal(t, 2, warmCost{Took: time.Second, AtLeast: true}.failed(now).turn())
}

// A failed cast quotes the log value it failed on.
func Test_WarmFailureReason_LeavesOutTheQuerysOwnErrors(t *testing.T) {
	own := panelQueryError(errors.New("invalid query: could not convert string 'jane@example.com' to INT32"))
	assert.NotContains(t, warmFailureReason(false, own), "jane")
	storage := panelQueryError(errors.New("no executor"))
	assert.Contains(t, warmFailureReason(false, storage), "no executor")
	assert.Contains(t, warmFailureReason(true, own), "pass ended")
}

func Test_ValkeyWarmCosts_AreSharedAndExpire(t *testing.T) {
	ctx := context.Background()
	costs, good, bad := valkeyWarmCosts{cache.GetCache()}, uuid.NewString(), uuid.NewString()
	assert.Empty(t, costs.Get(ctx, nil))
	ok := warmCost{Took: 90 * time.Second}
	failed := ok.failed(time.Now().UTC().Truncate(time.Second))
	never, neverRan := uuid.NewString(), warmCost{}.failed(time.Now().UTC().Truncate(time.Second))
	costs.Keep(ctx, good, ok)
	costs.Keep(ctx, bad, failed)
	costs.Keep(ctx, never, neverRan)

	assert.Equal(t, map[string]warmCost{good: ok, bad: failed, never: neverRan},
		valkeyWarmCosts{cache.GetCache()}.Get(ctx, []string{good, bad, never, uuid.NewString()}))
	for id, kept := range map[string]time.Duration{
		good: warmCostKept, bad: sharedWarmRetryFirst + warmCostKept, never: warmFailureKept,
	} {
		left, err := cache.GetCache().Do(ctx, cache.GetCache().B().Pttl().Key(warmCostPrefix+id).Build()).AsInt64()
		require.NoError(t, err)
		assert.InDelta(t, kept.Milliseconds(), left, 60_000)
	}
}
