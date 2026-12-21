package webanalytics

import (
	"fmt"
	"testing"
	"time"

	"obzly/internal/cache"
	logs_core "obzly/internal/features/logs/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each API replica's live read used to rescan every hour of the live range
// every 30 s. Now a closed slice is read once and shared through Valkey: a
// second replica reads only the slices still receiving rows.
func Test_GetReport_OnASecondReplica_ReadsOnlyTheLiveSlicesThatAreStillOpen(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour).Add(40 * time.Minute)
	open := now.Truncate(time.Hour)
	storeLogs(t, env.project.ID,
		accessLog(open.Add(-90*time.Minute), "", nginxRequest("198.51.100.1", "/", "200", "web-1")),
		accessLog(open.Add(5*time.Minute), "", nginxRequest("198.51.100.2", "/a", "200", "web-1")),
		accessLog(open.Add(20*time.Minute), "", nginxRequest("198.51.100.3", "/b", "500", "web-1")),
		accessLog(open.Add(38*time.Minute), "", nginxRequest("198.51.100.4", "/c", "200", "web-1")),
	)
	reads := &cappedRepository{LogRepository: logs_core.GetLogCoreRepository(), maxWindow: 24 * time.Hour}
	replica := func() {
		env.service.now = func() time.Time { return now }
		env.service.live = newLiveCache(env.service.now)
		env.service.slices = newSliceCache(cache.GetCache)
		env.service.logs = func() logs_core.LogRepository { return reads }
	}

	replica()
	first := env.report(t, now.Add(-3*time.Hour), time.Time{}, "")
	firstReads := reads.windows
	replica()
	reads.windows = nil
	second := env.report(t, now.Add(-3*time.Hour), time.Time{}, "")

	// Two closed hours, then the open hour in 5-minute slices up to now.
	require.Len(t, firstReads, 2+8)
	assert.Equal(t, []time.Duration{5 * time.Minute}, reads.windows,
		"only the slice newer than the build lag is read again")
	assert.Equal(t, int64(4), first.Totals.Requests)
	assert.Equal(t, first.Totals, second.Totals)
	assert.False(t, second.Live.Partial)
	t.Logf("live reads: first replica %d slices, second replica %d", len(firstReads), len(reads.windows))
}

// A closed live hour that times out is split as the builder's hours are,
// instead of being left out of the report.
func Test_GetReport_WhenALiveHourTimesOut_SplitsItAndCountsEveryRequest(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour).Add(10 * time.Minute)
	open := now.Truncate(time.Hour)
	storeLogs(t, env.project.ID,
		accessLog(open.Add(-50*time.Minute), "", nginxRequest("198.51.100.1", "/", "200", "web-1")),
		accessLog(open.Add(-10*time.Minute), "", nginxRequest("198.51.100.2", "/", "200", "web-1")),
		accessLog(open.Add(2*time.Minute), "", nginxRequest("198.51.100.3", "/", "200", "web-1")),
	)
	env.service.now = func() time.Time { return now }
	env.service.live = newLiveCache(env.service.now)
	env.useLogs(&cappedRepository{LogRepository: logs_core.GetLogCoreRepository(), maxWindow: 24 * time.Hour,
		slowWindow: 20 * time.Minute})

	report := env.report(t, now.Add(-3*time.Hour), time.Time{}, "")

	assert.False(t, report.Live.Partial)
	assert.Equal(t, int64(3), report.Totals.Requests)
}

// The builder's remembered split (on a worker) is where another replica's
// live read starts its closed hours.
func Test_GetReport_StartsClosedLiveHoursAtTheBuildersRememberedSplit(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour).Add(10 * time.Minute)
	newSharedSplitMemory(cache.GetCache).put(env.project.ID, 15*time.Minute, now)
	reads := &cappedRepository{LogRepository: logs_core.GetLogCoreRepository(), maxWindow: 24 * time.Hour}
	env.service.now = func() time.Time { return now }
	env.service.live = newLiveCache(env.service.now)
	env.service.splits = newSharedSplitMemory(cache.GetCache)
	env.useLogs(reads)

	env.report(t, now.Add(-3*time.Hour), time.Time{}, "")

	closedHours := reads.windows[2:]
	require.Len(t, closedHours, 8, "two closed hours in 15-minute slices")
	for _, window := range closedHours {
		assert.Equal(t, 15*time.Minute, window)
	}
}

func Test_EncodeRollup_RoundTripsWhatAScanRead(t *testing.T) {
	env := newTestEnv(t)
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	var items []*logs_core.LogItem
	for i := range 40 {
		items = append(items, accessLog(hour.Add(time.Duration(i)*time.Minute), "",
			nginxRequest(fmt.Sprintf("198.51.100.%d", i%9), fmt.Sprintf("/p/%d", i%4), "200", "web-1")))
	}
	storeLogs(t, env.project.ID, items...)
	scanned := scanHour(t, env.project.ID, hour, scanOptions{ipMode: ipModeTruncate})

	data, err := encodeRollup(scanned)
	require.NoError(t, err)
	decoded, err := decodeRollup(data)
	require.NoError(t, err)

	identity := "service\n\nnginx\nweb-1"
	want, got := totalsFor(t, scanned, identity), totalsFor(t, decoded, identity)
	assert.Equal(t, want.requests, got.requests)
	assert.Equal(t, want.hist, got.hist)
	assert.Equal(t, want.with, got.with)
	assert.Equal(t, want.visitors.estimate(), got.visitors.estimate())
	assert.Equal(t, scanned.rowsRead, decoded.rowsRead)
	wantKeys, gotKeys := keysFor(scanned, identity), keysFor(decoded, identity)
	require.Equal(t, len(wantKeys[dimPage]), len(gotKeys[dimPage]))
	for key, agg := range wantKeys[dimPage] {
		assert.Equal(t, agg.hits, gotKeys[dimPage][key].hits)
		assert.Equal(t, agg.visitors.estimate(), gotKeys[dimPage][key].visitors.estimate())
	}
	t.Logf("a 40-request hour is %d bytes in Valkey", len(data))
}
