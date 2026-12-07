// Package ingestrelay is what a control plane and a Site agree on for OTLP sent
// through the control plane's relay (POST /ingest/{siteId}/v1/...), for Sites that
// aren't reachable from the senders: the control plane signs each forwarded
// request, and the Site takes it only with a key that allows the relay
// (otlp.RelayMiddleware).
package ingestrelay

import (
	"context"
	"errors"
	"sync"
	"time"

	"obzly/internal/config"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	// Header carries the control plane's signed relay token.
	Header = "X-Obzly-Relay"
	// TokenUse keeps a relay token from passing as any other control plane document.
	TokenUse = "ingest_relay"
	// Lifetime of a relay token: one per forwarded request, used at once.
	Lifetime = 60 * time.Second

	maxClockSkew = 2 * time.Minute
)

// Claims is a relay token: the Site it's for (aud) and the sender's address.
type Claims struct {
	TokenUse string `json:"token_use"`
	ClientIP string `json:"ip"`
	IssuedAt int64  `json:"iat"`
	Expiry   int64  `json:"exp"`
}

var verifiers sync.Map // issuer|jwks|site -> *oidc.IDTokenVerifier

// Verify checks raw against the control plane's JWKS, issuer and this Site's id,
// then that it is a relay token within its lifetime.
func Verify(ctx context.Context, env config.EnvVariables, raw string, now time.Time) (*Claims, error) {
	if !env.SiteExchangeEnabled() {
		return nil, errors.New("this Site isn't behind a control plane")
	}
	token, err := verifier(env).Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	var claims Claims
	if err := token.Claims(&claims); err != nil {
		return nil, err
	}
	switch {
	case claims.TokenUse != TokenUse:
		return nil, errors.New("not a relay token")
	case claims.IssuedAt == 0 || time.Unix(claims.IssuedAt, 0).After(now.Add(maxClockSkew)):
		return nil, errors.New("relay token has no valid iat")
	case claims.Expiry-claims.IssuedAt > int64((Lifetime + maxClockSkew).Seconds()):
		return nil, errors.New("relay token lives too long")
	}
	return &claims, nil
}

func verifier(env config.EnvVariables) *oidc.IDTokenVerifier {
	key := env.ControlPlaneIssuer + "|" + env.ControlPlaneJWKSURL + "|" + env.SiteID
	if cached, ok := verifiers.Load(key); ok {
		v, _ := cached.(*oidc.IDTokenVerifier)
		return v
	}
	keySet := oidc.NewRemoteKeySet(context.Background(), env.ControlPlaneJWKSURL)
	v := oidc.NewVerifier(env.ControlPlaneIssuer, keySet, &oidc.Config{
		ClientID:             env.SiteID,
		SupportedSigningAlgs: []string{oidc.ES256},
	})
	actual, _ := verifiers.LoadOrStore(key, v)
	loaded, _ := actual.(*oidc.IDTokenVerifier)
	return loaded
}
