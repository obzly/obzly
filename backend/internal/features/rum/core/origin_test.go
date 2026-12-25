package rum_core_test

import (
	"testing"

	rum_core "obzly/internal/features/rum/core"

	"github.com/stretchr/testify/assert"
)

func Test_NormalizeOrigin_AcceptsSitesAndCanonicalizesThem(t *testing.T) {
	for in, out := range map[string]string{
		"https://www.example.com":       "https://www.example.com",
		" HTTPS://WWW.Example.com:443 ": "https://www.example.com",
		"https://*.example.com":         "https://*.example.com",
		"https://shop.example.com:8443": "https://shop.example.com:8443",
		"http://localhost:3000":         "http://localhost:3000",
		"http://localhost:80":           "http://localhost",
		"http://127.0.0.1:5173":         "http://127.0.0.1:5173",
		"https://bücher.example":        "https://xn--bcher-kva.example",
		"https://*.bücher.example":      "https://*.xn--bcher-kva.example",
	} {
		normalized, err := rum_core.NormalizeOrigin(in)
		assert.NoError(t, err, in)
		assert.Equal(t, out, normalized, in)
	}
}

func Test_NormalizeOrigin_RefusesAnythingElse(t *testing.T) {
	for _, in := range []string{
		"", "*", "null", "example.com", "https://", "https://*", "https://*.", "https://*.com", "https://*example.com",
		"https://www.*.example.com", "https://*.*.example.com", "https://example.com/", "https://example.com/shop",
		"https://example.com?x=1", "https://user@example.com", "http://www.example.com", "http://localhost.example.com",
		"http://*.localhost", "ftp://example.com", "https://example.com:0", "https://example.com:99999",
		"https://example.com:x", "https://example.com:", "https://example.com.", "https://exa mple.com",
		"https://-example.com", "https://a,https://b",
	} {
		_, err := rum_core.NormalizeOrigin(in)
		assert.ErrorIs(t, err, rum_core.ErrInvalidOrigin, in)
	}
}

func Test_OriginAllowed_MatchesSchemeHostAndPort(t *testing.T) {
	allowed := []string{"https://example.com", "https://*.shop.example.com", "http://localhost:3000"}
	for origin, want := range map[string]bool{
		"https://example.com":                  true,
		"https://EXAMPLE.com:443":              true,
		"https://eu.shop.example.com":          true,
		"https://a.b.shop.example.com":         true,
		"http://localhost:3000":                true,
		"":                                     false,
		"null":                                 false,
		"*":                                    false,
		"http://example.com":                   false,
		"https://example.com:8443":             false,
		"https://www.example.com":              false,
		"https://evil-example.com":             false,
		"https://example.com.evil.com":         false,
		"https://shop.example.com":             false,
		"https://evilshop.example.com":         false,
		"https://.shop.example.com":            false,
		"https://*.shop.example.com":           false,
		"https://eu.shop.example.com:8443":     false,
		"http://eu.shop.example.com":           false,
		"https://eu.shop.example.com.evil.com": false,
		"https://evil.com/.shop.example.com":   false,
		"https://evil.com#.shop.example.com":   false,
		"https://evil.com@a.shop.example.com":  false,
		"http://localhost":                     false,
		"http://localhost:3001":                false,
		"https://example.com https://evil.com": false,
	} {
		assert.Equal(t, want, rum_core.OriginAllowed(origin, allowed), origin)
	}
	assert.False(t, rum_core.OriginAllowed("https://example.com", nil))
	assert.False(t, rum_core.OriginAllowed("https://a.com", []string{"https://*", "https://*.", "*"}))
}
