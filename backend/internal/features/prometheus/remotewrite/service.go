package prometheus_remotewrite

import (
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

	"github.com/google/uuid"

	"github.com/prometheus/prometheus/prompb"
)

// maxSamplesPerWrite is far above real agents' batches (low thousands).
const maxSamplesPerWrite = 200_000

type WriteErrorCode string

const (
	WriteErrorUnauthenticated WriteErrorCode = "UNAUTHENTICATED"
	WriteErrorInvalidArgument WriteErrorCode = "INVALID_ARGUMENT"
	// The two retryable ones: the ingest buffer is full or unreachable.
	WriteErrorResourceExhausted WriteErrorCode = "RESOURCE_EXHAUSTED"
	WriteErrorUnavailable       WriteErrorCode = "UNAVAILABLE"
)

type WriteError struct {
	Code    WriteErrorCode
	Message string
	// RetryAfter: when a throttled write may be sent again; 0 is the default.
	RetryAfter time.Duration
}

func (e *WriteError) Error() string {
	return e.Message
}

type RemoteWriteService struct {
	apiKeyService *api_keys.ApiKeyService
}

// Write resolves the project from apiKey and stores the request's samples.
func (s *RemoteWriteService) Write(apiKey string, request *prompb.WriteRequest) (accepted, rejected int, err error) {
	projectID, err := s.Resolve(apiKey)
	if err != nil {
		return 0, 0, err
	}
	return s.WriteForProject(projectID, request)
}

// Resolve returns the project apiKey writes to; the key is the only way to
// name one.
func (s *RemoteWriteService) Resolve(apiKey string) (uuid.UUID, error) {
	if apiKey == "" {
		return uuid.Nil, &WriteError{
			Code:    WriteErrorUnauthenticated,
			Message: "API key required for remote-write ingestion",
		}
	}

	resolved, err := s.apiKeyService.ResolveProjectFromApiKey(apiKey)
	if err != nil {
		return uuid.Nil, &WriteError{Code: WriteErrorUnavailable, Message: api_keys.LookupUnavailableMessage}
	}
	if !resolved.IsValid {
		return uuid.Nil, &WriteError{Code: WriteErrorUnauthenticated, Message: "invalid API key"}
	}
	return resolved.ProjectID, nil
}

// WriteForProject stores the request's samples for a project Resolve
// returned. Samples dated outside what a segment can store are dropped and
// counted: remote write has no partial success.
func (s *RemoteWriteService) WriteForProject(
	projectID uuid.UUID,
	request *prompb.WriteRequest,
) (accepted, rejected int, err error) {
	// A project already over its limit is refused before conversion.
	if samples := countSamples(request.Timeseries); samples > 0 {
		if refused, retryAfter := otlp.RefusesSamples(projectID, samples); refused {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.RateLimitReason, samples)
			return 0, 0, samplesRateLimited(retryAfter)
		}
	}
	converted := ConvertTimeSeries(projectID, request.Timeseries, MetadataTypes(request.Metadata))
	if len(converted) == 0 {
		return 0, 0, nil
	}
	// The same rows for a resent request (ingest.RowIDs).
	encoded, err := request.Marshal()
	if err != nil {
		random := uuid.New()
		encoded = random[:]
	}
	ids := ingest.NewRowIDs(projectID, encoded)
	for _, sample := range converted {
		sample.ID = ids.Next()
	}
	converted, rejected = metrics_core.KeepStorable(converted)
	if rejected > 0 {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.InvalidTimestampReason, rejected)
		telemetry.IngestRejectedRows.WithLabelValues(telemetry.SignalMetrics).Add(float64(rejected))
	}
	if broker.Default() != nil {
		var notFinite int
		converted, notFinite = metrics_core.KeepFinite(converted)
		if notFinite > 0 {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.InvalidValueReason, notFinite)
			telemetry.IngestRejectedRows.WithLabelValues(telemetry.SignalMetrics).Add(float64(notFinite))
			rejected += notFinite
		}
	}
	if len(converted) == 0 {
		return 0, rejected, nil
	}
	if len(converted) > maxSamplesPerWrite {
		ingestion.GetTracker().
			Refused(projectID, ingestion.SignalMetrics, ingestion.TooLargeReason, len(converted))
		return 0, 0, &WriteError{
			Code: WriteErrorInvalidArgument,
			Message: fmt.Sprintf(
				"write request contains %d samples, exceeding the %d limit per request",
				len(converted),
				maxSamplesPerWrite,
			),
		}
	}

	if allowed, retryAfter := otlp.TakeSamples(projectID, len(converted)); !allowed {
		ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.RateLimitReason, len(converted))
		return 0, 0, samplesRateLimited(retryAfter)
	}

	entries := map[uuid.UUID][]*metrics_core.MetricSample{projectID: converted}
	if client := broker.Default(); client != nil {
		kept, encoded, refused := ingest.KeepPublishable(converted)
		if refused > 0 {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics, ingestion.RowTooLargeReason, refused)
			telemetry.IngestRejectedRows.WithLabelValues(telemetry.SignalMetrics).Add(float64(refused))
			converted, rejected = kept, rejected+refused
		}
		if err := ingest.PublishEncoded(client, broker.SignalMetrics, projectID, converted, encoded); err != nil {
			ingestion.GetTracker().Refused(projectID, ingestion.SignalMetrics,
				ingestion.PublishRefusalReason(err), len(converted))
			return 0, 0, publishError(err)
		}
	} else if err := metrics_core.GetMetricCoreRepository().StoreSamplesBatch(entries); err != nil {
		return 0, 0, fmt.Errorf("failed to store metric samples: %w", err)
	}

	ingestion.GetTracker().ObserveSamples(projectID, converted)
	telemetry.IngestAcceptedRows.WithLabelValues(telemetry.SignalMetrics).Add(float64(len(converted)))
	return len(converted), rejected, nil
}

// publishError maps a JetStream publish failure to a retryable WriteError.
func publishError(err error) error {
	if errors.Is(err, broker.ErrIngestFull) {
		return &WriteError{Code: WriteErrorResourceExhausted, Message: otlp.IngestBufferFullMessage}
	}
	return &WriteError{Code: WriteErrorUnavailable, Message: otlp.IngestBufferUnavailableMessage}
}

func samplesRateLimited(retryAfter time.Duration) error {
	return &WriteError{
		Code:       WriteErrorResourceExhausted,
		Message:    "project rate limit for metric samples exceeded, retry later",
		RetryAfter: retryAfter,
	}
}

// countSamples counts what ConvertTimeSeries converts (series with a name),
// without converting.
func countSamples(series []prompb.TimeSeries) int {
	samples := 0
	for _, ts := range series {
		for _, label := range ts.Labels {
			if label.Name == "__name__" && label.Value != "" {
				samples += len(ts.Samples)
				break
			}
		}
	}
	return samples
}
