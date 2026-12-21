package users_middleware

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The refresh endpoint's CSRF check: a page on another origin can't renew a session.
func Test_SameOrigin_AcceptsOnlyThisServersOrigin(t *testing.T) {
	cases := []struct {
		name, origin, host, base string
		dev, want                bool
	}{
		{name: "no Origin header", origin: "", host: "obzly.example.com", want: true},
		{name: "same host", origin: "https://obzly.example.com", host: "obzly.example.com", want: true},
		{
			name: "the public URL behind a proxy", origin: "https://obzly.example.com", host: "10.0.0.5:4005",
			base: "https://obzly.example.com", want: true,
		},
		{name: "another site", origin: "https://contoso.example", host: "obzly.example.com", want: false},
		{name: "another port", origin: "https://obzly.example.com:8443", host: "obzly.example.com", want: false},
		{name: "opaque origin", origin: "null", host: "obzly.example.com", want: false},
		{name: "dev UI on its own port", origin: "http://localhost:5173", host: "localhost:4005", dev: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sameOrigin(tc.origin, tc.host, tc.base, tc.dev))
		})
	}
}
