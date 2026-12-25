package rum_receiving

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"obzly/internal/cache"
	"obzly/internal/features/ingestrelay"
	"obzly/internal/features/orgplan"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	"obzly/internal/telemetry"
	"obzly/internal/util/uploadslots"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fiftyEvents() string {
	events := make([]string, rum_core.MaxEvents)
	for i := range events {
		events[i] = validEvent
	}
	return request(events...)
}

func results(result string) float64 {
	return testutil.ToFloat64(telemetry.RUMRequests.WithLabelValues(result))
}

func Test_Receive_OneAddress_GetsOnlyItsShareOfTheDay(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.DailyLimit = 2000 })
	before := results("address_limit")
	for range 4 {
		require.Equal(t, http.StatusNoContent, f.send(sent{body: fiftyEvents()}).Code)
	}

	refused := f.send(sent{body: fiftyEvents()})
	require.Equal(t, http.StatusTooManyRequests, refused.Code, "10% of the day's events are used")
	assert.InDelta(t, 1, results("address_limit")-before, 0)
	seconds, err := strconv.Atoi(refused.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.InDelta(t, 432, seconds, 2, "200 events come back in 24 hours")
	assert.Equal(t, http.StatusNoContent, f.send(sent{body: fiftyEvents(), ip: "198.51.100.7"}).Code)
}

func Test_Receive_OneAddress_GetsAtMostHalfTheEventRate(t *testing.T) {
	f := newFixture(t, nil)
	accepted := 0
	for range 2 * rum_core.AppEventsBurst / rum_core.MaxEvents {
		if f.send(sent{body: fiftyEvents()}).Code == http.StatusNoContent {
			accepted += rum_core.MaxEvents
		}
	}
	assert.GreaterOrEqual(t, accepted, rum_core.AddressEventsBurst)
	assert.Less(t, accepted, rum_core.AppEventsBurst)
	assert.Equal(t, http.StatusNoContent, f.send(sent{body: fiftyEvents(), ip: "198.51.100.7"}).Code)
}

func Test_Receive_WithRateLimitsOff_AnAddressHasNoShare(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled, app.DailyLimit = false, 1000 })
	for range 2 * rum_core.AddressEventsBurst / rum_core.MaxEvents {
		require.Equal(t, http.StatusNoContent, f.send(sent{body: fiftyEvents()}).Code)
	}
}

// The control plane knows the visitor's address and charges it, so it has to
// learn how many events were taken. Nobody else is told.
func Test_Receive_Relayed_ReportsItsEventsInsteadOfChargingTheNetwork(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.DailyLimit = 2000 })
	cp := newControlPlane(t, f)
	relayed := func(body string) *httptest.ResponseRecorder {
		return f.send(sent{body: body, headers: map[string]string{
			ingestrelay.Header: cp.token(t, ingestrelay.TokenUseRUM, nil),
		}})
	}
	for range 6 {
		response := relayed(fiftyEvents())
		require.Equal(t, http.StatusNoContent, response.Code)
		assert.Equal(t, "50", response.Header().Get(ingestrelay.RUMEventsHeader))
	}
	assert.Empty(t, relayed("junk").Header().Get(ingestrelay.RUMEventsHeader))
	assert.NotContains(t, f.post(validEvent).Header(), ingestrelay.RUMEventsHeader)
}

// largestEvents are the errors that take the most storage for their size as sent.
func largestEvents() string {
	filler := func(n int) string { return strings.Repeat("<", n) }
	events := make([]string, 25)
	for i := range events {
		events[i] = `{"t":"error","at":1700000000000,"vid":"` + viewID + `","path":"/` + filler(511) +
			`","name":"` + filler(100) + `","msg":"` + filler(400) + `","stack":"` + filler(1400) + `"}`
	}
	return request(events...)
}

// The daily limit is one of bytes too, so large events use up more of a share.
func Test_Receive_TwoAddressesWithTheLargestEvents_DontUseUpTheDay(t *testing.T) {
	const dailyLimit, requests = 5000, 40
	limited := func(app *rum_core.App) { app.DailyLimit = dailyLimit }

	t.Run("directly", func(t *testing.T) {
		f := newFixture(t, limited)
		for _, ip := range []string{"198.51.100.1", "198.51.100.2"} {
			accepted := 0
			for range requests {
				if f.send(sent{body: largestEvents(), ip: ip}).Code == http.StatusNoContent {
					accepted++
				}
				// As if it sent slowly: only its share of the day holds it back.
				f.service.limits.addressRate.Debit(sender{f.app.ID, addressKey(ip)}, -2*rum_core.AddressEventsBurst,
					rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst)
				require.NoError(t, f.service.limits.apps.ResetRateLimit(f.app.ID))
			}
			assert.Positive(t, accepted)
			assert.Less(t, accepted, requests)
		}
		assert.Equal(t, http.StatusNoContent, f.post(validEvent).Code, "a third address")
	})
	t.Run("relayed", func(t *testing.T) {
		f := newFixture(t, limited)
		token := newControlPlane(t, f).token(t, ingestrelay.TokenUseRUM, nil)
		_, share := rum_core.AddressDailyShare(dailyLimit)
		for range 2 {
			for used := 0; used < int(share); {
				response := f.send(sent{body: largestEvents(), headers: map[string]string{ingestrelay.Header: token}})
				require.Equal(t, http.StatusNoContent, response.Code)
				cost, err := strconv.Atoi(response.Header().Get(ingestrelay.RUMEventsHeader))
				require.NoError(t, err)
				used += cost
				require.NoError(t, f.service.limits.apps.ResetRateLimit(f.app.ID))
			}
		}
		assert.Equal(t, http.StatusNoContent, f.post(validEvent).Code, "a third address")
	})
}

func Test_Receive_OverTheEventRate_RefusesBeforeConverting(t *testing.T) {
	f := newFixture(t, nil)
	take := func(n int) bool {
		return f.service.limits.apps.TakeBatch(f.app.ID, n, rum_core.AppEventsPerSecond, rum_core.AppEventsBurst).Allowed
	}
	require.True(t, take(rum_core.AppEventsBurst))
	require.False(t, take(rum_core.MaxEvents))
	require.Eventually(t, func() bool {
		_, refused := f.service.limits.refuses(f.app, sender{}, 1, time.Now().UTC())
		return !refused
	}, time.Second, time.Millisecond, "one event would pass again, fifty would not")
	events := make([]string, rum_core.MaxEvents)
	for i := range events {
		events[i] = `{"t":"invalid"}`
	}
	invalid := testutil.ToFloat64(telemetry.RUMEvents.WithLabelValues("invalid"))

	response := f.post(events...)

	assert.Equal(t, http.StatusTooManyRequests, response.Code)
	assert.InDelta(t, invalid, testutil.ToFloat64(telemetry.RUMEvents.WithLabelValues("invalid")), 0)
	f.service.limits.usage.Flush()
	usage := rum_usage.Read(context.Background(), []uuid.UUID{f.app.ID})[f.app.ID]
	assert.EqualValues(t, rum_core.MaxEvents, usage.RefusedToday)
}

func Test_Receive_WithRateLimitsOff_TheSiteStillHasACeiling(t *testing.T) {
	t.Cleanup(cache.GetBreaker().HoldOpen())
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	started, taken := time.Now(), 0
	for range 2 { // one alone may not take all of it
		another := &rum_core.App{ID: uuid.New(), ProjectID: uuid.New()}
		for taken < 10*rum_core.SiteEventsBurst {
			if _, ok := f.service.limits.take(another, rum_core.MaxEvents); !ok {
				break
			}
			taken += rum_core.MaxEvents
		}
	}
	most := rum_core.SiteEventsBurst + time.Since(started).Seconds()*rum_core.SiteEventsPerSecond + rum_core.MaxEvents
	assert.GreaterOrEqual(t, taken, rum_core.SiteEventsBurst)
	assert.LessOrEqual(t, float64(taken), most)

	// Half a second's worth of debt: nothing comes back before the next request.
	f.service.limits.site.Debit(struct{}{}, rum_core.SiteEventsPerSecond/2, rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst)
	before := results("site_limit")
	response := f.send(sent{body: "never read"})
	assert.Equal(t, http.StatusTooManyRequests, response.Code, "all web apps without limits share it")
	assert.Equal(t, "1", response.Header().Get("Retry-After"))
	assert.InDelta(t, 1, results("site_limit")-before, 0)
	f.app.RateLimitsEnabled = true
	assert.Equal(t, http.StatusNoContent, f.post(validEvent).Code, "one with limits has its own")
}

func Test_Receive_WithRateLimitsOff_OneWebAppLeavesTheOthersSomeOfTheCeiling(t *testing.T) {
	t.Cleanup(cache.GetBreaker().HoldOpen())
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	flooded := &rum_core.App{ID: uuid.New(), ProjectID: f.app.ProjectID}
	limits := f.service.limits
	flood := func() (taken int) {
		for taken < 10*rum_core.SiteEventsBurst {
			if refusal, ok := limits.take(flooded, rum_core.MaxEvents); !ok {
				assert.Equal(t, "site_limit", refusal.result)
				break
			}
			taken += rum_core.MaxEvents
		}
		return taken
	}
	assert.GreaterOrEqual(t, flood(), rum_core.SiteAppEventsBurst)
	limits.siteApps.Debit(flooded.ID, rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsBurst)

	// What one bucket refuses isn't charged to the other.
	for range rum_core.SiteEventsBurst / rum_core.MaxEvents {
		_, ok := limits.take(flooded, rum_core.MaxEvents)
		require.False(t, ok)
	}
	_, refused := limits.refuses(flooded, sender{}, 1, time.Now().UTC())
	assert.True(t, refused, "before its body is read")
	for range 20 {
		require.Equal(t, http.StatusNoContent, f.send(sent{body: fiftyEvents()}).Code, "the other web app")
	}

	limits.site.Debit(struct{}{}, 2*rum_core.SiteEventsBurst, rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst)
	third := &rum_core.App{ID: uuid.New(), ProjectID: f.app.ProjectID}
	for range rum_core.SiteAppEventsBurst / rum_core.MaxEvents {
		_, ok := limits.take(third, rum_core.MaxEvents)
		require.False(t, ok)
	}
	assert.Zero(t, limits.siteApps.Wait(third.ID, rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsBurst))
}

// The control plane may then refuse the web app's other visitors itself.
func Test_Receive_Relayed_SaysWhenARefusalIsAboutTheWholeWebApp(t *testing.T) {
	previous := orgplan.Current()
	t.Cleanup(func() { orgplan.Set(previous) })
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	token := newControlPlane(t, f).token(t, ingestrelay.TokenUseRUM, nil)
	send := func(body, token string) (status int, aboutTheApp string) {
		response := f.send(sent{body: body, headers: map[string]string{ingestrelay.Header: token}})
		return response.Code, response.Header().Get(rum_core.AppRefusedHeader)
	}

	orgplan.Set(orgplan.Limits{LogsPerSecondLimit: 10})
	status, about := send(request(validEvent), token)
	assert.Equal(t, http.StatusNoContent, status)
	assert.Empty(t, about)
	status, about = send(fiftyEvents(), token)
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Empty(t, about, "one event would still pass")

	orgplan.Set(previous)
	f.service.limits.site.Debit(struct{}{}, 2*rum_core.SiteEventsBurst, rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst)
	status, about = send(request(validEvent), token)
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.NotEmpty(t, about)
	status, about = send(request(validEvent), "")
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Empty(t, about, "visitors aren't told")
}

func Test_Receive_OrganizationPlan_AppliesWithAndWithoutRateLimits(t *testing.T) {
	previous := orgplan.Current()
	t.Cleanup(func() { orgplan.Set(previous) })
	orgplan.Set(orgplan.Limits{LogsPerSecondLimit: 10})
	for _, limited := range []bool{true, false} {
		f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = limited })
		require.Equal(t, http.StatusNoContent, f.send(sent{body: fiftyEvents()}).Code)
		before := results("site_limit")
		response := f.send(sent{body: fiftyEvents(), ip: "198.51.100.7"})
		assert.Equal(t, http.StatusTooManyRequests, response.Code, "limits on: %v", limited)
		assert.Equal(t, "5", response.Header().Get("Retry-After"))
		assert.InDelta(t, 1, results("site_limit")-before, 0)
	}
}

func Test_Receive_DailyLimit_IsAlsoOneOfBytes(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.DailyLimit = rum_core.MinDailyLimit })
	f.service.limits.usage.AcceptedBytes(f.app.ID, rum_core.MinDailyLimit*rum_core.DailyBytesPerEvent-1)
	require.Equal(t, http.StatusNoContent, f.post(validEvent).Code)
	before := results("daily_limit")
	assert.Equal(t, http.StatusTooManyRequests, f.post(validEvent).Code)
	assert.InDelta(t, 1, results("daily_limit")-before, 0)
}

func Test_Receive_StackAndMessage_AreCutByTheirEncodedSize(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	texts := []string{"<", "\U0001F600", "é", `\"`, "a"}
	for _, text := range texts {
		full := strings.Repeat(text, 8192)
		require.Equal(t, http.StatusNoContent, f.post(`{"t":"error","at":1700000000000,"vid":"`+viewID+
			`","path":"/","msg":"`+full[:len(text)*1024]+`","stack":"`+full+`"}`).Code)
	}
	rows := f.stored()
	require.Len(t, rows, len(texts))
	for i, row := range rows {
		stack, _ := row.Fields["error_stack"].(string)
		for value, limit := range map[string]int{stack: 8 << 10, row.Message: 2 << 10} {
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(encoded)-2, limit, texts[i])
			assert.True(t, utf8.ValidString(value), texts[i])
			assert.NotContains(t, value, "\uFFFD", texts[i])
		}
		assert.Greater(t, len(stack), 1300, texts[i])
	}
}

func Test_Receive_PageAddressAndElement_AreCutByTheirEncodedSize(t *testing.T) {
	f := newFixture(t, nil)
	common := `"at":1700000000000,"vid":"` + viewID + `","path":"/` + strings.Repeat("<", 511) + `"`
	require.Equal(t, http.StatusNoContent, f.post(
		`{"t":"vitals",`+common+`,"lcp":1,"lcpEl":"`+strings.Repeat(">", 200)+`"}`,
		`{"t":"request",`+common+`,"m":"GET","url":"/`+strings.Repeat("&", 511)+`"}`,
	).Code)
	rows := f.stored()
	require.Len(t, rows, 2)
	for i, field := range []string{rum_core.FieldLCPElement, rum_core.FieldURL} {
		for name, limit := range map[string]int{rum_core.FieldPage: 1 << 10, field: 1 << 10} {
			encoded, err := json.Marshal(rows[i].Fields[name])
			require.NoError(t, err)
			assert.LessOrEqual(t, len(encoded)-2, limit, name)
			assert.Greater(t, len(encoded), 500, name)
		}
	}
}

func Test_CutEncoded_CountsLikeEncodingJSON(t *testing.T) {
	alphabet := []rune("ab<>&\"\\\n\t\x01\u007f\u00e9\u2028\u2029\uFFFD\U0001F600")
	for range 2000 {
		text := make([]rune, rand.IntN(60))
		for i := range text {
			text[i] = alphabet[rand.IntN(len(alphabet))]
		}
		s, limit := string(text), rand.IntN(120)
		cut := cutEncoded(s, limit)
		require.True(t, strings.HasPrefix(s, cut))
		encoded, err := json.Marshal(cut)
		require.NoError(t, err)
		require.LessOrEqual(t, len(encoded)-2, limit, "%q", s)
		if all, _ := json.Marshal(s); len(all)-2 <= limit {
			require.Equal(t, s, cut)
		}
	}
}

// stalledSite is the receiver behind a real connection, its visitors' addresses
// given by X-Forwarded-For. Bodies that don't arrive aren't cut off.
type stalledSite struct {
	*fixture
	server *httptest.Server
}

func newStalledSite(t *testing.T, f *fixture) *stalledSite {
	t.Helper()
	t.Cleanup(uploadslots.SetTimeoutsForTests(time.Minute, time.Minute))
	require.NoError(t, f.router.SetTrustedProxies([]string{"127.0.0.1"}))
	server := httptest.NewServer(f.router)
	t.Cleanup(server.Close)
	return &stalledSite{f, server}
}

// open sends the headers and all of the body but its last byte.
func (s *stalledSite) open(t *testing.T, key, ip, token string) (finish func() int) {
	t.Helper()
	conn, err := net.Dial("tcp", s.server.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	body, relay := request(validEvent), ""
	if token != "" {
		relay = ingestrelay.Header + ": " + token + "\r\n"
	}
	_, err = fmt.Fprintf(conn, "POST /v1/rum?key=%s HTTP/1.1\r\nHost: x\r\nOrigin: %s\r\nUser-Agent: %s\r\n"+
		"X-Forwarded-For: %s\r\n%sContent-Length: %d\r\n\r\n%s", key, shop, chrome, ip, relay, len(body), body[:len(body)-1])
	require.NoError(t, err)
	return func() int {
		_, err := conn.Write([]byte(body[len(body)-1:]))
		require.NoError(t, err)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		_ = response.Body.Close()
		return response.StatusCode
	}
}

func (s *stalledSite) waitFor(t *testing.T, bodies int) {
	t.Helper()
	require.Eventually(t, func() bool { return s.service.uploads.InUse() == bodies }, 10*time.Second, 5*time.Millisecond)
}

func Test_StalledBodies_OfOneAddress_LeaveRoomForOthers(t *testing.T) {
	site := newStalledSite(t, newFixture(t, nil))
	for range uploadLimits.PerAddress {
		site.open(t, site.app.PublicKey, "198.51.100.1", "")
	}
	site.waitFor(t, uploadLimits.PerAddress)
	before := results("address_uploads")

	assert.Equal(t, http.StatusServiceUnavailable, site.open(t, site.app.PublicKey, "198.51.100.1", "")())
	assert.InDelta(t, 1, results("address_uploads")-before, 0)
	assert.Equal(t, http.StatusNoContent, site.open(t, site.app.PublicKey, "198.51.100.2", "")())
}

func Test_StalledBodies_OfOneWebApp_LeaveRoomForOthers(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	other := *f.app
	other.ID, other.PublicKey = uuid.New(), rum_core.KeyPrefix+"other"
	f.service.appByKey = func(key string) (*rum_core.App, bool) {
		if key == other.PublicKey {
			return &other, true
		}
		return f.app, true
	}
	site := newStalledSite(t, f)
	for i := range uploadLimits.PerGroup {
		site.open(t, f.app.PublicKey, fmt.Sprintf("198.51.100.%d", i+1), "")
	}
	site.waitFor(t, uploadLimits.PerGroup)

	assert.Equal(t, http.StatusServiceUnavailable, site.open(t, f.app.PublicKey, "203.0.113.1", "")())
	assert.Equal(t, http.StatusNoContent, site.open(t, other.PublicKey, "203.0.113.1", "")())
}

func Test_StalledBodies_RelayedFromOneNetwork_AllHaveAPlace(t *testing.T) {
	f := newFixture(t, nil)
	token := newControlPlane(t, f).token(t, ingestrelay.TokenUseRUM, nil)
	site := newStalledSite(t, f)
	finish := make([]func() int, uploadLimits.PerAddress+1)
	for i := range finish {
		finish[i] = site.open(t, f.app.PublicKey, "203.0.113.0", token)
	}
	site.waitFor(t, len(finish))
	for _, done := range finish {
		assert.Equal(t, http.StatusNoContent, done())
	}
}
