package webanalytics

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// comparedSources are the services the comparison tests count; "balancer"
// logs too, but is left out of totals.
var comparedSources = []string{"shop", "api", "media"}

// knownRequests is how many requests a source had in hour: another number
// every hour of the day, and every day a few more.
func knownRequests(source int, hour time.Time) int64 {
	return int64(2 + (hour.Hour()*(source+3))%11 + hour.YearDay()%5)
}

func knownBetween(from, to time.Time) int64 {
	var sum int64
	for hour := from; hour.Before(to); hour = hour.Add(time.Hour) {
		for source := range comparedSources {
			sum += knownRequests(source, hour)
		}
	}
	return sum
}

// storeKnown stores hours [from, to) as logs, spread over each hour, up to until.
func storeKnown(t *testing.T, env *testEnv, from, to, until time.Time) {
	t.Helper()
	var items []*logs_core.LogItem
	for hour := from; hour.Before(to); hour = hour.Add(time.Hour) {
		for source, service := range append([]string{}, append(comparedSources, "balancer")...) {
			count := knownRequests(source, hour)
			for i := range count {
				at := hour.Add(time.Duration(i) * time.Hour / time.Duration(count))
				if at.Before(until) {
					items = append(items, accessLog(at, "", map[string]any{"service_name": service, "host_name": "web-1",
						"remote_addr": "198.51.100.1", "method": "GET", "path": "/", "status": "200"}))
				}
			}
		}
	}
	storeLogs(t, env.project.ID, items...)
}

// saveKnown stores hours [from, to) as summaries.
func saveKnown(t *testing.T, env *testEnv, from, to time.Time) {
	t.Helper()
	for hour := from; hour.Before(to); hour = hour.Add(time.Hour) {
		var rows []TotalsRow
		for source, service := range comparedSources {
			agg := newTotals()
			agg.requests = knownRequests(source, hour)
			identity := sourceKey("service\n\n" + service + "\nweb-1")
			rows = append(rows, totalsRowOf(env.project.ID, granularityHour, bucketKey{hour, identity, ""}, agg))
		}
		require.NoError(t, repo.saveBucket(context.Background(), Build{ProjectID: env.project.ID,
			Granularity: granularityHour, BucketStart: hour, BuiltAt: env.now()}, rows, nil))
	}
}

func leaveOutOfTotals(t *testing.T, env *testEnv, service string) {
	t.Helper()
	test_utils.MakePutRequest(t, env.router, env.url("settings"), "Bearer "+env.ownerToken,
		UpdateSettingsDTO{Sources: []UpdateSourceDTO{{Key: sourceKey("service\n\n" + service + "\nweb-1"),
			CountInTotals: new(bool)}}}, http.StatusOK)
}

func Test_GetReport_For24HoursOfThreeSources_ComparesTheSameHoursOfTheDayBefore(t *testing.T) {
	env := newTestEnv(t)
	now := env.now().Truncate(time.Hour).Add(-2 * time.Hour).Add(14 * time.Minute)
	env.setNow(now)
	open := now.Truncate(time.Hour)
	storeKnown(t, env, open.Add(-50*time.Hour), open.Add(time.Hour), now)
	settings := env.settings(t)
	// The newest closed hour isn't summarised yet: it is read from raw logs.
	for hour := open.Add(-50 * time.Hour); hour.Before(open.Add(-time.Hour)); hour = hour.Add(time.Hour) {
		require.NoError(t, env.builder.BuildHour(context.Background(), settings, hour))
	}
	env.report(t, now.Add(-time.Hour), time.Time{}, "")
	leaveOutOfTotals(t, env, "balancer")

	day := 24 * time.Hour
	for name, c := range map[string]struct {
		from, to                 time.Time
		wantFrom, wantTo, before time.Time
	}{
		"the last 24 hours": {now.Add(-day), time.Time{}, open.Add(-23 * time.Hour), open, open.Add(-47 * time.Hour)},
		// The browser's clock is a little behind the server's.
		"a late request": {now.Add(-day - 20*time.Second), time.Time{}, open.Add(-23 * time.Hour), open,
			open.Add(-47 * time.Hour)},
		"from a full hour": {open.Add(-day), time.Time{}, open.Add(-day), open, open.Add(-2 * day)},
		"a custom range that is over": {open.Add(-9*time.Hour - 30*time.Minute), open.Add(-4*time.Hour + 10*time.Minute),
			open.Add(-9 * time.Hour), open.Add(-4 * time.Hour), open.Add(-15 * time.Hour)},
		"a whole number of hours": {open.Add(-6 * time.Hour), open.Add(-3 * time.Hour), open.Add(-6 * time.Hour),
			open.Add(-3 * time.Hour), open.Add(-9 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			report := env.report(t, c.from, c.to, "")

			require.NotNil(t, report.Comparison)
			assert.Equal(t, c.wantFrom, report.Comparison.From)
			assert.Equal(t, c.wantTo, report.Comparison.To)
			assert.Equal(t, c.before, report.Comparison.PreviousFrom)
			length := c.wantTo.Sub(c.wantFrom)
			assert.Equal(t, c.before.Add(length), report.Comparison.PreviousTo)
			assert.Equal(t, int(length/time.Hour), report.Comparison.Hours)
			assert.Equal(t, knownBetween(c.wantFrom, c.wantTo), report.Comparison.Current.Requests)
			assert.Equal(t, knownBetween(c.before, c.before.Add(length)), report.Comparison.Previous.Requests)
		})
	}

	one := env.report(t, now.Add(-day), time.Time{}, sourceKey("service\n\nbalancer\nweb-1"))
	require.NotNil(t, one.Comparison)
	var current, previous int64
	for hour := open.Add(-23 * time.Hour); hour.Before(open); hour = hour.Add(time.Hour) {
		current += knownRequests(len(comparedSources), hour)
		previous += knownRequests(len(comparedSources), hour.Add(-day))
	}
	assert.Equal(t, current, one.Comparison.Current.Requests, "a picked source is compared with itself")
	assert.Equal(t, previous, one.Comparison.Previous.Requests)
}

func Test_GetReport_WhenHoursAreNotSummarised_LeavesThemOutOnBothSides(t *testing.T) {
	env := newTestEnv(t)
	open := env.now().Truncate(time.Hour)
	env.setNow(open.Add(14 * time.Minute))
	missing := []time.Time{open.Add(-30 * time.Hour), open.Add(-31 * time.Hour), open.Add(-10 * time.Hour)}
	from := open.Add(-50 * time.Hour)
	saveKnown(t, env, from, missing[1])
	saveKnown(t, env, missing[0].Add(time.Hour), missing[2])
	saveKnown(t, env, missing[2].Add(time.Hour), open)
	env.addKnownSources(t)

	report := env.report(t, env.now().Add(-24*time.Hour), time.Time{}, "")

	require.NotNil(t, report.Comparison)
	assert.Equal(t, 20, report.Comparison.Hours, "23 closed hours without the three")
	day := 24 * time.Hour
	lost := func(shift time.Duration) (sum int64) {
		for _, hour := range []time.Time{missing[0].Add(day), missing[1].Add(day), missing[2]} {
			sum += knownBetween(hour.Add(-shift), hour.Add(-shift+time.Hour))
		}
		return sum
	}
	start := open.Add(-23 * time.Hour)
	assert.Equal(t, knownBetween(start, open)-lost(0), report.Comparison.Current.Requests)
	assert.Equal(t, knownBetween(start.Add(-day), open.Add(-day))-lost(day), report.Comparison.Previous.Requests)

	first := env.report(t, env.now().Add(-40*time.Hour), time.Time{}, "")
	assert.Nil(t, first.Comparison, "most of the period before isn't summarised")
}

// Hours older than nine days are kept only as part of their day.
func Test_GetReport_ForLongRanges_ComparesWholeDaysWhereTheHoursAreGone(t *testing.T) {
	env := newTestEnv(t)
	open := env.now().Truncate(24 * time.Hour).Add(-24 * time.Hour).Add(14 * time.Hour)
	env.setNow(open.Add(14 * time.Minute))
	day := 24 * time.Hour
	midnight := open.Truncate(day)
	first := midnight.Add(-65 * day)
	saveKnown(t, env, first, open)
	for start := first; start.Before(midnight); start = start.Add(day) {
		hours := make([]time.Time, 24)
		for i := range hours {
			hours[i] = start.Add(time.Duration(i) * time.Hour)
		}
		require.NoError(t, env.builder.buildDay(context.Background(), env.project.ID, start, hours))
	}
	require.NoError(t, repo.deleteHoursCoveredBy(context.Background(), env.project.ID, env.now().Add(-keepHourly)))
	env.addKnownSources(t)

	week := env.report(t, env.now().Add(-7*day), time.Time{}, "")
	require.NotNil(t, week.Comparison)
	assert.Equal(t, knownBetween(open.Add(-7*day+time.Hour), open), week.Totals.Requests)
	// 14 days ago only the whole days are left.
	assert.Equal(t, midnight.Add(-6*day), week.Comparison.From)
	assert.Equal(t, open, week.Comparison.To)
	assert.Equal(t, 6*24+14, week.Comparison.Hours)
	assert.Equal(t, knownBetween(midnight.Add(-6*day), open), week.Comparison.Current.Requests)
	assert.Equal(t, knownBetween(midnight.Add(-13*day), open.Add(-7*day)), week.Comparison.Previous.Requests)
	assert.Nil(t, week.Previous, "not a period with a day too much")

	month := env.report(t, env.now().Add(-30*day), time.Time{}, "")
	require.NotNil(t, month.Comparison)
	assert.Equal(t, 29*24, month.Comparison.Hours)
	assert.Equal(t, midnight.Add(-29*day), month.Comparison.From)
	assert.Equal(t, midnight, month.Comparison.To, "today's hours 30 days ago are part of a day")
	assert.Equal(t, knownBetween(midnight.Add(-29*day), midnight), month.Comparison.Current.Requests)
	assert.Equal(t, knownBetween(midnight.Add(-59*day), midnight.Add(-30*day)), month.Comparison.Previous.Requests)
	assert.Equal(t, midnight.Add(-30*day), month.From, "the first day is in whole, and the report says so")
	assert.Equal(t, knownBetween(midnight.Add(-30*day), open), month.Totals.Requests)

	// The day whose first hours are gone and last ones aren't counts once.
	edge := env.report(t, midnight.Add(-10*day), midnight.Add(-8*day), "")
	assert.Equal(t, knownBetween(midnight.Add(-10*day), midnight.Add(-8*day)), edge.Totals.Requests)
	require.NotNil(t, edge.Comparison)
	assert.Equal(t, knownBetween(midnight.Add(-12*day), midnight.Add(-10*day)), edge.Comparison.Previous.Requests)

	old := env.report(t, midnight.Add(-20*day+10*time.Hour), midnight.Add(-19*day+10*time.Hour+30*time.Minute), "")
	assert.Equal(t, midnight.Add(-20*day), old.From)
	assert.Equal(t, midnight.Add(-18*day), old.To)
	assert.Equal(t, knownBetween(old.From, old.To), old.Totals.Requests)
	assert.Nil(t, old.Comparison, "no hour of it can be told apart")
}

func Test_GetReport_ForAnHour_ComparesAsManyMinutesRightBefore(t *testing.T) {
	env := newTestEnv(t)
	hour := env.now().Truncate(time.Hour).Add(-3 * time.Hour)
	now := hour.Add(2*time.Hour + 32*time.Minute + 20*time.Second)
	env.setNow(now)
	perMinute := func(at time.Time) int64 { return int64(1 + (at.Minute()+at.Hour()*7)%4) }
	var items []*logs_core.LogItem
	for minute := hour; minute.Before(now); minute = minute.Add(time.Minute) {
		for i := range perMinute(minute) {
			items = append(items, accessLog(minute.Add(time.Duration(i)*time.Second), "",
				nginxRequest("198.51.100.1", "/", "200", fmt.Sprintf("web-%d", i%3))))
		}
	}
	storeLogs(t, env.project.ID, items...)
	between := func(from, to time.Time) (sum int64) {
		for minute := from; minute.Before(to); minute = minute.Add(time.Minute) {
			sum += perMinute(minute)
		}
		return sum
	}

	// Asked for at 32:20: from 1:30 on, and compared up to 2:30.
	live := env.report(t, now.Add(-time.Hour), time.Time{}, "")
	require.NotNil(t, live.Comparison)
	assert.Equal(t, hour.Add(90*time.Minute), live.Comparison.From)
	assert.Equal(t, hour.Add(150*time.Minute), live.Comparison.To)
	assert.Equal(t, hour.Add(30*time.Minute), live.Comparison.PreviousFrom)
	assert.Equal(t, between(live.Comparison.From, live.Comparison.To), live.Comparison.Current.Requests)
	assert.Equal(t, between(hour.Add(30*time.Minute), hour.Add(90*time.Minute)), live.Comparison.Previous.Requests)
	assert.Equal(t, between(hour.Add(90*time.Minute), now), live.Totals.Requests, "the tile has the last minutes too")

	past := env.report(t, hour.Add(time.Hour), hour.Add(2*time.Hour-time.Second), "")
	require.NotNil(t, past.Comparison)
	assert.Equal(t, between(hour.Add(time.Hour), hour.Add(2*time.Hour)), past.Comparison.Current.Requests)
	assert.Equal(t, between(hour, hour.Add(time.Hour)), past.Comparison.Previous.Requests)
}

func Test_BuildDays_WhenTheDayMissesHours_KeepsItsHours(t *testing.T) {
	env := newTestEnv(t)
	day := env.now().Truncate(24 * time.Hour).Add(-7 * 24 * time.Hour)
	// Summaries started in the middle of the day.
	saveKnown(t, env, day.Add(15*time.Hour), day.Add(48*time.Hour))

	require.NoError(t, env.builder.buildDays(context.Background(), env.settings(t), day.Add(15*time.Hour),
		day.Add(47*time.Hour)))

	built, err := repo.builds(context.Background(), env.project.ID, granularityDay, day, day.Add(48*time.Hour))
	require.NoError(t, err)
	assert.NotContains(t, built, day, "9 hours of a day aren't a quiet day")
	assert.Contains(t, built, day.Add(24*time.Hour))
}

func Test_PeriodShift_IsTheRangeInWholeHoursOrDays(t *testing.T) {
	for length, want := range map[time.Duration]time.Duration{
		2 * time.Hour:                         2 * time.Hour,
		3*time.Hour - time.Second:             3 * time.Hour,
		5*time.Hour + 40*time.Minute:          6 * time.Hour,
		24 * time.Hour:                        24 * time.Hour,
		24*time.Hour + 5*time.Minute:          24 * time.Hour,
		30 * time.Hour:                        48 * time.Hour,
		7*24*time.Hour + 200*time.Millisecond: 7 * 24 * time.Hour,
	} {
		assert.Equal(t, want, periodShift(length), length.String())
	}
}

func (e *testEnv) addKnownSources(t *testing.T) {
	t.Helper()
	var sources []Source
	for _, service := range comparedSources {
		sources = append(sources, *sourceOf(e.project.ID, "service\n\n"+service+"\nweb-1", newTotals(), e.now()))
	}
	require.NoError(t, repo.upsertSources(context.Background(), sources))
}
