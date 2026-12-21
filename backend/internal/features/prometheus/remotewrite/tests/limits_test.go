package prometheus_remotewrite_tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/features/otlp"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/prompb"
)

func Test_RemoteWrite_WithInvalidApiKey_RefusedWithoutReadingBody(t *testing.T) {
	router, _, _ := setUpFixture("Remote Write Bad Key Unread")

	req, err := http.NewRequest(http.MethodPost, "/api/v1/write", test_utils.UnreadableBody(t))
	require.NoError(t, err)
	req.Header.Set("Content-Encoding", "snappy")
	req.Header.Set("X-API-Key", "lb_not-a-real-key")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func Test_RemoteWrite_WithSampleInYear3000_StoresTheOthers(t *testing.T) {
	router, apiKey, projectID := setUpFixture("Remote Write Year 3000")
	now := time.Now().UTC()
	request := &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{{
		Labels: []prompb.Label{{Name: "__name__", Value: "far_future_gauge"}},
		Samples: []prompb.Sample{
			{Value: 1, Timestamp: time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()},
			{Value: 2, Timestamp: now.UnixMilli()},
		},
	}}}

	recorder := postRemoteWrite(t, router, apiKey.Token, request)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())

	require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())
	from, to := now.Add(-time.Hour), now.Add(time.Hour)
	response, err := metrics_core.GetMetricCoreRepository().
		SelectSeries(context.Background(), projectID, &metrics_core.SelectSeriesRequestDTO{
			Matchers: []metrics_core.MatcherDTO{
				{Name: "__name__", Type: metrics_core.MatchEqual, Value: "far_future_gauge"},
			},
			TimeRange: &metrics_core.TimeRangeDTO{From: &from, To: &to},
		})
	require.NoError(t, err)
	require.Len(t, response.Series, 1)
	require.Len(t, response.Series[0].Samples, 1)
	assert.InDelta(t, 2, response.Series[0].Samples[0].Value, 0.0001)
}

// Prometheus retries 429 only with retry_on_http_429, so throttling is 503.
func Test_RemoteWrite_OverProjectSampleRate_Returns503WithRetryAfter(t *testing.T) {
	restore := otlp.SetIngestRatesForTest(1, 1)
	defer restore()
	router, apiKey, _ := setUpFixture("Remote Write Rate Limit")

	code, retryAfter := http.StatusNoContent, ""
	for i := 0; i < 10 && code == http.StatusNoContent; i++ {
		request := &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{{
			Labels:  []prompb.Label{{Name: "__name__", Value: "rate_limited_total"}},
			Samples: []prompb.Sample{{Value: float64(i), Timestamp: time.Now().UTC().UnixMilli()}},
		}}}
		recorder := postRemoteWrite(t, router, apiKey.Token, request)
		code, retryAfter = recorder.Code, recorder.Header().Get("Retry-After")
	}

	require.Equal(t, http.StatusServiceUnavailable, code)
	assert.NotEmpty(t, retryAfter)
}

// A throttled project's write is refused before it is converted: a write over
// the per-request sample limit gets the retryable 503 instead of 400.
func Test_RemoteWrite_WhileThrottled_RefusedBeforeConversion(t *testing.T) {
	restore := otlp.SetIngestRatesForTest(1, 1)
	defer restore()
	router, apiKey, _ := setUpFixture("Remote Write Throttled Before Conversion")
	now := time.Now().UTC().UnixMilli()
	for i := 0; i < 10; i++ {
		request := &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{{
			Labels:  []prompb.Label{{Name: "__name__", Value: "throttled_total"}},
			Samples: []prompb.Sample{{Value: float64(i), Timestamp: now}},
		}}}
		if postRemoteWrite(t, router, apiKey.Token, request).Code == http.StatusServiceUnavailable {
			break
		}
	}
	samples := make([]prompb.Sample, 200_001)
	for i := range samples {
		samples[i] = prompb.Sample{Value: float64(i), Timestamp: now}
	}
	oversized := &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{{
		Labels: []prompb.Label{{Name: "__name__", Value: "throttled_total"}}, Samples: samples,
	}}}

	recorder := postRemoteWrite(t, router, apiKey.Token, oversized)

	assert.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	assert.NotEmpty(t, recorder.Header().Get("Retry-After"))
}
