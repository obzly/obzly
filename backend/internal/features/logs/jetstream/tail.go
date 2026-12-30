package logs_jetstream

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	"obzly/internal/ingest"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// NewTail serves the logs-schema streams' rows still pending in JetStream
// (see ingest.Tail), written under dir. Visitors' events are a tail of their
// own: log searches don't read them, and there can be very many.
func NewTail(dir string, log *slog.Logger, options ...ingest.TailOption) (*ingest.Tail, error) {
	newWriter := func() (ingest.DeltaWriter, error) { return newDeltaWriter(dir) }
	options = append(options, ingest.WithSeparateStream(logs_core.StreamRUM, holdsOnlyRUM))
	return ingest.NewTail(broker.SignalLogs, dir, newWriter, log, options...)
}

var rumScopeJSON = []byte(`"` + logs_core.RUMScope + `"`)

// holdsOnlyRUM: the RUM receiver built this batch, and it never mixes its
// events with other rows (every other receiver strips the reserved scope),
// so the first row tells. Batches of logs aren't decoded for this.
func holdsOnlyRUM(payload []byte) bool {
	if !bytes.Contains(payload, rumScopeJSON) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if _, err := decoder.Token(); err != nil {
		return false
	}
	var first logs_core.LogItem
	return decoder.Decode(&first) == nil && logs_core.StreamOf(&first) == logs_core.StreamRUM
}

// newDeltaWriter is one of the tail's writers: its own logs and AI logs
// segment writers, as it buffers one project's rows at a time.
func newDeltaWriter(dir string) (ingest.DeltaWriter, error) {
	writers := map[string]*logs_ingester.LogIngester{}
	for _, stream := range logs_core.LogSchemaStreams {
		writer, err := logs_ingester.NewLogIngesterForStream(dir, stream,
			segments.WithMaxRows(math.MaxInt), segments.WithMaxBytes(math.MaxInt64), segments.WithoutMetrics())
		if err != nil {
			return nil, err
		}
		// The durable writer records these rows' sources; the tail is rebuilt
		// per query and would only add work to it.
		writer.DisableSourceIndex()
		writers[stream] = writer
	}

	write := func(projectID uuid.UUID, payloads [][]byte) (map[string]*segments.Segment, error) {
		var items []*logs_core.LogItem
		for _, payload := range payloads {
			decoded, err := ingest.DecodePayload[*logs_core.LogItem](payload)
			if err != nil {
				continue
			}
			for _, item := range decoded {
				item.ProjectID = projectID
			}
			items = append(items, decoded...)
		}

		files := map[string]*segments.Segment{}
		for stream, batch := range logs_core.SplitStreams(map[uuid.UUID][]*logs_core.LogItem{projectID: items}) {
			if len(batch[projectID]) == 0 {
				continue
			}
			if err := writers[stream].StoreLogsBatch(batch); err != nil {
				return nil, err
			}
			file, err := writers[stream].WriteFile(projectID)
			if err != nil {
				return nil, err
			}
			files[stream] = file
		}
		return files, nil
	}
	return write, nil
}
