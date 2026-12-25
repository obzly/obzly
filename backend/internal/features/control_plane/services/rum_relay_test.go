package control_plane_services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	control_plane_models "obzly/internal/features/control_plane/models"
	"obzly/internal/features/ingestrelay"
	rum_core "obzly/internal/features/rum/core"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/util/uploadslots"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rumKey     = "obz_rum_0123456789abcdef0123456789abcdef"
	rumOpenKey = "obz_rum_11111111111111111111111111111111" // rate limits off
	rumOrigin  = "https://shop.example.com"
)

// rumTwoApps are web apps with the rate limits off (rumOpenKey) and on (rumKey).
func rumTwoApps(dailyLimit int64) func(w http.ResponseWriter) {
	app := func(key string, limited bool) rum_core.RegistryApp {
		return rum_core.RegistryApp{
			Key: key, AllowedOrigins: []string{rumOrigin}, SampleRate: 100, RateLimitsEnabled: limited,
			DailyLimit: dailyLimit, Enabled: true,
		}
	}
	return func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode(rum_core.Registry{Apps: []rum_core.RegistryApp{app(rumKey, true), app(rumOpenKey, false)}})
	}
}

// rumAnsweringSite is a Site with registry that answers a visitor's events with answer.
func rumAnsweringSite(
	tb testing.TB, registry func(w http.ResponseWriter), answer func(w http.ResponseWriter, key string),
) *httptest.Server {
	tb.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/rum/registry" {
			registry(w)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		answer(w, r.URL.Query().Get("key"))
	}))
	tb.Cleanup(server.Close)
	return server
}

// rumStub is a Site answering its registry with registry and every event with 204.
func rumStub(tb testing.TB, limited bool, registry func(w http.ResponseWriter)) *httptest.Server {
	tb.Helper()
	if registry == nil {
		registry = func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(rum_core.Registry{Apps: []rum_core.RegistryApp{{
				Key: rumKey, AllowedOrigins: []string{rumOrigin}, SampleRate: 100, RateLimitsEnabled: limited,
				DailyLimit: rum_core.DefaultDailyLimit, Enabled: true,
			}}})
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/rum/registry" {
			registry(w)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	tb.Cleanup(server.Close)
	return server
}

func rumService(tb testing.TB, sites ...*control_plane_models.Site) *RumRelayService {
	tb.Helper()
	require.NoError(tb, signingKeyService.EnsureActiveKey())
	tb.Cleanup(SetEgressPolicyForTests(func(net.IP) error { return nil }))
	return NewRumRelayService(signingKeyService, func() ([]*control_plane_models.Site, error) { return sites, nil })
}

func rumSiteRow(id, apiURL string) *control_plane_models.Site {
	return &control_plane_models.Site{ID: id, ApiURL: apiURL, Enabled: true, RumRelay: true}
}

func rumRequest(origin, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("Origin", origin)
	r.Header.Set("User-Agent", "Mozilla/5.0")
	return r
}

func receive(s *RumRelayService, siteID string) RumAnswer {
	return receiveFrom(s, siteID, rumKey, "203.0.113.7")
}

func receiveFrom(s *RumRelayService, siteID, key, address string) RumAnswer {
	return s.Receive(httptest.NewRecorder(), rumRequest(rumOrigin, "{}"), siteID, key, address)
}

func Test_RumRelay_ASitesSwitchAndAddress_ApplyWithoutARestart(t *testing.T) {
	first, second := rumStub(t, true, nil), rumStub(t, true, nil)
	row := rumSiteRow("a", first.URL)
	s := rumService(t, row)
	require.Equal(t, http.StatusNoContent, receive(s, "a").Status)
	before := s.sites.value["a"]

	refresh := func() {
		s.sites.age(5 * time.Minute)
		s.sites.get(t.Context())
	}
	refresh()
	assert.Same(t, before, s.sites.value["a"], "an unchanged Site keeps its list and its requests in flight")

	row.ApiURL = second.URL
	refresh()
	first.Close()
	assert.Equal(t, http.StatusNoContent, receive(s, "a").Status, "the new address, with its own list")

	row.RumRelay = false
	refresh()
	assert.Equal(t, http.StatusUnauthorized, receive(s, "a").Status)
	assert.Empty(t, s.sites.value, "nothing is kept for a Site that is off")

	row.RumRelay, row.Enabled = true, false
	refresh()
	assert.Equal(t, http.StatusUnauthorized, receive(s, "a").Status)
}

func Test_RumRelay_UnknownSites_DontReachTheDatabase(t *testing.T) {
	var queries atomic.Int64
	s := NewRumRelayService(signingKeyService, func() ([]*control_plane_models.Site, error) {
		queries.Add(1)
		return nil, nil
	})

	for i := range 1000 {
		assert.Equal(t, http.StatusUnauthorized, receive(s, fmt.Sprintf("site-%d", i)).Status)
	}

	assert.EqualValues(t, 1, queries.Load())
}

func Test_RumRelay_DatabaseDownAtStart_Retryable(t *testing.T) {
	s := NewRumRelayService(signingKeyService, func() ([]*control_plane_models.Site, error) {
		return nil, errors.New("no connection")
	})

	answer := receive(s, "a")

	assert.Equal(t, http.StatusServiceUnavailable, answer.Status)
	assert.Positive(t, answer.RetryAfter)
}

func Test_RumRelay_ARegistryThatIsTooLargeOrNotOne_IsNotUsed(t *testing.T) {
	for name, registry := range map[string]func(w http.ResponseWriter){
		"too large": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"apps":[]}`))
			_, _ = w.Write(bytes.Repeat([]byte(" "), rumRegistryMaxBytes))
		},
		"not JSON": func(w http.ResponseWriter) { _, _ = w.Write([]byte("<html>")) },
		"an old Site": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		},
		"a redirect": func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://elsewhere.example.com")
			w.WriteHeader(http.StatusFound)
		},
	} {
		s := rumService(t, rumSiteRow("a", rumStub(t, true, registry).URL))
		assert.Equal(t, http.StatusServiceUnavailable, receive(s, "a").Status, name)
	}
}

func Test_RumRelay_ASlowBody_IsCutOff(t *testing.T) {
	t.Cleanup(uploadslots.SetTimeoutsForTests(100*time.Millisecond, time.Second))
	s := rumService(t, rumSiteRow("a", rumStub(t, true, nil).URL))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(s.Receive(w, r, "a", rumKey, "203.0.113.7").Status)
	}))
	t.Cleanup(server.Close)
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nOrigin: %s\r\nContent-Length: 1000\r\n\r\npart", rumOrigin)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	answer, err := io.ReadAll(conn)

	require.NoError(t, err, "answered and closed, not left hanging")
	assert.Contains(t, string(answer), "400 Bad Request")
	assert.Zero(t, s.uploads.InUse())
	assert.Zero(t, s.sites.value["a"].places.inUse())
}

// A forward outlasting the body's time limit must not be cut off by it.
func Test_RumRelay_TheBodysTimeLimit_EndsWithTheBody(t *testing.T) {
	t.Cleanup(uploadslots.SetTimeoutsForTests(50*time.Millisecond, 50*time.Millisecond))
	s := rumService(t, rumSiteRow("a", rumStub(t, true, nil).URL))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := s.Receive(w, r, "a", rumKey, "203.0.113.7").Status
		time.Sleep(150 * time.Millisecond)
		if r.Context().Err() != nil {
			status = http.StatusTeapot
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	for range 2 { // the second on the same connection
		request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Origin", rumOrigin)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		_ = response.Body.Close()
		assert.Equal(t, http.StatusNoContent, response.StatusCode)
	}
}

// slowUpload sends a body that stays open until finish is called.
func slowUpload(s *RumRelayService, siteID, key, address string) (finish func() RumAnswer) {
	body, sender := io.Pipe()
	answer := make(chan RumAnswer, 1)
	go func() {
		r := rumRequest(rumOrigin, "")
		r.Body, r.ContentLength = body, -1
		answer <- s.Receive(httptest.NewRecorder(), r, siteID, key, address)
		_ = body.Close() // a refused one isn't read
	}()
	return func() RumAnswer {
		_, _ = sender.Write([]byte("{}"))
		_ = sender.Close()
		return <-answer
	}
}

// Many slow connections from few addresses can't fill the places, so everyone else still
// gets one. Rate limits off: the caps on uploads must hold on their own.
func Test_RumRelay_SlowSendersFromAFewAddresses_DontKeepVisitorsOut(t *testing.T) {
	s := rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(rum_core.DefaultDailyLimit),
		func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusNoContent) }).URL))
	require.Equal(t, http.StatusNoContent, receive(s, "a").Status)
	site := s.sites.value["a"]

	const slow, perAddress = 128, 16
	finish := make([]func() RumAnswer, 0, slow)
	for i := range slow {
		finish = append(finish, slowUpload(s, "a", rumOpenKey, fmt.Sprintf("198.51.100.%d", i/perAddress)))
	}
	// Over half of the web app's 128, an address only gets 4.
	require.Eventually(t, func() bool { return site.uploads.InUse() > slow/2 }, 5*time.Second, time.Millisecond)

	assert.LessOrEqual(t, site.uploads.InUse(), 80)
	assert.Zero(t, site.places.inUse(), "slow senders hold no place at the Site")
	for i := range 100 {
		visitor := fmt.Sprintf("203.0.113.%d", i)
		require.Equal(t, http.StatusNoContent, receiveFrom(s, "a", rumOpenKey, visitor).Status, visitor)
	}
	refused := receiveFrom(s, "a", rumOpenKey, "198.51.100.0")
	assert.Equal(t, RumAnswer{Status: http.StatusServiceUnavailable, RetryAfter: 1}, refused, "one address's own cap")

	for _, end := range finish {
		assert.Contains(t, []int{http.StatusNoContent, http.StatusServiceUnavailable}, end().Status)
	}
	assert.Zero(t, s.uploads.InUse())
	assert.Zero(t, site.uploads.InUse())
}

// 40 addresses with 4 connections each, every one fast enough not to be cut off as slow.
func Test_RumRelay_SlowSendersFromManyAddresses_LoseTheirPlacesToVisitors(t *testing.T) {
	t.Cleanup(uploadslots.SetTimeoutsForTests(time.Minute, time.Minute))
	s := rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(rum_core.DefaultDailyLimit),
		func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusNoContent) }).URL))
	require.Equal(t, http.StatusNoContent, receive(s, "a").Status)
	site := s.sites.value["a"]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(s.Receive(w, r, "a", rumKey, r.Header.Get("X-Visitor")).Status)
	}))
	t.Cleanup(server.Close)

	var slow []net.Conn
	for i := range 160 {
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nOrigin: %s\r\nX-Visitor: 198.51.100.%d\r\n"+
			"Content-Length: 5000\r\n\r\n%s", rumOrigin, i%40, strings.Repeat("x", 3100))
		require.NoError(t, err)
		slow = append(slow, conn)
	}
	require.Eventually(t, func() bool { return site.uploads.InUse() == 128 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, http.StatusServiceUnavailable, receiveFrom(s, "a", rumKey, "203.0.113.200").Status)
	time.Sleep(1100 * time.Millisecond)

	// A visitor's place is free again after it, so each must find the group full.
	var visitors sync.WaitGroup
	for i := range 20 {
		visitors.Go(func() {
			finish := slowUpload(s, "a", rumKey, fmt.Sprintf("203.0.113.%d", i))
			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, http.StatusNoContent, finish().Status, i)
		})
	}
	visitors.Wait()

	require.Eventually(t, func() bool { return site.uploads.InUse() == 108 }, 5*time.Second, time.Millisecond,
		"those cut off end at once")
	assert.Equal(t, 108, s.uploads.InUse())
	for _, conn := range slow {
		_ = conn.Close()
	}
	require.Eventually(t, func() bool { return site.uploads.InUse()+s.uploads.InUse() == 0 }, 5*time.Second, time.Millisecond)
}

// A flood over the Site's ceiling is refused here, but only while the Site says so.
func Test_RumRelay_ARefusedWebAppWithoutLimits_IsntAskedForAgainAtOnce(t *testing.T) {
	var asked atomic.Int64
	var refusing, aboutTheApp atomic.Bool
	s := rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(rum_core.DefaultDailyLimit),
		func(w http.ResponseWriter, _ string) {
			asked.Add(1)
			if !refusing.Load() {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Retry-After", "1")
			if aboutTheApp.Load() {
				w.Header().Set(rum_core.AppRefusedHeader, "1")
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}).URL))
	send := func(key string) (requestsPassedOn int64) {
		before := asked.Load()
		for i := range 30 {
			answer := receiveFrom(s, "a", key, fmt.Sprintf("203.0.113.%d", i))
			assert.Equal(t, RumAnswer{Status: http.StatusTooManyRequests, RetryAfter: 1}, answer)
		}
		return asked.Load() - before
	}
	refusing.Store(true)

	assert.EqualValues(t, 30, send(rumOpenKey), "it may be about one visitor or request")
	aboutTheApp.Store(true)
	assert.EqualValues(t, 30, send(rumKey), "with limits, requests are counted here")
	assert.EqualValues(t, 1, send(rumOpenKey))

	refusing.Store(false)
	require.Eventually(t, func() bool {
		return receiveFrom(s, "a", rumOpenKey, "203.0.113.7").Status == http.StatusNoContent
	}, 1500*time.Millisecond, 10*time.Millisecond)
	for range 30 {
		require.Equal(t, http.StatusNoContent, receiveFrom(s, "a", rumOpenKey, "203.0.113.7").Status)
	}
}

func Test_RumRelay_ARefusalUntilMidnight_IsRememberedForSecondsOnly(t *testing.T) {
	s := rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(rum_core.DefaultDailyLimit),
		func(w http.ResponseWriter, _ string) {
			w.Header().Set("Retry-After", "40000")
			w.Header().Set(rum_core.AppRefusedHeader, "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}).URL))
	assert.Equal(t, 40000, receiveFrom(s, "a", rumOpenKey, "203.0.113.7").RetryAfter)
	assert.InDelta(t, rumRefusedMax.Seconds(), receiveFrom(s, "a", rumOpenKey, "203.0.113.8").RetryAfter, 1)
}

// Visitors who all send at the same moment wait for each other for a short time.
func Test_RumRelay_ManyVisitorsAtTheSameMoment_AreAllServed(t *testing.T) {
	s := rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(rum_core.DefaultDailyLimit),
		func(w http.ResponseWriter, _ string) {
			time.Sleep(10 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		}).URL))
	require.Equal(t, http.StatusNoContent, receive(s, "a").Status)

	var visitors sync.WaitGroup
	var served atomic.Int64
	start := make(chan struct{})
	for i := range 200 {
		visitors.Go(func() {
			<-start
			if receiveFrom(s, "a", rumKey, fmt.Sprintf("203.0.113.%d", i)).Status == http.StatusNoContent {
				served.Add(1)
			}
		})
	}
	close(start)
	visitors.Wait()

	assert.EqualValues(t, 200, served.Load())
	assert.Zero(t, s.uploads.InUse())
	assert.Zero(t, s.sites.value["a"].places.inUse())
}

// Turning the rate limits off for one web app must cost only that web app.
func Test_RumRelay_AnAppWithLimitsOff_CantKeepAnotherOut(t *testing.T) {
	var held atomic.Int64
	release := make(chan struct{})
	s := rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(rum_core.DefaultDailyLimit),
		func(w http.ResponseWriter, key string) {
			if key == rumOpenKey {
				held.Add(1)
				<-release
			}
			w.WriteHeader(http.StatusNoContent)
		}).URL))
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish) // or a failed test would wait for the Site for ever
	var flood sync.WaitGroup
	send := func(requests int, address func(i int) string) {
		for i := range requests {
			flood.Go(func() { receiveFrom(s, "a", rumOpenKey, address(i)) })
		}
	}

	send(16, func(int) string { return "198.51.100.0" })
	require.Eventually(t, func() bool { return held.Load() == rumMaxInFlightPerAddress }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.EqualValues(t, rumMaxInFlightPerAddress, held.Load(), "one address")

	send(60, func(i int) string { return fmt.Sprintf("198.51.100.%d", i+1) })
	require.Eventually(t, func() bool { return held.Load() == rumMaxInFlightPerApp }, 5*time.Second, time.Millisecond)
	for i := range 20 {
		answer := receiveFrom(s, "a", rumKey, fmt.Sprintf("203.0.113.%d", i))
		assert.Equal(t, http.StatusNoContent, answer.Status, "the other web app")
	}
	assert.EqualValues(t, rumMaxInFlightPerApp, held.Load(), "one web app")

	finish()
	flood.Wait()
	assert.Zero(t, s.sites.value["a"].places.inUse())
}

// The Site says how many events it accepted: one address gets a share of the web app's
// events, not all of them.
func Test_RumRelay_OneAddressesEvents_AreAShareOfTheApps(t *testing.T) {
	relay := func(t *testing.T, dailyLimit int64) *RumRelayService {
		return rumService(t, rumSiteRow("a", rumAnsweringSite(t, rumTwoApps(dailyLimit),
			func(w http.ResponseWriter, _ string) {
				w.Header().Set(ingestrelay.RUMEventsHeader, "50")
				w.WriteHeader(http.StatusNoContent)
			}).URL))
	}
	accepted := func(s *RumRelayService, key, address string) (requests int, refusal RumAnswer) {
		for range 20 {
			answer := receiveFrom(s, "a", key, address)
			if answer.Status != http.StatusNoContent {
				return requests, answer
			}
			requests++
		}
		return requests, RumAnswer{}
	}

	t.Run("of the daily limit", func(t *testing.T) {
		s := relay(t, 2000)
		requests, refusal := accepted(s, rumKey, "203.0.113.7")
		assert.Equal(t, 4, requests, "10% of 2,000 events")
		assert.Equal(t, http.StatusTooManyRequests, refusal.Status)
		assert.InDelta(t, 432, refusal.RetryAfter, 5, "when its next event comes back")
		assert.Equal(t, http.StatusNoContent, receiveFrom(s, "a", rumKey, "203.0.113.8").Status, "another visitor")
	})
	t.Run("of the events per second", func(t *testing.T) {
		s := relay(t, rum_core.MaxDailyLimit)
		requests, refusal := accepted(s, rumKey, "203.0.113.7")
		assert.InDelta(t, rum_core.AddressEventsBurst/50, requests, 1)
		assert.Equal(t, RumAnswer{Status: http.StatusTooManyRequests, RetryAfter: 1}, refusal)
	})
	t.Run("not with the rate limits off", func(t *testing.T) {
		requests, _ := accepted(relay(t, 2000), rumOpenKey, "203.0.113.7")
		assert.Equal(t, 20, requests)
	})
}

func Test_RumRelay_NetworkOf_DropsTheLastPart(t *testing.T) {
	for address, want := range map[string]string{
		"203.0.113.77": "203.0.113.0", "2001:db8:1:2:3::4": "2001:db8:1::", "::ffff:203.0.113.77": "203.0.113.0",
		"fe80::1%eth0": "fe80::", "": "", "junk": "",
	} {
		assert.Equal(t, want, networkOf(parseVisitorAddress(address)), address)
	}
}

func Test_SignSiteDocument_AfterARotation_UsesTheNewKey(t *testing.T) {
	svc := newTestSigningKeyService(t)
	require.NoError(t, svc.EnsureActiveKey())
	old, _, err := svc.cachedSigner()
	require.NoError(t, err)

	require.NoError(t, svc.Rotate(&users_models.User{ID: uuid.New(), Role: users_enums.UserRoleAdmin, IsRootAdmin: true}))

	current, _, err := svc.cachedSigner()
	require.NoError(t, err)
	assert.NotEqual(t, old, current)
}

func Benchmark_RumRelay_Refused(b *testing.B) {
	for name, request := range map[string]struct{ site, key, origin, body string }{
		"unknown site":   {"nope", rumKey, rumOrigin, ""},
		"unknown key":    {"a", "obz_rum_nope", rumOrigin, ""},
		"wrong origin":   {"a", rumKey, "https://evil.example.com", ""},
		"address limit":  {"b", rumKey, rumOrigin, "{}"},
		"body too large": {"a", rumKey, rumOrigin, strings.Repeat("x", rum_core.MaxBodyBytes+1)},
	} {
		b.Run(name, func(b *testing.B) {
			s := rumService(b, rumSiteRow("a", rumStub(b, false, nil).URL), rumSiteRow("b", rumStub(b, true, nil).URL))
			r := rumRequest(request.origin, request.body)
			w := httptest.NewRecorder()
			// Uses up address b's burst with a refusal further down the list.
			r.Header.Set("Content-Encoding", "gzip")
			for range rum_core.AddressBurst {
				s.Receive(w, r, "b", rumKey, "203.0.113.7")
			}
			r.Header.Del("Content-Encoding")
			b.ReportAllocs()
			for b.Loop() {
				// "address limit" lets the 20 a second it allows through.
				s.Receive(w, r, request.site, request.key, "203.0.113.7")
			}
		})
	}
}

func Benchmark_RumRelay_Forwarded(b *testing.B) {
	s := rumService(b, rumSiteRow("a", rumStub(b, false, nil).URL))
	body := strings.Repeat("x", 4096)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			answer := s.Receive(httptest.NewRecorder(), rumRequest(rumOrigin, body), "a", rumKey, "203.0.113.7")
			if answer.Status != http.StatusNoContent {
				b.Fatal(answer.Status)
			}
		}
	})
}
