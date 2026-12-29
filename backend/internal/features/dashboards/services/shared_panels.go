package dashboards_services

import (
	"context"
	"time"

	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query/resultcache"

	"github.com/google/uuid"
)

// warmSQLThreads: a pass runs for up to half of every step, and on more
// threads its SQL panels slowed the ingest of the replica they ran on.
const warmSQLThreads = 1

// sharedSources are the panel sources whose results replicas share
// (resultcache): log panels have their own per-hour partition cache.
var sharedSources = map[dashboards_models.PanelSource]bool{
	dashboards_models.PanelSourceLogsSQL: true,
	dashboards_models.PanelSourceSpans:   true,
	dashboards_models.PanelSourceMetrics: true,
}

// sharedPanelQuery runs a SQL, span or metric panel once per aligned window
// across replicas and keeps its result for one step (resultcache). The caller
// has checked access. It takes the user's panel slot while it runs here; a
// SQL panel also takes one of its project's SQL slots.
func (s *DashboardService) sharedPanelQuery(
	ctx context.Context,
	projectID uuid.UUID,
	request *dashboards_dto.PanelQueryRequestDTO,
	userID uuid.UUID,
) (*dashboards_dto.PanelQueryResponseDTO, error) {
	shaped, key, ttl := sharedPanelEntry(projectID, request)
	return resultcache.DoJSON(ctx, s.results, key, ttl,
		func(ctx context.Context) (*dashboards_dto.PanelQueryResponseDTO, error) {
			release, err := s.panelQueryLimiter.Acquire(ctx, userID)
			if err != nil {
				return nil, err
			}
			defer release()
			if shaped.Panel.EffectiveSource() == dashboards_models.PanelSourceLogsSQL {
				release, err := s.sqlLimiter.AcquireFor(ctx, userID, projectID)
				if err != nil {
					return nil, err
				}
				defer release()
			}
			return s.executeSharedPanel(ctx, projectID, shaped, 0)
		})
}

// warmSharedPanel is sharedPanelQuery in the background: it takes no slots.
// took is how long the panel ran here (0: its result was kept already).
func (s *DashboardService) warmSharedPanel(
	ctx context.Context, projectID uuid.UUID, request *dashboards_dto.PanelQueryRequestDTO,
) (took time.Duration, err error) {
	shaped, key, ttl := sharedPanelEntry(projectID, request)
	_, err = resultcache.DoJSON(ctx, s.results, key, ttl,
		func(ctx context.Context) (*dashboards_dto.PanelQueryResponseDTO, error) {
			started := time.Now().UTC()
			defer func() { took = time.Since(started) }()
			return s.executeSharedPanel(ctx, projectID, shaped, warmSQLThreads)
		})
	return took, err
}

// executeSharedPanel: sqlThreads caps a SQL panel (0: as SQL mode's); span
// and metric panels run on the queriers' shared databases, with their threads.
func (s *DashboardService) executeSharedPanel(
	ctx context.Context, projectID uuid.UUID, shaped *dashboards_dto.PanelQueryRequestDTO, sqlThreads int,
) (*dashboards_dto.PanelQueryResponseDTO, error) {
	switch shaped.Panel.EffectiveSource() {
	case dashboards_models.PanelSourceLogsSQL:
		return s.executeSQLPanelQuery(ctx, projectID, shaped, sqlThreads)
	case dashboards_models.PanelSourceSpans:
		return s.executeSpanPanelQuery(ctx, projectID, shaped)
	default:
		return s.executeMetricPanelQuery(ctx, projectID, shaped)
	}
}

// sharedPanelEntry is request as run for the cache (a SQL or span panel's
// window aligned to its cache step), its key and its TTL. A metric panel's
// range query is aligned to its own step already.
func sharedPanelEntry(
	projectID uuid.UUID, request *dashboards_dto.PanelQueryRequestDTO,
) (*dashboards_dto.PanelQueryRequestDTO, string, time.Duration) {
	panel := request.Panel
	source := panel.EffectiveSource()
	if source == dashboards_models.PanelSourceMetrics {
		query, start, end, step := metricPanelRange(request)
		if step <= resultcache.MaxStep {
			return request, resultcache.Key("panel-metrics", projectID, query, start, end, step),
				resultcache.TTL(end, max(step, resultcache.MinStep))
		}
		// With a wider step the same range would keep its key for longer than
		// its result: a warm found the last one about to expire, ran nothing,
		// and left the panel cold until the next.
		_, to := resolveMetricPanelTimeRange(request.TimeRange)
		_, until := resultcache.Align(to, to, resultcache.MaxStep)
		return request, resultcache.Key("panel-metrics", projectID, query, start, end, step, until),
			resultcache.TTL(until, resultcache.MaxStep)
	}
	from, to := *request.TimeRange.From, *request.TimeRange.To
	step := resultcache.Step(to.Sub(from))
	from, to = resultcache.Align(from, to, step)
	shaped := *request
	shaped.TimeRange = &logs_core.TimeRangeDTO{From: &from, To: &to}
	var key string
	if source == dashboards_models.PanelSourceLogsSQL {
		key = resultcache.Key("panel-sql", projectID, panel.SQL, panel.Query, from, to)
	} else {
		key = resultcache.Key("panel-spans", projectID, panel.ServiceName, panel.OperationName, panel.RootSpansOnly,
			panel.GroupField, panel.BucketMs, panel.Metric, panel.Limit, from, to)
	}
	return &shaped, key, resultcache.TTL(to, step)
}
