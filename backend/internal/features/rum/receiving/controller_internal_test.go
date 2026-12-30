package rum_receiving

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/features/ingestrelay"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	"obzly/internal/util/uploadslots"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Receive_EveryEventType_StoresOnlyMaskedKnownFields(t *testing.T) {
	f := newFixture(t, nil)
	const at = `"at":1699999998500,"vid":"0123456789abcdef"`

	response := f.post(
		`{"t":"view",`+at+`,"path":"/orders/1842?token=abc#x","nav":"load","load":1234.56,"evil":{"a":[1]}}`,
		`{"t":"vitals",`+at+`,"path":"/","lcp":2100.04,"inp":0,"cls":0.12345,"ttfb":-3,"fcp":1e999,"lcpTtfb":9999999,`+
			`"lcpEl":"#order-4111111111111111"}`,
		`{"t":"error",`+at+`,"path":"/","kind":"error","name":"TypeError","msg":"No order 12345678 for alex@example.com",`+
			`"stack":"TypeError: No order 12345678 for alex@example.com\n    at pay (https://shop.example.com/app.js?v=secret:10:1234567)"}`,
		`{"t":"request",`+at+`,"path":"/","m":"post","url":"https://u:p@api.example.com/v1/users/77?email=a@b.co","st":0,"dur":88.8,`+
			`"tid":"4bf92f3577b34da6a3ce929d0e0e4736"}`,
		`{"t":"leave",`+at+`,"path":"/"}`,
	)

	require.Equal(t, http.StatusNoContent, response.Code)
	assert.Empty(t, response.Body.String())
	rows := f.stored()
	require.Len(t, rows, 5)

	view := rows[0]
	assert.WithinDuration(t, time.Now().UTC().Add(-1500*time.Millisecond), view.Timestamp, 2*time.Second)
	assert.Equal(t, "rum.view", view.Message)
	assert.EqualValues(t, "info", view.Level)
	assert.Equal(t, f.app.ProjectID, view.ProjectID)
	session, _ := view.Fields["session_id"].(string)
	assert.Len(t, session, 32)
	delete(view.Fields, "session_id")
	assert.Equal(t, map[string]any{
		"scope_name": "obzly.rum", "event_name": "rum.view", "rum_app": f.app.ID.String(),
		"service_name": "Contoso Shop", "view_id": viewID, "page": "/orders/{id}", "nav_type": "load",
		"load_ms": "1234.6", "release": "2026.12.1", "browser": "Chrome", "browser_version": "149", "os": "macOS",
		"device": "Desktop",
	}, view.Fields)

	vitals := rowsOf(rows, "vitals")[0].Fields
	assert.Equal(t, "2100", vitals["lcp_ms"])
	assert.Equal(t, "0", vitals["inp_ms"], "a measured 0 is kept")
	assert.Equal(t, "0.1235", vitals["cls"])
	assert.Equal(t, "600000", vitals["lcp_ttfb_ms"], "clamped")
	assert.Equal(t, "#order-{number}", vitals["lcp_element"])
	assert.NotContains(t, vitals, "ttfb_ms", "negative isn't a measurement")
	assert.NotContains(t, vitals, "fcp_ms", "nor is infinity")
	assert.NotContains(t, vitals, "lcp_delay_ms", "nor a missing one")

	failure := rowsOf(rows, "error")[0]
	assert.EqualValues(t, "error", failure.Level)
	assert.Equal(t, "No order {number} for {email}", failure.Message)
	assert.Equal(t, "TypeError: No order {number} for {email}\n    at pay (https://shop.example.com/app.js:10:1234567)",
		failure.Fields["error_stack"])
	assert.Equal(t, "error", failure.Fields["error_kind"])
	assert.Equal(t, "TypeError", failure.Fields["error_name"])
	assert.Regexp(t, "^[0-9a-f]{16}$", failure.Fields["error_group"])

	call := rowsOf(rows, "request")[0]
	assert.Equal(t, "POST", call.Fields["method"])
	assert.Equal(t, "https://api.example.com/v1/users/{id}", call.Fields["url"])
	assert.Equal(t, "0", call.Fields["status"], "a network failure")
	assert.Equal(t, "88.8", call.Fields["duration_ms"])
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", call.TraceID)
}

func Test_Receive_VisitorAddress_IsNeitherStoredNorLogged(t *testing.T) {
	f := newFixture(t, nil)
	require.Equal(t, http.StatusNoContent, f.send(sent{
		body: request(validEvent), headers: map[string]string{"X-Forwarded-For": "198.51.100.23"},
	}).Code)
	f.send(sent{body: "not json"})
	f.send(sent{body: request(validEvent), origin: "https://evil.example"})
	f.send(sent{body: request(validEvent), key: "obz_rum_unknown"})
	f.send(sent{body: request(validEvent), headers: map[string]string{ingestrelay.Header: "junk"}})

	rows := f.stored()
	require.Len(t, rows, 1)
	raw, err := json.Marshal(rows[0])
	require.NoError(t, err)
	assert.Empty(t, rows[0].ClientIP)
	require.NotEmpty(t, f.logs.String())
	for _, secret := range []string{visitorIP, "203.0.113", "198.51.100", f.app.PublicKey} {
		assert.NotContains(t, string(raw), secret)
		assert.NotContains(t, f.logs.String(), secret)
	}
}

func Test_Receive_Origin_MustBeAllowed(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	for origin, want := range map[string]int{
		shop:                                  http.StatusNoContent,
		"https://eu.contoso.example":          http.StatusNoContent,
		"http://localhost:3000":               http.StatusNoContent,
		"null":                                http.StatusBadRequest,
		"https://evil.example":                http.StatusBadRequest,
		"http://shop.example.com":             http.StatusBadRequest,
		"https://shop.example.com:8443":       http.StatusBadRequest,
		"https://contoso.example":             http.StatusBadRequest,
		"https://evil-contoso.example":        http.StatusBadRequest,
		"https://shop.example.com.evil.com":   http.StatusBadRequest,
		"https://eu.contoso.example.evil.com": http.StatusBadRequest,
		"http://localhost:3001":               http.StatusBadRequest,
	} {
		response := f.send(sent{body: request(validEvent), origin: origin})
		assert.Equal(t, want, response.Code, origin)
		assert.Equal(t, "*", response.Header().Get("Access-Control-Allow-Origin"), origin)
		assert.NotContains(t, response.Body.String(), "evil", "input is never repeated")
	}
	missing := f.send(sent{body: request(validEvent), headers: map[string]string{"Origin": ""}})
	assert.Equal(t, http.StatusBadRequest, missing.Code)
	assert.Equal(t, "{}", missing.Body.String())
	referer := f.send(sent{body: request(validEvent), headers: map[string]string{"Origin": "", "Referer": shop + "/"}})
	assert.Equal(t, http.StatusBadRequest, referer.Code, "a Referer is no Origin")
	assert.Len(t, f.stored(), 3)
}

func Test_Receive_Key_UnknownOrDisabled_Returns401(t *testing.T) {
	f := newFixture(t, nil)
	for _, key := range []string{"x", "lb_0123456789abcdef0123456789abcdef", strings.Repeat("k", 5000), "%zz", "a&b=c"} {
		response := f.send(sent{body: request(validEvent), key: key})
		assert.Equal(t, http.StatusUnauthorized, response.Code)
		assert.Equal(t, "{}", response.Body.String())
		assert.Equal(t, "*", response.Header().Get("Access-Control-Allow-Origin"))
	}
	f.app.Enabled = false
	assert.Equal(t, http.StatusUnauthorized, f.post(validEvent).Code)
	assert.Empty(t, f.stored())
}

func Test_Receive_Clocks_OnlyTheEventsAgeCounts(t *testing.T) {
	f := newFixture(t, nil)
	body := func(now, at string) string {
		return fmt.Sprintf(`{"v":1,"now":%s,"sid":"%s","events":[{"t":"view","at":%s,"vid":"%s","path":"/"}]}`,
			now, sessionID(), at, viewID)
	}
	for _, clock := range []struct {
		now, at string
		age     time.Duration
	}{
		{"86400000", "86399000", time.Second},                      // a phone that thinks it is 1970
		{"4102444800000", "4102444800000", 0},                      // or 2100
		{"1700003600000", "1700000000000", time.Hour},              // just within the limit
		{"1700000000000.75", "1699999999999.25", time.Millisecond}, // performance.timeOrigin has fractions
	} {
		require.Equal(t, http.StatusNoContent, f.send(sent{body: body(clock.now, clock.at)}).Code)
		f.service.batcher.release(time.Now().Add(time.Hour))
		require.Eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.rows) == 1 },
			5*time.Second, 5*time.Millisecond, clock)
		f.mu.Lock()
		assert.WithinDuration(t, time.Now().UTC().Add(-clock.age), f.rows[0].Timestamp, 2*time.Second)
		f.rows = nil
		f.mu.Unlock()
	}
	for _, clock := range [][2]string{
		{"1700003600001", "1700000000000"}, // over an hour old
		{"1700000000000", "1700000000001"}, // not yet happened
		{"1700000000000", "-1"}, {"1700000000000", "null"}, {"1e999", "1"}, {"1700000000000", "1e999"},
	} {
		response := f.send(sent{body: body(clock[0], clock[1])})
		assert.Contains(t, []int{http.StatusNoContent, http.StatusBadRequest}, response.Code, clock)
	}
	assert.Empty(t, f.stored())
}

func Test_Receive_WrongTypes_DropThatEventOnly(t *testing.T) {
	f := newFixture(t, nil)
	const start = `{"t":"vitals","at":1700000000000,"vid":"0123456789abcdef","path":"/"`
	response := f.post(
		start+`,"lcp":"2100"}`, start+`,"lcp":{"a":1}}`, start+`,"lcp":true}`, start+`,"lcpEl":7}`,
		`{"t":"view","at":"1700000000000","vid":"0123456789abcdef","path":"/"}`,
		`{"t":"view","at":1700000000000,"vid":"../../etc/passwd","path":"/"}`,
		`{"t":"view","at":1700000000000,"path":"/"}`,
		`{"t":"replay","at":1700000000000,"vid":"0123456789abcdef","path":"/"}`,
		`{"t":7}`, `7`, `null`, `"view"`, `[]`,
		`{"t":"request","at":1700000000000,"vid":"0123456789abcdef","path":"/","m":"GET","url":"javascript:alert(1)"}`,
		`{"t":"request","at":1700000000000,"vid":"0123456789abcdef","path":"/","m":"<b>","url":"/a"}`,
		start+`,"lcp":1000}`,
	)
	require.Equal(t, http.StatusNoContent, response.Code)
	rows := f.stored()
	require.Len(t, rows, 1)
	assert.Equal(t, "1000", rows[0].Fields["lcp_ms"])
}

func Test_Receive_NotARumRequest_Returns400(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	deep := strings.Repeat("[", 30_000) + strings.Repeat("]", 30_000)
	for name, body := range map[string]string{
		"empty":         "",
		"not json":      "hello",
		"cut off":       request(validEvent)[:60],
		"an array":      "[" + validEvent + "]",
		"other version": strings.Replace(request(validEvent), `"v":1`, `"v":2`, 1),
		"no session":    `{"v":1,"now":1700000000000,"events":[` + validEvent + `]}`,
		"bad session":   `{"v":1,"now":1700000000000,"sid":"<script>alert(1)</script>","events":[]}`,
		"no clock":      `{"v":1,"sid":"` + sessionID() + `","events":[]}`,
		"events object": `{"v":1,"now":1,"sid":"` + sessionID() + `","events":{}}`,
		"too deep":      `{"v":1,"now":1,"sid":"` + sessionID() + `","x":` + deep + `}`,
		"text after":    request(validEvent) + "{}",
	} {
		response := f.send(sent{body: body})
		assert.Equal(t, http.StatusBadRequest, response.Code, name)
		assert.Equal(t, "{}", response.Body.String(), name)
	}
	assert.Empty(t, f.stored())
}

func Test_Receive_Strings_AreCutAndStrippedOfControlCharacters(t *testing.T) {
	f := newFixture(t, nil)
	message, _ := json.Marshal("a\x00b\u202ec\x1b[31m\nd" + strings.Repeat("é", 3000))
	body := `{"v":1,"now":1700000000000,"sid":"` + sessionID() + `","rel":"` + strings.Repeat("r", 500) + `","events":[` +
		`{"t":"error","at":1700000000000,"vid":"0123456789abcdef","path":"/` + "\xff" + `","name":"` +
		strings.Repeat("N", 500) + `","msg":` + string(message) + `,"stack":"` + strings.Repeat(`s\n`, 9000) + `"}]}`
	require.Equal(t, http.StatusNoContent, f.send(sent{body: body}).Code)

	rows := f.stored()
	require.Len(t, rows, 1)
	assert.True(t, strings.HasPrefix(rows[0].Message, "abc[31m dé"), rows[0].Message[:20])
	assert.Len(t, []rune(rows[0].Message), 1024)
	assert.Len(t, rows[0].Fields["release"], 64)
	assert.Len(t, rows[0].Fields["error_name"], 100)
	assert.Len(t, rows[0].Fields["error_stack"], 5461, "8 KB as JSON, where a line break takes two")
	assert.Equal(t, "/\uFFFD", rows[0].Fields["page"])
}

func Test_Receive_TooBigOrCompressed_IsRefused(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled = false })
	padded := func(size int) string {
		body := request(validEvent)
		return body[:1] + `"pad":"` + strings.Repeat("x", size-len(body)-9) + `",` + body[1:]
	}
	require.Len(t, padded(rum_core.MaxBodyBytes), rum_core.MaxBodyBytes)
	assert.Equal(t, http.StatusNoContent, f.send(sent{body: padded(rum_core.MaxBodyBytes)}).Code)
	assert.Equal(t, http.StatusRequestEntityTooLarge, f.send(sent{body: padded(rum_core.MaxBodyBytes + 1)}).Code)

	chunked := f.request(sent{body: padded(rum_core.MaxBodyBytes + 1)})
	chunked.ContentLength = -1
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, chunked)
	assert.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code, "without a Content-Length too")

	many := make([]string, rum_core.MaxEvents+1)
	for i := range many {
		many[i] = validEvent
	}
	assert.Equal(t, http.StatusNoContent, f.post(many[1:]...).Code)
	assert.Equal(t, http.StatusRequestEntityTooLarge, f.post(many...).Code)

	var zipped bytes.Buffer
	writer := gzip.NewWriter(&zipped)
	_, _ = writer.Write([]byte(request(validEvent)))
	require.NoError(t, writer.Close())
	for _, encoding := range []string{"gzip", "br", "identity"} {
		response := f.send(sent{body: zipped.String(), headers: map[string]string{"Content-Encoding": encoding}})
		assert.Equal(t, http.StatusUnsupportedMediaType, response.Code, encoding)
	}
	assert.Equal(t, http.StatusBadRequest, f.send(sent{body: zipped.String()}).Code)
	assert.Len(t, f.stored(), 1+rum_core.MaxEvents)
}

func Test_Receive_SlowBody_IsCutOff(t *testing.T) {
	f := newFixture(t, nil)
	t.Cleanup(uploadslots.SetTimeoutsForTests(300*time.Millisecond, time.Minute))
	server := httptest.NewServer(f.router)
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = fmt.Fprintf(conn, "POST /v1/rum?key=%s HTTP/1.1\r\nHost: x\r\nOrigin: %s\r\nUser-Agent: %s\r\n"+
		"Content-Length: 500\r\n\r\n{", f.app.PublicKey, shop, chrome)
	require.NoError(t, err)

	started := time.Now()
	require.NoError(t, conn.SetReadDeadline(started.Add(8*time.Second)))
	answer := make([]byte, 64)
	n, err := conn.Read(answer)
	require.NoError(t, err)
	assert.Contains(t, string(answer[:n]), "400")
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Zero(t, f.service.uploads.InUse(), "its place is free again")
}

func Test_Receive_TooManyBodiesAtOnce_Returns503(t *testing.T) {
	f := newFixture(t, nil)
	f.service.uploads = uploadslots.New(uploadslots.Limits{Total: 1, PerGroup: 1, PerAddress: 1})
	place, _ := f.service.uploads.Take("another", netip.Prefix{}, nil)
	response := f.post(validEvent)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.Equal(t, "5", response.Header().Get("Retry-After"))
	place.Release()
	assert.Equal(t, http.StatusNoContent, f.post(validEvent).Code)
}

func Test_Receive_AddressLimit_IsPerIPv4AddressAndIPv6Network(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.SampleRate = 1 })
	exhaust := func(ip string) *httptest.ResponseRecorder {
		for range 2 * rum_core.AddressBurst {
			if response := f.send(sent{body: "x", ip: ip}); response.Code == http.StatusTooManyRequests {
				return response
			}
		}
		return nil
	}
	refused := exhaust("198.51.100.1")
	require.NotNil(t, refused)
	assert.Equal(t, "1", refused.Header().Get("Retry-After"))
	assert.Equal(t, "Retry-After", refused.Header().Get("Access-Control-Expose-Headers"))
	assert.Equal(t, http.StatusBadRequest, f.send(sent{body: "x", ip: "198.51.100.2"}).Code)

	require.NotNil(t, exhaust("2001:db8:1:2::1"))
	assert.Equal(t, http.StatusTooManyRequests, f.send(sent{body: "x", ip: "2001:db8:1:2:ffff::9"}).Code)
	assert.Equal(t, http.StatusBadRequest, f.send(sent{body: "x", ip: "2001:db8:1:3::1"}).Code)
	assert.Equal(t, addressKey("198.51.100.1"), addressKey("::ffff:198.51.100.1"))
	assert.Equal(t, addressKey(""), addressKey("junk"), "an unknown address shares one limit")
}

func Test_Receive_EventLimit_PerWebApp_AndOffWithTheRateLimits(t *testing.T) {
	events := make([]string, rum_core.MaxEvents)
	for i := range events {
		events[i] = validEvent
	}
	limited := newFixture(t, nil)
	refused := 0
	for i := range 2 * rum_core.AppEventsBurst / rum_core.MaxEvents {
		response := limited.send(sent{body: request(events...), ip: fmt.Sprintf("198.51.100.%d", i+1)})
		if response.Code == http.StatusTooManyRequests {
			refused++
			seconds, err := strconv.Atoi(response.Header().Get("Retry-After"))
			require.NoError(t, err)
			assert.Positive(t, seconds)
		}
	}
	assert.Positive(t, refused)
	assert.GreaterOrEqual(t, len(limited.stored()), rum_core.AppEventsBurst)

	unlimited := newFixture(t, func(app *rum_core.App) { app.RateLimitsEnabled, app.DailyLimit = false, 1000 })
	for range 2 * rum_core.AddressBurst {
		require.Equal(t, http.StatusNoContent, unlimited.post(events...).Code)
	}
	assert.Len(t, unlimited.stored(), 2*rum_core.AddressBurst*rum_core.MaxEvents)
	assert.Equal(t, http.StatusRequestEntityTooLarge, unlimited.post(append(events, validEvent)...).Code,
		"the size checks always apply")
}

func Test_Receive_DailyLimit_RefusesUntilMidnightAndCountsBothSides(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.DailyLimit = rum_core.MinDailyLimit })
	f.service.limits.usage.Accepted(f.app.ID, rum_core.MinDailyLimit-1)
	require.Equal(t, http.StatusNoContent, f.post(validEvent).Code)

	response := f.post(validEvent)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	seconds, err := strconv.Atoi(response.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.InDelta(t, untilMidnight(time.Now().UTC()).Seconds(), seconds, 5)

	f.service.limits.usage.Flush()
	usage := rum_usage.Read(context.Background(), []uuid.UUID{f.app.ID})[f.app.ID]
	assert.EqualValues(t, rum_core.MinDailyLimit, usage.EventsToday)
	assert.EqualValues(t, 1, usage.RefusedToday)
	assert.NotNil(t, usage.LastEventAt)
}

func Test_Receive_WhenValkeyIsDown_StillTakesEventsWithinTheLimits(t *testing.T) {
	f := newFixture(t, nil)
	t.Cleanup(cache.GetBreaker().HoldOpen())
	assert.Equal(t, http.StatusNoContent, f.post(validEvent).Code)
}

func Test_Receive_BotsAndObzlyProbes_AreIgnoredBeforeTheirBodyIsRead(t *testing.T) {
	f := newFixture(t, nil)
	for _, agent := range []string{chrome + " obzly-probe", "Mozilla/5.0 (compatible; Googlebot/2.1)", "curl/8.9.1", "-"} {
		assert.Equal(t, http.StatusNoContent, f.send(sent{body: "not even json", agent: agent}).Code, agent)
	}
	assert.Equal(t, http.StatusNoContent,
		f.send(sent{body: request(validEvent), headers: map[string]string{"User-Agent": ""}}).Code)
	assert.Empty(t, f.stored())
}

// The crawler pattern is shared with Web analytics (util/useragent).
func Test_Receive_HealthChecksAndAIAgentsAreIgnored_ButACubotPhoneIsAVisitor(t *testing.T) {
	const phone = "Mozilla/5.0 (Linux; Android 11; CUBOT NOTE 20) AppleWebKit/537.36 (KHTML, like Gecko) " +
		"Chrome/118.0.0.0 Mobile Safari/537.36"
	for agent, rows := range map[string]int{
		"ELB-HealthChecker/2.0": 0, "Mozilla/5.0 (compatible; Claude-User/1.0)": 0, "k6/0.49.0": 0, phone: 1,
	} {
		f := newFixture(t, nil)
		assert.Equal(t, http.StatusNoContent, f.send(sent{body: request(validEvent), agent: agent}).Code, agent)
		assert.Len(t, f.stored(), rows, agent)
	}
}

func Test_Receive_UnsampledSession_IsDropped(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.SampleRate = 83 })
	body := strings.Replace(request(validEvent), `"sid":"`, `"sid":"0123456789abcdef0123456789abcdef","x":"`, 1)
	require.Equal(t, http.StatusNoContent, f.send(sent{body: body}).Code)
	f.app.SampleRate = 84
	require.Equal(t, http.StatusNoContent, f.send(sent{body: body}).Code)
	assert.Len(t, f.stored(), 1)
}

func Test_Receive_ResentRequest_GivesTheSameRowIDs(t *testing.T) {
	f := newFixture(t, nil)
	body := request(validEvent, validEvent)
	f.send(sent{body: body})
	f.send(sent{body: strings.Replace(body, `"now":1700000000000`, `"now":1700000005000`, 1)})
	f.post(validEvent)

	rows := f.stored()
	require.Len(t, rows, 5)
	assert.Equal(t, rows[0].ID, rows[2].ID, "compaction then keeps one of the two")
	assert.Equal(t, rows[1].ID, rows[3].ID)
	assert.NotEqual(t, rows[0].ID, rows[1].ID)
	assert.NotEqual(t, rows[0].ID, rows[4].ID)
}

func Test_Receive_Relayed_TrustsOnlyItsControlPlanesVisitorToken(t *testing.T) {
	f := newFixture(t, nil)
	cp := newControlPlane(t, f)
	relayed := func(token string) *httptest.ResponseRecorder {
		return f.send(sent{body: request(validEvent), headers: map[string]string{ingestrelay.Header: token}})
	}
	for range 2 * rum_core.AddressBurst {
		require.Equal(t, http.StatusNoContent, relayed(cp.token(t, ingestrelay.TokenUseRUM, nil)).Code,
			"every relayed visitor has the control plane's address")
	}
	stranger := newControlPlane(t, newFixture(t, nil))
	past := time.Now().UTC().Add(-10 * time.Minute)
	for name, token := range map[string]string{
		"junk":            "junk",
		"expired":         cp.token(t, ingestrelay.TokenUseRUM, map[string]any{"iat": past.Unix(), "exp": past.Add(time.Minute).Unix()}),
		"for OTLP":        cp.token(t, ingestrelay.TokenUse, nil),
		"for the list":    cp.token(t, ingestrelay.TokenUseRUMRegistry, nil),
		"without a use":   cp.token(t, "", nil),
		"other Site":      cp.token(t, ingestrelay.TokenUseRUM, map[string]any{"aud": "another-site"}),
		"other signer":    stranger.token(t, ingestrelay.TokenUseRUM, map[string]any{"iss": cp.server.URL}),
		"lives too long":  cp.token(t, ingestrelay.TokenUseRUM, map[string]any{"exp": time.Now().Add(time.Hour).Unix()}),
		"no longer valid": cp.token(t, ingestrelay.TokenUseRUM, map[string]any{"exp": past.Unix()}),
	} {
		response := relayed(token)
		assert.Equal(t, http.StatusServiceUnavailable, response.Code, name)
		assert.NotEmpty(t, response.Header().Get("Retry-After"), name)
		assert.Equal(t, "{}", response.Body.String(), name)
	}
	wrongOrigin := f.send(sent{
		body: request(validEvent), origin: "https://evil.example",
		headers: map[string]string{ingestrelay.Header: cp.token(t, ingestrelay.TokenUseRUM, nil)},
	})
	assert.Equal(t, http.StatusBadRequest, wrongOrigin.Code, "the Site checks again")
	assert.Len(t, f.stored(), 2*rum_core.AddressBurst)
}

func Test_Registry_OnlyForTheControlPlane_WithoutNamesOrIDs(t *testing.T) {
	f := newFixture(t, nil)
	cp := newControlPlane(t, f)
	get := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/rum/registry", nil)
		if token != "" {
			req.Header.Set(ingestrelay.Header, token)
		}
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, req)
		return recorder
	}
	assert.Equal(t, http.StatusUnauthorized, get("").Code)
	for _, token := range []string{"junk", cp.token(t, ingestrelay.TokenUseRUM, nil), cp.token(t, ingestrelay.TokenUse, nil)} {
		response := get(token)
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "{}", response.Body.String())
	}

	response := get(cp.token(t, ingestrelay.TokenUseRUMRegistry, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	assert.Empty(t, response.Header().Get("Access-Control-Allow-Origin"), "no page may read it")
	assert.JSONEq(t, `{"apps":[{"key":"`+f.app.PublicKey+`","allowedOrigins":["https://shop.example.com",`+
		`"https://*.contoso.example","http://localhost:3000"],"sampleRate":100,"rateLimitsEnabled":true,"dailyLimit":2000000,`+
		`"traceEnabled":true,"traceOrigins":["https://api.example.com"],"waitForConsent":false,`+
		`"rememberSession":true,"enabled":true}]}`, response.Body.String())
}

// A refused key is remembered: by the script for the page, by the control plane
// for its next minutes. None may be refused before the web apps were read.
func Test_WebAppsNotLoadedYet_EverythingAnswersTryAgain(t *testing.T) {
	f := newFixture(t, nil)
	cp := newControlPlane(t, f)
	loaded := false
	f.service.loaded = func() bool { return loaded }
	f.service.appByKey = func(string) (*rum_core.App, bool) { return f.app, loaded }
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(ingestrelay.Header, cp.token(t, ingestrelay.TokenUseRUMRegistry, nil))
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, req)
		return recorder
	}
	config, registry := "/v1/rum/config?key="+f.app.PublicKey, "/v1/rum/registry"

	for name, response := range map[string]*httptest.ResponseRecorder{
		"events": f.post(validEvent), "config": get(config), "registry": get(registry),
	} {
		assert.Equal(t, http.StatusServiceUnavailable, response.Code, name)
		assert.Equal(t, "5", response.Header().Get("Retry-After"), name)
		assert.Equal(t, "{}", response.Body.String(), name)
		assert.NotContains(t, response.Header().Get("Cache-Control"), "public", name)
	}

	loaded = true
	assert.Equal(t, http.StatusNoContent, f.post(validEvent).Code)
	assert.Equal(t, http.StatusOK, get(config).Code)
	assert.Equal(t, http.StatusOK, get(registry).Code)
	assert.Len(t, f.stored(), 1)
}

func Test_Config_TellsTheScriptNothingElse(t *testing.T) {
	f := newFixture(t, func(app *rum_core.App) { app.SampleRate, app.WaitForConsent = 25, true })
	get := func(key string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/rum/config?key="+key, nil))
		return recorder
	}
	response := get(f.app.PublicKey)
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"v":1,"sample":25,"trace":true,"traceTo":["https://api.example.com"],"consent":true,"remember":true}`,
		response.Body.String())
	assert.Equal(t, "public, max-age=300", response.Header().Get("Cache-Control"))
	assert.Equal(t, "*", response.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "cross-origin", response.Header().Get("Cross-Origin-Resource-Policy"))

	f.app.TraceOriginsRaw = ""
	assert.Contains(t, get(f.app.PublicKey).Body.String(), `"traceTo":[]`)

	unknown := get("obz_rum_unknown")
	assert.Equal(t, http.StatusNotFound, unknown.Code)
	assert.Equal(t, "{}", unknown.Body.String())
	assert.Equal(t, "public, max-age=60", unknown.Header().Get("Cache-Control"))
	assert.Equal(t, "*", unknown.Header().Get("Access-Control-Allow-Origin"))
}

func Test_Preflight_AllowsSendingWithoutCredentials(t *testing.T) {
	f := newFixture(t, nil)
	for _, path := range []string{"/v1/rum", "/v1/rum/config"} {
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodOptions, path, nil))
		assert.Equal(t, http.StatusNoContent, recorder.Code)
		header := recorder.Header()
		assert.Equal(t, "*", header.Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "GET, POST, OPTIONS", header.Get("Access-Control-Allow-Methods"))
		assert.Equal(t, "Content-Type", header.Get("Access-Control-Allow-Headers"))
		assert.Equal(t, "86400", header.Get("Access-Control-Max-Age"))
		assert.Empty(t, header.Get("Access-Control-Allow-Credentials"))
	}
}
