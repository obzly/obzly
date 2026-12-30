package logs_querying

import (
	"context"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// cutCounts answers every count as if the newest logs couldn't be read, with
// a pattern that has no line left in the range.
type cutCounts struct{ logs_core.LogRepository }

func (cutCounts) ExecuteGroupWindows(
	_ context.Context, _ uuid.UUID, request *logs_core.GroupWindowsRequestDTO,
) (*logs_core.GroupWindowsResponseDTO, error) {
	response := &logs_core.GroupWindowsResponseDTO{
		Totals:     make([]int64, len(request.Windows)),
		Selections: make([]logs_core.GroupSelectionResultDTO, len(request.Selections)),
		Incomplete: true,
	}
	if len(request.Selections) == 4 { // the Patterns tab's comparison
		response.Selections[3] = logs_core.GroupSelectionResultDTO{
			Matched: 1, Rows: []logs_core.GroupCountsDTO{{Key: "p4stopped", Counts: []int64{0, 500}}},
		}
	}
	return response, nil
}

func (cutCounts) ExecuteAggregation(
	context.Context, uuid.UUID, *logs_core.AggregationRequestDTO,
) (*logs_core.AggregationResponseDTO, error) {
	return &logs_core.AggregationResponseDTO{}, nil
}

func (cutCounts) ExecutePatternSamples(
	context.Context, uuid.UUID, *logs_core.PatternSamplesRequestDTO,
) (map[string]logs_core.PatternSampleDTO, error) {
	return map[string]logs_core.PatternSampleDTO{}, nil
}

func (cutCounts) FirstLogTime(uuid.UUID) (time.Time, error) {
	return time.Now().UTC().AddDate(0, -1, 0), nil
}

func (cutCounts) GetProjectLogStats(uuid.UUID) (*logs_core.LogsStatsDTO, error) { return nil, nil }

// Counts that miss the newest logs say so on every tab, and a pattern
// without lines may only be one of those: it isn't dropping.
func Test_Insights_WhenTheNewestLogsCouldNotBeRead_SayTheyAreIncomplete(t *testing.T) {
	previous := currentRepository()
	logs_core.SetRepository(cutCounts{})
	t.Cleanup(func() { logs_core.SetRepository(previous) })
	service, ctx, projectID := &LogQueryService{}, context.Background(), uuid.New()
	to := time.Now().UTC().Truncate(time.Minute)
	window := &logs_core.TimeRangeDTO{From: new(to.Add(-time.Hour)), To: &to}

	trends, err := service.patternTrends(ctx, projectID, &logs_core.PatternTrendsRequestDTO{
		TimeRange: window, BucketMs: 60_000, Limit: 30,
	})
	require.NoError(t, err)
	require.True(t, trends.Incomplete)
	require.Zero(t, trends.DropCount)
	require.Empty(t, trends.Patterns)
	volume, err := service.volume(ctx, projectID, 7, to)
	require.NoError(t, err)
	require.True(t, volume.Incomplete)
	health, err := service.healthMap(ctx, projectID, &logs_core.HealthMapRequestDTO{
		TimeRange: window, GroupBy: logs_core.HealthMapByService,
	})
	require.NoError(t, err)
	require.True(t, health.Incomplete)
}
