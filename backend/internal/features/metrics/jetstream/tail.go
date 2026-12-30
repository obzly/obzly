package metrics_jetstream

import (
	"log/slog"
	"math"

	"obzly/internal/broker"
	metrics_core "obzly/internal/features/metrics/core"
	metrics_ingester "obzly/internal/features/metrics/ingester"
	"obzly/internal/ingest"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// NewTail serves the metrics rows still pending in JetStream (see
// ingest.Tail), written under dir.
func NewTail(dir string, log *slog.Logger, options ...ingest.TailOption) (*ingest.Tail, error) {
	newWriter := func() (ingest.DeltaWriter, error) { return newDeltaWriter(dir) }
	return ingest.NewTail(broker.SignalMetrics, dir, newWriter, log, options...)
}

// newDeltaWriter is one of the tail's writers, with its own segment writer:
// it buffers one project's rows at a time.
func newDeltaWriter(dir string) (ingest.DeltaWriter, error) {
	writer, err := metrics_ingester.NewSampleOnlyIngester(dir,
		segments.WithMaxRows(math.MaxInt), segments.WithMaxBytes(math.MaxInt64), segments.WithoutMetrics())
	if err != nil {
		return nil, err
	}

	write := func(projectID uuid.UUID, payloads [][]byte) (map[string]*segments.Segment, error) {
		var items []*metrics_core.MetricSample
		for _, payload := range payloads {
			decoded, err := ingest.DecodePayload[*metrics_core.MetricSample](payload)
			if err != nil {
				continue
			}
			for _, item := range decoded {
				item.ProjectID = projectID
			}
			items = append(items, decoded...)
		}
		if len(items) == 0 {
			return map[string]*segments.Segment{}, nil
		}
		if err := writer.StoreSamplesBatch(map[uuid.UUID][]*metrics_core.MetricSample{projectID: items}); err != nil {
			return nil, err
		}
		file, err := writer.WriteFile(projectID)
		if err != nil {
			return nil, err
		}
		return map[string]*segments.Segment{metrics_ingester.MetricSchema.Stream: file}, nil
	}
	return write, nil
}
