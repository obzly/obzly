package control_plane_controllers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	control_plane_models "obzly/internal/features/control_plane/models"
	control_plane_repositories "obzly/internal/features/control_plane/repositories"
	control_plane_services "obzly/internal/features/control_plane/services"
	"obzly/internal/features/ingestrelay"
	rum_core "obzly/internal/features/rum/core"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rumTestKey    = "obz_rum_0123456789abcdef0123456789abcdef"
	rumOpenKey    = "obz_rum_11111111111111111111111111111111" // rate limits off
	rumOffKey     = "obz_rum_22222222222222222222222222222222" // disabled
	rumTestOrigin = "https://shop.example.com"
)

// rumTestSite is a Site with three web apps that records what reached it.
type rumTestSite struct {
	server       *httptest.Server
	registryHits atomic.Int64
	otlpHits     atomic.Int64
	mu           sync.Mutex
	requests     []*http.Request
	bodies       []string
	answer       func(w http.ResponseWriter)
}

func newRumTestSite(t *testing.T) *rumTestSite {
	t.Helper()
	s := &rumTestSite{}
	app := func(key string, limited, enabled bool) rum_core.RegistryApp {
		return rum_core.RegistryApp{
			DailyLimit: rum_core.DefaultDailyLimit,
			Key:        key, AllowedOrigins: []string{rumTestOrigin}, SampleRate: 25, RateLimitsEnabled: limited,
			TraceEnabled: true, TraceOrigins: []string{"https://api.example.com"}, RememberSession: true, Enabled: enabled,
		}
	}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/rum/registry":
			s.registryHits.Add(1)
			if use := relayTokenClaims(t, r.Header.Get(ingestrelay.Header))["token_use"]; use != ingestrelay.TokenUseRUMRegistry {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(rum_core.Registry{Apps: []rum_core.RegistryApp{
				app(rumTestKey, true, true), app(rumOpenKey, false, true), app(rumOffKey, true, false),
			}})
		case "/v1/rum":
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.requests, s.bodies = append(s.requests, r), append(s.bodies, string(body))
			s.mu.Unlock()
			if s.answer != nil {
				s.answer(w)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			s.otlpHits.Add(1)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *rumTestSite) received() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// setupRumFixture serves both relays with state of their own.
func setupRumFixture(t *testing.T, site *rumTestSite, relayOn bool) (*gin.Engine, string) {
	t.Helper()
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	t.Cleanup(control_plane_services.SetEgressPolicyForTests(func(net.IP) error { return nil }))
	row := &control_plane_models.Site{
		ID: "rum-" + uuid.NewString()[:8], Name: "Private", ApiURL: site.server.URL, Enabled: true,
		IngestRelay: true, RumRelay: relayOn, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	repository := &control_plane_repositories.SiteRepository{}
	require.NoError(t, repository.Create(row))
	t.Cleanup(func() { _ = repository.Delete(row.ID) })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	require.NoError(t, r.SetTrustedProxies(nil))
	(&RumRelayController{relayService: control_plane_services.NewRumRelayService(
		control_plane_services.GetSigningKeyService(), repository.List)}).RegisterRoutes(r)
	(&IngestRelayController{relayService: control_plane_services.NewIngestRelayService(
		control_plane_services.GetSigningKeyService(), repository.List)}).RegisterRoutes(r)
	return r, row.ID
}

type rumPost struct {
	key, origin, address string
	body                 io.Reader
	headers              map[string]string
}

func postRum(r http.Handler, siteID string, post rumPost) *httptest.ResponseRecorder {
	if post.body == nil {
		post.body = strings.NewReader(`{"v":1}`)
	}
	req := httptest.NewRequest(http.MethodPost, "/ingest/"+siteID+"/v1/rum?key="+post.key, post.body)
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	if post.origin != "" {
		req.Header.Set("Origin", post.origin)
	}
	if post.address != "" {
		req.RemoteAddr = net.JoinHostPort(post.address, "1234")
	}
	for name, value := range post.headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func getRumConfig(r http.Handler, siteID, key string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ingest/"+siteID+"/v1/rum/config?key="+key, nil))
	return rec
}

func Test_RumRelay_WhenTheSiteHasItOff_LooksLikeAnUnknownKeyAndAsksTheSiteNothing(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, false)

	for _, id := range []string{siteID, "no-such-site"} {
		assert.Equal(t, http.StatusUnauthorized, postRum(r, id, rumPost{key: rumTestKey, origin: rumTestOrigin}).Code)
		assert.Equal(t, http.StatusNotFound, getRumConfig(r, id, rumTestKey).Code)
	}
	assert.Zero(t, site.received())
	assert.Zero(t, site.registryHits.Load())
}

func Test_RumRelay_UnknownOrDisabledKeys_NeverReachTheSite(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)

	for _, key := range []string{"", rumOffKey, "obz_rum_unknown", relayTestKey, strings.Repeat("a", 100_000)} {
		rec := postRum(r, siteID, rumPost{key: key, origin: rumTestOrigin})
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "{}", rec.Body.String())
		config := getRumConfig(r, siteID, key)
		assert.Equal(t, http.StatusNotFound, config.Code)
		assert.Equal(t, "{}", config.Body.String())
		assert.Equal(t, "public, max-age=60", config.Header().Get("Cache-Control"))
	}
	assert.Zero(t, site.received())
	assert.EqualValues(t, 1, site.registryHits.Load(), "the list is read once, whatever strangers send")
}

func Test_RumRelay_WrongMissingOrNullOrigin_NeverReachesTheSite(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)

	for _, origin := range []string{
		"", "null", "https://evil.example.com", "http://shop.example.com", "https://shop.example.com.evil.example",
		"https://shop.example.com:8443",
	} {
		rec := postRum(r, siteID, rumPost{key: rumOpenKey, origin: origin})
		assert.Equal(t, http.StatusBadRequest, rec.Code, origin)
		assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	assert.Zero(t, site.received())
}

func Test_RumRelay_AddressLimit_PerVisitorUnlessTheAppTurnedLimitsOff(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)
	send := func(key, address string, times int) (limited int) {
		for range times {
			// Refused as compressed, so nothing is forwarded and the test stays fast.
			rec := postRum(r, siteID, rumPost{key: key, origin: rumTestOrigin, address: address,
				headers: map[string]string{"Content-Encoding": "gzip"}})
			if rec.Code == http.StatusTooManyRequests {
				assert.Equal(t, "1", rec.Header().Get("Retry-After"))
				limited++
			}
		}
		return limited
	}

	assert.Zero(t, send(rumTestKey, "203.0.113.7", rum_core.AddressBurst))
	assert.Positive(t, send(rumTestKey, "203.0.113.7", 50))
	assert.Zero(t, send(rumTestKey, "203.0.113.8", 10), "another visitor on the same network")
	assert.Zero(t, send(rumTestKey, "2001:db8:1:2::1", rum_core.AddressBurst))
	assert.Positive(t, send(rumTestKey, "2001:db8:1:2:ffff::9", 50), "IPv6 is limited by /64")
	assert.Zero(t, send(rumOpenKey, "203.0.113.7", 200), "limits off")
}

func Test_RumRelay_AppLimit_AcrossAddressesUnlessTurnedOff(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)
	send := func(key string) (limited int) {
		for i := range 2 * rum_core.AppEventsBurst {
			address := net.IPv4(198, 51, byte(i/250), byte(i%250)).String()
			if postRum(r, siteID, rumPost{key: key, origin: rumTestOrigin, address: address,
				headers: map[string]string{"Content-Encoding": "gzip"}}).Code == http.StatusTooManyRequests {
				limited++
			}
		}
		return limited
	}

	assert.Positive(t, send(rumTestKey))
	assert.Zero(t, send(rumOpenKey))
}

func Test_RumRelay_ForwardsOnlyTheDataBrowserAndNetwork(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)

	rec := postRum(r, siteID, rumPost{
		key: rumTestKey, origin: rumTestOrigin, address: "203.0.113.77", body: strings.NewReader("visitor-data"),
		headers: map[string]string{
			"User-Agent": "Mozilla/5.0 " + strings.Repeat("x", 1000), "Cookie": "session=abc",
			"Authorization": "Bearer user-token", "X-API-Key": relayTestKey, "X-Forwarded-For": "198.51.100.1",
			"Referer": "https://shop.example.com/private", "Accept-Language": "de", "Content-Type": "application/json",
			ingestrelay.Header: "forged", "X-Obzly-Session": "x",
		},
	})
	v6 := postRum(r, siteID, rumPost{key: rumTestKey, origin: rumTestOrigin, address: "2001:db8:1:2:3::4"})

	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
	require.Equal(t, http.StatusNoContent, v6.Code)
	site.mu.Lock()
	defer site.mu.Unlock()
	got := site.requests[0]
	assert.Equal(t, "/v1/rum", got.URL.Path)
	assert.Equal(t, "key="+rumTestKey, got.URL.RawQuery)
	assert.Equal(t, "visitor-data", site.bodies[0])
	names := make([]string, 0, len(got.Header))
	for name := range got.Header {
		names = append(names, name)
	}
	slices.Sort(names)
	assert.Equal(t, []string{"Content-Length", "Content-Type", "Origin", "User-Agent", ingestrelay.Header}, names)
	assert.Equal(t, rumTestOrigin, got.Header.Get("Origin"))
	assert.Equal(t, "text/plain;charset=UTF-8", got.Header.Get("Content-Type"))
	assert.Len(t, got.Header.Get("User-Agent"), 512)

	claims := relayTokenClaims(t, got.Header.Get(ingestrelay.Header))
	assert.Equal(t, ingestrelay.TokenUseRUM, claims["token_use"])
	assert.Equal(t, siteID, claims["aud"])
	assert.Equal(t, "203.0.113.0", claims["ip"], "never the full address")
	assert.Equal(t, "2001:db8:1::", relayTokenClaims(t, site.requests[1].Header.Get(ingestrelay.Header))["ip"])
}

func Test_RumRelay_PassesBackOnlyTheStatusAndRetryAfter(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)

	for answered, want := range map[int]int{
		200: 204, 204: 204, 400: 400, 401: 401, 413: 413, 415: 415, 429: 429, 503: 503,
		302: 503, 403: 503, 404: 503, 500: 503,
	} {
		site.answer = func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "7")
			w.Header().Set("Location", "https://internal.example.com")
			w.Header().Set("Set-Cookie", "session=abc")
			w.Header().Set("Access-Control-Allow-Origin", "https://internal.example.com")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("X-Site-Internal", "secret")
			w.Header().Set(ingestrelay.RUMEventsHeader, "3")
			w.WriteHeader(answered)
			if answered != http.StatusNoContent {
				_, _ = w.Write([]byte("internal detail"))
			}
		}
		rec := postRum(r, siteID, rumPost{key: rumOpenKey, origin: rumTestOrigin})

		assert.Equal(t, want, rec.Code, answered)
		assert.Equal(t, []string{"*"}, rec.Header().Values("Access-Control-Allow-Origin"), answered)
		for _, name := range []string{
			"Set-Cookie", "Location", "Access-Control-Allow-Credentials", "X-Site-Internal", ingestrelay.RUMEventsHeader,
		} {
			assert.Empty(t, rec.Header().Get(name), name)
		}
		assert.NotContains(t, rec.Body.String(), "internal")
		if answered == want && (want == 429 || want == 503) {
			assert.Equal(t, "7", rec.Header().Get("Retry-After"))
		}
	}
	// None of those made this replica refuse the key.
	site.answer = nil
	assert.Equal(t, http.StatusNoContent, postRum(r, siteID, rumPost{key: rumOpenKey, origin: rumTestOrigin}).Code)
}

func Test_RumRelay_BadBodies_NeverReachTheSite(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)
	tooBig := bytes.Repeat([]byte("x"), rum_core.MaxBodyBytes+1)
	post := func(body io.Reader, headers map[string]string) int {
		return postRum(r, siteID, rumPost{key: rumTestKey, origin: rumTestOrigin, body: body, headers: headers}).Code
	}

	assert.Equal(t, http.StatusRequestEntityTooLarge, post(bytes.NewReader(tooBig), nil))
	assert.Equal(t, http.StatusRequestEntityTooLarge, post(io.MultiReader(bytes.NewReader(tooBig)), nil), "chunked")
	assert.Equal(t, http.StatusUnsupportedMediaType,
		post(strings.NewReader("x"), map[string]string{"Content-Encoding": "gzip"}))
	assert.Equal(t, http.StatusBadRequest, post(strings.NewReader(""), nil))
	assert.Zero(t, site.received())

	assert.Equal(t, http.StatusNoContent, post(bytes.NewReader(tooBig[1:]), nil), "exactly the limit")
}

// Visitors and the AI relay each have their own share of a Site.
func Test_RumRelay_InFlightCap_IsItsOwn(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)
	release := make(chan struct{})
	site.answer = func(w http.ResponseWriter) { <-release; w.WriteHeader(http.StatusNoContent) }
	// An address each and two web apps: those have caps of their own.
	send := func(i int) int {
		return postRum(r, siteID, rumPost{
			key: []string{rumOpenKey, rumTestKey}[i%2], origin: rumTestOrigin, address: fmt.Sprintf("203.0.113.%d", i),
		}).Code
	}

	var held sync.WaitGroup
	for i := range 32 {
		held.Go(func() { assert.Equal(t, http.StatusNoContent, send(i)) })
	}
	require.Eventually(t, func() bool { return site.received() == 32 }, 5*time.Second, 5*time.Millisecond)

	full := postRum(r, siteID, rumPost{key: rumOpenKey, origin: rumTestOrigin})
	assert.Equal(t, http.StatusServiceUnavailable, full.Code)
	assert.NotEmpty(t, full.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusOK, postRelay(r, siteID, "logs", relayTestKey, strings.NewReader("x"), nil).Code,
		"the AI relay isn't held up")
	assert.EqualValues(t, 1, site.otlpHits.Load())
	assert.Equal(t, 32, site.received())

	close(release)
	held.Wait()
	assert.Equal(t, http.StatusNoContent, send(0), "every place is given back")
}

func Test_RumRelay_WhenTheSiteIsDown_RetryableAndTheConfigStillServed(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)
	require.Equal(t, http.StatusOK, getRumConfig(r, siteID, rumTestKey).Code)
	site.server.Close()

	rec := postRum(r, siteID, rumPost{key: rumTestKey, origin: rumTestOrigin})

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusOK, getRumConfig(r, siteID, rumTestKey).Code)
	assert.Equal(t, http.StatusUnauthorized, postRum(r, siteID, rumPost{key: "obz_rum_x", origin: rumTestOrigin}).Code)
}

func Test_RumRelay_WhenTheSiteWasNeverReached_RetryableNotUnknown(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)
	site.server.Close()

	config := getRumConfig(r, siteID, rumTestKey)

	assert.Equal(t, http.StatusServiceUnavailable, config.Code)
	assert.Equal(t, "no-store", config.Header().Get("Cache-Control"), "a browser must not remember it")
	assert.Equal(t, http.StatusServiceUnavailable, postRum(r, siteID, rumPost{key: rumTestKey, origin: rumTestOrigin}).Code)
}

func Test_RumRelay_Config_OnlyWhatTheScriptNeeds(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)

	rec := getRumConfig(r, siteID, rumTestKey)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"v":1,"sample":25,"trace":true,"traceTo":["https://api.example.com"],"consent":false,"remember":true}`,
		rec.Body.String())
	assert.Equal(t, "public, max-age=300", rec.Header().Get("Cache-Control"))
	assert.Equal(t, []string{"*"}, rec.Header().Values("Access-Control-Allow-Origin"))
	assert.Equal(t, "cross-origin", rec.Header().Get("Cross-Origin-Resource-Policy"))
	assert.Empty(t, rec.Header().Get("Set-Cookie"))
}

func Test_RumRelay_Options_AnswersWithoutLookingAnythingUp(t *testing.T) {
	site := newRumTestSite(t)
	r, siteID := setupRumFixture(t, site, true)

	for _, path := range []string{"/v1/rum", "/v1/rum/config"} {
		req := httptest.NewRequest(http.MethodOptions, "/ingest/"+siteID+path, nil)
		req.Header.Set("Origin", "https://anything.example.com")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Credentials"))
		assert.Equal(t, "GET, POST, OPTIONS", rec.Header().Get("Access-Control-Allow-Methods"))
		assert.Equal(t, "Content-Type", rec.Header().Get("Access-Control-Allow-Headers"))
		assert.Equal(t, "86400", rec.Header().Get("Access-Control-Max-Age"))
	}
	assert.Zero(t, site.registryHits.Load())
}
