// Package logs_jetstream wires logs into the JetStream ingest path: AI tool
// events, kept AI content and RUM events go to their own streams, everything
// else to logs.
package logs_jetstream

import (
	"fmt"
	"log/slog"
	"time"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/ingest"

	"github.com/google/uuid"
)

// Writer is one logs stream's durable writer (logs_parquetstore.DurableWriter).
type Writer interface {
	ingest.Writer
	Append(entries map[uuid.UUID][]*logs_core.LogItem) error
}

// NewSink writes each logs-schema stream's rows (logs_core.StreamOf) to its writer.
func NewSink(writers map[string]Writer, targetBytes int64, maxAge time.Duration, log *slog.Logger) *ingest.Sink {
	appendRows := func(projectID uuid.UUID, data []byte) error {
		items, err := ingest.DecodePayload[*logs_core.LogItem](data)
		if err != nil {
			return err
		}
		for _, item := range items {
			item.ProjectID = projectID
		}

		split := logs_core.SplitStreams(map[uuid.UUID][]*logs_core.LogItem{projectID: items})
		for _, stream := range logs_core.LogSchemaStreams {
			batch := split[stream]
			if len(batch) == 0 {
				continue
			}
			writer, ok := writers[stream]
			if !ok {
				return fmt.Errorf("no writer for the %s stream", stream)
			}
			if err := writer.Append(batch); err != nil {
				return err
			}
		}
		return nil
	}

	ingestWriters := make(map[string]ingest.Writer, len(writers))
	for stream, writer := range writers {
		ingestWriters[stream] = writer
	}
	return ingest.NewSink(broker.SignalLogs, appendRows, ingestWriters, targetBytes, maxAge, log)
}
