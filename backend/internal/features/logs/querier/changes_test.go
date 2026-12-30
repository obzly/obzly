package logs_querier_test

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	logs_querier "obzly/internal/features/logs/querier"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Against the previous hour: a pattern that holds is not listed; one that
// first shows up is new, one that quadruples spikes, one that falls away
// drops - each with its template, newest log and level.
func Test_ExecutePatternChanges_NewSpikingAndDroppingPatterns(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	var items []*logs_core.LogItem
	add := func(hour int, n int, level logs_core.LogLevel, format string) {
		for i := range n {
			items = append(items, &logs_core.LogItem{
				Timestamp: base.Add(time.Duration(hour)*time.Hour + time.Duration(i)*time.Minute),
				Level:     level, Message: fmt.Sprintf(format, i),
			})
		}
	}
	add(0, 20, logs_core.LogLevelInfo, "request %d served")
	add(1, 20, logs_core.LogLevelInfo, "request %d served")
	add(0, 20, logs_core.LogLevelInfo, "cache %d warmed")
	add(1, 2, logs_core.LogLevelInfo, "cache %d warmed")
	add(1, 8, logs_core.LogLevelError, "payment %d failed: upstream 301")
	add(0, 5, logs_core.LogLevelWarn, "retry %d scheduled")
	add(1, 20, logs_core.LogLevelWarn, "retry %d scheduled")
	projectID, querier := seedProject(t, items)

	baseline := &logs_core.TimeRangeDTO{From: &base, To: new(base.Add(time.Hour - time.Nanosecond))}
	current := &logs_core.TimeRangeDTO{From: new(base.Add(time.Hour)), To: new(base.Add(2*time.Hour - time.Nanosecond))}
	response, err := querier.ExecutePatternChanges(context.Background(), projectID, &logs_core.PatternChangesRequestDTO{
		Current: current, Baseline: baseline,
	})
	require.NoError(t, err)

	type summary struct {
		pattern, level, change string
		current, baseline      int64
	}
	var got []summary
	for _, change := range response.Changes {
		got = append(got, summary{change.Pattern, change.Level, change.Change, change.Current, change.Baseline})
		assert.Equal(t, logs_core.PatternHash(change.Sample), change.Hash)
	}
	assert.Equal(t, []summary{
		{"payment <num> failed: upstream <num>", "error", logs_core.PatternChangeNew, 8, 0},
		{"retry <num> scheduled", "warn", logs_core.PatternChangeSpike, 20, 5},
		{"cache <num> warmed", "info", logs_core.PatternChangeDrop, 2, 20},
	}, got)
	assert.Equal(t, int64(50), response.CurrentTotal)
	assert.Equal(t, int64(45), response.BaselineTotal)

	errorsOnly, err := querier.ExecutePatternChanges(context.Background(), projectID, &logs_core.PatternChangesRequestDTO{
		Query:   condition("level", logs_core.ConditionOperatorEquals, "error"),
		Current: current, Baseline: baseline,
	})
	require.NoError(t, err)
	require.Len(t, errorsOnly.Changes, 1)
	assert.Equal(t, logs_core.PatternChangeNew, errorsOnly.Changes[0].Change)
}

// Across a pattern version: lines that were stored under several older
// patterns, or shared one, are compared with what they were; only a pattern
// the baseline has under no hash is new, in the list and in the count.
func Test_ExecutePatternChanges_AcrossAPatternVersion_ComparesWithTheOlderPatterns(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	lines := func(hour int, n int, format string) []*logs_core.LogItem {
		items := make([]*logs_core.LogItem, n)
		for i := range items {
			message := format
			if strings.Contains(format, "%") {
				message = fmt.Sprintf(format, string(rune('a'+i))+"-scarf")
			}
			items[i] = &logs_core.LogItem{
				Timestamp: base.Add(time.Duration(hour)*time.Hour + time.Duration(i)*time.Minute),
				Level:     logs_core.LogLevelInfo, Message: message,
			}
		}
		return items
	}
	jsonLine := func(text string) string {
		return "{\n  \"level\": \"info\",\n  \"msg\": \"" + text + "\"\n}"
	}
	before := slices.Concat(
		// A pattern per URL before, one now: steady, and four times as many.
		lines(0, 10, "fetched https://example.com/%s ok"),
		lines(0, 5, "missing 'x-%s' key"),
		// One pattern between them before, one each now.
		lines(0, 12, jsonLine("user login")), lines(0, 12, jsonLine("cart updated")),
		// The same in both versions.
		lines(0, 20, "cache warmed"),
	)
	after := slices.Concat(
		lines(3, 10, "fetched https://example.com/%s ok"),
		lines(3, 20, "missing 'x-%s' key"),
		lines(3, 12, jsonLine("user login")), lines(3, 12, jsonLine("cart updated")),
		lines(3, 2, "cache warmed"),
		// New under every version, and new with a template only version 4 gives.
		lines(3, 8, "payment failed"),
		lines(3, 7, "lost 'y-%s' lock"),
	)
	projectID, querier := seedVersions(t, before, after)
	logs_core.SetPatternVersionSinceForTest(base.Add(90 * time.Minute))
	t.Cleanup(func() { logs_core.SetPatternVersionSinceForTest(time.Time{}) })
	request := func(countOnly bool) *logs_core.PatternChangesRequestDTO {
		return &logs_core.PatternChangesRequestDTO{
			Current: &logs_core.TimeRangeDTO{
				From: new(base.Add(3 * time.Hour)),
				To:   new(base.Add(4*time.Hour - time.Nanosecond)),
			},
			Baseline:  &logs_core.TimeRangeDTO{From: &base, To: new(base.Add(time.Hour - time.Nanosecond))},
			CountOnly: countOnly,
		}
	}

	response, err := querier.ExecutePatternChanges(context.Background(), projectID, request(false))
	require.NoError(t, err)

	got := map[string]string{}
	for _, change := range response.Changes {
		got[change.Pattern] = fmt.Sprintf("%s %d from %d", change.Change, change.Current, change.Baseline)
	}
	assert.Equal(t, map[string]string{
		"payment failed":      "new 8 from 0",
		"lost '<str>' lock":   "new 7 from 0",
		"missing '<str>' key": "spike 20 from 5",
		"cache warmed":        "drop 2 from 20",
	}, got)
	require.NotNil(t, response.PatternVersionSince)

	counted, err := querier.ExecutePatternChanges(context.Background(), projectID, request(true))
	require.NoError(t, err)
	for _, answer := range []*logs_core.PatternChangesResponseDTO{response, counted} {
		assert.Equal(t, []int{2, 1, 1}, []int{answer.NewCount, answer.SpikeCount, answer.DropCount})
	}
}

// The version started inside the baseline: a steady pattern's new hash has few
// lines there, which must not read as a spike, while a real rise still does.
func Test_ExecutePatternChanges_WhenTheVersionStartsInTheBaseline_CountsOnlyRealSpikes(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
	since := base.Add(18 * time.Hour)
	middle := base.Add(20 * time.Hour)
	every := func(from, to time.Time, interval time.Duration, message string) []*logs_core.LogItem {
		var items []*logs_core.LogItem
		for at := from; at.Before(to); at = at.Add(interval) {
			items = append(items, &logs_core.LogItem{Timestamp: at, Level: logs_core.LogLevelError, Message: message})
		}
		return items
	}
	const steady, rising = "level=error lease lost", "level=error disk full"
	before := slices.Concat(
		every(base, since, 30*time.Second, steady), every(base, since, 30*time.Second, rising),
	)
	// More retired patterns than are looked up, so those two stay unknown.
	for i := range 110 {
		before = append(before, every(base, base.Add(3*time.Hour), 4*time.Second, "level=error retired "+letters(i))...)
	}
	projectID, querier := seedVersions(t, before, slices.Concat(
		every(since, middle.Add(time.Hour), 30*time.Second, steady),
		every(since, middle, 30*time.Second, rising),
		every(middle, middle.Add(time.Hour), 3*time.Second, rising),
	))
	logs_core.SetPatternVersionSinceForTest(since)
	t.Cleanup(func() { logs_core.SetPatternVersionSinceForTest(time.Time{}) })

	for _, countOnly := range []bool{false, true} {
		response, err := querier.ExecutePatternChanges(t.Context(), projectID, &logs_core.PatternChangesRequestDTO{
			Current:   &logs_core.TimeRangeDTO{From: &middle, To: new(middle.Add(time.Hour - time.Nanosecond))},
			Baseline:  &logs_core.TimeRangeDTO{From: &base, To: new(middle.Add(-time.Nanosecond))},
			CountOnly: countOnly,
		})
		require.NoError(t, err)
		assert.Equal(t, 1, response.SpikeCount, "count only: %v", countOnly)
		assert.Equal(t, 0, response.NewCount, "count only: %v", countOnly)
		if !countOnly {
			require.Len(t, response.Changes, 1)
			assert.Contains(t, response.Changes[0].Pattern, "disk full")
		}
	}
}

// Counts that only vary by chance aren't changes, a real small burst is.
func Test_ExecutePatternChanges_SteadyLowCounts_AreNotFlagged(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	random := rand.New(rand.NewPCG(1, 2))
	poisson := func(mean float64) int {
		n, limit := 0, math.Exp(-mean)
		for p := random.Float64(); p > limit; p *= random.Float64() {
			n++
		}
		return n
	}
	var items []*logs_core.LogItem
	const steady = 400
	for i := range steady {
		mean := []float64{5, 10, 20}[i%3]
		for hour := range 2 {
			items = append(
				items,
				patternLines(base.Add(time.Duration(hour)*time.Hour), poisson(mean), "steady "+letters(i))...)
		}
	}
	items = append(items, patternLines(base, 1, "burst small")...)
	items = append(items, patternLines(base.Add(time.Hour), 14, "burst small")...)
	projectID, querier := seedProject(t, items)

	response := changesBetween(t, querier, projectID, base, base.Add(time.Hour), base.Add(2*time.Hour), 0)

	flagged := 0
	found := false
	for _, change := range response.Changes {
		if change.Pattern == "burst small" {
			found = true
		} else if change.Change != logs_core.PatternChangeNew {
			flagged++
		}
	}
	require.True(t, found)
	require.LessOrEqual(t, flagged, steady/100, "of %d steady patterns", steady)
}

// The spike with the most extra lines is listed first, however many small
// patterns rose by a larger factor, and the counts cover those left out.
func Test_ExecutePatternChanges_ManySmallSpikes_ListTheBiggestFirst(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	var items []*logs_core.LogItem
	for i := range 60 {
		items = append(items, patternLines(base, 1, "small "+letters(i))...)
		items = append(items, patternLines(base.Add(time.Hour), 20, "small "+letters(i))...)
	}
	items = append(items, patternLines(base, 500, "checkout failed")...)
	items = append(items, patternLines(base.Add(time.Hour), 2500, "checkout failed")...)
	projectID, querier := seedProject(t, items)

	response := changesBetween(t, querier, projectID, base, base.Add(time.Hour), base.Add(2*time.Hour), 0)

	require.Equal(t, 61, response.SpikeCount)
	require.Len(t, response.Changes, 50)
	require.Equal(t, "checkout failed", response.Changes[0].Pattern)
}

// A baseline that starts before the project's first log is as long as its
// logs; with hardly any of it nothing can be told.
func Test_ExecutePatternChanges_BaselineBeforeTheFirstLog_UsesOnlyTheTimeWithLogs(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	seed := func(history time.Duration) (uuid.UUID, *logs_querier.LogQuerier) {
		var items []*logs_core.LogItem
		for at := now.Add(-history); at.Before(now); at = at.Add(30 * time.Second) {
			items = append(
				items,
				&logs_core.LogItem{Timestamp: at, Level: logs_core.LogLevelInfo, Message: "heartbeat sent"},
			)
		}
		return seedProject(t, append(items, patternLines(now.Add(-5*time.Minute), 8, "payment failed")...))
	}

	projectID, querier := seed(6 * time.Hour)
	response := changesBetween(t, querier, projectID, now.Add(-24*time.Hour), now.Add(-5*time.Minute), now, 0)
	require.False(t, response.NotEnoughHistory)
	require.Len(t, response.Changes, 1, "%v", response.Changes)
	require.Equal(t, "payment failed", response.Changes[0].Pattern)

	projectID, querier = seed(time.Hour)
	response = changesBetween(t, querier, projectID, now.Add(-24*time.Hour), now.Add(-5*time.Minute), now, 0)
	require.True(t, response.NotEnoughHistory)
	require.Empty(t, response.Changes)
	require.Zero(t, response.NewCount+response.SpikeCount+response.DropCount)
	require.EqualValues(t, 18, response.CurrentTotal)
}

// Logs still in the brokers that can't be read are said to be missing, and
// don't make patterns look as if they stopped.
func Test_ExecutePatternChanges_WhenPendingLogsCouldNotBeRead_SaysSoAndReportsNoDrops(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	projectID, querier := seedProject(t, patternLines(now.Add(-2*time.Hour), 60, "request served"))
	require.Equal(
		t,
		1,
		changesBetween(t, querier, projectID, now.Add(-2*time.Hour), now.Add(-time.Hour), now, 0).DropCount,
	)
	cut, err := logs_querier.NewLogQuerier(logs_querier.WithTail(tailOf{complete: false}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cut.Close() })

	response := changesBetween(t, cut, projectID, now.Add(-2*time.Hour), now.Add(-time.Hour), now, 0)

	require.True(t, response.Incomplete)
	require.Empty(t, response.Changes)
	require.Zero(t, response.DropCount)
	old := changesBetween(t, cut, projectID, now.Add(-50*time.Hour), now.Add(-49*time.Hour), now.Add(-48*time.Hour), 0)
	require.False(t, old.Incomplete, "no row waits for so long")
}

// changesBetween compares [middle, to) with [from, middle).
func changesBetween(
	t *testing.T, querier *logs_querier.LogQuerier, projectID uuid.UUID, from, middle, to time.Time, limit int,
) *logs_core.PatternChangesResponseDTO {
	t.Helper()
	response, err := querier.ExecutePatternChanges(context.Background(), projectID, &logs_core.PatternChangesRequestDTO{
		Current:  &logs_core.TimeRangeDTO{From: &middle, To: new(to.Add(-time.Nanosecond))},
		Baseline: &logs_core.TimeRangeDTO{From: &from, To: new(middle.Add(-time.Nanosecond))},
		Limit:    limit,
	})
	require.NoError(t, err)
	return response
}

// patternLines is n of one message from at on, all within 5 minutes.
func patternLines(at time.Time, n int, message string) []*logs_core.LogItem {
	items := make([]*logs_core.LogItem, n)
	for i := range items {
		items[i] = &logs_core.LogItem{
			Timestamp: at.Add(5 * time.Minute * time.Duration(i) / time.Duration(n)),
			Level:     logs_core.LogLevelInfo, Message: message,
		}
	}
	return items
}

// letters is a word per n: digits would be masked in a pattern.
func letters(n int) string {
	return string([]rune{rune('g' + n/400), rune('g' + n/20%20), rune('g' + n%20)})
}

// The first half hour after the upgrade: both versions' logs are in the
// current range, so regrouped patterns can't be told and are left out.
func Test_ExecutePatternChanges_CountOnly_WhenTheVersionStartsInTheCurrentRange_CountsSpikesOnly(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	var items []*logs_core.LogItem
	add := func(hour int, n int, format string) {
		for i := range n {
			items = append(items, &logs_core.LogItem{
				Timestamp: base.Add(time.Duration(hour)*time.Hour + time.Duration(i)*time.Minute),
				Level:     logs_core.LogLevelInfo, Message: fmt.Sprintf(format, i),
			})
		}
	}
	add(1, 8, "payment %d failed")
	add(0, 5, "retry %d scheduled")
	add(1, 20, "retry %d scheduled")
	add(0, 10, "cache %d warmed")
	projectID, querier := seedProject(t, items)
	since := base.Add(65 * time.Minute)
	logs_core.SetPatternVersionSinceForTest(since)
	t.Cleanup(func() { logs_core.SetPatternVersionSinceForTest(time.Time{}) })

	response, err := querier.ExecutePatternChanges(context.Background(), projectID, &logs_core.PatternChangesRequestDTO{
		Current:   &logs_core.TimeRangeDTO{From: new(base.Add(time.Hour)), To: new(base.Add(2*time.Hour - time.Nanosecond))},
		Baseline:  &logs_core.TimeRangeDTO{From: &base, To: new(base.Add(time.Hour - time.Nanosecond))},
		CountOnly: true,
	})
	require.NoError(t, err)

	require.NotNil(t, response.PatternVersionSince)
	assert.True(t, since.Equal(*response.PatternVersionSince))
	assert.Equal(t, 0, response.NewCount)
	assert.Equal(t, 0, response.DropCount)
	assert.Equal(t, 1, response.SpikeCount)
}

// A pattern stored under two versions is listed under both, each with the
// template its hash stands for.
func Test_ExecutePatterns_AcrossAPatternVersion_ShowsEachHashsOwnTemplate(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	line := func(at time.Time) []*logs_core.LogItem {
		return []*logs_core.LogItem{{Timestamp: at, Level: logs_core.LogLevelInfo, Message: "level=info cache warmed"}}
	}
	projectID, querier := seedVersions(t, line(now.Add(-time.Hour)), line(now))

	response, err := querier.ExecutePatterns(projectID, &logs_core.PatternsRequestDTO{
		TimeRange: &logs_core.TimeRangeDTO{From: new(now.Add(-2 * time.Hour)), To: new(now.Add(time.Hour))},
	})
	require.NoError(t, err)

	require.Len(t, response.Patterns, 2)
	assert.ElementsMatch(t, []string{"level=<v> cache warmed", "level=info cache warmed"},
		[]string{response.Patterns[0].Pattern, response.Patterns[1].Pattern})
	for _, pattern := range response.Patterns {
		assert.Equal(t, logs_core.PatternHashOf(pattern.Pattern), pattern.Hash)
	}
}

// seedVersions stores before hashed as version 3 did, and after as now.
func seedVersions(t *testing.T, before, after []*logs_core.LogItem) (uuid.UUID, *logs_querier.LogQuerier) {
	t.Helper()
	ingester, err := logs_ingester.NewLogIngester(t.TempDir(), segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	projectID := uuid.New()
	store := func(items []*logs_core.LogItem) {
		for _, item := range items {
			item.ID, item.ProjectID = uuid.New(), projectID
		}
		require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
		_, err := ingester.FlushAll()
		require.NoError(t, err)
	}
	logs_core.StoreUnderPatternVersionForTest(3, func() { store(before) })
	store(after)
	querier, err := logs_querier.NewLogQuerier()
	require.NoError(t, err)
	t.Cleanup(func() { _ = querier.Close() })
	return projectID, querier
}
