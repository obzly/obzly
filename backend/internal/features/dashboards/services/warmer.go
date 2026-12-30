package dashboards_services

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query/resultcache"
	"obzly/internal/telemetry"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
)

const (
	// warmEvery: a finished hour is in the cache at most this long after
	// QUERY_CACHE_DELAY_SECONDS lets it be cached.
	warmEvery = 10 * time.Minute
	// warmWindow is the range warmed, the one people open most; a stat with
	// trend also reads the window before it.
	warmWindow = 24 * time.Hour
	// Bucket counts the browser aims for (computeAutoBucketMs), so warmed
	// series use the buckets it asks for.
	seriesBuckets = 60
	trendBuckets  = 30
	// sharedWarmDelay: shared panels warm this long after a step boundary,
	// once the browser's aligned window is the next one.
	sharedWarmDelay = 2 * time.Second
	// sharedWarmBudget is how long a pass over the shared panels may run: half
	// of what their results last. A pass that took longer than that kept a
	// replica busy all day for results that had expired by the time they came.
	sharedWarmBudget = resultcache.MaxStep / 2
	// A panel that failed or didn't finish in a pass is tried again after
	// sharedWarmRetryFirst, then after twice as long each time up to
	// sharedWarmRetry: one bad run may be a blip, a slow panel stays slow.
	sharedWarmRetryFirst = 2 * resultcache.MaxStep
	sharedWarmRetry      = 6 * time.Hour
)

// niceBucketsMs mirrors the browser's NICE_INTERVALS_MS (bucketInterval.ts).
var niceBucketsMs = []int64{
	1_000, 5_000, 10_000, 15_000, 30_000,
	60_000, 2 * 60_000, 5 * 60_000, 10 * 60_000, 15 * 60_000, 30 * 60_000,
	3_600_000, 2 * 3_600_000, 3 * 3_600_000, 6 * 3_600_000, 12 * 3_600_000,
	86_400_000, 2 * 86_400_000, 7 * 86_400_000, 30 * 86_400_000,
}

// warmMeasures are the measures the query cache keeps by hour: warming a
// distinct count or a percentile would rescan its whole range every pass.
var warmMeasures = map[logs_core.AggregationMeasure]bool{
	"": true, logs_core.AggregationMeasureCount: true, logs_core.AggregationMeasureSum: true,
	logs_core.AggregationMeasureAvg: true, logs_core.AggregationMeasureMin: true, logs_core.AggregationMeasureMax: true,
}

// Warmer computes kept-warm dashboards' logs panels over the last day, every
// warmEvery, as the browser would ask for them: each finished hour lands in
// the query cache, so opening the dashboard reads only the current hour.
type Warmer struct {
	dashboards interface {
		ListKeptWarm() ([]*dashboards_models.Dashboard, error)
	}
	aggregate func(context.Context, uuid.UUID, *logs_core.AggregationRequestDTO) error
	now       func() time.Time
	log       *slog.Logger
	// shared is DashboardService.warmSharedPanel.
	shared func(context.Context, uuid.UUID, *dashboards_dto.PanelQueryRequestDTO) (time.Duration, error)
	costs  warmCosts
	// sharedBudget is sharedWarmBudget, less in tests.
	sharedBudget time.Duration
}

// sharedWarmPanel is one panel of a shared pass.
type sharedWarmPanel struct {
	id          string
	projectID   uuid.UUID
	dashboardID uuid.UUID
	request     *dashboards_dto.PanelQueryRequestDTO
	cost        warmCost
}

var warmer = &Warmer{
	dashboardRepository,
	func(ctx context.Context, projectID uuid.UUID, request *logs_core.AggregationRequestDTO) error {
		_, err := logs_core.GetLogCoreRepository().ExecuteAggregation(ctx, projectID, request)
		return err
	},
	func() time.Time { return time.Now().UTC() },
	logger.GetLogger(),
	dashboardService.warmSharedPanel,
	valkeyWarmCosts{cache.GetCache()},
	sharedWarmBudget,
}

func GetWarmer() *Warmer {
	return warmer
}

// Start warms on one replica at a time. It runs where the query cache is
// (replicas serving the API); with the cache off it does nothing.
func (w *Warmer) Start(ctx context.Context) {
	if config.GetEnv().QueryResultCache.On() {
		go w.keepSharedWarm(ctx)
	}
	if config.GetEnv().QueryCacheTTL <= 0 {
		w.log.Info("Keeping dashboards' log panels warm is off: QUERY_CACHE_TTL_HOURS is 0")
		return
	}
	go func() {
		ticker := time.NewTicker(warmEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), "dashboard-keep-warm", warmEvery,
					2*warmEvery, w.WarmOnce)
				if err != nil {
					w.log.Warn("Keeping dashboards warm failed", "error", err)
				}
			}
		}
	}()
}

// WarmOnce runs every kept-warm dashboard's warmable panels once, one at a
// time, and one query once however many panels ask for it. A panel that
// fails is logged and skipped.
func (w *Warmer) WarmOnce(ctx context.Context) error {
	dashboards, err := w.dashboards.ListKeptWarm()
	if err != nil {
		return err
	}
	// Ends on the last hour the cache takes, so every hour warmed is whole.
	to := w.now().Add(-config.GetEnv().QueryCacheDelay).Truncate(time.Hour)
	ran := map[string]bool{}
	for _, dashboard := range dashboards {
		unset := unsetOnOpen(dashboard.Variables)
		for _, tab := range dashboard.Tabs {
			for _, panel := range tab.Panels {
				panel.Query = WithoutUnsetConditions(panel.Query, unset)
				for _, request := range warmRequests(panel, to) {
					if err := ctx.Err(); err != nil {
						return err
					}
					id := resultcache.Key("warm-logs", dashboard.ProjectID, request)
					if ran[id] {
						continue
					}
					ran[id] = true
					if err := w.aggregate(ctx, dashboard.ProjectID, request); err != nil {
						w.log.Debug("Warming a dashboard panel failed", "dashboard", dashboard.ID,
							"panel", panel.ID, "error", err)
					}
				}
			}
		}
	}
	return nil
}

// keepSharedWarm runs kept-warm dashboards' SQL, span and metric panels just
// after each result-cache step boundary (on one replica), so their results
// over the day the browser opens are kept for that whole step.
func (w *Warmer) keepSharedWarm(ctx context.Context) {
	for {
		now := w.now()
		next := now.Truncate(resultcache.MaxStep).Add(resultcache.MaxStep + sharedWarmDelay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(next.Sub(now)):
		}
		_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), "dashboard-keep-warm-shared",
			resultcache.MaxStep/2, resultcache.MaxStep, w.WarmSharedOnce)
		if err != nil {
			w.log.Warn("Keeping dashboards' SQL, span and metric panels warm failed", "error", err)
		}
	}
}

// WarmSharedOnce runs kept-warm dashboards' SQL, span and metric panels over
// the last day once, as the browser asks for them, one at a time, for at most
// sharedBudget, in warmCost.turn's order. A panel that doesn't fit in what is
// left, or failed lately, is skipped, and runs when someone opens it.
func (w *Warmer) WarmSharedOnce(ctx context.Context) error {
	dashboards, err := w.dashboards.ListKeptWarm()
	if err != nil {
		return err
	}
	panels := w.sharedPanels(ctx, dashboards)
	passCtx, cancel := context.WithTimeout(ctx, w.sharedBudget)
	defer cancel()
	deadline, _ := passCtx.Deadline()
	for _, panel := range panels {
		if err := ctx.Err(); err != nil {
			return err
		}
		if left := time.Until(deadline); left <= 0 || panel.cost.Took > left || panel.cost.RetryAt.After(w.now()) {
			telemetry.DashboardWarmPanels.WithLabelValues(telemetry.ResultSkipped).Inc()
			continue
		}
		took, err := w.shared(passCtx, panel.projectID, panel.request)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		w.recordShared(ctx, panel, took, passCtx.Err() != nil, err)
	}
	return nil
}

// sharedPanels are the panels of a shared pass in the order they run, each
// query once: two copies of a dashboard cost as much as one.
func (w *Warmer) sharedPanels(ctx context.Context, dashboards []*dashboards_models.Dashboard) []sharedWarmPanel {
	to := w.now()
	var panels []sharedWarmPanel
	var ids []string
	seen := map[string]bool{}
	for _, dashboard := range dashboards {
		unset := unsetOnOpen(dashboard.Variables)
		for _, tab := range dashboard.Tabs {
			for _, panel := range tab.Panels {
				panel.Query = WithoutUnsetConditions(panel.Query, unset)
				request := sharedWarmRequest(panel, to)
				if request == nil {
					continue
				}
				// Its cache key over a fixed window: the same in every pass.
				_, id, _ := sharedPanelEntry(dashboard.ProjectID, sharedWarmRequest(panel, time.Unix(0, 0).UTC()))
				if seen[id] {
					continue
				}
				seen[id] = true
				ids = append(ids, id)
				panels = append(panels, sharedWarmPanel{
					id: id, projectID: dashboard.ProjectID, dashboardID: dashboard.ID, request: request,
				})
			}
		}
	}
	costs := w.costs.Get(ctx, ids)
	for i := range panels {
		panels[i].cost = costs[panels[i].id]
	}
	slices.SortStableFunc(panels, func(a, b sharedWarmPanel) int {
		return cmp.Or(cmp.Compare(a.cost.turn(), b.cost.turn()), cmp.Compare(a.cost.Took, b.cost.Took))
	})
	return panels
}

// recordShared keeps what running panel showed for the next passes; cutOff:
// the pass ended meanwhile.
func (w *Warmer) recordShared(
	ctx context.Context, panel sharedWarmPanel, took time.Duration, cutOff bool, err error,
) {
	if err == nil {
		telemetry.DashboardWarmPanels.WithLabelValues(telemetry.ResultOK).Inc()
		if took > 0 { // else its result was kept already
			w.costs.Keep(ctx, panel.id, warmCost{Took: took})
		}
		return
	}
	telemetry.DashboardWarmPanels.WithLabelValues(telemetry.ResultError).Inc()
	if took <= 0 || errors.Is(err, querylimit.ErrTooManyQueries) {
		// Being run for someone who opened it, or this replica is busy.
		w.log.Debug("Warming a dashboard panel failed", "dashboard", panel.dashboardID,
			"panel", panel.request.Panel.ID, "error", err)
		return
	}
	if cutOff && panel.cost == (warmCost{}) && took < w.sharedBudget/2 {
		// New, and last in a full pass: it goes by how far it got next time,
		// or a quick panel would only ever get the few seconds left over.
		w.costs.Keep(ctx, panel.id, warmCost{Took: took, AtLeast: true})
		return
	}
	now := w.now()
	cost := panel.cost.failed(now)
	w.costs.Keep(ctx, panel.id, cost)
	w.log.Info("Keep fast leaves out a dashboard panel that failed or takes too long to refresh",
		"dashboard", panel.dashboardID, "panel", panel.request.Panel.ID, "ranFor", took.Round(time.Millisecond),
		"failures", cost.Failures, "retryIn", cost.RetryAt.Sub(now), "reason", warmFailureReason(cutOff, err))
}

// warmFailureReason is err for the log. The text of an error in the panel's
// own query can quote a log's values (a failed cast), so it stays out.
func warmFailureReason(cutOff bool, err error) string {
	switch {
	case cutOff:
		return "not done when the pass ended"
	case errors.Is(err, ErrPanelQueryFailed), errors.Is(err, logs_core.ErrSQLOutOfMemory),
		errors.Is(err, context.DeadlineExceeded):
		return err.Error()
	default:
		return "the panel's query is invalid"
	}
}

// sharedWarmRequest is the request the browser sends for a SQL, span or
// metric panel over the last day ending at to (nil for any other panel, or
// one whose query still has variables).
func sharedWarmRequest(panel dashboards_models.Panel, to time.Time) *dashboards_dto.PanelQueryRequestDTO {
	if !sharedSources[panel.EffectiveSource()] || usesVariables(panel.Query) ||
		strings.Contains(panel.SQL+panel.PromQuery, "${") {
		return nil
	}
	from := to.Add(-warmWindow)
	shaped := panel
	if shaped.BucketMs <= 0 {
		switch panel.Type {
		case dashboards_models.PanelTypeLine, dashboards_models.PanelTypeBar, dashboards_models.PanelTypeStackedBar,
			dashboards_models.PanelTypeStatusStrip:
			shaped.BucketMs = autoBucketMs(warmWindow, seriesBuckets)
		case dashboards_models.PanelTypeStatTrend:
			shaped.BucketMs = autoBucketMs(warmWindow, trendBuckets)
		}
	}
	return &dashboards_dto.PanelQueryRequestDTO{Panel: shaped, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}}
}

// warmRequests are the aggregations the browser runs for panel over the
// last day ending at to (none for a panel warming can't help).
func warmRequests(panel dashboards_models.Panel, to time.Time) []*logs_core.AggregationRequestDTO {
	if panel.EffectiveSource() != dashboards_models.PanelSourceLogs || !warmMeasures[panel.Measure] ||
		usesVariables(panel.Query) {
		return nil
	}
	request := func(bucketMs int64, window time.Duration) *logs_core.AggregationRequestDTO {
		from := to.Add(-window)
		shaped := panel
		shaped.BucketMs = bucketMs
		return logAggregationRequest(&dashboards_dto.PanelQueryRequestDTO{
			Panel: shaped, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
		})
	}
	bucketMs := panel.BucketMs
	switch panel.Type {
	case dashboards_models.PanelTypeLine, dashboards_models.PanelTypeBar, dashboards_models.PanelTypeStackedBar,
		dashboards_models.PanelTypeStatusStrip:
		if bucketMs <= 0 {
			bucketMs = autoBucketMs(warmWindow, seriesBuckets)
		}
		return []*logs_core.AggregationRequestDTO{request(bucketMs, warmWindow)}
	case dashboards_models.PanelTypeStatTrend:
		if bucketMs <= 0 {
			bucketMs = autoBucketMs(warmWindow, trendBuckets)
		}
		// Its total over this window and the one before share hourly partitions.
		return []*logs_core.AggregationRequestDTO{request(bucketMs, warmWindow), request(0, 2*warmWindow)}
	default:
		return []*logs_core.AggregationRequestDTO{request(0, warmWindow)}
	}
}

// autoBucketMs is the browser's computeAutoBucketMs for a window.
func autoBucketMs(window time.Duration, target int64) int64 {
	raw := float64(window.Milliseconds()) / float64(target)
	for _, interval := range niceBucketsMs {
		if float64(interval) >= raw {
			return interval
		}
	}
	return niceBucketsMs[len(niceBucketsMs)-1]
}

// usesVariables: the browser fills ${key} in, so the saved query isn't what
// anyone opens (conditions on unset variables are left out before this).
func usesVariables(query *logs_core.QueryNode) bool {
	if query == nil {
		return false
	}
	encoded, err := json.Marshal(query)
	return err != nil || strings.Contains(string(encoded), "${")
}
