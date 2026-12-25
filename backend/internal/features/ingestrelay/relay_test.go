package ingestrelay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"obzly/internal/config"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Verify_OnlyRelayTokensForThisSite(t *testing.T) {
	cp := newFakeSigner(t)
	env := config.EnvVariables{SiteID: "site-a", ControlPlaneIssuer: cp.server.URL,
		ControlPlaneJWKSURL: cp.server.URL + "/.well-known/jwks.json"}
	now := time.Now().UTC()

	claims, err := Verify(context.Background(), env, cp.sign(t, cp.claims("site-a", now)), now)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", claims.ClientIP)

	for name, mutate := range map[string]func(map[string]any){
		"sign-in assertion": func(c map[string]any) { delete(c, "token_use"); c["sub"] = "user" },
		"other document":    func(c map[string]any) { c["token_use"] = "site_plan" },
		"other site":        func(c map[string]any) { c["aud"] = "site-b" },
		"other issuer":      func(c map[string]any) { c["iss"] = "https://elsewhere.example.com" },
		"long lifetime":     func(c map[string]any) { c["exp"] = now.Add(time.Hour).Unix() },
		"issued later":      func(c map[string]any) { c["iat"] = now.Add(time.Hour).Unix() },
		"expired": func(c map[string]any) {
			c["iat"], c["exp"] = now.Add(-10*time.Minute).Unix(), now.Add(-9*time.Minute).Unix()
		},
	} {
		claims := cp.claims("site-a", now)
		mutate(claims)
		_, err := Verify(context.Background(), env, cp.sign(t, claims), now)
		assert.Error(t, err, name)
	}

	other := newFakeSigner(t)
	_, err = Verify(context.Background(), env, other.sign(t, other.claims("site-a", now)), now)
	assert.Error(t, err, "signed by another key")
}

// Each token passes for its own use only: a visitor's request must never pass as an
// OTLP export, nor read the list of web apps.
func Test_VerifyUse_OnlyTheUseTheTokenWasSignedFor(t *testing.T) {
	cp := newFakeSigner(t)
	env := config.EnvVariables{SiteID: "site-a", ControlPlaneIssuer: cp.server.URL,
		ControlPlaneJWKSURL: cp.server.URL + "/.well-known/jwks.json"}
	now := time.Now().UTC()
	uses := []string{TokenUse, TokenUseRUM, TokenUseRUMRegistry}

	for _, signed := range append(uses, "") {
		claims := cp.claims("site-a", now)
		if claims["token_use"] = signed; signed == "" {
			delete(claims, "token_use")
		}
		raw := cp.sign(t, claims)
		for _, wanted := range append(uses, "") {
			_, err := VerifyUse(context.Background(), env, raw, now, wanted)
			if signed == wanted && wanted != "" {
				assert.NoError(t, err, signed)
			} else {
				assert.Error(t, err, "signed for %q, wanted %q", signed, wanted)
			}
		}
	}
}

func Test_Verify_OnASiteWithoutAControlPlane_Refuses(t *testing.T) {
	cp := newFakeSigner(t)
	now := time.Now().UTC()

	_, err := Verify(context.Background(), config.EnvVariables{}, cp.sign(t, cp.claims("site-a", now)), now)

	assert.Error(t, err)
}

type fakeSigner struct {
	key    *ecdsa.PrivateKey
	server *httptest.Server
}

func newFakeSigner(t *testing.T) *fakeSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	s := &fakeSigner{key: key}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.ES256), Use: "sig"},
		}})
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *fakeSigner) claims(site string, now time.Time) map[string]any {
	return map[string]any{
		"iss": s.server.URL, "aud": site, "iat": now.Unix(), "nbf": now.Add(-5 * time.Second).Unix(),
		"exp": now.Add(Lifetime).Unix(), "token_use": TokenUse, "ip": "203.0.113.7",
	}
}

func (s *fakeSigner) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: s.key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	require.NoError(t, err)
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return raw
}
