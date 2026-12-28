package prometheus_remotewrite_tests

import (
	"math"
	"net/http"
	"strconv"
	"testing"
	"time"

	"obzly/internal/broker"
	"obzly/internal/features/ingestion"
	"obzly/internal/ingest"
	"obzly/internal/ingest/ingesttest"

	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/require"
)

// Prometheus retries 429 only with retry_on_http_429, so a full buffer is 503.
func Test_RemoteWrite_WhenIngestBufferFull_Returns503WithRetryAfter(t *testing.T) {
	ingesttest.StartBroker(t, 2048)
	router, apiKey, _ := setUpFixture("Remote Write JetStream full")
	code, retryAfter := http.StatusNoContent, ""
	for i := 0; i < 20 && code == http.StatusNoContent; i++ {
		// A different sample each time: an identical request is a duplicate
		// the stream drops, which never fills it.
		request := &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{{
			Labels:  []prompb.Label{{Name: "__name__", Value: "fill_total"}},
			Samples: []prompb.Sample{{Value: float64(i), Timestamp: time.Now().UTC().UnixMilli()}},
		}}}
		recorder := postRemoteWrite(t, router, apiKey.Token, request)
		code, retryAfter = recorder.Code, recorder.Header().Get("Retry-After")
	}

	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, strconv.Itoa(ingest.RetryAfterSeconds), retryAfter)
}

// Prometheus writes a staleness marker (a NaN) whenever a series ends, and
// sends a batch answered with 503 again until it is taken.
func Test_RemoteWrite_WithJetStreamAndStalenessMarker_StoresTheOtherSamples(t *testing.T) {
	client := ingesttest.StartBroker(t, 64<<20)
	router, apiKey, _ := setUpFixture("Remote Write JetStream stale")
	series := func(name string, number float64) prompb.TimeSeries {
		return prompb.TimeSeries{
			Labels:  []prompb.Label{{Name: "__name__", Value: name}},
			Samples: []prompb.Sample{{Value: number, Timestamp: time.Now().UTC().UnixMilli()}},
		}
	}
	stale := series("ended", math.Float64frombits(value.StaleNaN))

	recorder := postRemoteWrite(t, router, apiKey.Token, &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{stale}})
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.Zero(t, ingesttest.StreamMessages(t, client, broker.SignalMetrics))

	recorder = postRemoteWrite(t, router, apiKey.Token,
		&prompb.WriteRequest{Timeseries: []prompb.TimeSeries{stale, series("alive", 1)}})
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.EqualValues(t, 1, ingesttest.StreamMessages(t, client, broker.SignalMetrics))
}

// Prometheus sends a refused request again: its NaN was counted each time.
func Test_RemoteWrite_WhenIngestBufferFull_CountsLeftOutSamplesOnlyOnceTaken(t *testing.T) {
	client := ingesttest.StartBroker(t, 2048)
	router, apiKey, projectID := setUpFixture("Remote Write JetStream left out")
	at := time.Now().UTC().UnixMilli()
	request := func(number float64) *prompb.WriteRequest {
		return &prompb.WriteRequest{Timeseries: []prompb.TimeSeries{{
			Labels:  []prompb.Label{{Name: "__name__", Value: "ratio"}},
			Samples: []prompb.Sample{{Value: math.NaN(), Timestamp: at}, {Value: number, Timestamp: at}},
		}}}
	}
	refused := func() int64 { return ingestion.GetTracker().PendingRefused(projectID) }

	taken, code := int64(0), http.StatusNoContent
	for ; code == http.StatusNoContent; taken++ {
		require.Less(t, taken, int64(20))
		code = postRemoteWrite(t, router, apiKey.Token, request(float64(taken))).Code
	}
	taken--
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, taken+1, refused(), "a NaN for each request taken, and the good sample of the refused one")
	for i := range int64(3) {
		require.Equal(t, code, postRemoteWrite(t, router, apiKey.Token, request(float64(taken))).Code)
		require.Equal(t, taken+2+i, refused(), "the good sample only")
	}
	require.EqualValues(t, taken, ingesttest.StreamMessages(t, client, broker.SignalMetrics))
}
