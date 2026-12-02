package posture

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"obzly/internal/features/api_keys"
)

// A plain ingest key, the kind every collector holds, can't resolve findings.
func Test_PostureReceiver_WithAKeyWithoutTheCloudScope_Returns403NamingTheScope(t *testing.T) {
	f := newFixture(t, "Posture scope refused")
	ingestOnly := api_keys.CreateTestApiKey("collector", f.project, f.user.Token, f.router)

	answer := f.post(t, ingestOnly.Token, f.batch(testNow, nil), http.StatusForbidden)

	assert.Contains(t, answer["error"], `"cloud" scope`)
	f.post(t, f.apiKey, f.batch(testNow, nil), http.StatusOK)
}
