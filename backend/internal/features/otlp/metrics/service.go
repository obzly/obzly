package otlp_metrics

import (
	"context"
	"errors"
	"fmt"
	"time"

	"obzly/internal/broker"
	api_keys "obzly/internal/features/api_keys"
	"obzly/internal/features/ingestion"
	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/features/otlp"
	"obzly/internal/ingest"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/google/uuid"

	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// maxSamplesPerExport bounds one export request. It counts converted samples,
// since one histogram point can become a dozen or more.
const maxSamplesPerExport = 200_000

const (
	deltaTotalsTimeout            = 5 * time.Second
	deltaTotalsUnavailableMessage = "delta temporality totals are unavailable, retry later"
)

type ExportErrorCode string

const (
	ExportErrorUnauthenticated ExportErrorCode = "UNAUTHENTICATED"
	ExportErrorInvalidArgument ExportErrorCode = "INVALID_ARGUMENT"
	// The two retryable ones: the ingest buffer is full or unreachable.
	ExportErrorResourceExhausted ExportErrorCode = "RESOURCE_EXHAUSTED"
	ExportErrorUnavailable       ExportErrorCode = "UNAVAILABLE"
)

type ExportError struct {
	Code    ExportErrorCode
	Message string
	// RetryAfter: when a throttled export may be sent again; 0 is the default.
	RetryAfter time.Duration
}

func (e *ExportError) Error() string {
	return e.Message
}

type OtlpMetricsService struct {
	apiKeyService *api_keys.ApiKeyService
	deltaTotals   DeltaTotals
}

// Export resolves the project from apiKey and stores the converted samples.
func (s *OtlpMetricsService) Export(
	apiKey string,
	resourceMetrics []*metricsv1.ResourceMetrics,
) (accepted, rejected int, err error) {
	projectID, err := s.Resolve(apiKey)
	if err != nil {
		return 0, 0, err
	}
	return s.ExportForProject(projectID, resourceMetrics)
}

// Resolve returns the project apiKey sends to. The key is always required:
// OTLP has no other place to name a project.
func (s *OtlpMetricsService) Resolve(apiKey string) (uuid.UUID, error) {
	if apiKey == "" {
		return uuid.Nil, &ExportError{
			Code:    ExportErrorUnauthenticated,
			Message: "API key required for OTLP ingestion",
		}
	}

	resolved, err := s.apiKeyService.ResolveProjectFromApiKey(apiKey)
	if err != nil {
		return uuid.Nil, &ExportError{Code: ExportErrorUnavailable, Message: api_keys.LookupUnavailableMessage}
	}
	if !resolved.IsValid {
		return uuid.Nil, &ExportError{Code: ExportErrorUnauthenticated, Message: "invalid API key"}
	}
	return resolved.ProjectID, nil
}

// ExportForProject stores the converted samples for a project Resolve
// returned.
func (s *OtlpMetricsService) ExportForProject(
	projectID uuid.UUID,
	resourceMetrics []*metricsv1.ResourceMetrics,
) (accepted, rejected int, err error) {
	// Each data point becomes at least one sample: a project already over its
	// limit is refused before the request is converted.
	if points := CountDataPoints(resourceMetrics); points > 0 {
		if refused, retryAfter := otlp.RefusesSamples(projectID, points); refused {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.RateLimitReason, points)
			return 0, 0, rateLimited(retryAfter)
		}
	}
	conversion := ConvertResourceMetrics(projectID, resourceMetrics)
	converted := conversion.Samples
	leftOut := ingestion.NewLeftOut(projectID, ingestion.SignalMetrics)
	ids := otlp.RowIDs(
		projectID,
		&collectormetricsv1.ExportMetricsServiceRequest{ResourceMetrics: resourceMetrics},
	)
	for _, sample := range converted {
		sample.ID = ids.Next()
	}
	converted, outOfRange := metrics_core.KeepStorable(converted)
	if outOfRange > 0 {
		conversion.Delta, _ = metrics_core.KeepStorable(conversion.Delta)
		leftOut.Add(ingestion.InvalidTimestampReason, outOfRange)
	}
	if broker.Default() != nil {
		var notFinite int
		converted, notFinite = metrics_core.KeepFinite(converted)
		leftOut.Add(ingestion.InvalidValueReason, notFinite)
	}
	// Only when the sender won't send the request again.
	countLeftOut := func() int {
		leftOut.Count()
		total := conversion.Rejected + leftOut.Total()
		telemetry.IngestRejectedRows.WithLabelValues(telemetry.SignalMetrics).Add(float64(total))
		return total
	}
	if len(converted) == 0 {
		return 0, countLeftOut(), nil
	}
	if len(converted) > maxSamplesPerExport {
		countLeftOut()
		ingestion.GetTracker().
			Refused(projectID, ingestion.SignalMetrics, ingestion.TooLargeReason, len(converted))
		return 0, 0, &ExportError{
			Code: ExportErrorInvalidArgument,
			Message: fmt.Sprintf(
				"export converts to %d samples, exceeding the %d limit per request",
				len(converted),
				maxSamplesPerExport,
			),
		}
	}
	if allowed, retryAfter := otlp.TakeSamples(projectID, len(converted)); !allowed {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.RateLimitReason, len(converted))
		return 0, 0, rateLimited(retryAfter)
	}
	undo, err := s.makeCumulative(projectID, conversion.Delta)
	if err != nil {
		return 0, 0, err
	}
	converted, overflowed := withoutOverflowed(converted, conversion.Delta)
	leftOut.Add(ingestion.InvalidValueReason, overflowed)
	if len(converted) == 0 {
		return 0, countLeftOut(), nil
	}

	entries := map[uuid.UUID][]*metrics_core.MetricSample{projectID: converted}
	if client := broker.Default(); client != nil {
		kept, encoded, tooLarge := ingest.KeepPublishable(converted)
		converted = kept
		leftOut.Add(ingestion.RowTooLargeReason, tooLarge)
		if err := ingest.PublishEncoded(client, broker.SignalMetrics, projectID, converted, encoded); err != nil {
			s.undoCumulative(undo)
			ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics,
				ingestion.PublishRefusalReason(err), len(converted))
			return 0, 0, publishError(err)
		}
	} else if err := metrics_core.GetMetricCoreRepository().StoreSamplesBatch(entries); err != nil {
		s.undoCumulative(undo)
		return 0, 0, fmt.Errorf("failed to store metric samples: %w", err)
	}

	ingestion.GetTracker().ObserveResourceMetrics(projectID, resourceMetrics)
	telemetry.IngestAcceptedRows.WithLabelValues(telemetry.SignalMetrics).Add(float64(len(converted)))
	return len(converted), countLeftOut(), nil
}

// makeCumulative turns delta samples into running totals. Without Valkey the
// request is refused as retryable rather than stored with wrong numbers.
func (s *OtlpMetricsService) makeCumulative(
	projectID uuid.UUID,
	deltas []*metrics_core.MetricSample,
) ([]DeltaIncrement, error) {
	if len(deltas) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), deltaTotalsTimeout)
	defer cancel()
	undo, err := toCumulative(ctx, s.deltaTotals, projectID, deltas)
	if err != nil {
		telemetry.OTLPDeltaSamples.WithLabelValues(telemetry.ResultError).Add(float64(len(deltas)))
		logger.GetLogger().Warn("OTLP delta metrics refused: running totals unavailable",
			"project_id", projectID, "samples", len(deltas), "error", err)
		return nil, &ExportError{Code: ExportErrorUnavailable, Message: deltaTotalsUnavailableMessage}
	}
	telemetry.OTLPDeltaSamples.WithLabelValues(telemetry.ResultOK).Add(float64(len(deltas)))
	return undo, nil
}

// undoCumulative takes back a refused request's increments, so the sender's
// retry doesn't count them twice. Best effort: if this fails too, the
// totals stay high by this request's deltas.
func (s *OtlpMetricsService) undoCumulative(undo []DeltaIncrement) {
	if len(undo) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deltaTotalsTimeout)
	defer cancel()
	if _, err := s.deltaTotals.Add(ctx, undo); err != nil {
		logger.GetLogger().Warn("failed to undo OTLP delta totals after a refused request", "error", err)
	}
}

func rateLimited(retryAfter time.Duration) error {
	return &ExportError{
		Code:       ExportErrorResourceExhausted,
		Message:    "project rate limit for metric samples exceeded, retry later",
		RetryAfter: retryAfter,
	}
}

// publishError maps a JetStream publish failure to a retryable ExportError.
func publishError(err error) error {
	if errors.Is(err, broker.ErrIngestFull) {
		return &ExportError{Code: ExportErrorResourceExhausted, Message: otlp.IngestBufferFullMessage}
	}
	return &ExportError{Code: ExportErrorUnavailable, Message: otlp.IngestBufferUnavailableMessage}
}
