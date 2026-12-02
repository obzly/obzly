package otlp

import (
	"time"

	"obzly/internal/config"
	"obzly/internal/telemetry"
	rate_limit "obzly/internal/util/rate_limit"

	"github.com/google/uuid"
)

// ingestBurstMultiplier matches the logs limit's burst.
const ingestBurstMultiplier = 5

var (
	sampleLimiter = rate_limit.NewNamedRateLimiter("ingest:metrics")
	spanLimiter   = rate_limit.NewNamedRateLimiter("ingest:spans")

	samplesPerSecond = func() int { return config.GetEnv().IngestMetricSamplesPerSecond }
	spansPerSecond   = func() int { return config.GetEnv().IngestSpansPerSecond }
)

// TakeSamples admits a request's n metric samples for the project as one
// batch, like the logs limit: refused, the sender retries the whole request
// after retryAfter (429 / RESOURCE_EXHAUSTED).
func TakeSamples(projectID uuid.UUID, n int) (bool, time.Duration) {
	return take(sampleLimiter, projectID, n, samplesPerSecond(), telemetry.SignalMetrics)
}

// TakeSpans is TakeSamples for spans.
func TakeSpans(projectID uuid.UUID, n int) (bool, time.Duration) {
	return take(spanLimiter, projectID, n, spansPerSecond(), telemetry.SignalSpans)
}

// SetIngestRatesForTest replaces the per-project rates until restore runs.
func SetIngestRatesForTest(samples, spans int) (restore func()) {
	previousSamples, previousSpans := samplesPerSecond, spansPerSecond
	samplesPerSecond = func() int { return samples }
	spansPerSecond = func() int { return spans }
	return func() { samplesPerSecond, spansPerSecond = previousSamples, previousSpans }
}

func take(limiter *rate_limit.RateLimiter, projectID uuid.UUID, n, rate int, signal string) (bool, time.Duration) {
	if rate <= 0 || n <= 0 {
		return true, 0
	}
	decision := limiter.TakeBatch(projectID, n, rate, rate*ingestBurstMultiplier)
	if decision.Allowed {
		return true, 0
	}
	telemetry.IngestThrottledRows.WithLabelValues(signal).Add(float64(n))
	return false, decision.RetryAfter
}
