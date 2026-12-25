package control_plane_controllers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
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
	control_plane_repositories "obzly/internal/features/control_plane/repositories"
	control_plane_services "obzly/internal/features/control_plane/services"
	"obzly/internal/features/ingestrelay"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const relayTestKey = "lb_0123456789abcdef0123456789abcdef"

// relayTestSite is an httptest Site that records what reached it and answers with
// answer (200 by default).
type relayTestSite struct {
	server  *httptest.Server
	hits    atomic.Int64
	mu      sync.Mutex
	request *http.Request
	body    []byte
	answer  func(w http.ResponseWriter)
}

func newRelayTestSite(t *testing.T) *relayTestSite {
	t.Helper()
	s := &relayTestSite{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.request, s.body = r, body
		s.mu.Unlock()
		if s.answer != nil {
			s.answer(w)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.Header().Set("X-Site-Internal", "secret")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-from-site"))
	}))
	t.Cleanup(s.server.Close)
	return s
}

func setupRelayFixture(t *testing.T, site *relayTestSite, relayOn bool) (*gin.Engine, string) {
	t.Helper()
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	t.Cleanup(control_plane_services.SetEgressPolicyForTests(func(net.IP) error { return nil }))

	siteRow := &control_plane_models.Site{
		ID: "relay-" + uuid.NewString()[:8], Name: "Private", ApiURL: site.server.URL, Enabled: true,
		IngestRelay: relayOn, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	repository := &control_plane_repositories.SiteRepository{}
	require.NoError(t, repository.Create(siteRow))

	gin.SetMode(gin.TestMode)
	r := gin.New()
	// No trusted proxies, as TRUSTED_PROXIES unset: X-Forwarded-For is the sender's word.
	require.NoError(t, r.SetTrustedProxies(nil))
	// A service of its own: the shared one may not have reread the Sites yet.
	(&IngestRelayController{relayService: control_plane_services.NewIngestRelayService(
		control_plane_services.GetSigningKeyService(), repository.List)}).RegisterRoutes(r)
	return r, siteRow.ID
}

func postRelay(r http.Handler, siteID, signal, apiKey string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/ingest/"+siteID+"/v1/"+signal, body)
	req.Header.Set("Content-Type", "application/x-protobuf")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := newRecorder()
	r.ServeHTTP(rec, req)
	return rec.ResponseRecorder
}

func Test_IngestRelay_WhenTheSiteHasItOff_NotFoundWithoutReachingTheSite(t *testing.T) {
	site := newRelayTestSite(t)
	r, siteID := setupRelayFixture(t, site, false)

	rec := postRelay(r, siteID, "logs", relayTestKey, strings.NewReader("x"), nil)
	unknown := postRelay(r, "no-such-site", "logs", relayTestKey, strings.NewReader("x"), nil)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, http.StatusNotFound, unknown.Code)
	assert.Zero(t, site.hits.Load())
}

func Test_IngestRelay_ForwardsTheExportSignedAndWithoutTheSendersCredentials(t *testing.T) {
	site := newRelayTestSite(t)
	r, siteID := setupRelayFixture(t, site, true)

	rec := postRelay(r, siteID, "metrics", relayTestKey, strings.NewReader("gzipped-otlp"), map[string]string{
		"Content-Encoding": "gzip", "Cookie": "session=abc", "Authorization": "Bearer user-token",
		"X-Forwarded-For": "198.51.100.1", "Origin": "https://shop.example.com",
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "ok-from-site", rec.Body.String())
	assert.Equal(t, "application/x-protobuf", rec.Header().Get("Content-Type"))
	assert.Empty(t, rec.Header().Get("X-Site-Internal"), "only OTLP response headers come back")

	site.mu.Lock()
	defer site.mu.Unlock()
	assert.Equal(t, "/v1/metrics", site.request.URL.Path)
	assert.Equal(t, "gzipped-otlp", string(site.body), "the body is passed through untouched")
	assert.Equal(t, relayTestKey, site.request.Header.Get("X-API-Key"))
	assert.Equal(t, "gzip", site.request.Header.Get("Content-Encoding"))
	assert.Equal(t, "https://shop.example.com", site.request.Header.Get("Origin"), "for the project's domain filter")
	assert.Empty(t, site.request.Header.Get("Cookie"))
	assert.Empty(t, site.request.Header.Get("Authorization"))
	assert.Empty(t, site.request.Header.Get("X-Forwarded-For"))

	claims := relayTokenClaims(t, site.request.Header.Get(ingestrelay.Header))
	assert.Equal(t, ingestrelay.TokenUse, claims["token_use"])
	assert.Equal(t, siteID, claims["aud"])
	assert.Equal(t, "192.0.2.1", claims["ip"], "the sender's address as the control plane saw it")
}

func Test_IngestRelay_WithoutAKeyShapedKey_UnauthorizedWithoutReachingTheSite(t *testing.T) {
	site := newRelayTestSite(t)
	r, siteID := setupRelayFixture(t, site, true)

	for _, key := range []string{"", "not-a-key", "lb_short"} {
		rec := postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, key)
	}
	assert.Zero(t, site.hits.Load())
}

func Test_IngestRelay_AKeyTheSiteRefused_IsRefusedHereAfterwards(t *testing.T) {
	site := newRelayTestSite(t)
	site.answer = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"this API key lacks the \"relay\" scope"}`))
	}
	r, siteID := setupRelayFixture(t, site, true)
	key := "lb_" + strings.Repeat("ab", 16)

	first := postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil)
	second := postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil)

	assert.Equal(t, http.StatusForbidden, first.Code)
	assert.Contains(t, first.Body.String(), "relay", "the Site's reason reaches the sender")
	assert.Equal(t, http.StatusUnauthorized, second.Code)
	assert.EqualValues(t, 1, site.hits.Load(), "the refused key isn't sent to the Site again")
}

// Sites before v1.3.7 answer 401 when they couldn't verify the relay token (a failed
// JWKS fetch, a clock): that must not block the key for everyone who sends with it.
func Test_IngestRelay_WhenTheSiteOnlyFailedToVerifyTheRelayToken_TheKeyIsNotRemembered(t *testing.T) {
	site := newRelayTestSite(t)
	answers := atomic.Int64{}
	site.answer = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		if answers.Add(1) == 1 { // an old Site
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid control plane relay token"}`))
			return
		}
		if answers.Load() == 2 { // a new one
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"invalid control plane relay token"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	r, siteID := setupRelayFixture(t, site, true)
	key := "lb_" + strings.Repeat("cd", 16)

	for range 2 {
		rec := postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "OTLP senders retry a 503 and drop a 401")
		assert.Equal(t, "5", rec.Header().Get("Retry-After"))
		assert.JSONEq(t, `{"error":"invalid control plane relay token"}`, rec.Body.String())
	}
	assert.Equal(t, http.StatusOK, postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil).Code)
}

func Test_IngestRelay_A401ForTheKeyItself_IsStillRemembered(t *testing.T) {
	site := newRelayTestSite(t)
	site.answer = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid API key"}`))
	}
	r, siteID := setupRelayFixture(t, site, true)
	key := "lb_" + strings.Repeat("ef", 16)

	first := postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil)
	second := postRelay(r, siteID, "logs", key, strings.NewReader("x"), nil)

	assert.Equal(t, http.StatusUnauthorized, first.Code)
	assert.JSONEq(t, `{"error":"invalid API key"}`, first.Body.String(), "the body read for the check is passed on")
	assert.Equal(t, http.StatusUnauthorized, second.Code)
	assert.EqualValues(t, 1, site.hits.Load())
}

func Test_IngestRelay_BodyOverTheLimit_Returns413(t *testing.T) {
	site := newRelayTestSite(t)
	r, siteID := setupRelayFixture(t, site, true)
	tooBig := bytes.Repeat([]byte("x"), int(control_plane_services.GetIngestRelayService().MaxBodyBytes())+1)

	declared := postRelay(r, siteID, "logs", relayTestKey, bytes.NewReader(tooBig), nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, declared.Code)
	assert.Zero(t, site.hits.Load())

	// Chunked: no length up front, cut off while streaming.
	chunked := postRelay(r, siteID, "logs", relayTestKey, io.MultiReader(bytes.NewReader(tooBig)), nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, chunked.Code)
}

func Test_IngestRelay_TheSitesRetryAnswerReachesTheSender(t *testing.T) {
	site := newRelayTestSite(t)
	site.answer = func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("partial-success"))
	}
	r, siteID := setupRelayFixture(t, site, true)

	rec := postRelay(r, siteID, "traces", relayTestKey, strings.NewReader("x"), nil)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "7", rec.Header().Get("Retry-After"))
	assert.Equal(t, "partial-success", rec.Body.String())
}

func Test_IngestRelay_WhenTheSiteIsDown_Returns503WithRetryAfter(t *testing.T) {
	site := newRelayTestSite(t)
	r, siteID := setupRelayFixture(t, site, true)
	site.server.Close()

	rec := postRelay(r, siteID, "logs", relayTestKey, strings.NewReader("x"), nil)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
}

func relayTokenClaims(t *testing.T, raw string) map[string]any {
	t.Helper()
	parts := strings.Split(raw, ".")
	require.Len(t, parts, 3, "a signed JWT")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(payload, &claims))
	return claims
}
