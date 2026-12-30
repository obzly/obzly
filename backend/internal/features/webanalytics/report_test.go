package webanalytics

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/features/audit_logs"
	logs_core "obzly/internal/features/logs/core"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_BuildHour_WithVeryLongPathHostAndReferrer_StoresTheHour(t *testing.T) {
	env := newTestEnv(t)
	hour := env.now().Truncate(time.Hour).Add(-3 * time.Hour)
	// Random: Postgres compresses repeated text below the index row limit.
	random := func(n int) string {
		text := make([]byte, n)
		for i := range text {
			text[i] = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_"[rand.IntN(53)]
		}
		return string(text)
	}
	long := nginxRequest("198.51.100.1", "/"+random(8000), "200", "web-1")
	long["http_host"], long["host"] = random(4000), random(4000)
	long["referer"] = "https://" + random(4000) + "/x"
	wide := nginxRequest("198.51.100.2", "/"+random(200), "404", "web-1")
	for range 8000 {
		wide["path"] = fmt.Sprint(wide["path"], string(rune(0x1F300+rand.IntN(500))))
		if len(fmt.Sprint(wide["path"])) > 8000 {
			break
		}
	}
	storeLogs(t, env.project.ID,
		accessLog(hour.Add(time.Minute), "", long),
		accessLog(hour.Add(2*time.Minute), "", wide),
		accessLog(hour.Add(3*time.Minute), `198.51.100.3 - - [18/Nov/2026:10:00:00 +0000] "GET /`+random(8000)+
			` HTTP/1.1" 404 10 "https://`+random(3000)+`/" "`+chromeUA+`"`, map[string]any{"service_name": "text"}),
		accessLog(hour.Add(4*time.Minute), "", nginxRequest("198.51.100.4", "/ok", "200", "web-1")),
	)

	require.NoError(t, env.builder.BuildHour(context.Background(), env.settings(t), hour))

	report := env.report(t, hour, hour.Add(2*time.Hour), "")
	assert.Equal(t, int64(4), report.Totals.Requests)
	for _, row := range append(report.Panels.Pages, report.Panels.NotFound...) {
		assert.LessOrEqual(t, len([]rune(row.Key)), maxPathLength)
	}
}

func Test_GetReport_ForAPastWindow_CountsOnlyThatWindow(t *testing.T) {
	env := newTestEnv(t)
	liveStart := env.now().Truncate(time.Hour)
	settings := env.settings(t)
	for back := 8; back >= 1; back-- {
		hour := liveStart.Add(-time.Duration(back) * time.Hour)
		for i := range 10 {
			storeLogs(t, env.project.ID, accessLog(hour.Add(time.Duration(i*6)*time.Minute), "",
				nginxRequest(fmt.Sprintf("198.51.100.%d", back), "/", "200", "web-1")))
		}
		require.NoError(t, env.builder.BuildHour(context.Background(), settings, hour))
	}
	start := liveStart.Add(-8 * time.Hour)

	whole := env.report(t, start, start.Add(3*time.Hour), "")
	assert.Equal(t, int64(30), whole.Totals.Requests)
	assert.Equal(t, int64(3), *whole.Totals.Visitors)
	assert.Len(t, whole.Series, 3)
	assert.Equal(t, start.Add(3*time.Hour), whole.To)
	assert.Zero(t, whole.Live.Rows, "every hour is stored")

	partly := env.report(t, start, start.Add(2*time.Hour+30*time.Minute), "")
	assert.Equal(t, int64(25), partly.Totals.Requests, "the half hour is read from raw logs")
	assert.Equal(t, start.Add(2*time.Hour+30*time.Minute), partly.Live.To)

	short := env.report(t, start, start.Add(time.Hour), "")
	assert.Equal(t, int64(10), short.Totals.Requests)

	lastMinute := env.report(t, start, start.Add(3*time.Hour-time.Second), "")
	assert.Equal(t, int64(30), lastMinute.Totals.Requests, "10:00 to 12:59:59 is three hours")
	assert.Zero(t, lastMinute.Live.Rows)
}

func Test_GetReport_WhenEveryVisitorComesOnce_CountsNoMoreVisitorsThanHits(t *testing.T) {
	env := newTestEnv(t)
	start := env.now().Truncate(time.Hour).Add(-time.Hour)
	var requests []*logs_core.LogItem
	for page := range 20 {
		for visitor := range 40 {
			requests = append(requests, accessLog(start.Add(time.Duration(visitor)*time.Minute), "",
				nginxRequest(fmt.Sprintf("198.51.%d.%d", 100+page, visitor), fmt.Sprintf("/page%c", 'a'+page), "200", "web-1")))
		}
	}
	storeLogs(t, env.project.ID, requests...)

	pages := env.report(t, start, start.Add(time.Hour), "").Panels.Pages
	require.NotEmpty(t, pages)
	for _, page := range pages {
		assert.Equal(t, int64(40), page.Hits)
		assert.LessOrEqual(t, *page.Visitors, page.Hits, page.Key)
	}
}

func Test_GetReport_PageViews_AreUnknownWhileOlderHoursHaveNone(t *testing.T) {
	env := newTestEnv(t)
	liveStart := env.now().Truncate(time.Hour)
	settings := env.settings(t)
	for back := 4; back >= 1; back-- {
		hour := liveStart.Add(-time.Duration(back) * time.Hour)
		storeLogs(t, env.project.ID,
			accessLog(hour.Add(time.Minute), "", nginxRequest("198.51.100.1", "/", "200", "web-1")),
			accessLog(hour.Add(time.Minute), "", nginxRequest("198.51.100.1", "/app.css", "200", "web-1")))
		require.NoError(t, env.builder.BuildHour(context.Background(), settings, hour))
	}
	require.NoError(t, storage.GetDb().Exec("UPDATE web_analytics_totals SET page_views = NULL "+
		"WHERE project_id = ? AND bucket_start = ?", env.project.ID, liveStart.Add(-4*time.Hour)).Error)

	newer := env.report(t, liveStart.Add(-3*time.Hour), liveStart, "")
	require.NotNil(t, newer.Totals.PageViews)
	assert.Equal(t, int64(3), *newer.Totals.PageViews)
	assert.Equal(t, int64(6), newer.Totals.Requests)

	older := env.report(t, liveStart.Add(-4*time.Hour), liveStart, "")
	assert.Nil(t, older.Totals.PageViews, "not a count that is too low")
	assert.Equal(t, int64(8), older.Totals.Requests)
}

func Test_UpdateSettings_WhenASourceIsLeftOutOfTotals_CountsItOnlyWhenPicked(t *testing.T) {
	env := newTestEnv(t)
	closed := env.now().Truncate(time.Hour).Add(-2 * time.Hour)
	for i := range 5 {
		path := fmt.Sprintf("/p-%c", 'a'+i)
		storeLogs(t, env.project.ID,
			accessLog(closed.Add(time.Minute), "", nginxRequest("198.51.100.1", path, "200", "balancer")),
			accessLog(closed.Add(time.Minute), "", nginxRequest("198.51.100.1", path, "200", "ingress")))
	}
	require.NoError(t, env.builder.BuildHour(context.Background(), env.settings(t), closed))
	balancer, ingress := sourceKey("service\n\nnginx\nbalancer"), sourceKey("service\n\nnginx\ningress")
	assert.Equal(t, int64(10), env.report(t, closed, closed.Add(time.Hour), "").Totals.Requests, "both, by default")
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	leaveOut := UpdateSettingsDTO{Sources: []UpdateSourceDTO{{Key: ingress, CountInTotals: new(bool)}}}
	test_utils.MakePutRequest(t, env.router, env.url("settings"), "Bearer "+member.Token, leaveOut,
		http.StatusForbidden)

	test_utils.MakePutRequest(t, env.router, env.url("settings"), "Bearer "+env.ownerToken, leaveOut, http.StatusOK)

	report := env.report(t, closed, closed.Add(time.Hour), "")
	assert.Equal(t, int64(5), report.Totals.Requests, "each request once")
	assert.Equal(t, []string{balancer}, report.Selected)
	assert.Len(t, report.Sources, 2, "still in the picker")
	assert.Equal(t, int64(5), env.report(t, closed, closed.Add(time.Hour), ingress).Totals.Requests)
	assert.Equal(t, int64(10),
		env.report(t, closed, closed.Add(time.Hour), ingress+","+balancer).Totals.Requests)
	// A later build and a rename without the flag keep it.
	require.NoError(t, env.builder.BuildHour(context.Background(), env.settings(t), closed))
	test_utils.MakePutRequest(t, env.router, env.url("settings"), "Bearer "+env.ownerToken,
		UpdateSettingsDTO{Sources: []UpdateSourceDTO{{Key: ingress, Name: "Ingress"}}}, http.StatusOK)
	assert.Equal(t, int64(5), env.report(t, closed, closed.Add(time.Hour), "").Totals.Requests)
	assert.Contains(t, env.auditMessages(t),
		`Web analytics settings changed: source "nginx@ingress" counted in totals true → false`)
}

func Test_GetSettings_AfterAMerge_StillListsTheMergedSourceSoItCanBeUnmerged(t *testing.T) {
	env := newTestEnv(t)
	closed := env.now().Truncate(time.Hour).Add(-2 * time.Hour)
	storeLogs(t, env.project.ID,
		accessLog(closed.Add(time.Minute), "", nginxRequest("198.51.100.1", "/a", "200", "web-1")),
		accessLog(closed.Add(time.Minute), "", nginxRequest("198.51.100.2", "/b", "200", "web-2")))
	require.NoError(t, env.builder.BuildHour(context.Background(), env.settings(t), closed))
	web1, web2 := sourceKey("service\n\nnginx\nweb-1"), sourceKey("service\n\nnginx\nweb-2")
	merge := func(into string) SettingsDTO {
		var saved SettingsDTO
		test_utils.MakePutRequestAndUnmarshal(t, env.router, env.url("settings"), "Bearer "+env.ownerToken,
			UpdateSettingsDTO{Sources: []UpdateSourceDTO{{Key: web2, MergedInto: into}}}, http.StatusOK, &saved)
		return saved
	}

	merged := merge(web1)

	mergedInto := map[string]string{}
	for _, source := range merged.Sources {
		mergedInto[source.Key] = source.MergedInto
	}
	assert.Equal(t, map[string]string{web1: "", web2: web1}, mergedInto)
	assert.Len(t, env.report(t, closed, closed.Add(time.Hour), "").Sources, 1, "the report lists it as web-1")
	merge("")
	assert.Len(t, env.report(t, closed, closed.Add(time.Hour), "").Sources, 2)
}

func Test_BuildProject_WhenLogsArriveLate_BuildsTheHourAndItsDayAgain(t *testing.T) {
	env := newTestEnv(t)
	day := env.now().Truncate(24 * time.Hour).Add(-48 * time.Hour)
	hour := day.Add(5 * time.Hour)
	request := func(minute int) *logs_core.LogItem {
		return accessLog(hour.Add(time.Duration(minute)*time.Minute), "",
			nginxRequest("198.51.100.1", "/", "200", "web-1"))
	}
	storeLogs(t, env.project.ID, request(1))
	settings := env.settings(t)
	for h := env.now().Add(-backfillWindow).Truncate(time.Hour); !h.After(lastBuildableHour(env.now())); h = h.Add(time.Hour) {
		require.NoError(t, repo.saveBucket(context.Background(), Build{ProjectID: env.project.ID,
			Granularity: granularityHour, BucketStart: h, BuiltAt: env.now()}, nil, nil))
	}
	require.NoError(t, env.builder.BuildHour(context.Background(), settings, hour))
	require.NoError(t, env.builder.buildDays(context.Background(), settings, day, day.Add(24*time.Hour)))
	built := env.hourBuild(t, hour)
	require.NotNil(t, built.LogRows)
	assert.Equal(t, int64(1), *built.LogRows)
	later := env.now().Add(2 * lateRebuildAge)
	env.builder.now = func() time.Time { return later }

	require.NoError(t, env.builder.BuildProject(context.Background(), settings))
	assert.True(t, env.hourBuild(t, hour).BuiltAt.Equal(built.BuiltAt), "nothing new: not built again")

	storeLogs(t, env.project.ID, request(2), request(3), request(4))
	require.NoError(t, env.builder.BuildProject(context.Background(), settings))

	totals, err := repo.totalsOfBuckets(context.Background(), env.project.ID, granularityHour, []time.Time{hour})
	require.NoError(t, err)
	require.Len(t, totals, 1)
	assert.Equal(t, int64(4), totals[0].Requests)
	days, err := repo.totalsOfBuckets(context.Background(), env.project.ID, granularityDay, []time.Time{day})
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, int64(4), days[0].Requests, "the day too")
}

func Test_BuildProject_WhenManyHoursGotLateLogs_BuildsAFewPerPassAndSkipsHoursThatOnlyMerged(t *testing.T) {
	env := newTestEnv(t)
	newest := lastBuildableHour(env.now())
	settings := env.settings(t)
	hours := make([]time.Time, 5)
	for i := range hours {
		hours[i] = newest.Add(-time.Duration(i) * time.Hour)
		storeLogs(t, env.project.ID, accessLog(hours[i].Add(time.Minute), "",
			nginxRequest("198.51.100.1", "/", "200", "web-1")))
	}
	require.NoError(t, env.builder.BuildProject(context.Background(), settings))
	before := map[time.Time]Build{}
	for _, hour := range hours {
		before[hour] = env.hourBuild(t, hour)
	}
	// The newest hour's segments changed as a merge changes them: same logs.
	require.NoError(t, repo.saveSegments(context.Background(), before[hours[0]], "as before a merge"))
	for _, hour := range hours[1:] {
		storeLogs(t, env.project.ID, accessLog(hour.Add(2*time.Minute), "",
			nginxRequest("198.51.100.1", "/", "200", "web-1")))
	}
	later := env.now().Add(lateRebuildAge + time.Minute)
	env.builder.now = func() time.Time { return later }

	require.NoError(t, env.builder.BuildProject(context.Background(), settings))

	rebuilt := []time.Time{}
	for _, hour := range hours {
		if !env.hourBuild(t, hour).BuiltAt.Equal(before[hour].BuiltAt) {
			rebuilt = append(rebuilt, hour)
		}
	}
	assert.Equal(t, hours[1:1+lateRebuildsPerPass], rebuilt, "newest first, at most two a pass")
	assert.Equal(t, *before[hours[0]].SegmentsHash, *env.hourBuild(t, hours[0]).SegmentsHash, "noted, not rebuilt")
}

func Test_BuildProject_WhenTheNewestHoursAlwaysFail_StillBuildsOlderOnesAndWaits(t *testing.T) {
	for name, retries := range map[string]*hourRetries{"in this process": newHourRetries(nil),
		"shared": newHourRetries(cache.GetCache)} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			newest := lastBuildableHour(env.now())
			env.builder.retries, env.service.retries = retries, retries
			broken := &brokenHours{LogRepository: logs_core.GetLogCoreRepository(), from: newest.Add(-time.Hour)}
			env.builder.logs = func() logs_core.LogRepository { return broken }
			settings := env.settings(t)

			require.NoError(t, env.builder.BuildProject(context.Background(), settings))
			assert.Equal(t, 2, broken.failed)
			require.NoError(t, env.builder.BuildProject(context.Background(), settings))

			assert.Equal(t, 2, broken.failed, "the failing hours wait")
			builds, err := repo.builds(context.Background(), env.project.ID, granularityHour,
				newest.Add(-backfillWindow), newest.Add(time.Hour))
			require.NoError(t, err)
			assert.Len(t, builds, hoursPerPass, "older hours are built meanwhile")
			assert.Equal(t, 2, env.settingsDTO(t).FailedHours)

			later := env.now().Add(retryWaits[0] + time.Minute)
			env.builder.now = func() time.Time { return later }
			require.NoError(t, env.builder.BuildProject(context.Background(), settings))
			assert.Equal(t, 4, broken.failed, "tried again after the wait")
			assert.Equal(t, 2, retries.load(env.project.ID)[newest].attempts)

			broken.from = newest.Add(48 * time.Hour)
			muchLater := later.Add(retryWaits[1] + time.Minute)
			env.builder.now = func() time.Time { return muchLater }
			require.NoError(t, env.builder.BuildProject(context.Background(), settings))
			assert.Zero(t, env.settingsDTO(t).FailedHours, "forgotten once built")
		})
	}
}

func Test_GetReport_OnABusyProject_FindsTheOpenHourReadAheadByTheWorker(t *testing.T) {
	env := newTestEnv(t)
	now := env.now().Truncate(time.Hour).Add(-time.Hour).Add(50 * time.Minute)
	env.setNow(now)
	liveStart := now.Truncate(time.Hour)
	var items []*logs_core.LogItem
	for minute := range 50 {
		items = append(items, accessLog(liveStart.Add(time.Duration(minute)*time.Minute), "",
			nginxRequest("198.51.100.1", "/", "200", "web-1")))
	}
	storeLogs(t, env.project.ID, items...)
	settings := env.settings(t)
	settings.LastOpenedAt = now
	for h := now.Add(-backfillWindow).Truncate(time.Hour); h.Before(liveStart); h = h.Add(time.Hour) {
		require.NoError(t, repo.saveBucket(context.Background(), Build{ProjectID: env.project.ID,
			Granularity: granularityHour, BucketStart: h, BuiltAt: now, DurationMs: 60_000}, nil, nil))
	}
	env.builder.slices, env.service.slices = newSliceCache(cache.GetCache), newSliceCache(cache.GetCache)

	require.NoError(t, env.builder.BuildProject(context.Background(), settings))

	reads := &cappedRepository{LogRepository: logs_core.GetLogCoreRepository(), maxWindow: 24 * time.Hour}
	env.useLogs(reads)
	report := env.report(t, now.Add(-3*time.Hour), time.Time{}, "")
	assert.Equal(t, int64(50), report.Totals.Requests)
	assert.False(t, report.Live.Partial)
	var read time.Duration
	for _, window := range reads.windows {
		read += window
	}
	assert.LessOrEqual(t, read, buildLag()+liveOpenSlice, "only the part still receiving logs")

	// An hour later the same slices still serve the hour until it is built.
	next := liveStart.Add(time.Hour + time.Minute)
	env.setNow(next)
	reads.windows = nil
	env.report(t, next.Add(-3*time.Hour), time.Time{}, "")
	for _, window := range reads.windows {
		assert.LessOrEqual(t, window, liveOpenSlice, "not the whole hour again")
	}
}

func Test_Build_WhenNobodyOpenedTheReportFor30Days_StopsUntilTheNextVisit(t *testing.T) {
	env := newTestEnv(t)
	env.report(t, env.now().Add(-time.Hour), time.Time{}, "")
	isActive := func() bool {
		t.Helper()
		projects, err := repo.activeProjects(context.Background(), env.now().Add(-openedWindow))
		require.NoError(t, err)
		for _, project := range projects {
			if project.ProjectID == env.project.ID {
				return true
			}
		}
		return false
	}
	setOpened := func(at time.Time) {
		t.Helper()
		require.NoError(t, storage.GetDb().Exec("UPDATE web_analytics_settings SET last_opened_at = ? "+
			"WHERE project_id = ?", at, env.project.ID).Error)
	}
	assert.True(t, isActive())

	setOpened(env.now().Add(-openedWindow - time.Hour))
	assert.False(t, isActive())
	env.settingsDTO(t)
	assert.False(t, isActive(), "settings aren't the report")
	report := env.report(t, env.now().Add(-time.Hour), time.Time{}, "")
	assert.True(t, isActive(), "a visit starts them again")
	assert.True(t, report.Summaries.Started)
	assert.WithinDuration(t, env.now().Add(openedWindow), *report.Summaries.Until, time.Minute)

	recent := env.now().Add(-openedNoteEvery / 2)
	setOpened(recent)
	env.report(t, env.now().Add(-time.Hour), time.Time{}, "")
	assert.WithinDuration(t, recent, env.settings(t).LastOpenedAt, time.Second, "noted at most every 10 minutes")
}

func Test_UpdateSettings_WhenSummariesAreSwitchedOff_AVisitDoesNotTurnThemOn(t *testing.T) {
	env := newTestEnv(t)
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	off := UpdateSettingsDTO{BuildEnabled: new(bool)}
	test_utils.MakePutRequest(t, env.router, env.url("settings"), "Bearer "+member.Token, off, http.StatusForbidden)

	var saved SettingsDTO
	test_utils.MakePutRequestAndUnmarshal(t, env.router, env.url("settings"), "Bearer "+env.ownerToken, off,
		http.StatusOK, &saved)

	assert.False(t, saved.BuildEnabled)
	assert.Nil(t, saved.SummariesUntil)
	report := env.report(t, env.now().Add(-time.Hour), time.Time{}, "")
	assert.False(t, report.Summaries.Enabled)
	assert.False(t, report.Summaries.Started)
	projects, err := repo.activeProjects(context.Background(), env.now().Add(-openedWindow))
	require.NoError(t, err)
	for _, project := range projects {
		assert.NotEqual(t, env.project.ID, project.ProjectID)
	}
	idle, err := repo.idleProjects(context.Background(), env.now().Add(-openedWindow))
	require.NoError(t, err)
	found := false
	for _, project := range idle {
		found = found || project.ProjectID == env.project.ID
	}
	assert.True(t, found, "its stored hours still expire")
	assert.Contains(t, env.auditMessages(t), "Web analytics settings changed: hourly summaries true → false")
}

func Test_ApplyRetention_DropsOnlySourcesNothingRefersTo(t *testing.T) {
	env := newTestEnv(t)
	settings := env.settings(t)
	settings.RetentionDays = 10
	now := env.now()
	old, target := now.Add(-20*24*time.Hour), "target"
	sources := []Source{
		{SourceKey: "forgotten", LastSeen: old, CountInTotals: true},
		{SourceKey: "recent", LastSeen: now, CountInTotals: true},
		{SourceKey: "named", LastSeen: old, CountInTotals: true, Name: "Shop"},
		{SourceKey: "merged", LastSeen: old, CountInTotals: true, MergedInto: &target},
		{SourceKey: target, LastSeen: old, CountInTotals: true},
		{SourceKey: "left out", LastSeen: old},
	}
	for i := range sources {
		sources[i].ProjectID, sources[i].Identity, sources[i].FirstSeen = env.project.ID, []byte("{}"), old
		require.NoError(t, storage.GetDb().Select("*").Create(&sources[i]).Error)
	}

	require.NoError(t, env.builder.applyRetention(context.Background(), settings, now))

	left, err := repo.sources(context.Background(), env.project.ID)
	require.NoError(t, err)
	var keys []string
	for _, source := range left {
		keys = append(keys, source.SourceKey)
	}
	assert.ElementsMatch(t, []string{"recent", "named", "merged", target, "left out"}, keys)
}

// brokenHours fails every scan (not counts) of hours from from on.
type brokenHours struct {
	logs_core.LogRepository
	from   time.Time
	failed int
}

func (r *brokenHours) ExecuteScopedSQL(projectID uuid.UUID, request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	if !request.From.Before(r.from) {
		r.failed++
		return nil, fmt.Errorf("damaged file")
	}
	return r.LogRepository.ExecuteScopedSQL(projectID, request)
}

// setNow moves the report's and the builder's clock.
func Test_GetReport_WhenNoResponseSizeIsLogged_SaysSoInsteadOfZero(t *testing.T) {
	env := newTestEnv(t)
	at := env.now().Truncate(time.Hour).Add(-3 * time.Hour)
	sized, unsized := nginxRequest("198.51.100.7", "/", "200", "web-1"), nginxRequest("198.51.100.7", "/", "200", "web-2")
	delete(unsized, "body_bytes_sent")
	storeLogs(t, env.project.ID, accessLog(at.Add(time.Minute), "", sized), accessLog(at.Add(2*time.Minute), "", unsized))

	both := env.report(t, at, at.Add(time.Hour), "")
	assert.True(t, both.Totals.BytesKnown)
	assert.EqualValues(t, 100, both.Totals.Bytes)
	for _, source := range both.Sources {
		assert.Equal(t, source.Key == sourceKey("service\n\nnginx\nweb-1"), source.HasBytes)
	}
	assert.False(t, env.report(t, at, at.Add(time.Hour), sourceKey("service\n\nnginx\nweb-2")).Totals.BytesKnown)
}

func Test_GetReport_Heatmap_TellsQuietHoursFromHoursNotSummarised(t *testing.T) {
	env := newTestEnv(t)
	current := env.now().Truncate(time.Hour)
	busy, quiet, missing := current.Add(-30*time.Hour), current.Add(-29*time.Hour), current.Add(-28*time.Hour)
	storeLogs(t, env.project.ID, accessLog(busy.Add(time.Minute), "", nginxRequest("198.51.100.7", "/", "200", "web-1")))
	settings := env.settings(t)
	require.NoError(t, env.builder.BuildHour(t.Context(), settings, busy))
	require.NoError(t, env.builder.BuildHour(t.Context(), settings, quiet))

	hours := map[time.Time]int64{}
	for _, item := range env.report(t, current.Add(-48*time.Hour), time.Time{}, "").Heatmap {
		hours[item.Hour.UTC()] = item.Requests
	}
	assert.EqualValues(t, 1, hours[busy])
	assert.Contains(t, hours, quiet, "a summarised hour without requests is a 0")
	assert.NotContains(t, hours, missing)
}

func (e *testEnv) setNow(now time.Time) {
	e.now = func() time.Time { return now }
	e.service.now, e.builder.now = e.now, e.now
	e.service.live = newLiveCache(e.now)
}

func (e *testEnv) hourBuild(t *testing.T, hour time.Time) Build {
	t.Helper()
	builds, err := repo.builds(context.Background(), e.project.ID, granularityHour, hour, hour.Add(time.Hour))
	require.NoError(t, err)
	require.Contains(t, builds, hour)
	return builds[hour]
}

func (e *testEnv) settingsDTO(t *testing.T) SettingsDTO {
	t.Helper()
	var settings SettingsDTO
	test_utils.MakeGetRequestAndUnmarshal(t, e.router, e.url("settings"), "Bearer "+e.ownerToken, http.StatusOK,
		&settings)
	return settings
}

func (e *testEnv) auditMessages(t *testing.T) []string {
	t.Helper()
	var messages []string
	require.NoError(t, storage.GetDb().Model(&audit_logs.AuditLog{}).Where("project_id = ?", e.project.ID).
		Pluck("message", &messages).Error)
	return messages
}
