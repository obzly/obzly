package rum_reports

import (
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Test_Measure_ADayOfTwoMillionEvents prints what an app at its default daily
// limit costs. Run it with OBZLY_RUM_BENCH=1; it takes a minute or so.
func Test_Measure_ADayOfTwoMillionEvents(t *testing.T) {
	if os.Getenv("OBZLY_RUM_BENCH") == "" {
		t.Skip("set OBZLY_RUM_BENCH=1 to measure")
	}
	e := newTestEnv(t)
	started := time.Now()
	for hour := range 24 {
		e.storeBusyHour(t, e.now.Truncate(time.Hour).Add(-time.Duration(hour)*time.Hour), 2_000_000/24)
	}
	t.Logf("stored 2M events in %s", time.Since(started).Round(time.Millisecond))
	if err := logs_core.GetRUMRepository().CompactSmallSegments(e.project.ID); err != nil {
		t.Logf("compaction left some segments: %.120s", err)
	}
	report := func(name, path string, params ...string) {
		e.service.cache = newAnswerCache()
		started := time.Now()
		size := len(testGet(t, e, path, params...))
		t.Logf("%-32s %6d ms  %6d bytes", name, time.Since(started).Milliseconds(), size)
	}
	report("24h, nothing summarised", "overview")
	started = time.Now()
	e.build(t)
	t.Logf("built %d hours in %s", 4*24, time.Since(started).Round(time.Millisecond))
	var parts []struct {
		Granularity, Part string
		Rows, Bytes       int64
	}
	require.NoError(t, storage.GetDb().Raw(`SELECT granularity, part, count(*) AS rows, sum(length(data)) AS bytes
		FROM rum_summaries WHERE app_id = ? GROUP BY 1, 2 ORDER BY 1, 2`, e.app.ID).Scan(&parts).Error)
	for _, part := range parts {
		t.Logf("%-5s %-9s %3d rows %8d bytes", part.Granularity, part.Part, part.Rows, part.Bytes)
	}
	var slowest int64
	require.NoError(t, storage.GetDb().Raw("SELECT max(duration_ms) FROM rum_summary_buckets WHERE project_id = ?",
		e.project.ID).Scan(&slowest).Error)
	t.Logf("slowest hour %d ms", slowest)

	report("1h", "overview", "range", "1h")
	report("24h", "overview")
	report("24h pages", "pages")
	report("24h errors", "errors")
	report("24h filtered on a page (raw)", "page", "page", "/p/1")
	report("24h filtered on a browser (raw)", "overview", "filterType", "browser", "filterValue", "Chrome")
	report("24h sessions (raw)", "sessions")
	report("24h error detail (raw)", "errors/group1")
	report("24h session detail (raw)", "sessions/"+sid(1_000_000))
	started = time.Now()
	test_utils.MakeGetRequest(t, e.router, e.path("sessions/"+sid(99_000_000)), "Bearer "+e.owner, http.StatusNotFound)
	t.Logf("24h session that isn't there %d ms", time.Since(started).Milliseconds())

	// The same day for the weeks before.
	e.copyDays(t)
	report("7d", "overview", "range", "7d")
	report("7d pages", "pages", "range", "7d")
	report("7d filtered on a page", "overview", "range", "7d", "filterType", "page", "filterValue", "/p/1")
	report("30d", "overview", "range", "30d")
}

// storeBusyHour is n events of one hour: sessions of 20 events over 400 pages,
// 150 error groups and 80 addresses.
func (e *testEnv) storeBusyHour(t *testing.T, hour time.Time, n int) {
	random := rand.New(rand.NewPCG(uint64(hour.Unix()), 1))
	skewed := func(limit int) int { return int(float64(limit) * math.Pow(random.Float64(), 3)) }
	pick := func(values ...string) string { return values[skewed(len(values))] }
	items := make([]*logs_core.LogItem, 0, n)
	for session := 0; len(items) < n; session++ {
		id := sid(int(hour.Unix()/3600%24)*1_000_000 + session)
		start := hour.Add(time.Duration(random.Int64N(int64(50 * time.Minute))))
		browser, device := pick("Chrome", "Safari", "Edge", "Firefox"), pick("desktop", "mobile", "tablet")
		country, release := fmt.Sprintf("C%d", skewed(40)), fmt.Sprintf("2026.12.%d", skewed(6))
		for i := range 20 {
			at := start.Add(time.Duration(i) * 20 * time.Second)
			page := fmt.Sprintf("/p/%d", skewed(400))
			fields := map[string]any{"scope_name": logs_core.RUMScope, rum_core.FieldApp: e.app.ID.String(),
				rum_core.FieldSession: id, rum_core.FieldView: id[:16], rum_core.FieldPage: page,
				rum_core.FieldBrowser: browser, rum_core.FieldBrowserVersion: "143.0", rum_core.FieldOS: "Windows",
				rum_core.FieldDevice: device, rum_core.FieldCountry: country, rum_core.FieldRelease: release,
				rum_core.FieldServiceName: "Contoso shop"}
			item := &logs_core.LogItem{ID: uuid.New(), ProjectID: e.project.ID, Timestamp: at,
				Level: logs_core.LogLevelInfo, Fields: fields}
			ms := func(median float64) string {
				return fmt.Sprint(int(median * math.Exp(random.NormFloat64()/2)))
			}
			kind := []string{rum_core.EventView, rum_core.EventVitals, rum_core.EventRequest, rum_core.EventLeave}[i%4]
			if random.IntN(50) == 0 {
				kind = rum_core.EventError
				group := skewed(150)
				fields[rum_core.FieldErrorGroup] = fmt.Sprintf("group%d", group)
				fields[rum_core.FieldErrorName] = "TypeError"
				fields[rum_core.FieldErrorStack] = fmt.Sprintf(
					"at f%d (/static/app.js:1:%d)\nat g (/static/app.js:1:9)",
					group,
					group,
				)
				item.Message = fmt.Sprintf("Cannot read properties of undefined (reading 'field%d')", group)
			}
			switch kind {
			case rum_core.EventVitals:
				fields[rum_core.FieldLCP], fields[rum_core.FieldFCP] = ms(1800), ms(900)
				fields[rum_core.FieldINP], fields[rum_core.FieldTTFB] = ms(120), ms(300)
				fields[rum_core.FieldCLS] = fmt.Sprintf("%.4f", random.Float64()/8)
				fields[rum_core.FieldLCPElement] = "img.hero"
			case rum_core.EventRequest:
				fields[rum_core.FieldMethod] = "GET"
				fields[rum_core.FieldURL] = fmt.Sprintf("https://api.example.com/v1/items%d/:id", skewed(80))
				fields[rum_core.FieldStatus], fields[rum_core.FieldDurationMs] = pick(
					"200",
					"200",
					"404",
					"500",
				), ms(
					90,
				)
				item.TraceID = fmt.Sprintf("%016x%016x", random.Uint64(), random.Uint64())
			}
			fields["event_name"] = rum_core.EventNamePrefix + kind
			if item.Message == "" {
				item.Message = rum_core.EventNamePrefix + kind
			}
			items = append(items, item)
		}
	}
	for len(items) > 0 {
		batch := items[:min(20_000, len(items))]
		items = items[len(batch):]
		require.NoError(t, logs_core.GetRUMRepository().StoreLogsBatch(
			map[uuid.UUID][]*logs_core.LogItem{e.project.ID: batch}))
	}
	require.NoError(t, logs_core.GetRUMRepository().ForceFlush())
}

// copyDays makes the app 100 days old, with yesterday's hours on each of the
// 15 days before and a day merged from them on each of the 60.
func (e *testEnv) copyDays(t *testing.T) {
	db := storage.GetDb()
	newest := lastBuildableHour(e.now)
	require.NoError(
		t,
		db.Exec("UPDATE rum_apps SET created_at = ? WHERE id = ?", e.now.AddDate(0, 0, -100), e.app.ID).Error,
	)
	merged := newState()
	require.NoError(t, store{}.read(t.Context(), e.app.ID, granularityHour, allParts, newest.Add(-23*time.Hour),
		newest.Add(time.Hour), func(_ time.Time, st *state) { merged.merge(st) }))
	merged.truncate()
	require.NoError(
		t,
		db.Exec("DELETE FROM rum_summary_buckets WHERE project_id = ? AND (granularity = 'day' OR bucket <= ?)",
			e.project.ID, newest.Add(-24*time.Hour)).Error,
	)
	require.NoError(t, db.Exec("DELETE FROM rum_summaries WHERE app_id = ? AND (granularity = 'day' OR bucket <= ?)",
		e.app.ID, newest.Add(-24*time.Hour)).Error)
	for day := 1; day <= 15; day++ {
		shift := fmt.Sprintf("%d days", day)
		require.NoError(t, db.Exec(`INSERT INTO rum_summary_buckets SELECT project_id, granularity,
			bucket - CAST(? AS INTERVAL), built_at, complete, rows_read, bytes, duration_ms FROM rum_summary_buckets
			WHERE project_id = ? AND granularity = 'hour' AND bucket > ?`, shift, e.project.ID,
			newest.Add(-24*time.Hour)).Error)
		require.NoError(t, db.Exec(`INSERT INTO rum_summaries SELECT app_id, granularity, part,
			bucket - CAST(? AS INTERVAL), data FROM rum_summaries
			WHERE app_id = ? AND granularity = 'hour' AND bucket > ?`, shift, e.app.ID,
			newest.Add(-24*time.Hour)).Error)
	}
	for day := 1; day <= 60; day++ {
		bucket := &summaryBucket{ProjectID: e.project.ID, Granularity: granularityDay, BuiltAt: e.now, Complete: true,
			Bucket: e.now.Truncate(24*time.Hour).AddDate(0, 0, -day)}
		require.NoError(t, store{}.save(t.Context(), bucket, map[uuid.UUID]*state{e.app.ID: merged}))
		if day == 1 {
			t.Logf("a day's row: %d bytes", bucket.Bytes)
		}
	}
}
