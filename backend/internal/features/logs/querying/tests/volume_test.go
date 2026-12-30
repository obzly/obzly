package logs_querying_tests

import (
	"net/http"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const checkoutPod = "checkout-5c8b6d7f9-m4tqz"

func volumeOf(
	t *testing.T, router *gin.Engine, projectID uuid.UUID, token string, days int,
) logs_core.VolumeResponseDTO {
	t.Helper()
	var response logs_core.VolumeResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, insightURL("volume", projectID), "Bearer "+token,
		logs_core.VolumeRequestDTO{Days: days}, http.StatusOK, &response)
	return response
}

func noisyBySample(response logs_core.VolumeResponseDTO, text string) *logs_core.NoisyPatternDTO {
	for i := range response.Noisy {
		if strings.Contains(response.Noisy[i].Sample, text) {
			return &response.Noisy[i]
		}
	}
	return nil
}

// Container logs mostly have no service name: they were all "other", the
// biggest group too, and a rule for them applied to every service.
func Test_Volume_LinesWithoutAServiceName_AreCountedByWorkload(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Volume workloads")
	at := time.Now().UTC().Truncate(time.Minute).Add(-40 * time.Minute)
	logs := &insightLogs{uniqueID: uniqueID}
	logs.add(at, 20, logs_core.LogLevelInfo, "cart %d saved", map[string]any{"k8s_pod_name": checkoutPod})
	logs.add(at, 12, logs_core.LogLevelInfo, "cart %d saved", map[string]any{"k8s_pod_name": "postgres-0"})
	logs.add(at, 9, logs_core.LogLevelInfo, "cart %d saved", nil)
	logs.add(at, 6, logs_core.LogLevelInfo, "cart %d saved", map[string]any{
		"service_name": "checkout", "k8s_pod_name": checkoutPod,
	})
	logs.submit(t, router, project.ID, owner.Token)

	response := volumeOf(t, router, project.ID, owner.Token, 7)

	type source struct {
		name, source string
		workload     bool
		total        int64
	}
	want := []source{
		{"checkout", "k8s_workload=checkout", true, 20}, {"postgres", "k8s_workload=postgres", true, 12},
		{"", logs_core.NoServiceSource, false, 9}, {"checkout", "checkout", false, 6},
	}
	var chart, table, noisy []source
	for _, s := range response.Services {
		assert.False(t, s.Other)
		chart = append(chart, source{s.Name, s.Source, s.Workload, s.Total})
	}
	for _, s := range response.TopServices {
		table = append(table, source{s.Name, s.Source, s.Workload, s.Total})
	}
	for _, p := range response.Noisy {
		assert.Contains(t, p.Sample, "saved")
		assert.Equal(t, p.Hash, p.Hashes[0])
		noisy = append(noisy, source{p.Service + p.Workload, p.Source, p.Workload != "", int64(p.PerDay)})
	}
	assert.Equal(t, want, chart)
	assert.Equal(t, want, table)
	assert.Equal(t, want, noisy)
	assert.EqualValues(t, 4, response.ServiceCount)

	var trends logs_core.PatternTrendsResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, insightURL("pattern-trends", project.ID), "Bearer "+owner.Token,
		logs_core.PatternTrendsRequestDTO{
			Query:     &logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: serviceMissing()},
			TimeRange: &logs_core.TimeRangeDTO{From: &at, To: new(time.Now().UTC())},
		}, http.StatusOK, &trends)
	require.Len(t, trends.Patterns, 1)
	assert.Empty(t, trends.Patterns[0].Services)
	assert.Equal(t, []string{"checkout", "postgres"}, trends.Patterns[0].Workloads)
}

func serviceMissing() *logs_core.ConditionNode {
	return &logs_core.ConditionNode{Field: "service_name", Operator: logs_core.ConditionOperatorNotExists}
}

// Lines a day were the week's lines over the days with logs, so a pattern
// that started today showed a seventh of its volume and one that stopped
// still had some. days=1 divided a week by one day.
func Test_Volume_NoisyPatterns_CountTheLastDayAgainstTheUsual(t *testing.T) {
	logs_core.SetPatternVersionSinceForTest(time.Time{})
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Volume per day")
	now := time.Now().UTC().Truncate(time.Minute)
	logs := &insightLogs{uniqueID: uniqueID}
	web := map[string]any{"service_name": "web"}
	recent := now.Add(-40 * time.Minute)
	logs.add(recent, 20, logs_core.LogLevelInfo, "steady tick %d", web)
	logs.add(recent, 30, logs_core.LogLevelDebug, "fresh debug line %d", web)
	for ago := 2; ago <= 7; ago++ {
		logs.add(now.Add(-time.Duration(ago)*24*time.Hour+time.Hour), 20, logs_core.LogLevelInfo, "steady tick %d", web)
	}
	logs.add(now.Add(-5*24*time.Hour), 24, logs_core.LogLevelInfo, "stopped job %d", web)
	logs.add(now.Add(-8*24*time.Hour), 1, logs_core.LogLevelInfo, "first line %d", web)
	logs.submit(t, router, project.ID, owner.Token)

	for _, days := range []int{1, 14} {
		response := volumeOf(t, router, project.ID, owner.Token, days)

		steady, fresh := noisyBySample(response, "steady tick"), noisyBySample(response, "fresh debug")
		stopped := noisyBySample(response, "stopped job")
		require.NotNil(t, steady)
		require.NotNil(t, fresh)
		require.NotNil(t, stopped)
		assert.InDelta(t, 20, steady.PerDay, 0.01)
		assert.InDelta(t, 20, *steady.UsualPerDay, 0.01)
		assert.EqualValues(t, 140, steady.Count)
		assert.InDelta(t, 30, fresh.PerDay, 0.01)
		assert.Zero(t, *fresh.UsualPerDay)
		assert.Zero(t, stopped.PerDay)
		assert.InDelta(t, 4, *stopped.UsualPerDay, 0.01)
		assert.Equal(t, "fresh debug line", response.Noisy[0].Sample[:16])
		assert.Contains(t, response.Noisy[len(response.Noisy)-1].Sample, "stopped job", "after the ones still logging")
	}
}

// Every line had the project's average size: long lines looked cheap, and
// the pattern filling the disk wasn't even listed.
func Test_Volume_PricesLinesByTheirSize_AndListsTheBiggestPatterns(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Volume sizes")
	at := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Minute)
	logs := &insightLogs{uniqueID: uniqueID}
	for i := range 12 {
		logs.add(at, 20, logs_core.LogLevelInfo, "tick "+letters(i)+" %d", map[string]any{"service_name": "ticker"})
	}
	payload := strings.Repeat("order dumped with every field it has, ", 100)
	logs.add(at, 5, logs_core.LogLevelInfo, "dump %d "+payload, map[string]any{"service_name": "exporter"})
	logs.submit(t, router, project.ID, owner.Token)

	response := volumeOf(t, router, project.ID, owner.Token, 7)

	perLine := map[string]float64{}
	for _, service := range response.TopServices {
		perLine[service.Name] = service.BytesPerLine
	}
	assert.Greater(t, perLine["exporter"], 5*perLine["ticker"])
	assert.Greater(t, perLine["exporter"], response.BytesPerLine)
	assert.Less(t, perLine["ticker"], response.BytesPerLine)
	dump := noisyBySample(response, "order dumped")
	require.NotNil(t, dump, "13th by lines, first by size")
	assert.InDelta(t, perLine["exporter"], dump.BytesPerLine, 0.01)
	estimated := 0.0
	for _, service := range response.TopServices {
		estimated += float64(service.Total) * service.BytesPerLine
	}
	assert.InEpsilon(t, float64(response.StoredBytes), estimated, 0.25, "the services' sizes add up to what is stored")
}

func Test_Volume_ComparesServicesWithTheWeekBefore_AndSaysHowFarBackLogsGo(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Volume weeks")
	today := time.Now().UTC().Truncate(24 * time.Hour)
	logs := &insightLogs{uniqueID: uniqueID}
	web := map[string]any{"service_name": "web"}
	logs.add(time.Now().UTC().Truncate(time.Minute).Add(-40*time.Minute), 3, logs_core.LogLevelInfo, "hit %d", web)
	logs.add(today.Add(-3*24*time.Hour), 12, logs_core.LogLevelInfo, "hit %d", web)
	first := today.Add(-9 * 24 * time.Hour)
	logs.add(first, 5, logs_core.LogLevelInfo, "hit %d", web)
	logs.submit(t, router, project.ID, owner.Token)

	response := volumeOf(t, router, project.ID, owner.Token, 7)

	require.NotNil(t, response.OldestStored)
	assert.WithinDuration(t, first.Add(time.Minute), *response.OldestStored, time.Second)
	assert.Positive(t, response.RetentionDays)
	require.Len(t, response.TopServices, 1)
	assert.Nil(t, response.TopServices[0].Previous7Days, "9 days are stored, not 14")

	router, owner, project, uniqueID = SetupBasicQueryTest(t, "Volume weeks known")
	logs = &insightLogs{uniqueID: uniqueID}
	logs.add(time.Now().UTC().Truncate(time.Minute).Add(-40*time.Minute), 3, logs_core.LogLevelInfo, "hit %d", web)
	logs.add(today.Add(-3*24*time.Hour), 12, logs_core.LogLevelInfo, "hit %d", web)
	logs.add(first, 5, logs_core.LogLevelInfo, "hit %d", web)
	logs.add(today.Add(-20*24*time.Hour), 2, logs_core.LogLevelInfo, "hit %d", web)
	logs.submit(t, router, project.ID, owner.Token)

	service := volumeOf(t, router, project.ID, owner.Token, 7).TopServices[0]
	require.NotNil(t, service.Previous7Days)
	assert.EqualValues(t, 5, *service.Previous7Days)
	assert.GreaterOrEqual(t, service.Last7Days, int64(12))
	assert.LessOrEqual(t, service.Last7Days, int64(15), "today's lines only when 00:00 was within the last hour")
}
