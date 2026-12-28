package otlp_traces

import (
	"errors"
	"fmt"
	"time"

	"obzly/internal/broker"
	"obzly/internal/features/aicontent"
	api_keys "obzly/internal/features/api_keys"
	"obzly/internal/features/ingestion"
	"obzly/internal/features/otlp"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/ingest"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/google/uuid"

	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
)

// maxSpansPerExport is a sanity cap against a misbehaving or malicious client;
// real batches are far smaller.
const maxSpansPerExport = 50_000

// ExportErrorCode is transport-agnostic, so HTTP and gRPC each map it to their
// own status.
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

type OtlpTracesService struct {
	apiKeyService *api_keys.ApiKeyService
}

// Export resolves the project from apiKey and stores the converted spans.
func (s *OtlpTracesService) Export(
	apiKey string,
	resourceSpans []*tracev1.ResourceSpans,
) (accepted, rejected int, err error) {
	projectID, err := s.Resolve(apiKey)
	if err != nil {
		return 0, 0, err
	}
	return s.ExportForProject(projectID, resourceSpans)
}

// Resolve returns the project apiKey sends to. The key is always required:
// OTLP has no other place to name a project.
func (s *OtlpTracesService) Resolve(apiKey string) (uuid.UUID, error) {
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

// ExportForProject stores the converted spans for a project Resolve returned.
func (s *OtlpTracesService) ExportForProject(
	projectID uuid.UUID,
	resourceSpans []*tracev1.ResourceSpans,
) (accepted, rejected int, err error) {

	spanCount := 0
	for _, rs := range resourceSpans {
		for _, ss := range rs.GetScopeSpans() {
			spanCount += len(ss.GetSpans())
		}
	}
	if spanCount == 0 {
		return 0, 0, nil
	}
	if spanCount > maxSpansPerExport {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalTraces, ingestion.TooLargeReason, spanCount)
		return 0, 0, &ExportError{
			Code: ExportErrorInvalidArgument,
			Message: fmt.Sprintf(
				"export contains %d spans, exceeding the %d limit per request",
				spanCount,
				maxSpansPerExport,
			),
		}
	}

	// A project already over its limit is refused before conversion.
	if refused, retryAfter := otlp.RefusesSpans(projectID, spanCount); refused {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalTraces, ingestion.RateLimitReason, spanCount)
		return 0, 0, spansRateLimited(retryAfter)
	}

	converted := ConvertResourceSpans(projectID, resourceSpans)
	ids := otlp.RowIDs(projectID, &collectortracev1.ExportTraceServiceRequest{ResourceSpans: resourceSpans})
	for _, span := range converted {
		span.ID = ids.Next()
	}
	converted, rejected = spans_core.KeepStorable(converted)
	if rejected > 0 {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalTraces, ingestion.InvalidTimestampReason, rejected)
		telemetry.IngestRejectedRows.WithLabelValues(telemetry.SignalSpans).Add(float64(rejected))
	}
	if len(converted) == 0 {
		return 0, rejected, nil
	}
	if allowed, retryAfter := otlp.TakeSpans(projectID, len(converted)); !allowed {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalTraces, ingestion.RateLimitReason, len(converted))
		return 0, 0, spansRateLimited(retryAfter)
	}
	// Prompts and responses never stay on spans; kept ones go to their own stream.
	content := aicontent.ExtractFromSpans(projectID, converted)
	entries := map[uuid.UUID][]*spans_core.Span{projectID: converted}
	if client := broker.Default(); client != nil {
		kept, encoded, refused := ingest.KeepPublishable(converted)
		if refused > 0 {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalTraces, ingestion.RowTooLargeReason, refused)
			telemetry.IngestRejectedRows.WithLabelValues(telemetry.SignalSpans).Add(float64(refused))
			converted, rejected = kept, rejected+refused
		}
		if err := ingest.PublishEncoded(client, broker.SignalSpans, projectID, converted, encoded); err != nil {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalTraces,
				ingestion.PublishRefusalReason(err), len(converted))
			return 0, 0, publishError(err)
		}
	} else if err := spans_core.GetSpanCoreRepository().StoreSpansBatch(entries); err != nil {
		return 0, 0, fmt.Errorf("failed to store spans: %w", err)
	}

	if err := aicontent.Queue(projectID, content); err != nil {
		// The spans are stored; losing kept content doesn't fail the export.
		logger.GetLogger().Warn("AI content not stored", "projectId", projectID, "items", len(content), "error", err)
	}
	ingestion.GetTracker().ObserveResourceSpans(projectID, resourceSpans)
	telemetry.IngestAcceptedRows.WithLabelValues(telemetry.SignalSpans).Add(float64(len(converted)))
	return len(converted), rejected, nil
}

func spansRateLimited(retryAfter time.Duration) error {
	return &ExportError{
		Code:       ExportErrorResourceExhausted,
		Message:    "project rate limit for spans exceeded, retry later",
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
