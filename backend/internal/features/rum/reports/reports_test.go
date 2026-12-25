package rum_reports

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_models "obzly/internal/features/projects/models"
	projects_testing "obzly/internal/features/projects/testing"
	rum_apps "obzly/internal/features/rum/apps"
	rum_core "obzly/internal/features/rum/core"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testEnv is a project with one web app, 4 days old, at half past an hour.
type testEnv struct {
	router  *gin.Engine
	project *projects_models.Project
	owner   string
	app     *rum_core.App
	service *Service
	builder *Builder
	now     time.Time
}

func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	e := &testEnv{now: time.Now().UTC().Truncate(time.Hour).Add(30 * time.Minute)}
	now := func() time.Time { return e.now }
	e.service = &Service{store{}, logs_core.GetRUMRepository, rum_apps.GetApp, service.limits, newAnswerCache(), now}
	e.builder = &Builder{logs: logs_core.GetRUMRepository, projects: rum_apps.ProjectsWithApps,
		behind: func(context.Context) bool { return false }, log: slog.Default(), now: now}
	users_testing.CleanupPlans()
	e.router = projects_testing.CreateTestRouter(projects_controllers.GetProjectController(),
		projects_controllers.GetMembershipController(), &Controller{e.service})
	e.owner = users_testing.CreateTestUser(users_enums.UserRoleMember).Token
	e.project, _ = projects_testing.CreateTestProjectWithToken("RUM "+uuid.NewString()[:8], e.owner, e.router)
	e.app = e.addApp(t, "Contoso shop", 4*24*time.Hour)
	return e
}

func (e *testEnv) addApp(t testing.TB, name string, age time.Duration) *rum_core.App {
	t.Helper()
	app := &rum_core.App{ID: uuid.New(), ProjectID: e.project.ID, Name: name,
		PublicKey: rum_core.KeyPrefix + strings.ReplaceAll(uuid.NewString(), "-", ""), SampleRate: 100,
		AllowedOriginsRaw: "https://shop.example.com", DailyLimit: rum_core.DefaultDailyLimit, Enabled: true,
		CreatedAt: e.now.Add(-age), UpdatedAt: e.now}
	require.NoError(t, storage.GetDb().Create(app).Error)
	return app
}

// event is one stored event; fields as the receiver names them.
type event struct {
	at      time.Time
	kind    string
	sid     string
	page    string
	message string
	fields  map[string]string
}

func (e *testEnv) store(t testing.TB, app *rum_core.App, events ...event) {
	t.Helper()
	items := make([]*logs_core.LogItem, len(events))
	for i, ev := range events {
		fields := map[string]any{"scope_name": logs_core.RUMScope, "event_name": rum_core.EventNamePrefix + ev.kind,
			rum_core.FieldApp: app.ID.String(), rum_core.FieldSession: ev.sid, rum_core.FieldPage: ev.page,
			rum_core.FieldBrowser: "Chrome", rum_core.FieldBrowserVersion: "143.0.1", rum_core.FieldDevice: "desktop"}
		for name, value := range ev.fields {
			if value == "" {
				delete(fields, name)
			} else {
				fields[name] = value
			}
		}
		item := &logs_core.LogItem{ID: uuid.New(), ProjectID: app.ProjectID, Timestamp: ev.at,
			Level: logs_core.LogLevelInfo, Message: ev.message, Fields: fields}
		if ev.message == "" {
			item.Message = rum_core.EventNamePrefix + ev.kind
		}
		if id, ok := ev.fields["trace"]; ok {
			delete(fields, "trace")
			item.TraceID = id
		}
		items[i] = item
	}
	require.NoError(t, logs_core.GetRUMRepository().StoreLogsBatch(
		map[uuid.UUID][]*logs_core.LogItem{app.ProjectID: items}))
	require.NoError(t, logs_core.GetRUMRepository().ForceFlush())
	e.service.cache = newAnswerCache()
}

func (e *testEnv) build(t testing.TB) int {
	t.Helper()
	built := 0
	for {
		n, err := e.builder.BuildProject(t.Context(), e.project.ID)
		require.NoError(t, err)
		if n == 0 {
			break
		}
		built += n
	}
	e.service.cache = newAnswerCache()
	return built
}

func (e *testEnv) path(report string, params ...string) string {
	values := url.Values{"app": {e.app.ID.String()}}
	for i := 0; i < len(params); i += 2 {
		values.Set(params[i], params[i+1])
	}
	return "/api/v1/projects/" + e.project.ID.String() + "/rum/" + report + "?" + values.Encode()
}

func get[T any](t *testing.T, e *testEnv, report string, params ...string) *T {
	t.Helper()
	var response T
	test_utils.MakeGetRequestAndUnmarshal(t, e.router, e.path(report, params...), "Bearer "+e.owner,
		http.StatusOK, &response)
	return &response
}

func sid(n int) string { return fmt.Sprintf("%032x", n+1) }

func view(at time.Time, session int, page string) event {
	return event{at: at, kind: rum_core.EventView, sid: sid(session), page: page}
}

func failure(at time.Time, session int, page, group, message string) event {
	return event{at: at, kind: rum_core.EventError, sid: sid(session), page: page, message: message,
		fields: map[string]string{rum_core.FieldErrorName: "TypeError", rum_core.FieldErrorGroup: group,
			rum_core.FieldErrorStack: "at checkout (/static/app.js:1:200)"}}
}

func vitals(at time.Time, session int, page string, lcp, inp int, cls float64) event {
	return event{at: at, kind: rum_core.EventVitals, sid: sid(session), page: page, fields: map[string]string{
		rum_core.FieldLCP: fmt.Sprint(lcp), rum_core.FieldINP: fmt.Sprint(inp), rum_core.FieldCLS: fmt.Sprint(cls)}}
}

func call(at time.Time, session int, url, status string, ms int, trace string) event {
	fields := map[string]string{rum_core.FieldMethod: "GET", rum_core.FieldURL: url,
		rum_core.FieldStatus: status, rum_core.FieldDurationMs: fmt.Sprint(ms)}
	if trace != "" {
		fields["trace"] = trace
	}
	return event{at: at, kind: rum_core.EventRequest, sid: sid(session), page: "/", fields: fields}
}

// exact is what the synthetic visits add up to.
type exact struct {
	views, errors, requests, failed int64
	sessions, errorSessions         map[string]bool
	lcp                             []float64
}

// visits are random events of sessions over [from, to), and their exact numbers.
func visits(from, to time.Time, sessions int, seed uint64) ([]event, exact) {
	random := rand.New(rand.NewPCG(seed, 1))
	want := exact{sessions: map[string]bool{}, errorSessions: map[string]bool{}}
	var events []event
	for n := range sessions {
		session := int(seed)*1_000_000 + n
		at := from.Add(time.Duration(random.Int64N(int64(to.Sub(from)))))
		page := fmt.Sprintf("/products/%d", random.IntN(5))
		lcp := int(1500 * math.Exp(random.NormFloat64()/2))
		events = append(events, view(at, session, page), vitals(at, session, page, lcp, 120, 0.05),
			call(at, session, "https://api.example.com/cart", "200", 80, ""))
		want.views++
		want.requests++
		want.lcp = append(want.lcp, float64(lcp))
		want.sessions[sid(session)] = true
		if random.IntN(10) == 0 {
			events = append(events, failure(at, session, page, "abc123", "x is undefined"),
				call(at, session, "https://api.example.com/cart", "503", 900, ""))
			want.errors++
			want.requests++
			want.failed++
			want.errorSessions[sid(session)] = true
		}
	}
	return events, want
}

func (x *exact) p75() float64 {
	slices.Sort(x.lcp)
	return x.lcp[int(math.Ceil(0.75*float64(len(x.lcp))))-1]
}

func Test_Overview_OverRawAndSummaries_MatchesExactNumbers(t *testing.T) {
	e := newTestEnv(t)
	events, want := visits(e.now.Add(-23*time.Hour), e.now, 3000, 1)
	e.store(t, e.app, events...)

	check := func(name, reportRange string) *Overview {
		overview := get[Overview](t, e, "overview", "range", reportRange)
		assert.Equal(t, want.views, overview.Totals.Views, name)
		assert.Equal(t, want.requests, overview.Totals.Requests, name)
		assert.Equal(t, want.failed, overview.Totals.FailedRequests, name)
		assert.InEpsilon(t, len(want.sessions), overview.Totals.Sessions, 0.05, name)
		assert.InEpsilon(t, len(want.errorSessions), overview.Totals.ErrorSessions, 0.08, name)
		require.NotNil(t, overview.Vitals.LCP.P75, name)
		assert.InEpsilon(t, want.p75(), *overview.Vitals.LCP.P75, 0.03, name)
		good, poor := int64(0), int64(0)
		for _, lcp := range want.lcp {
			if lcp <= 2500 {
				good++
			} else if lcp > 4000 {
				poor++
			}
		}
		assert.Equal(t, Dist{overview.Vitals.LCP.P75, want.views, good, want.views - good - poor, poor},
			overview.Vitals.LCP, name)
		assert.InDelta(t, 0.05, *overview.Vitals.CLS.P75, 0.002, name)
		assert.Nil(t, overview.Vitals.FCP.P75, name)
		var views, errors int64
		for _, point := range overview.Series {
			views += point.Views
			errors += point.Errors
		}
		assert.Equal(t, want.views, views, name)
		assert.Equal(t, want.errors, errors, name)
		assert.False(t, overview.Partial, name)
		require.Len(t, overview.Pages, 5, name)
		require.Len(t, overview.Errors, 1, name)
		assert.Equal(t, want.errors, overview.Errors[0].Count, name)
		assert.Equal(t, []Share{{"Chrome", want.views}}, overview.Browsers, name)
		assert.Empty(t, overview.Countries, name)
		require.Len(t, overview.Requests, 1, name)
		assert.Equal(t, want.failed, overview.Requests[0].Failed, name)
		return overview
	}
	raw := check("raw", "24h")
	assert.Len(t, raw.Series, 24)
	assert.Equal(t, int64(3600), raw.BucketSeconds)
	assert.Nil(t, raw.Previous, "the day before isn't summarised yet")
	assert.Positive(t, e.build(t))
	assert.Equal(t, &Totals{}, check("summaries", "24h").Previous)
	week := check("week", "7d")
	assert.Len(t, week.Series, 168)
	month := check("month", "30d")
	assert.Equal(t, int64(86400), month.BucketSeconds)
}

func Test_Overview_AfterRawEventsExpire_KeepsItsNumbers(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	events, want := visits(hour, hour.Add(2*time.Hour), 200, 2)
	e.store(t, e.app, events...)
	e.build(t)
	before := get[Overview](t, e, "overview", "range", "7d")
	require.Equal(t, want.views, before.Totals.Views)

	require.NoError(t, logs_core.GetRUMRepository().DeleteLogsByProject(e.project.ID))
	assert.Zero(t, e.build(t), "built hours are never built again")
	assert.Equal(t, before, get[Overview](t, e, "overview", "range", "7d"))
	pages := get[PagesResponse](t, e, "pages", "range", "24h")
	assert.Len(t, pages.Pages, 5)
}

func Test_BuildProject_BeforeLateEventsCanHaveArrived_LeavesTheHourToRawReads(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-time.Hour)
	e.store(t, e.app, view(hour.Add(50*time.Minute), 1, "/"))
	e.build(t)
	built, err := e.builder.store.buckets(t.Context(), e.project.ID, granularityHour, hour, hour.Add(time.Hour))
	require.NoError(t, err)
	require.Empty(t, built, "an hour that closed 30 minutes ago can still get events")

	// Sent 59 minutes after it happened.
	e.store(t, e.app, view(hour.Add(51*time.Minute), 2, "/"))
	assert.Equal(t, int64(2), get[Overview](t, e, "overview", "range", "24h").Totals.Views)

	e.now = hour.Add(time.Hour + rum_core.MaxEventAge + settleTime + time.Minute)
	if newest := lastBuildableHour(e.now); newest.Before(hour) {
		e.now = e.now.Add(hour.Sub(newest))
	}
	e.build(t)
	built, err = e.builder.store.buckets(t.Context(), e.project.ID, granularityHour, hour, hour.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, built, 1)
	assert.Equal(t, int64(2), get[Overview](t, e, "overview", "range", "7d").Totals.Views)
}

func Test_BuildProject_WhileIngestIsBehind_WaitsWithTheNewestHours(t *testing.T) {
	e := newTestEnv(t)
	e.builder.behind = func(context.Context) bool { return true }
	e.build(t)
	from := e.now.Add(-maxBacklogWait).Truncate(time.Hour)
	built, err := e.builder.store.buckets(t.Context(), e.project.ID, granularityHour, from, e.now)
	require.NoError(t, err)
	assert.Empty(t, built)
	built, err = e.builder.store.buckets(t.Context(), e.project.ID, granularityHour, from.Add(-24*time.Hour), from)
	require.NoError(t, err)
	assert.NotEmpty(t, built)
}

func Test_Reports_WithMorePagesAndErrorsThanKept_CountTheRestAsOther(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	var events []event
	for n := range maxPages + 30 {
		page := fmt.Sprintf("/articles/%03d", n)
		events = append(events, view(hour.Add(time.Minute), n, page), view(hour.Add(2*time.Minute), n, page),
			failure(hour.Add(3*time.Minute), n, page, fmt.Sprintf("group%03d", n), "failed"))
		if n < maxPages {
			events = append(events, view(hour.Add(time.Minute), n, page),
				failure(hour.Add(4*time.Minute), n, page, fmt.Sprintf("group%03d", n), "failed"))
		}
	}
	e.store(t, e.app, events...)

	check := func(name string) {
		pages := get[PagesResponse](t, e, "pages", "range", "24h")
		require.Len(t, pages.Pages, maxPages, name)
		assert.Equal(t, PageRow{Page: "/articles/000", Views: 3, ErrorSessions: 1}, pages.Pages[0], name)
		require.NotNil(t, pages.Other, name)
		assert.Equal(t, int64(60), pages.Other.Views, name)
		assert.Equal(t, int64(30), pages.Other.ErrorSessions, name)
		assert.True(t, pages.Partial, name)
		listed := get[ErrorsResponse](t, e, "errors", "range", "24h")
		require.Len(t, listed.Errors, maxErrors, name)
		assert.Equal(t, int64(2), listed.Errors[0].Count, name)
		assert.True(t, listed.Partial, "%s: 30 groups are left out", name)
		assert.Equal(t, int64(2*maxErrors+30), get[Overview](t, e, "overview").seriesErrors(), name)
	}
	check("raw")
	e.build(t)
	check("summaries")

	// A page in "other" can't be told apart: its long view says it is partial.
	hidden := get[Overview](t, e, "overview", "range", "7d", "filterType", "page", "filterValue", "/articles/129")
	assert.True(t, hidden.Partial)
	assert.Len(t, hidden.Series, 167, "the hour it may have views in has no point")
	kept := get[Overview](t, e, "overview", "range", "7d", "filterType", "page", "filterValue", "/articles/001")
	assert.False(t, kept.Partial)
	assert.Equal(t, int64(3), kept.Totals.Views)
}

func (o *Overview) seriesErrors() (errors int64) {
	for _, point := range o.Series {
		errors += point.Errors
	}
	return errors
}

func Test_Reports_WithAFilter_ReadRawUpToADayAndLeaveListsOutBeyond(t *testing.T) {
	e := newTestEnv(t)
	at := e.now.Truncate(time.Hour).Add(-5 * time.Hour)
	inGermany := view(at, 1, "/de")
	inGermany.fields = map[string]string{rum_core.FieldCountry: "DE", rum_core.FieldRelease: "v2"}
	e.store(t, e.app, inGermany, view(at, 2, "/"), failure(at, 2, "/", "abc", "x is undefined"),
		vitals(at, 2, "/", 900, 50, 0))
	e.build(t)
	filter := []string{"filterType", "country", "filterValue", "DE"}

	day := get[Overview](t, e, "overview", append(filter, "range", "24h")...)
	assert.Equal(t, int64(1), day.Totals.Views)
	assert.Equal(t, int64(1), day.Totals.Sessions)
	assert.Equal(t, []Share{{"DE", 1}}, day.Countries)
	assert.Equal(t, []ReleaseRow{{Release: "v2", Views: 1}}, day.Releases)
	assert.NotNil(t, day.Errors)
	assert.Empty(t, day.Errors)
	assert.Len(t, get[PagesResponse](t, e, "pages", append(filter, "range", "24h")...).Pages, 1)

	for _, reportRange := range []string{"7d", "30d"} {
		long := get[Overview](t, e, "overview", append(filter, "range", reportRange)...)
		assert.Equal(t, int64(1), long.Totals.Views)
		assert.False(t, long.Partial)
		assert.Nil(t, long.Pages)
		assert.Nil(t, long.Errors)
		assert.Nil(t, long.Requests)
		assert.Nil(t, long.Browsers)
		assert.Nil(t, long.Devices)
		assert.Nil(t, long.Countries)
		assert.Nil(t, long.Releases)
		assert.Equal(t, PagesResponse{}, *get[PagesResponse](t, e, "pages", append(filter, "range", reportRange)...))
		assert.Nil(t, get[ErrorsResponse](t, e, "errors", append(filter, "range", reportRange)...).Errors)
	}

	page := get[PageDetail](t, e, "page", "page", "/", "range", "7d")
	assert.Equal(t, int64(1), page.Overview.Totals.Views)
	assert.Nil(t, page.Requests)
	assert.Nil(t, page.LCPParts)
	assert.Nil(t, page.LCPElement)
	assert.Equal(t, int64(0), get[PageDetail](t, e, "page", append(filter, "page", "/", "range", "24h")...).
		Overview.Totals.Views)
	test_utils.MakeGetRequest(t, e.router, e.path("page", append(filter, "page", "/", "range", "7d")...),
		"Bearer "+e.owner, http.StatusBadRequest)
}

func Test_Page_WithLCPParts_ShowsThemAndTheUsualElement(t *testing.T) {
	e := newTestEnv(t)
	at := e.now.Add(-20 * time.Minute)
	measured := func(session int, element string) event {
		ev := vitals(at, session, "/", 2000, 40, 0.01)
		ev.fields[rum_core.FieldLCPTTFB], ev.fields[rum_core.FieldLCPDelay] = "300", "100"
		ev.fields[rum_core.FieldLCPElement] = element
		return ev
	}
	e.store(t, e.app, measured(1, "img.hero"), measured(2, "img.hero"), measured(3, "h1"),
		call(at, 1, "https://api.example.com/a", "0", 70, strings.Repeat("ab", 16)),
		call(at.Add(time.Minute), 1, "https://api.example.com/a", "200", 60, strings.Repeat("cd", 16)))
	page := get[PageDetail](t, e, "page", "page", "/", "range", "1h")
	require.NotNil(t, page.LCPParts)
	assert.InDelta(t, 300, *page.LCPParts.TTFB, 6)
	assert.InDelta(t, 100, *page.LCPParts.Delay, 2)
	assert.Nil(t, page.LCPParts.Load, "not measured")
	assert.Equal(t, "img.hero", *page.LCPElement)
	require.Len(t, page.Requests, 1)
	assert.Equal(t, int64(1), page.Requests[0].Failed)
	assert.Equal(t, strings.Repeat("ab", 16), *page.Requests[0].TraceID, "the failed call's, though older")
	assert.Equal(t, at.Truncate(time.Millisecond), *page.Requests[0].TraceAt)
	assert.Len(t, page.Overview.Series, 60)
	assert.NotNil(t, page.Overview.Previous)
}

// Whatever a stranger's browser sent comes back as text and changes nothing else.
func Test_Reports_WithHostileValues_TreatThemAsText(t *testing.T) {
	e := newTestEnv(t)
	at := e.now.Truncate(time.Hour).Add(-4 * time.Hour)
	hostile := []string{
		`/' OR '1'='1`, `/"); DROP TABLE logs; --`, `/{{promoted:service_name}}`, `/<script>alert(1)</script>&x`,
		`/%_\\u0027\\`, `/$1 ? :name`, "/\u202egnp.exe", "/日本語", "/" + strings.Repeat("語", 511),
	}
	events := []event{view(at, 100, "/plain")}
	for n, page := range hostile {
		ev := view(at, n, page)
		ev.fields = map[string]string{rum_core.FieldRelease: page}
		broken := failure(at, n, page, fmt.Sprintf("hostile%d", n), page)
		broken.fields[rum_core.FieldRelease] = page
		events = append(events, ev, broken)
	}
	e.store(t, e.app, events...)
	check := func(ranges ...string) {
		for _, reportRange := range ranges {
			for _, page := range hostile {
				for _, filterType := range []string{"page", "release"} {
					overview := get[Overview](t, e, "overview", "range", reportRange, "filterType", filterType,
						"filterValue", page)
					assert.Equal(t, int64(1), overview.Totals.Views, "%s %s %q", reportRange, filterType, page)
				}
				assert.Equal(t, int64(1), get[PageDetail](t, e, "page", "range", reportRange, "page", page).
					Overview.Totals.Views, page)
			}
			assert.Len(t, get[PagesResponse](t, e, "pages", "range", reportRange).Pages, len(hostile)+1)
		}
	}
	check("24h")
	e.build(t)
	check("24h", "7d")

	for n, page := range hostile {
		detail := get[ErrorDetail](t, e, fmt.Sprintf("errors/hostile%d", n))
		assert.Equal(t, page, detail.Error.Message)
		assert.Equal(t, []Count{{page, 1}}, detail.Releases)
		sessions := get[SessionsResponse](t, e, "sessions", "filterType", "page", "filterValue", page)
		require.Len(t, sessions.Sessions, 1)
		assert.Equal(t, page, *sessions.Sessions[0].Release)
	}
	for _, params := range [][]string{
		{"filterType", "page"}, {"filterValue", "/"}, {"filterType", "message", "filterValue", "x"},
		{"filterType", "page", "filterValue", "a\x00b"}, {"filterType", "page", "filterValue", "\xff"},
		{"filterType", "page", "filterValue", strings.Repeat("a", 513)}, {"range", "90d"}, {"app", "' OR 1=1"},
	} {
		test_utils.MakeGetRequest(t, e.router, e.path("overview", params...), "Bearer "+e.owner, http.StatusBadRequest)
	}
	for _, cursor := range []string{"x", formatCursor(1, "' OR '1'='1"), "MTI"} {
		test_utils.MakeGetRequest(t, e.router, e.path("sessions", "cursor", cursor), "Bearer "+e.owner,
			http.StatusBadRequest)
	}
	test_utils.MakeGetRequest(t, e.router, e.path("sessions/'%20OR%201=1"), "Bearer "+e.owner, http.StatusBadRequest)
	test_utils.MakeGetRequest(t, e.router, e.path("errors/%27%20OR%201=1"), "Bearer "+e.owner, http.StatusNotFound)
}

func Test_Reports_ByReader_NeedAccessAndAnAppOfTheProject(t *testing.T) {
	e, other := newTestEnv(t), newTestEnv(t)
	e.store(t, e.app, view(e.now.Add(-time.Minute), 1, "/"))
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	projects_testing.AddMemberToProject(e.project, member, users_enums.ProjectRoleMember, e.owner, e.router)
	reports := []string{"overview", "pages", "page", "errors", "errors/abc", "sessions", "sessions/" + sid(1)}
	for _, report := range reports {
		path := e.path(report, "page", "/")
		test_utils.MakeGetRequest(t, e.router, path, "Bearer "+other.owner, http.StatusForbidden)
		test_utils.MakeGetRequest(t, e.router, path, "", http.StatusUnauthorized)
		// The app of a project the reader can't open, asked for through one they can.
		test_utils.MakeGetRequest(t, other.router, other.path(report, "page", "/", "app", e.app.ID.String()),
			"Bearer "+other.owner, http.StatusNotFound)
	}
	for _, report := range []string{"overview", "pages", "page", "errors", "sessions", "sessions/" + sid(1)} {
		test_utils.MakeGetRequest(t, e.router, e.path(report, "page", "/"), "Bearer "+member.Token, http.StatusOK)
	}
}

func Test_Reports_OfAnotherAppInTheProject_AreKeptApart(t *testing.T) {
	e := newTestEnv(t)
	second := e.addApp(t, "Fabrikam blog", 4*24*time.Hour)
	at := e.now.Truncate(time.Hour).Add(-4 * time.Hour)
	e.store(t, e.app, view(at, 1, "/"))
	// Naming the first app in a field doesn't make it the first app's event.
	e.store(t, second, view(at, 2, "/"), view(at, 2, "/"+e.app.ID.String()))
	for _, stage := range []string{"raw", "summaries"} {
		assert.Equal(t, int64(1), get[Overview](t, e, "overview").Totals.Views, stage)
		assert.Equal(t, int64(2), get[Overview](t, e, "overview", "app", second.ID.String()).Totals.Views, stage)
		assert.Len(t, get[SessionsResponse](t, e, "sessions").Sessions, 1, stage)
		e.build(t)
	}
}

func Test_Reports_OfAnAppWithoutEvents_AreEmptyNotFailing(t *testing.T) {
	e := newTestEnv(t)
	for _, reportRange := range []string{"1h", "24h", "7d", "30d"} {
		overview := get[Overview](t, e, "overview", "range", reportRange)
		assert.Equal(t, Totals{}, overview.Totals)
		assert.Equal(t, Vitals{}, overview.Vitals, "not measured, so no percentile")
		for _, point := range overview.Series {
			assert.Nil(t, point.LCP)
		}
		assert.NotNil(t, overview.Pages)
		assert.Empty(t, overview.Pages)
	}
	pages := get[PagesResponse](t, e, "pages")
	assert.Equal(t, PagesResponse{Pages: []PageRow{}}, *pages)
	assert.Equal(t, []ErrorRow{}, get[ErrorsResponse](t, e, "errors").Errors)
	sessions := get[SessionsResponse](t, e, "sessions")
	assert.Equal(t, []SessionRow{}, sessions.Sessions)
	assert.Nil(t, sessions.NextCursor)
	test_utils.MakeGetRequest(t, e.router, e.path("sessions/"+sid(1)), "Bearer "+e.owner, http.StatusNotFound)
	test_utils.MakeGetRequest(t, e.router, e.path("errors/abc"), "Bearer "+e.owner, http.StatusNotFound)
	test_utils.MakeGetRequest(t, e.router, e.path("errors/abc", "range", "30d"), "Bearer "+e.owner, http.StatusNotFound)
}

func Test_Overview_WithOldHoursNeverSummarised_SaysItIsPartial(t *testing.T) {
	e := newTestEnv(t)
	overview := get[Overview](t, e, "overview", "range", "7d")
	assert.True(t, overview.Partial)
	assert.Nil(t, overview.Previous)
	assert.Len(t, overview.Series, 168-73, "hours nobody knows about have no point")
	assert.True(t, get[PagesResponse](t, e, "pages", "range", "7d").Partial)
	assert.True(t, get[ErrorsResponse](t, e, "errors", "range", "7d").Partial)
	assert.False(t, get[ErrorsResponse](t, e, "errors", "range", "24h").Partial)
}

// Each hour's list is short, so only adding them up goes over the limit.
func Test_Errors_WithMoreGroupsThanListedOverSeveralHours_SaysItIsPartial(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	var events []event
	for n := range maxErrors + 1 {
		at := hour.Add(time.Duration(n%2) * time.Hour)
		events = append(events, failure(at, n, "/", fmt.Sprintf("group%03d", n), "failed"))
	}
	e.store(t, e.app, events[1:]...)
	e.build(t)
	assert.False(t, get[ErrorsResponse](t, e, "errors").Partial, "all 100 are listed")

	e = newTestEnv(t)
	e.store(t, e.app, events...)
	e.build(t)
	listed := get[ErrorsResponse](t, e, "errors")
	assert.Len(t, listed.Errors, maxErrors)
	assert.True(t, listed.Partial)
}

func Test_Errors_FirstSeenDaysAgo_AreNotNew(t *testing.T) {
	e := newTestEnv(t)
	first := e.now.Add(-3 * 24 * time.Hour).Truncate(time.Millisecond)
	e.store(t, e.app, failure(first, 1, "/", "old", "x is undefined"),
		failure(e.now.Add(-time.Minute), 1, "/", "old", "x is undefined"),
		failure(e.now.Add(-2*time.Minute), 2, "/", "new", "y is undefined"))
	e.build(t)
	for _, reportRange := range []string{"1h", "24h", "7d"} {
		rows := map[string]ErrorRow{}
		for _, row := range get[ErrorsResponse](t, e, "errors", "range", reportRange).Errors {
			rows[row.Group] = row
		}
		require.Len(t, rows, 2)
		assert.Equal(t, first, *rows["old"].FirstSeen)
		assert.False(t, rows["old"].IsNew)
		assert.True(t, rows["new"].IsNew)
	}
	detail := get[ErrorDetail](t, e, "errors/old", "range", "7d")
	assert.Equal(t, int64(2), detail.Error.Count)
	assert.Equal(t, "at checkout (/static/app.js:1:200)", *detail.Stack)
	assert.Equal(t, []Count{{"Chrome", 1}}, detail.Browsers, "samples are of the newest day it was seen on")
	require.Len(t, detail.Sessions, 1)
	assert.Equal(t, "Chrome 143", detail.Sessions[0].Browser)
}

func Test_NoteErrors_PastTheLimit_ForgetsTheOldestGroups(t *testing.T) {
	e := newTestEnv(t)
	note := func(prefix string, count int, at time.Time) {
		st := newState()
		for n := range count {
			st.errors[fmt.Sprintf("%s%d", prefix, n)] = &errorGroup{FirstMs: at.UnixMilli(), LastMs: at.UnixMilli()}
		}
		require.NoError(t, store{}.noteErrors(t.Context(), e.project.ID, map[uuid.UUID]*state{e.app.ID: st},
			e.now.Add(-90*24*time.Hour)))
	}
	note("old", 10, e.now.Add(-48*time.Hour))
	note("flood", maxErrorGroups, e.now)
	var groups int64
	require.NoError(t, storage.GetDb().Model(&errorSeen{}).Where("app_id = ?", e.app.ID).Count(&groups).Error)
	assert.Equal(t, int64(maxErrorGroups), groups)
	seen, err := store{}.firstSeen(t.Context(), e.app.ID, []string{"old1", "flood1"})
	require.NoError(t, err)
	assert.Len(t, seen, 1)
}

func Test_Sessions_WithACursor_ListEachOnceNewestFirst(t *testing.T) {
	e := newTestEnv(t)
	start := e.now.Add(-3 * time.Hour)
	var events []event
	for n := range 7 {
		// Two at the same time, so the cursor needs the id too.
		at := start.Add(time.Duration(n/2) * time.Minute)
		events = append(events, view(at, n, "/"), view(at.Add(30*time.Second), n, "/next"))
	}
	events = append(events, failure(start, 0, "/", "abc", "x is undefined"))
	e.store(t, e.app, events...)
	var listed []SessionRow
	params := []string{"limit", "3", "range", "30d"}
	for {
		page := get[SessionsResponse](t, e, "sessions", params...)
		assert.Equal(t, e.now.Add(-24*time.Hour), page.From, "raw events: the last 24 hours only")
		listed = append(listed, page.Sessions...)
		if page.NextCursor == nil {
			break
		}
		params = append(params[:4:4], "cursor", *page.NextCursor)
	}
	require.Len(t, listed, 7)
	for i, session := range listed {
		assert.Equal(t, sid(6-i), session.ID)
		assert.Equal(t, int64(30_000), session.DurationMs)
		assert.Equal(t, int64(2), session.Views)
	}
	assert.Equal(t, int64(1), listed[6].Errors)
	assert.Nil(t, listed[0].Country)
	filtered := get[SessionsResponse](t, e, "sessions", "filterType", "page", "filterValue", "/next", "limit", "1")
	assert.Equal(t, int64(2), filtered.Sessions[0].Views, "the whole session, not only that page")
}

func Test_Session_WithManyEvents_ListsTheFirst500InOrder(t *testing.T) {
	e := newTestEnv(t)
	start := e.now.Add(-30 * time.Hour).Truncate(time.Millisecond)
	events := []event{view(start, 1, "/"), vitals(start.Add(time.Second), 1, "/", 1800, 40, 0.01),
		failure(start.Add(2*time.Second), 1, "/", "abc", "x is undefined"),
		call(start.Add(3*time.Second), 1, "https://api.example.com/a", "0", 70, strings.Repeat("ab", 16)),
		view(start, 2, "/")}
	for n := range maxSessionEvents {
		events = append(events, view(start.Add(time.Minute+time.Duration(n)*time.Second), 1, "/more"))
	}
	e.store(t, e.app, events...)
	detail := get[SessionDetail](t, e, "sessions/"+sid(1), "range", "7d")
	assert.True(t, detail.Truncated)
	require.Len(t, detail.Events, maxSessionEvents)
	assert.Equal(t, int64(maxSessionEvents+1), detail.Session.Views)
	assert.Equal(t, SessionEvent{At: start, Type: "view", Page: "/"}, detail.Events[0])
	assert.Equal(t, int64(1800), *detail.Events[1].LCP)
	assert.Equal(t, "x is undefined", *detail.Events[2].Message)
	assert.Equal(t, int64(0), *detail.Events[3].Status, "a call without an answer")
	assert.Equal(t, strings.Repeat("ab", 16), *detail.Events[3].TraceID)
	// Outside the range asked for.
	test_utils.MakeGetRequest(t, e.router, e.path("sessions/"+sid(1), "range", "24h"), "Bearer "+e.owner,
		http.StatusNotFound)
}

func Test_Session_ThatDoesNotExist_IsLookedForOnlyWhereItCouldBe(t *testing.T) {
	e := newTestEnv(t)
	e.app.CreatedAt = e.now.Add(-30 * time.Hour)
	require.NoError(t, storage.GetDb().Save(e.app).Error)
	repository := &fakeReads{}
	e.service.logs = func() logs_core.LogRepository { return repository }
	test_utils.MakeGetRequest(t, e.router, e.path("sessions/"+sid(1), "range", "7d"), "Bearer "+e.owner,
		http.StatusNotFound)
	assert.Equal(t, 2, repository.reads, "the app is 30 hours old")
}

func Test_Session_WhenTheSearchTakesTooLong_SaysHowFarItGot(t *testing.T) {
	e := newTestEnv(t)
	repository := &fakeReads{}
	repository.read = func(request *logs_core.ScopedSQLRequestDTO) error {
		assert.LessOrEqual(t, time.Until(request.Deadline), sessionSearchTime, "all days share one time limit")
		if repository.reads == 3 {
			return fmt.Errorf("query execution failed: %w", context.DeadlineExceeded)
		}
		return nil
	}
	e.service.logs = func() logs_core.LogRepository { return repository }
	response := test_utils.MakeGetRequest(t, e.router, e.path("sessions/"+sid(1), "range", "7d"), "Bearer "+e.owner,
		http.StatusRequestTimeout)
	searched := e.now.Truncate(time.Hour).Add(time.Hour - 48*time.Hour).Format("2006-01-02 15:04")
	assert.Contains(t, string(response.Body), "Not found since "+searched+" UTC")
	assert.Equal(t, 3, repository.reads)
}

// fakeReads finds nothing; read, when set, sees each request first.
type fakeReads struct {
	logs_core.LogRepository
	reads int
	read  func(request *logs_core.ScopedSQLRequestDTO) error
}

func (r *fakeReads) ExecuteScopedSQL(
	_ uuid.UUID, request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	r.reads++
	if r.read != nil {
		if err := r.read(request); err != nil {
			return nil, err
		}
	}
	results := make([]*logs_core.SQLQueryResponseDTO, len(request.Statements))
	for i := range results {
		results[i] = &logs_core.SQLQueryResponseDTO{}
	}
	return results, nil
}

func Test_Reports_WhoseReaderLeft_StopReading(t *testing.T) {
	e := newTestEnv(t)
	for _, report := range []func(ctx context.Context) error{
		func(ctx context.Context) error {
			_, err := e.service.Overview(ctx, e.project.ID, uuid.New(), Query{AppID: e.app.ID, Range: "24h"})
			return err
		},
		func(ctx context.Context) error {
			_, err := e.service.Sessions(ctx, e.project.ID, uuid.New(), Query{AppID: e.app.ID, Range: "24h"}, "", 0)
			return err
		},
	} {
		ctx, leave := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		repository := &fakeReads{read: func(request *logs_core.ScopedSQLRequestDTO) error {
			leave()
			select {
			case <-request.Context.Done():
				close(stopped)
			case <-time.After(10 * time.Second):
			}
			return errors.New("INTERRUPT Error: Interrupted!")
		}}
		e.service.logs = func() logs_core.LogRepository { return repository }
		assert.ErrorIs(t, report(ctx), context.Canceled)
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatal("the read went on without its reader")
		}
	}
}

func Test_AnswerCache_WhenTheCallerComputingLeaves_WorksItOutOnceForThoseWaiting(t *testing.T) {
	cache := newAnswerCache()
	first, leave := context.WithCancel(t.Context())
	started := make(chan struct{})
	go func() {
		_, _ = cache.do(first, "key", func() (any, error) {
			close(started)
			<-first.Done()
			// Time for the others to join.
			time.Sleep(100 * time.Millisecond)
			return nil, first.Err()
		})
	}()
	<-started
	var computed atomic.Int64
	var waiting sync.WaitGroup
	for range 5 {
		waiting.Go(func() {
			value, err := cache.do(t.Context(), "key", func() (any, error) {
				computed.Add(1)
				return "answer", nil
			})
			assert.NoError(t, err)
			assert.Equal(t, "answer", value)
		})
	}
	leave()
	waiting.Wait()
	assert.Equal(t, int64(1), computed.Load())
}

func Test_DeleteApp_WithSummaries_RemovesThem(t *testing.T) {
	e := newTestEnv(t)
	e.store(t, e.app, failure(e.now.Add(-6*time.Hour), 1, "/", "abc", "x is undefined"))
	e.build(t)
	require.NoError(t, storage.GetDb().Delete(e.app).Error)
	for _, model := range []any{&summary{}, &errorSeen{}} {
		var left int64
		require.NoError(t, storage.GetDb().Model(model).Where("app_id = ?", e.app.ID).Count(&left).Error)
		assert.Zero(t, left)
	}
	test_utils.MakeGetRequest(t, e.router, e.path("overview"), "Bearer "+e.owner, http.StatusNotFound)
}

func Test_BuildProject_PastRetention_DropsOldSummaries(t *testing.T) {
	e := newTestEnv(t)
	old := e.now.AddDate(0, 0, -91).Truncate(24 * time.Hour)
	kept := e.now.AddDate(0, 0, -80).Truncate(24 * time.Hour)
	for _, day := range []time.Time{old, kept} {
		st := newState()
		st.dim(dimAll).add(dimAll, "", &cell{views: 1, sessions: newCounter(totalPrecision),
			errorSessions: newCounter(totalPrecision)})
		require.NoError(t, store{}.save(t.Context(), &summaryBucket{
			ProjectID:   e.project.ID,
			Granularity: granularityDay,
			Bucket:      day,
			BuiltAt:     e.now,
			Complete:    true,
		}, map[uuid.UUID]*state{e.app.ID: st}))
	}
	e.build(t)
	days, err := store{}.buckets(t.Context(), e.project.ID, granularityDay, old, kept.Add(24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, map[time.Time]bool{kept: true}, days)
	var rows int64
	require.NoError(t, storage.GetDb().Model(&summary{}).Where("app_id = ? AND bucket <= ?", e.app.ID, kept).
		Count(&rows).Error)
	assert.Equal(t, int64(1), rows)
}

func testGet(t *testing.T, e *testEnv, report string, params ...string) []byte {
	t.Helper()
	return test_utils.MakeGetRequest(t, e.router, e.path(report, params...), "Bearer "+e.owner, http.StatusOK).Body
}

// shortReads fails reads longer than limit as DuckDB does out of memory.
type shortReads struct {
	logs_core.LogRepository
	limit time.Duration
	reads int
}

func (r *shortReads) ExecuteScopedSQL(
	projectID uuid.UUID, request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	r.reads++
	if request.To.Sub(request.From) > r.limit {
		return nil, errors.New("Out of Memory Error: failed to allocate data")
	}
	return r.LogRepository.ExecuteScopedSQL(projectID, request)
}

func Test_BuildHour_TooLargeForItsMemory_ReadsItInPartsOnceEach(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	events, want := visits(hour, hour.Add(time.Hour), 300, 3)
	e.store(t, e.app, events...)
	apps, err := store{}.apps(t.Context(), e.project.ID)
	require.NoError(t, err)

	repository := &shortReads{LogRepository: logs_core.GetRUMRepository(), limit: 20 * time.Minute}
	e.builder.logs = func() logs_core.LogRepository { return repository }
	require.NoError(t, e.builder.buildHour(t.Context(), e.project.ID, apps, hour, e.now.AddDate(0, 0, -90)))
	assert.Equal(t, 7, repository.reads, "an hour, two halves and four quarters")
	overview := get[Overview](t, e, "overview")
	assert.Equal(t, want.views, overview.Totals.Views)
	assert.Equal(t, want.requests, overview.Totals.Requests)
	assert.InEpsilon(t, want.p75(), *overview.Vitals.LCP.P75, 0.03)

	repository.limit = time.Minute
	assert.Error(t, e.builder.buildHour(t.Context(), e.project.ID, apps, hour.Add(-time.Hour), e.now),
		"it gives up rather than reading ever smaller parts")
	built, err := store{}.buckets(t.Context(), e.project.ID, granularityHour, hour.Add(-time.Hour), hour)
	require.NoError(t, err)
	assert.Empty(t, built, "a failed hour is tried again")
}

func Test_Save_OfABucketAlreadyThere_ChangesNothing(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	for _, views := range []int64{5, 9} {
		st := newState()
		st.dim(dimAll).add(dimAll, "", &cell{views: views, sessions: newCounter(totalPrecision),
			errorSessions: newCounter(totalPrecision)})
		require.NoError(t, store{}.save(t.Context(), &summaryBucket{
			ProjectID:   e.project.ID,
			Granularity: granularityHour,
			Bucket:      hour,
			BuiltAt:     e.now,
			Complete:    true,
		}, map[uuid.UUID]*state{e.app.ID: st}))
	}
	assert.Equal(t, int64(5), get[Overview](t, e, "overview").Totals.Views)
}

func Test_BuildAll_WithSeveralProjects_BuildsEach(t *testing.T) {
	e := newTestEnv(t)
	others := []*testEnv{newTestEnv(t), newTestEnv(t)}
	e.builder.projects = func(context.Context) ([]uuid.UUID, error) {
		return []uuid.UUID{e.project.ID, others[0].project.ID, others[1].project.ID}, nil
	}
	require.NoError(t, e.builder.BuildAll(t.Context()))
	for _, project := range append(others, e) {
		built, err := store{}.buckets(t.Context(), project.project.ID, granularityHour, e.now.AddDate(0, 0, -5), e.now)
		require.NoError(t, err)
		assert.Len(t, built, hoursPerPass, "the rest waits for the next pass")
	}
}

// failingHours fails every read that starts in one of hours.
type failingHours struct {
	logs_core.LogRepository
	hours map[time.Time]bool
}

func (r *failingHours) ExecuteScopedSQL(
	projectID uuid.UUID, request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	if r.hours[request.From.Truncate(time.Hour)] {
		return nil, errors.New("segment is unreadable")
	}
	return r.LogRepository.ExecuteScopedSQL(projectID, request)
}

// Two hours that always failed used up every pass's failures, so the older
// ones behind them were never built and expired.
func Test_BuildProject_WithHoursThatAlwaysFail_StillBuildsTheOthers(t *testing.T) {
	e := newTestEnv(t)
	newest := lastBuildableHour(e.now)
	broken := &failingHours{logs_core.GetRUMRepository(), map[time.Time]bool{newest: true, newest.Add(-time.Hour): true}}
	e.builder.logs = func() logs_core.LogRepository { return broken }
	first := startOf([]rum_core.App{*e.app})
	hours := int(newest.Sub(first)/time.Hour) + 1

	_, err := e.builder.BuildProject(t.Context(), e.project.ID)
	require.Error(t, err)
	for range hours/hoursPerPass + 1 {
		_, _ = e.builder.BuildProject(t.Context(), e.project.ID)
	}
	built, err := store{}.buckets(t.Context(), e.project.ID, granularityHour, first, newest.Add(time.Hour))
	require.NoError(t, err)
	assert.Len(t, built, hours-2)

	broken.hours = nil
	require.Equal(t, 2, e.build(t), "they are still tried")
	assert.Empty(t, e.builder.failures)
}

// trim deletes the project's oldest events down to rows, as the cleanup does
// for a project over its quota.
func (e *testEnv) trim(t testing.TB, rows int64) {
	t.Helper()
	deleted, err := logs_core.GetRUMRepository().EnforceQuotas(e.project.ID, rows, 0,
		func(spans []logs_core.TimeSpan) error { return NoteLost(t.Context(), e.project.ID, spans) })
	require.NoError(t, err)
	require.Positive(t, deleted)
	e.service.cache = newAnswerCache()
}

func Test_Reports_OfHoursAQuotaTrimmedBeforeTheirSummary_SayTheyArePartial(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	e.store(t, e.app, view(hour.Add(time.Minute), 1, "/"))
	e.store(t, e.app, view(hour.Add(time.Hour), 2, "/"))
	assert.False(t, get[PagesResponse](t, e, "pages").Partial)
	e.trim(t, 1)

	check := func(when string) {
		t.Helper()
		overview := get[Overview](t, e, "overview")
		assert.True(t, overview.Partial, when)
		assert.Equal(t, int64(1), overview.Totals.Views, when)
		assert.Len(t, overview.Series, 23, "%s: the emptied hour isn't shown as one without visitors", when)
		assert.True(t, get[Overview](t, e, "overview", "filterType", dimBrowser, "filterValue", "Chrome").Partial, when)
	}
	check("read raw")
	e.build(t)
	check("summarised")
	built, err := store{}.buckets(t.Context(), e.project.ID, granularityHour, hour, hour.Add(2*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, map[time.Time]bool{hour: false, hour.Add(time.Hour): true}, built)
}

// What was left of the hour is in its summary: reading it raw too would count
// it twice.
func Test_Overview_OfAnHourAQuotaTrimmedInPart_CountsTheRestOnce(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	e.store(t, e.app, view(hour.Add(time.Minute), 1, "/"))
	e.store(t, e.app, view(hour.Add(30*time.Minute), 2, "/"))
	e.trim(t, 1)
	e.build(t)

	overview := get[Overview](t, e, "overview")
	assert.True(t, overview.Partial)
	assert.Equal(t, int64(1), overview.Totals.Views)
	assert.Len(t, overview.Series, 24, "the hour still shows what is left")
}

func Test_Overview_OfSummarisedHoursAQuotaTrimmedLater_StaysComplete(t *testing.T) {
	e := newTestEnv(t)
	hour := e.now.Truncate(time.Hour).Add(-6 * time.Hour)
	e.store(t, e.app, view(hour, 1, "/"))
	e.store(t, e.app, view(hour.Add(time.Hour), 2, "/"))
	e.build(t)
	e.trim(t, 1)

	overview := get[Overview](t, e, "overview")
	assert.False(t, overview.Partial)
	assert.Equal(t, int64(2), overview.Totals.Views)
}

func Test_Overview_OfTheLastHour_AfterAQuotaTrimmedIt_IsPartial(t *testing.T) {
	e := newTestEnv(t)
	e.store(t, e.app, view(e.now.Add(-20*time.Minute), 1, "/"))
	e.store(t, e.app, view(e.now.Add(-10*time.Minute), 2, "/"))
	before := get[Overview](t, e, "overview", "range", "1h")
	assert.False(t, before.Partial)
	assert.NotNil(t, before.Previous)
	e.trim(t, 1)

	overview := get[Overview](t, e, "overview", "range", "1h")
	assert.True(t, overview.Partial)
	assert.Equal(t, int64(1), overview.Totals.Views)

	e.now = e.now.Add(time.Hour)
	e.service.cache = newAnswerCache()
	assert.Nil(t, get[Overview](t, e, "overview", "range", "1h").Previous, "nothing to compare with")
}

func Test_BuildDays_WithAnIncompleteHour_AreIncompleteAndCountedOnce(t *testing.T) {
	e := newTestEnv(t)
	day := e.now.Truncate(24*time.Hour).AddDate(0, 0, -2)
	e.store(t, e.app, view(day.Add(5*time.Hour), 1, "/"))
	e.store(t, e.app, view(day.Add(6*time.Hour), 2, "/"))
	e.trim(t, 1)
	e.build(t)

	days, err := store{}.buckets(t.Context(), e.project.ID, granularityDay, day.AddDate(0, 0, -1), day.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, map[time.Time]bool{day.AddDate(0, 0, -1): true, day: false}, days)
	overview := get[Overview](t, e, "overview", "range", "30d")
	assert.True(t, overview.Partial)
	assert.Equal(t, int64(1), overview.Totals.Views)
}
