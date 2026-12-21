package otlp_traces_tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"obzly/internal/features/otlp"
	spans_core "obzly/internal/features/spans/core"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
)

func Test_OtlpHttpExport_WithInvalidApiKey_RefusedWithoutReadingBody(t *testing.T) {
	fixture := SetUpFixture("OTLP Traces Bad Key Unread")

	req, err := http.NewRequest(http.MethodPost, "/v1/traces", test_utils.UnreadableBody(t))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-API-Key", "lb_not-a-real-key")
	recorder := httptest.NewRecorder()
	fixture.Router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func Test_OtlpHttpExport_WithSpanOutsideStorableRange_StoresTheOthers(t *testing.T) {
	fixture := SetUpFixture("OTLP Traces Out Of Range")
	request := BuildExportRequest("kept span")
	spans := &request.ResourceSpans[0].ScopeSpans[0].Spans
	// Past MaxInt64 nanoseconds: wraps to 1677, which no segment can hold.
	*spans = append(*spans, &tracev1.Span{
		TraceId:           (*spans)[0].TraceId,
		SpanId:            []byte{8, 7, 6, 5, 4, 3, 2, 1},
		Name:              "dropped span",
		StartTimeUnixNano: 1 << 63,
		EndTimeUnixNano:   1<<63 + 1000,
	})

	recorder := postOtlpTraces(t, fixture, fixture.ApiKey.Token, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var response collectortracev1.ExportTraceServiceResponse
	require.NoError(t, proto.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.PartialSuccess)
	assert.Equal(t, int64(1), response.PartialSuccess.RejectedSpans)

	require.NoError(t, spans_core.GetSpanCoreRepository().ForceFlush())
	from, to := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)
	trace, err := spans_core.GetSpanCoreRepository().GetTrace(
		context.Background(), uuid.MustParse(fixture.ProjectID), "0102030405060708090a0b0c0d0e0f10",
		&spans_core.TimeRangeDTO{From: &from, To: &to},
	)
	require.NoError(t, err)
	require.Len(t, trace.Spans, 1)
	assert.Equal(t, "kept span", trace.Spans[0].Name)
}

func Test_OtlpHttpExport_OverProjectSpanRate_Returns429WithRetryAfter(t *testing.T) {
	restore := otlp.SetIngestRatesForTest(1, 1)
	defer restore()
	fixture := SetUpFixture("OTLP Traces Rate Limit")

	code, retryAfter := http.StatusOK, ""
	for i := 0; i < 10 && code == http.StatusOK; i++ {
		recorder := postOtlpTraces(t, fixture, fixture.ApiKey.Token, BuildExportRequest("rate limited span"))
		code, retryAfter = recorder.Code, recorder.Header().Get("Retry-After")
	}

	require.Equal(t, http.StatusTooManyRequests, code)
	assert.NotEmpty(t, retryAfter)
}
