package logs_jetstream

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
	"obzly/internal/ingest"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Full buffers of several projects flushed at the same moment used to run the
// shared writer database out of memory: a flush failed, and its batches came
// back only after the ack wait. A visitor sending large stacks made it likelier.
func Test_Sink_FullBuffersOfSeveralProjectsFlushedAtOnce_AllAreWrittenOnce(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	dir := t.TempDir()
	writers := map[string]Writer{}
	for _, stream := range []string{logs_core.StreamLogs, logs_core.StreamRUM} {
		store, err := logs_parquetstore.New(dir, logs_parquetstore.WithStream(stream))
		require.NoError(t, err)
		writers[stream], err = store.NewDurableWriter()
		require.NoError(t, err)
	}
	streams := []string{logs_core.StreamRUM, logs_core.StreamRUM, logs_core.StreamLogs, logs_core.StreamLogs}
	sink := NewSink(writers, 1<<40, time.Hour, discardLogger())
	projects := make([]uuid.UUID, len(streams))
	rows := make([]int, len(streams))
	var fill sync.WaitGroup
	for i, stream := range streams {
		projects[i] = uuid.New()
		fill.Go(func() {
			for size := 0; size < 62<<20; {
				payload, count := largePayload(t, stream)
				size += len(payload)
				rows[i] += count
				// A shard each, so that releasing them flushes side by side.
				require.NoError(t, sink.Handle(i, projects[i], payload, broker.NewAck(nil, "", 0)))
			}
		})
	}
	fill.Wait()

	var flushes sync.WaitGroup
	for i := range projects {
		flushes.Go(func() { sink.Release(context.Background(), i) })
	}
	flushes.Wait()

	for i, projectID := range projects {
		written, err := (&segments.SegmentRepository{}).ListByProject(projectID, streams[i])
		require.NoError(t, err)
		require.Len(t, written, 1, "project %d (%s) was flushed", i, streams[i])
		require.EqualValues(t, rows[i], written[0].RowCount, "every row once")
	}
}

// largePayload is one message of rows whose text hardly compresses.
func largePayload(t *testing.T, stream string) ([]byte, int) {
	t.Helper()
	var items []*logs_core.LogItem
	for range 100 {
		text := make([]byte, 8000)
		for i := range text {
			text[i] = byte(' ' + 1 + rand.IntN(94))
		}
		item := &logs_core.LogItem{ID: uuid.New(), Timestamp: time.Now().UTC(), Level: "error"}
		if stream == logs_core.StreamRUM {
			item.Message = "x is undefined"
			item.Fields = map[string]any{"scope_name": logs_core.RUMScope, "error_stack": string(text)}
		} else {
			item.Message, item.Fields = string(text), map[string]any{"service_name": fmt.Sprint(rand.IntN(5))}
		}
		items = append(items, item)
	}
	payloads, err := ingest.EncodePayloads(items)
	require.NoError(t, err)
	require.Len(t, payloads, 1)
	return payloads[0], len(items)
}
