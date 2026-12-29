package dashboards_services

import (
	"context"
	"testing"
	"time"

	"obzly/internal/cache"
	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	logs_querying "obzly/internal/features/logs/querying"
	"obzly/internal/query/resultcache"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SQL panels share the project's SQL slots with the Logs SQL page: a project
// running its maximum waits, then refuses, whoever asks.
func Test_SharedPanelQuery_SQLPanelWhenTheProjectsSQLSlotsAreTaken_IsRefused(t *testing.T) {
	slots := querylimit.NewSlots(cache.GetCache(), 0)
	projectID := uuid.New()
	var held []*querylimit.Slot
	t.Cleanup(func() {
		for _, slot := range held {
			slot.Release()
		}
	})
	limiter := logs_querying.NewSQLProjectLimiter(slots, 100*time.Millisecond)
	for range 8 {
		slot, _, err := slots.TryAcquire(context.Background(),
			[]querylimit.Bound{{Key: querylimit.ProjectKey(logs_querying.SQLKind, projectID), Max: 8}})
		require.NoError(t, err)
		require.NotNil(t, slot)
		held = append(held, slot)
	}
	s := &DashboardService{
		panelQueryLimiter: querylimit.New(cache.GetCache(), "panel", 12, time.Second),
		sqlLimiter:        limiter,
	}
	from, to := time.Now().UTC().Add(-time.Hour), time.Now().UTC()
	userID := uuid.New()

	_, err := s.sharedPanelQuery(context.Background(), projectID, &dashboards_dto.PanelQueryRequestDTO{
		Panel: dashboards_models.Panel{Type: dashboards_models.PanelTypeTable,
			Source: dashboards_models.PanelSourceLogsSQL, SQL: "SELECT 1"},
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
	}, userID)
	require.ErrorIs(t, err, querylimit.ErrTooManyQueries)
}

// Requests a few seconds apart share one aligned window, so one key.
func Test_SharedPanelEntry_RequestsWithinOneStep_ShareAKey(t *testing.T) {
	projectID := uuid.New()
	panel := dashboards_models.Panel{Type: dashboards_models.PanelTypeTable,
		Source: dashboards_models.PanelSourceLogsSQL, SQL: "SELECT count(*) FROM logs"}
	at := func(to time.Time) *dashboards_dto.PanelQueryRequestDTO {
		from := to.Add(-24 * time.Hour)
		return &dashboards_dto.PanelQueryRequestDTO{Panel: panel,
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}}
	}
	base := time.Now().UTC().Truncate(resultcache.MaxStep).Add(10 * time.Second)
	shaped, first, ttl := sharedPanelEntry(projectID, at(base))
	_, second, _ := sharedPanelEntry(projectID, at(base.Add(90*time.Second)))
	_, next, _ := sharedPanelEntry(projectID, at(base.Add(resultcache.MaxStep)))
	_, other, _ := sharedPanelEntry(uuid.New(), at(base))

	assert.Equal(t, first, second)
	assert.NotEqual(t, first, next)
	assert.NotEqual(t, first, other, "keyed by project")
	assert.LessOrEqual(t, ttl, resultcache.MaxStep)
	assert.Equal(t, base.Truncate(resultcache.MaxStep).Add(resultcache.MaxStep), *shaped.TimeRange.To)
}

// A metric panel with a wide step gets a new key every MaxStep, though its
// range stays the same: under one key a warm found the last result about to
// expire, ran nothing, and left every other step cold.
func Test_SharedPanelEntry_WideStepMetricPanel_ChangesKeyEveryCacheStep(t *testing.T) {
	projectID := uuid.New()
	entry := func(to time.Time) (string, time.Duration) {
		from := to.Add(-24 * time.Hour)
		_, key, ttl := sharedPanelEntry(projectID, &dashboards_dto.PanelQueryRequestDTO{
			Panel: dashboards_models.Panel{Type: dashboards_models.PanelTypeLine, BucketMs: 30 * 60 * 1000,
				Source: dashboards_models.PanelSourceMetrics, PromQuery: "up"},
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
		return key, ttl
	}
	base := time.Now().UTC().Truncate(30 * time.Minute).Add(2 * time.Second)
	first, ttl := entry(base)
	same, _ := entry(base.Add(4 * time.Minute))
	next, _ := entry(base.Add(resultcache.MaxStep))
	assert.Equal(t, first, same)
	assert.NotEqual(t, first, next)
	assert.LessOrEqual(t, ttl, resultcache.MaxStep)

	_, _, unset := sharedPanelEntry(projectID, &dashboards_dto.PanelQueryRequestDTO{Panel: dashboards_models.Panel{
		Source: dashboards_models.PanelSourceMetrics, PromQuery: "up", BucketMs: 30 * 60 * 1000}})
	assert.Positive(t, unset, "without a time range")
}

// Warming asks for kept-warm SQL, span and metric panels over the last day as
// the browser does, skipping log panels (their own warmer) and variables.
func Test_WarmSharedOnce_RunsSQLSpanAndMetricPanels(t *testing.T) {
	projectID := uuid.New()
	panels := []dashboards_models.Panel{
		{ID: "sql", Type: dashboards_models.PanelTypeTable, Source: dashboards_models.PanelSourceLogsSQL, SQL: "SELECT 1"},
		{ID: "spans", Type: dashboards_models.PanelTypeLine, Source: dashboards_models.PanelSourceSpans},
		{ID: "metrics", Type: dashboards_models.PanelTypeLine, Source: dashboards_models.PanelSourceMetrics, PromQuery: "up"},
		{ID: "logs", Type: dashboards_models.PanelTypeLine},
		{ID: "variable", Type: dashboards_models.PanelTypeTable, Source: dashboards_models.PanelSourceLogsSQL,
			SQL: "SELECT * FROM logs WHERE host = '${host}'"},
	}
	now := time.Date(2026, 12, 15, 10, 5, 2, 0, time.UTC)
	var ran []string
	var buckets []int64
	w := &Warmer{
		dashboards: keptWarm{{ProjectID: projectID, Tabs: dashboards_models.Tabs{{Panels: panels}}}},
		now:        func() time.Time { return now },
		shared: func(_ context.Context, project uuid.UUID, request *dashboards_dto.PanelQueryRequestDTO) (time.Duration, error) {
			require.Equal(t, projectID, project)
			require.Equal(t, 24*time.Hour, request.TimeRange.To.Sub(*request.TimeRange.From))
			ran = append(ran, request.Panel.ID)
			buckets = append(buckets, request.Panel.BucketMs)
			return time.Second, nil
		},
		costs:        memoryWarmCosts{},
		sharedBudget: sharedWarmBudget,
	}

	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Equal(t, []string{"sql", "spans", "metrics"}, ran)
	assert.Equal(t, []int64{0, 30 * 60 * 1000, 30 * 60 * 1000}, buckets)
}

// The warmer learns how long a panel ran, and that a kept result ran nothing.
func Test_WarmSharedPanel_ReportsHowLongItRanHere(t *testing.T) {
	s := &DashboardService{results: resultcache.New(cache.GetCache())}
	to := time.Now().UTC()
	from := to.Add(-time.Hour)
	request := &dashboards_dto.PanelQueryRequestDTO{
		Panel:     dashboards_models.Panel{Type: dashboards_models.PanelTypeLine, Source: dashboards_models.PanelSourceSpans},
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
	}
	projectID := uuid.New()
	_, key, _ := sharedPanelEntry(projectID, request)
	require.NoError(t, cache.GetCache().Do(context.Background(),
		cache.GetCache().B().Set().Key(key).Value(`{"buckets":[]}`).Px(time.Minute).Build()).Error())

	took, err := s.warmSharedPanel(context.Background(), projectID, request)
	require.NoError(t, err)
	assert.Zero(t, took)
}

// threadsRepository records the thread cap of each SQL statement.
type threadsRepository struct {
	logs_core.LogRepository
	threads []int
}

func (r *threadsRepository) ExecuteSQLQueryContext(
	_ context.Context, _ uuid.UUID, request *logs_core.ExecuteSQLQueryRequestDTO,
) (*logs_core.SQLQueryResponseDTO, error) {
	r.threads = append(r.threads, request.Threads)
	return &logs_core.SQLQueryResponseDTO{}, nil
}

// A Keep fast pass took every CPU of the replica it ran on, and ingest there
// slowed down; a panel someone opens keeps the usual threads.
func Test_WarmSharedPanel_SQLPanel_RunsOnOneThreadUnlikeAnOpenedOne(t *testing.T) {
	repository := &threadsRepository{}
	logs_core.SetRepository(repository)
	t.Cleanup(func() { logs_core.SetRepository(nil) })
	s := &DashboardService{
		results:           resultcache.New(cache.GetCache()),
		panelQueryLimiter: querylimit.New(cache.GetCache(), "panel", 12, time.Second),
		sqlLimiter:        logs_querying.NewSQLProjectLimiter(querylimit.NewSlots(cache.GetCache(), 0), time.Second),
	}
	to := time.Now().UTC()
	from := to.Add(-time.Hour)
	request := &dashboards_dto.PanelQueryRequestDTO{
		Panel: dashboards_models.Panel{Type: dashboards_models.PanelTypeTable,
			Source: dashboards_models.PanelSourceLogsSQL, SQL: "SELECT 1"},
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
	}

	_, err := s.warmSharedPanel(context.Background(), uuid.New(), request)
	require.NoError(t, err)
	_, err = s.sharedPanelQuery(context.Background(), uuid.New(), request, uuid.New())
	require.NoError(t, err)

	assert.Equal(t, []int{1, 0}, repository.threads)
}
