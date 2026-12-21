package metrics_promapi_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	api_keys "obzly/internal/features/api_keys"
	metrics_promapi "obzly/internal/features/metrics/promapi"
	"obzly/internal/util/querylimit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One reader can't hold every query slot of a replica: past its own cap a
// call queues, then gets 429.
func Test_PromapiQuery_WhenTheReaderHoldsEverySlot_Returns429(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Reader Limit")
	occupier := querylimit.New(cache.GetCache(), "promapi", config.GetEnv().PrometheusAPIConcurrency, time.Second)
	for range config.GetEnv().PrometheusAPIConcurrency {
		release, err := occupier.Acquire(context.Background(), fixture.owner.UserID)
		require.NoError(t, err)
		t.Cleanup(release)
	}

	started := time.Now().UTC()
	recorder := promapiGet(t, fixture, "query?query=up", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+fixture.owner.Token)
	})

	require.Equal(t, http.StatusTooManyRequests, recorder.Code, recorder.Body.String())
	assert.GreaterOrEqual(t, time.Since(started), 10*time.Second, "it queued first")
	var envelope apiEnvelope
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &envelope))
	assert.Equal(t, "error", envelope.Status)
	assert.Contains(t, envelope.Error, "too many concurrent Prometheus API queries")

	other := setUpFixtureWithKey(t, "Promapi Reader Limit Other")
	recorder = promapiGet(t, other, "query?query=up", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+other.owner.Token)
	})
	assert.Equal(t, http.StatusOK, recorder.Code, "another reader still queries: %s", recorder.Body.String())
}

// A client that left stops its query: the service runs on the request's context.
func Test_PromapiService_WithACanceledContext_StopsTheQuery(t *testing.T) {
	_, _, projectID := setUpFixtureWithData(t, "Promapi Canceled")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := metrics_promapi.GetService().InstantQuery(ctx, projectID, "sum(http_requests_total)", time.Now().UTC())

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// A read key sent as ?api_key= still works, and is taken out of the request
// URL before anything after the sign-in check could log it.
func Test_PromapiQuery_WithTheKeyInTheURL_SucceedsAndScrubsTheKey(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Key In URL")
	readKey := api_keys.CreateTestApiKeyWithScopes("grafana", fixture.projectID, fixture.owner.Token,
		fixture.router, api_keys.ScopeRead).Token
	request, err := http.NewRequest(http.MethodGet,
		"/api/v1/metrics/"+fixture.projectID.String()+"/api/v1/query?query=up&api_key="+readKey, nil)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	fixture.router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.NotContains(t, request.URL.String(), readKey)
	assert.NotContains(t, request.RequestURI, readKey)
	assert.Contains(t, request.URL.RawQuery, "query=up")
}
