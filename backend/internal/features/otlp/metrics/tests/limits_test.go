package otlp_metrics_tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/features/otlp"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

func Test_OtlpHttpExport_WithInvalidApiKey_RefusedWithoutReadingBody(t *testing.T) {
	fixture := SetUpFixture("OTLP Metrics Bad Key Unread")

	req, err := http.NewRequest(http.MethodPost, "/v1/metrics", test_utils.UnreadableBody(t))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-API-Key", "lb_not-a-real-key")
	recorder := httptest.NewRecorder()
	fixture.Router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func Test_OtlpHttpExport_WithSampleOutsideStorableRange_StoresTheOthers(t *testing.T) {
	fixture := SetUpFixture("OTLP Metrics Out Of Range")
	request := BuildGaugeExportRequest("disk_temperature")
	gauge := request.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetGauge()
	// Past MaxInt64 nanoseconds: wraps to 1677, which no segment can hold.
	gauge.DataPoints = append(gauge.DataPoints, &metricsv1.NumberDataPoint{
		TimeUnixNano: 1 << 63,
		Value:        &metricsv1.NumberDataPoint_AsDouble{AsDouble: 1},
	})

	recorder := postOtlpMetrics(t, fixture, fixture.ApiKey.Token, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var response collectormetricsv1.ExportMetricsServiceResponse
	require.NoError(t, proto.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.PartialSuccess)
	assert.Equal(t, int64(1), response.PartialSuccess.RejectedDataPoints)

	require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())
	projectID := uuid.MustParse(fixture.ProjectID)
	from, to := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)
	series, err := metrics_core.GetMetricCoreRepository().
		SelectSeries(context.Background(), projectID, &metrics_core.SelectSeriesRequestDTO{
			Matchers: []metrics_core.MatcherDTO{
				{Name: "__name__", Type: metrics_core.MatchEqual, Value: "disk_temperature"},
			},
			TimeRange: &metrics_core.TimeRangeDTO{From: &from, To: &to},
		})
	require.NoError(t, err)
	require.Len(t, series.Series, 1)
	require.Len(t, series.Series[0].Samples, 1)
}

func Test_OtlpHttpExport_OverProjectSampleRate_Returns429WithRetryAfter(t *testing.T) {
	restore := otlp.SetIngestRatesForTest(1, 1)
	defer restore()
	fixture := SetUpFixture("OTLP Metrics Rate Limit")

	code, retryAfter := http.StatusOK, ""
	for i := 0; i < 10 && code == http.StatusOK; i++ {
		recorder := postOtlpMetrics(t, fixture, fixture.ApiKey.Token, BuildGaugeExportRequest("rate_limited_gauge"))
		code, retryAfter = recorder.Code, recorder.Header().Get("Retry-After")
	}

	require.Equal(t, http.StatusTooManyRequests, code)
	assert.NotEmpty(t, retryAfter)
}

// A throttled project's export is refused before it is converted: an export
// over the per-request sample limit, which conversion would find, gets the
// retryable 429 instead of 400.
func Test_OtlpHttpExport_WhileThrottled_RefusedBeforeConversion(t *testing.T) {
	restore := otlp.SetIngestRatesForTest(1, 1)
	defer restore()
	fixture := SetUpFixture("OTLP Metrics Throttled Before Conversion")
	for i := 0; i < 10; i++ {
		recorder := postOtlpMetrics(t, fixture, fixture.ApiKey.Token, BuildGaugeExportRequest("throttled_gauge"))
		if recorder.Code == http.StatusTooManyRequests {
			break
		}
	}
	oversized := BuildGaugeExportRequest("throttled_gauge")
	gauge := oversized.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetGauge()
	point := gauge.DataPoints[0]
	for range 200_001 {
		gauge.DataPoints = append(gauge.DataPoints, point)
	}

	recorder := postOtlpMetrics(t, fixture, fixture.ApiKey.Token, oversized)

	assert.Equal(t, http.StatusTooManyRequests, recorder.Code, recorder.Body.String())
	assert.NotEmpty(t, recorder.Header().Get("Retry-After"))
}
