package logs_receiving

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_OriginHost_ReturnsTheBrowsersHost(t *testing.T) {
	for _, tc := range []struct{ origin, referer, want string }{
		{"https://example.com", "", "example.com"},
		{"http://localhost:3000", "", "localhost"},
		{"https://example.com", "https://example.net/page", "example.com"},
		{"", "https://example.com/page?q=1:2", "example.com"},
		{"", "https://example.com:8443/page", "example.com"},
		{"", "https://example.com?q=1", "example.com"},
		{"null", "", "null"},
		{"", "", ""},
	} {
		header := http.Header{}
		if tc.origin != "" {
			header.Set("Origin", tc.origin)
		}
		if tc.referer != "" {
			header.Set("Referer", tc.referer)
		}
		assert.Equal(t, tc.want, OriginHost(header), "%+v", tc)
	}
}
