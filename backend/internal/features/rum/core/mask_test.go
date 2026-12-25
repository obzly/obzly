package rum_core_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	rum_core "obzly/internal/features/rum/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_MaskPath_SharedCases_MatchTheBrowserScript(t *testing.T) {
	raw, err := os.ReadFile("testdata/mask_paths.json")
	require.NoError(t, err)
	var cases []struct{ In, Out string }
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.NotEmpty(t, cases)

	for _, test := range cases {
		masked := rum_core.MaskPath(test.In)
		assert.Equal(t, test.Out, masked, test.In)
		assert.Equal(t, masked, rum_core.MaskPath(masked), "masking again changes nothing: %s", test.In)
	}
}

func Test_MaskPath_IDsWithoutTheUsualShape_AreMasked(t *testing.T) {
	for in, out := range map[string]string{
		"/u/00000000-0000-0000-0000-000000000000": "/u/{id}",
		"/u/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee": "/u/{id}",
		"/u/DEADBEEF01": "/u/{id}",
		"/u/%31%32%33":  "/u/{id}",
		"/reset/eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln": "/reset/{id}",
		"/u/alexander1842.long@example.com":                "/u/{email}",
		"/#/account/1842":                                  "/",
	} {
		assert.Equal(t, out, rum_core.MaskPath(in), in)
	}
}

func Test_MaskPath_LongPath_IsCutAtACharacter(t *testing.T) {
	masked := rum_core.MaskPath("/" + strings.Repeat("ä", 2000))
	assert.Equal(t, "/"+strings.Repeat("ä", 511), masked)
}

func Test_MaskURL_KeepsOnlyOriginAndMaskedPath(t *testing.T) {
	for in, out := range map[string]string{
		"/api/orders/1842?token=abc":                               "/api/orders/{id}",
		"https://user:secret@API.example.com:443/v1/users/7?x=1#h": "https://api.example.com/v1/users/{id}",
		"http://api.example.com:8080":                              "http://api.example.com:8080/",
		"https://api.example.com?email=alex@example.com":           "https://api.example.com/",
		"https://api.example.com/a?next=https://b@evil.example":    "https://api.example.com/a",
	} {
		masked, ok := rum_core.MaskURL(in)
		assert.True(t, ok, in)
		assert.Equal(t, out, masked, in)
	}
	for _, in := range []string{
		"", "//evil.example/x", "data:text/plain,secret", "blob:https://example.com/x", "file:///etc/passwd",
		"https://", "https://ex ample.com/", "javascript:alert(1)", "https://[::1]/x",
	} {
		_, ok := rum_core.MaskURL(in)
		assert.False(t, ok, in)
	}
}
