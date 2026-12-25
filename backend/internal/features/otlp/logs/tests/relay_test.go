package otlp_logs_tests

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"obzly/internal/config"
	api_keys "obzly/internal/features/api_keys"
	"obzly/internal/features/ingestrelay"
	"obzly/internal/features/otlp"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const relaySiteID = "relay-site"

func Test_OtlpHttpExport_RelayedWithARelayKey_Accepted(t *testing.T) {
	cp := newRelaySigner(t)
	fixture := SetUpFixture("OTLP Relay Accepted")
	key := api_keys.CreateTestApiKeyWithScopes("Claude Code", uuid.MustParse(fixture.ProjectID),
		fixture.User.Token, fixture.Router, api_keys.ScopeRelay)

	recorder := postRelayedLogs(t, fixture.Router, key.Token, cp.token(t, relaySiteID, "203.0.113.7", nil), "")

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func Test_OtlpHttpExport_RelayedWithoutTheRelayScope_Forbidden(t *testing.T) {
	cp := newRelaySigner(t)
	fixture := SetUpFixture("OTLP Relay No Scope")

	recorder := postRelayedLogs(t, fixture.Router, fixture.ApiKey.Token,
		cp.token(t, relaySiteID, "203.0.113.7", nil), "")

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "Send via control plane")
	assert.Equal(t, http.StatusOK, postOtlpLogs(t, fixture, fixture.ApiKey.Token, BuildExportRequest("direct")).Code,
		"the same key still sends directly")
}

// 503, not 401: the control plane remembers a 401 as a refused key.
func Test_OtlpHttpExport_RelayedWithABadToken_IsRetryable(t *testing.T) {
	cp := newRelaySigner(t)
	fixture := SetUpFixture("OTLP Relay Bad Token")
	key := api_keys.CreateTestApiKeyWithScopes("Claude Code", uuid.MustParse(fixture.ProjectID),
		fixture.User.Token, fixture.Router, api_keys.ScopeRelay)
	stranger := &relaySigner{key: mustKey(t)}

	for name, token := range map[string]string{
		"other site": cp.token(t, "other-site", "203.0.113.7", nil),
		"rum relay token": cp.token(t, relaySiteID, "203.0.113.7", func(c map[string]any) {
			c["token_use"] = ingestrelay.TokenUseRUM
		}),
		"sign-in token":    cp.token(t, relaySiteID, "203.0.113.7", func(c map[string]any) { delete(c, "token_use") }),
		"another signer":   stranger.signWith(t, cp.claims(relaySiteID, "203.0.113.7")),
		"not a JWT at all": "garbage",
	} {
		recorder := postRelayedLogs(t, fixture.Router, key.Token, token, "")
		assert.Equal(t, http.StatusServiceUnavailable, recorder.Code, name)
		assert.NotEmpty(t, recorder.Header().Get("Retry-After"), name)
		assert.Contains(t, recorder.Body.String(), ingestrelay.TokenRefusedMessage, name)
	}
}

func Test_OtlpHttpExport_Relayed_AllowedIPsJudgeTheSignedAddress(t *testing.T) {
	cp := newRelaySigner(t)
	router := CreateOtlpTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProjectWithConfiguration("OTLP Relay IPs "+uuid.NewString()[:8], user, router,
		&projects_testing.ProjectConfigurationDTO{IsFilterByIP: true, AllowedIPs: []string{"203.0.113.7"}})
	key := api_keys.CreateTestApiKeyWithScopes("Claude Code", project.ID, user.Token, router, api_keys.ScopeRelay)

	allowed := postRelayedLogs(t, router, key.Token, cp.token(t, relaySiteID, "203.0.113.7", nil), "")
	assert.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())

	// A forged X-Forwarded-For can't stand in for the address the control plane signed.
	spoofed := postRelayedLogs(t, router, key.Token, cp.token(t, relaySiteID, "198.51.100.9", nil), "203.0.113.7")
	assert.NotEqual(t, http.StatusOK, spoofed.Code)
}

func postRelayedLogs(t *testing.T, router http.Handler, apiKey, token, forwardedFor string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := proto.Marshal(BuildExportRequest("relayed from claude code"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set(ingestrelay.Header, token)
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

// relaySigner is a fake control plane: a JWKS server and its ES256 key.
type relaySigner struct {
	key    *ecdsa.PrivateKey
	server *httptest.Server
}

func newRelaySigner(t *testing.T) *relaySigner {
	t.Helper()
	s := &relaySigner{key: mustKey(t)}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &s.key.PublicKey, KeyID: "k1", Algorithm: string(jose.ES256), Use: "sig"},
		}})
	}))
	t.Cleanup(s.server.Close)
	t.Cleanup(otlp.SetRelayEnvForTests(config.EnvVariables{
		SiteID: relaySiteID, ControlPlaneIssuer: s.server.URL, ControlPlaneJWKSURL: s.server.URL + "/jwks",
	}))
	return s
}

func (s *relaySigner) claims(site, ip string) map[string]any {
	now := time.Now().UTC()
	return map[string]any{
		"iss": s.server.URL, "aud": site, "iat": now.Unix(), "nbf": now.Add(-5 * time.Second).Unix(),
		"exp": now.Add(ingestrelay.Lifetime).Unix(), "token_use": ingestrelay.TokenUse, "ip": ip,
	}
}

func (s *relaySigner) token(t *testing.T, site, ip string, mutate func(map[string]any)) string {
	claims := s.claims(site, ip)
	if mutate != nil {
		mutate(claims)
	}
	return s.signWith(t, claims)
}

func (s *relaySigner) signWith(t *testing.T, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: s.key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	require.NoError(t, err)
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return raw
}

func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}
