package dashboards_services

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"obzly/internal/config"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type keptWarm []*dashboards_models.Dashboard

func (k keptWarm) ListKeptWarm() ([]*dashboards_models.Dashboard, error) { return k, nil }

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
		{ID: "fixed", Type: dashboards_models.PanelTypeBar, BucketMs: 3_600_000},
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
		{projectID, 3_600_000, day, end, ""},
		{projectID, 0, day, end, logs_core.AggregationMeasureMax},
	}, requests)
}

func Test_AutoBucketMs_MatchesTheBrowser(t *testing.T) {
	assert.Equal(t, int64(30*60*1000), autoBucketMs(24*time.Hour, 60))
	assert.Equal(t, int64(3_600_000), autoBucketMs(24*time.Hour, 30))
	assert.Equal(t, int64(60_000), autoBucketMs(time.Hour, 60))
	assert.Equal(t, int64(30*86_400_000), autoBucketMs(10*365*24*time.Hour, 60))
}
