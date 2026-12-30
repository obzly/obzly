package logs_querying_tests

import (
	"net/http"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"
	users_dto "obzly/internal/features/users/dto"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hour = time.Hour

// A burst of a message seen once this week, but not at this time yesterday,
// spikes and is listed though 40 patterns are bigger; one at its usual rate
// doesn't.
func Test_PatternTrends_BurstOfAPatternSeenOnceThisWeek_IsASpike(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Pattern trends returning burst")
	unlimited(project, owner.Token, router)
	now := time.Now().UTC().Truncate(10 * time.Minute)
	from := now.Add(-hour)
	logs := &insightLogs{uniqueID: uniqueID}
	for i := range 40 {
		logs.addMessages(from, 60, "steady "+letters(i), "web")
		logs.addMessages(from.Add(-24*hour), 60, "steady "+letters(i), "web")
	}
	logs.addMessages(from.Add(-5*24*hour), 1, "database unreachable", "api")
	logs.addMessages(from, 50, "database unreachable", "api")
	logs.addMessages(from.Add(-6*24*hour), 840, "report sent", "api")
	logs.addMessages(from, 5, "report sent", "api")
	logs.addMessages(from.Add(-7*24*hour), 1, "started", "api")
	logs.submit(t, router, project.ID, owner.Token)

	response := patternTrends(t, router, project, owner, uniqueID, from, now)

	assert.Equal(t, 1, response.SpikeCount)
	assert.Equal(t, 0, response.NewCount)
	burst, listed := trendOf(response, "database unreachable")
	require.True(t, listed)
	assert.Equal(t, logs_core.PatternChangeSpike, burst.Change)
	assert.EqualValues(t, 0, burst.Yesterday)
	assert.InDelta(t, 1.0/168, burst.Expected, 0.001)
}

// Ranges longer than a day are compared with the same time so many days
// earlier that the two don't overlap, over 7 days with the 7 days before.
func Test_PatternTrends_RangesOverADay_AreComparedWithoutOverlap(t *testing.T) {
	const day = 24 * hour
	now := time.Now().UTC().Truncate(time.Hour)
	for name, test := range map[string]struct {
		days                     int
		comparedFrom, comparedTo time.Time
	}{
		"3 days":  {3, now.Add(-6 * day), now.Add(-3 * day)},
		"7 days":  {7, now.Add(-14 * day), now.Add(-7 * day)},
		"14 days": {14, now.Add(-21 * day), now.Add(-14 * day)},
	} {
		t.Run(name, func(t *testing.T) {
			router, owner, project, uniqueID := SetupBasicQueryTest(t, "Pattern trends "+name)
			unlimited(project, owner.Token, router)
			from := now.Add(-time.Duration(test.days) * day)
			logs := &insightLogs{uniqueID: uniqueID}
			for ago := 1; ago <= test.days+7; ago++ {
				at, inRange := now.Add(-time.Duration(ago)*day), ago <= test.days
				logs.addMessages(at, 10, "request served", "web")
				risen := 10
				if ago == 1 {
					risen = 40 * test.days
				}
				logs.addMessages(at, risen, "upstream timed out", "web")
				// Stopped before the range's last part.
				if !inRange || ago == test.days {
					logs.addMessages(at, 10, "heartbeat sent", "web")
				}
				if ago == 1 || ago == test.days {
					logs.addMessages(at, 8, "schema missing column", "web")
				}
			}
			logs.submit(t, router, project.ID, owner.Token)

			response := patternTrends(t, router, project, owner, uniqueID, from, now)

			assert.True(t, test.comparedFrom.Equal(response.ComparedFrom), "%s", response.ComparedFrom)
			assert.True(t, test.comparedTo.Equal(response.ComparedTo), "%s", response.ComparedTo)
			assert.False(t, response.NotEnoughHistory)
			changes := map[string]string{}
			for _, pattern := range response.Patterns {
				changes[pattern.Pattern] = pattern.Change
			}
			assert.Equal(t, map[string]string{
				"request served": "", "upstream timed out": logs_core.PatternChangeSpike,
				"heartbeat sent": logs_core.PatternChangeDrop, "schema missing column": logs_core.PatternChangeNew,
			}, changes)
		})
	}
}

// In a project's first hours, or past its retention, there is nothing to
// compare with: patterns aren't all new.
func Test_PatternTrends_WhenTheProjectJustStarted_MarksNothing(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Pattern trends first hours")
	now := time.Now().UTC().Truncate(10 * time.Minute)
	from := now.Add(-hour)
	logs := &insightLogs{uniqueID: uniqueID}
	for _, message := range []string{"request served", "cache warmed"} {
		logs.addMessages(from.Add(-hour), 10, message, "web")
		logs.addMessages(from, 10, message, "web")
	}
	logs.addMessages(from, 10, "order placed", "web")
	logs.submit(t, router, project.ID, owner.Token)

	response := patternTrends(t, router, project, owner, uniqueID, from, now)

	assert.True(t, response.NotEnoughHistory)
	assert.Zero(t, response.NewCount+response.SpikeCount+response.DropCount)
	require.Len(t, response.Patterns, 3)
	for _, pattern := range response.Patterns {
		assert.Empty(t, pattern.Change, pattern.Pattern)
	}
}

// Explaining a dip names what stopped, not what is left; explaining a spike
// names the message too.
func Test_Explain_DipAndSpike_NameWhatChangedAndItsMessage(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Explain dip")
	unlimited(project, owner.Token, router)
	now := time.Now().UTC().Truncate(time.Minute)
	before, after := now.Add(-hour), now.Add(-30*time.Minute)
	logs := &insightLogs{uniqueID: uniqueID}
	logs.addMessages(before, 100, "request served", "web")
	logs.addMessages(after, 100, "request served", "web")
	logs.addMessages(before, 300, "job finished", "jobs")
	logs.addMessages(after, 20, "job finished", "jobs")
	logs.submit(t, router, project.ID, owner.Token)
	explain := func(current, baseline time.Time) logs_core.ExplainResponseDTO {
		var response logs_core.ExplainResponseDTO
		test_utils.MakePostRequestAndUnmarshal(t, router, insightURL("explain", project.ID), "Bearer "+owner.Token,
			logs_core.ExplainRequestDTO{
				Query: BuildCondition("test_id", "equals", uniqueID),
				Current: &logs_core.TimeRangeDTO{
					From: &current,
					To:   new(current.Add(30*time.Minute - time.Nanosecond)),
				},
				Baseline: &logs_core.TimeRangeDTO{
					From: &baseline,
					To:   new(baseline.Add(30*time.Minute - time.Nanosecond)),
				},
			}, http.StatusOK, &response)
		return response
	}

	dip := explain(after, before)
	assert.True(t, dip.Shrank)
	require.Len(t, dip.Fields, 1, "%v", dip.Fields)
	assert.Equal(t, "jobs", dip.Fields[0].Value)
	assert.EqualValues(t, 20, dip.Fields[0].Current)
	assert.EqualValues(t, 300, dip.Fields[0].Baseline)
	require.Len(t, dip.Patterns, 1)
	assert.Equal(t, "job finished", dip.Patterns[0].Pattern)
	assert.Equal(t, logs_core.PatternChangeDrop, dip.Patterns[0].Change)

	// The other way round it is a spike.
	spike := explain(before, after)
	assert.False(t, spike.Shrank)
	require.Len(t, spike.Fields, 1)
	assert.Equal(t, "jobs", spike.Fields[0].Value)
	require.Len(t, spike.Patterns, 1)
	assert.Equal(t, "job finished", spike.Patterns[0].Pattern)
	assert.Equal(t, logs_core.PatternChangeSpike, spike.Patterns[0].Change)
}

// An hourly job that logs in this quarter of an hour, or in the one before,
// is marked as usual; the same change without other days like it isn't.
func Test_PatternChanges_JobThatRunsAtThisTimeEveryDay_IsMarkedUsual(t *testing.T) {
	router, owner, project, uniqueID := SetupBasicQueryTest(t, "Pattern changes usual")
	unlimited(project, owner.Token, router)
	to := time.Now().UTC().Truncate(time.Minute)
	from, before := to.Add(-15*time.Minute), to.Add(-30*time.Minute)
	logs := &insightLogs{uniqueID: uniqueID}
	logs.addMessages(to.Add(-7*24*hour), 1, "started", "web")
	for days := range 4 {
		ago := time.Duration(days) * 24 * hour
		logs.addMessages(from.Add(-ago), 12, "report sent", "jobs")
		logs.addMessages(before.Add(-ago), 12, "cache rebuilt", "jobs")
		logs.addMessages(before.Add(-ago), 12, "request served", "web")
		if days > 0 {
			logs.addMessages(from.Add(-ago), 12, "request served", "web")
		}
	}
	logs.addMessages(from, 12, "payment failed", "web")
	logs.submit(t, router, project.ID, owner.Token)

	var response logs_core.PatternChangesResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, changesURL(project.ID), "Bearer "+owner.Token,
		logs_core.PatternChangesRequestDTO{
			Current:  &logs_core.TimeRangeDTO{From: &from, To: new(to.Add(-time.Nanosecond))},
			Baseline: &logs_core.TimeRangeDTO{From: &before, To: new(from.Add(-time.Nanosecond))},
		}, http.StatusOK, &response)

	type change struct {
		kind  string
		usual bool
	}
	got := map[string]change{}
	for _, c := range response.Changes {
		got[c.Pattern] = change{c.Change, c.Usual}
	}
	assert.Equal(t, map[string]change{
		"report sent":    {logs_core.PatternChangeNew, true},
		"payment failed": {logs_core.PatternChangeNew, false},
		"cache rebuilt":  {logs_core.PatternChangeDrop, true},
		"request served": {logs_core.PatternChangeDrop, false},
	}, got)
}

func patternTrends(
	t *testing.T, router *gin.Engine, project *projects_models.Project, owner *users_dto.SignInResponseDTO,
	uniqueID string, from, to time.Time,
) logs_core.PatternTrendsResponseDTO {
	t.Helper()
	var response logs_core.PatternTrendsResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, insightURL("pattern-trends", project.ID), "Bearer "+owner.Token,
		logs_core.PatternTrendsRequestDTO{
			Query:     BuildCondition("test_id", "equals", uniqueID),
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
		}, http.StatusOK, &response)
	return response
}

func trendOf(response logs_core.PatternTrendsResponseDTO, pattern string) (logs_core.PatternTrendDTO, bool) {
	for _, trend := range response.Patterns {
		if trend.Pattern == pattern {
			return trend, true
		}
	}
	return logs_core.PatternTrendDTO{}, false
}
