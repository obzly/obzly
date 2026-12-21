package ingest

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"obzly/internal/broker"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// retainingWriter keeps each project's appended payloads, as a segment
// writer keeps rows, until Flush.
type retainingWriter struct {
	mu       sync.Mutex
	rows     map[uuid.UUID][][]byte
	retained int64
	peak     int64
	flushed  map[uuid.UUID]int
}

// Past the budget the project buffer holding the most is written, whichever
// signal's sink holds it; the others keep theirs.
func Test_SinkHandle_OverTheBudget_FlushesTheLargestBufferOfAnySink(t *testing.T) {
	budget := NewBudget(100)
	logsWriter, spansWriter := newRetainingWriter(), newRetainingWriter()
	logs, spans := newRetainingSink(logsWriter), newRetainingSink(spansWriter)
	logs.SetBudget(budget)
	spans.SetBudget(budget)
	busy, quiet := uuid.New(), uuid.New()

	require.NoError(t, logs.Handle(1, busy, make([]byte, 60), broker.Ack{}))
	require.NoError(t, spans.Handle(2, quiet, make([]byte, 30), broker.Ack{}))
	require.Zero(t, budget.Used()-90, "within the budget nothing is written")
	require.NoError(t, spans.Handle(2, quiet, make([]byte, 30), broker.Ack{}))

	assert.Equal(t, 1, logsWriter.flushes(busy), "the largest buffer, in the other sink")
	assert.Zero(t, spansWriter.flushes(quiet))
	assert.Equal(t, int64(60), budget.Used())
}

// A consumer's MaxAckPending stops deliveries once that many batches are
// unacked; rows waiting for size or age would then wait for good. Half-way
// the shard's largest project buffer is written.
func Test_SinkHandle_ShardHoldsHalfItsMaxAckPending_FlushesItsLargestBuffer(t *testing.T) {
	writer := newRetainingWriter()
	sink := newRetainingSink(writer)
	sink.SetMaxAckPending(10)
	big, small, elsewhere := uuid.New(), uuid.New(), uuid.New()
	for range 3 {
		require.NoError(t, sink.Handle(7, big, []byte("rows"), broker.Ack{}))
	}
	for range 4 {
		require.NoError(t, sink.Handle(8, elsewhere, []byte("rows"), broker.Ack{}))
	}
	require.NoError(t, sink.Handle(7, small, []byte("rows"), broker.Ack{}))
	require.Zero(t, writer.flushes(big))

	require.NoError(t, sink.Handle(7, small, []byte("rows"), broker.Ack{}))

	assert.Equal(t, 1, writer.flushes(big))
	assert.Zero(t, writer.flushes(small))
	assert.Zero(t, writer.flushes(elsewhere), "another shard's count is its own")
	assert.Equal(t, 2, sink.countHeld(7, 0))
}

// The measurement behind INGEST_BUFFER_MAX_BYTES: 200 projects of 4 KB
// batches arriving interleaved, 1 MB each, none reaching the 64 MB target
// before max-age. Without a budget all of it stays in memory.
func Test_SinkHandle_ManyProjects_PeakMemoryStaysWithinTheBudget(t *testing.T) {
	const projects, batches, batchBytes = 200, 256, 4 << 10
	measure := func(budget *Budget) (peakRows, peakHeap int64) {
		writer := newRetainingWriter()
		sink := newRetainingSink(writer)
		sink.SetBudget(budget)
		ids := make([]uuid.UUID, projects)
		for i := range ids {
			ids[i] = uuid.New()
		}
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		base := int64(stats.HeapAlloc)
		for b := range batches {
			for i, projectID := range ids {
				require.NoError(t, sink.Handle(i, projectID, make([]byte, batchBytes), broker.Ack{}))
			}
			if b%32 == 31 {
				runtime.ReadMemStats(&stats)
				peakHeap = max(peakHeap, int64(stats.HeapAlloc)-base)
			}
		}
		writer.mu.Lock()
		defer writer.mu.Unlock()
		return writer.peak, peakHeap
	}

	unbudgetedRows, unbudgetedHeap := measure(nil)
	budgetedRows, budgetedHeap := measure(NewBudget(32 << 20))

	t.Logf("peak rows held: %d MB without a budget, %d MB with 32 MB; heap growth %d MB vs %d MB",
		unbudgetedRows>>20, budgetedRows>>20, unbudgetedHeap>>20, budgetedHeap>>20)
	assert.Equal(t, int64(projects*batches*batchBytes), unbudgetedRows)
	assert.LessOrEqual(t, budgetedRows, int64(32<<20+batchBytes))
}

func Test_DefaultBufferBudget(t *testing.T) {
	assert.Equal(t, int64(3<<30/8), DefaultBufferBudget(3<<30))
	assert.Equal(t, int64(128<<20), DefaultBufferBudget(512<<20))
	assert.Equal(t, int64(1<<30), DefaultBufferBudget(0))
}

func newRetainingWriter() *retainingWriter {
	return &retainingWriter{rows: map[uuid.UUID][][]byte{}, flushed: map[uuid.UUID]int{}}
}

func newRetainingSink(writer *retainingWriter) *Sink {
	appendRows := func(projectID uuid.UUID, data []byte) error {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		writer.rows[projectID] = append(writer.rows[projectID], data)
		writer.retained += int64(len(data))
		writer.peak = max(writer.peak, writer.retained)
		return nil
	}
	return NewSink("logs", appendRows, map[string]Writer{"logs": writer}, 64<<20, time.Hour,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func (w *retainingWriter) Flush(projectID uuid.UUID, seqs segments.IngestSeqs) (*segments.SegmentRecord, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, row := range w.rows[projectID] {
		w.retained -= int64(len(row))
	}
	delete(w.rows, projectID)
	w.flushed[projectID]++
	return &segments.SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", IngestSeqs: seqs}, nil
}

func (w *retainingWriter) Upload(context.Context, *segments.SegmentRecord) error { return nil }

func (w *retainingWriter) Acked([]*segments.SegmentRecord) error { return nil }

func (w *retainingWriter) flushes(projectID uuid.UUID) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushed[projectID]
}
