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
	}, &userID)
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
		shared: func(_ context.Context, project uuid.UUID, request *dashboards_dto.PanelQueryRequestDTO) error {
			require.Equal(t, projectID, project)
			require.Equal(t, 24*time.Hour, request.TimeRange.To.Sub(*request.TimeRange.From))
			ran = append(ran, request.Panel.ID)
			buckets = append(buckets, request.Panel.BucketMs)
			return nil
		},
	}

	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Equal(t, []string{"sql", "spans", "metrics"}, ran)
	assert.Equal(t, []int64{0, 30 * 60 * 1000, 30 * 60 * 1000}, buckets)
}
