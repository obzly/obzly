package rum_receiving

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/ingestion"
	"obzly/internal/features/ingestrelay"
	logs_core "obzly/internal/features/logs/core"
	logs_testsupport "obzly/internal/features/logs/testsupport"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	"obzly/internal/util/geoip"
	"obzly/internal/util/rate_limit"
	"obzly/internal/util/requestlog"
	"obzly/internal/util/uploadslots"

	"github.com/gin-gonic/gin"
	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	chrome = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) " +
		"Chrome/149.0.0.0 Safari/537.36"
	shop       = "https://shop.example.com"
	visitorIP  = "203.0.113.77"
	siteID     = "relay-site"
	testClock  = 1_700_000_000_000
	viewID     = "0123456789abcdef"
	validEvent = `{"t":"view","at":1700000000000,"vid":"0123456789abcdef","path":"/","nav":"load"}`
)

// fixture is a Site with one web app; what it queues is kept in rows.
type fixture struct {
	t       testing.TB
	service *Service
	router  *gin.Engine
	app     *rum_core.App
	logs    *bytes.Buffer

	mu   sync.Mutex
	rows []*logs_core.LogItem
}

type sent struct {
	origin  string
	ip      string
	agent   string
	key     string
	headers map[string]string
	body    string
}

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	logs_testsupport.SetupRepository()
	os.Exit(m.Run())
}

func newFixture(t testing.TB, change func(app *rum_core.App)) *fixture {
	t.Helper()
	f := &fixture{t: t, logs: &bytes.Buffer{}, app: &rum_core.App{
		ID: uuid.New(), ProjectID: uuid.New(), Name: "Contoso Shop",
		PublicKey:         rum_core.KeyPrefix + strings.ReplaceAll(uuid.NewString(), "-", ""),
		AllowedOriginsRaw: shop + ",https://*.contoso.example,http://localhost:3000",
		SampleRate:        100, RateLimitsEnabled: true, DailyLimit: rum_core.DefaultDailyLimit,
		TraceEnabled: true, TraceOriginsRaw: "https://api.example.com", RememberSession: true, CountryEnabled: true,
		Enabled: true,
	}}
	if change != nil {
		change(f.app)
	}
	log := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, benchmark := t.(*testing.B); benchmark {
		log = discard()
	}
	f.service = &Service{
		func(key string) (*rum_core.App, bool) { return f.app, f.app.Enabled && key == f.app.PublicKey },
		func() []rum_core.App { return []rum_core.App{*f.app} },
		func() config.EnvVariables { return config.EnvVariables{} },
		rate_limit.NewKeyedLimiter[netip.Prefix](
			rum_core.AddressRequestsPerSecond, rum_core.AddressBurst, rum_core.MaxAddresses),
		newLimits(rum_usage.NewCounter(), "rum:events:test"),
		ingestion.GetTracker(),
		geoip.NewCountryDB(func() string { return "" }, log),
		&pressure{fill: func(context.Context) (float64, error) { return 0, nil }, now: utcNow},
		newBatcher(f.keep, heldMaxBytes, log),
		uploadslots.New(uploadLimits),
		log,
		utcNow,
		func() bool { return true },
	}
	f.service.batcher.start()
	t.Cleanup(f.service.batcher.Stop)

	f.router = gin.New()
	_ = f.router.SetTrustedProxies(nil)
	f.router.Use(requestlog.Middleware(log))
	(&Controller{f.service}).RegisterReceiver(f.router)
	return f
}

func (f *fixture) keep(projectID uuid.UUID, ids []rowID, encoded [][]byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range encoded {
		row := &logs_core.LogItem{}
		if err := json.Unmarshal(encoded[i], row); err != nil {
			return err
		}
		if row.ID != ids[i].RowID() || row.ProjectID != projectID {
			return fmt.Errorf("row %s of project %s is queued as another", row.ID, row.ProjectID)
		}
		f.rows = append(f.rows, row)
	}
	return nil
}

// stored ends the test's requests and returns what was queued.
func (f *fixture) stored() []*logs_core.LogItem {
	f.service.batcher.Stop()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows
}

func (f *fixture) post(events ...string) *httptest.ResponseRecorder {
	return f.send(sent{body: request(events...)})
}

func (f *fixture) send(s sent) *httptest.ResponseRecorder {
	f.t.Helper()
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, f.request(s))
	return recorder
}

// request fills in what a visitor of the shop would send.
func (f *fixture) request(s sent) *http.Request {
	if s.key == "" {
		s.key = f.app.PublicKey
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/rum?key="+s.key, strings.NewReader(s.body))
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	req.Header.Set("Origin", shop)
	if s.origin != "" {
		req.Header.Set("Origin", s.origin)
	}
	req.Header.Set("User-Agent", chrome)
	if s.agent != "" {
		req.Header.Set("User-Agent", s.agent)
	}
	req.RemoteAddr = visitorIP + ":4711"
	if s.ip != "" {
		req.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(s.ip), 4711).String()
	}
	for name, value := range s.headers {
		if value == "" {
			req.Header.Del(name)
			continue
		}
		req.Header.Set(name, value)
	}
	return req
}

// request is a body whose clock reads testClock, from a session of its own.
func request(events ...string) string {
	return fmt.Sprintf(`{"v":1,"now":%d,"sid":"%s","rel":"2026.12.1","events":[%s]}`,
		testClock, sessionID(), strings.Join(events, ","))
}

func sessionID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func rowsOf(rows []*logs_core.LogItem, eventType string) []*logs_core.LogItem {
	var found []*logs_core.LogItem
	for _, row := range rows {
		if row.Fields["event_name"] == rum_core.EventNamePrefix+eventType {
			found = append(found, row)
		}
	}
	return found
}

// controlPlane is a fake one: a key server and its ES256 key.
type controlPlane struct {
	key    *ecdsa.PrivateKey
	server *httptest.Server
}

func newControlPlane(t *testing.T, f *fixture) *controlPlane {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cp := &controlPlane{key: key}
	cp.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.ES256), Use: "sig"},
		}})
	}))
	t.Cleanup(cp.server.Close)
	f.service.env = func() config.EnvVariables {
		return config.EnvVariables{
			SiteID: siteID, ControlPlaneIssuer: cp.server.URL, ControlPlaneJWKSURL: cp.server.URL + "/jwks",
		}
	}
	return cp
}

func (cp *controlPlane) token(t *testing.T, use string, change map[string]any) string {
	t.Helper()
	now := time.Now().UTC()
	claims := map[string]any{
		"iss": cp.server.URL, "aud": siteID, "iat": now.Unix(), "nbf": now.Add(-5 * time.Second).Unix(),
		"exp": now.Add(ingestrelay.Lifetime).Unix(), "token_use": use, "ip": "203.0.113.0",
	}
	for name, value := range change {
		claims[name] = value
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: cp.key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	require.NoError(t, err)
	raw, err := josejwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return raw
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
