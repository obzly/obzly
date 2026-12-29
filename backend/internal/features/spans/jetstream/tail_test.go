package spans_jetstream

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"obzly/internal/broker"
	spans_core "obzly/internal/features/spans/core"
	spans_parquetstore "obzly/internal/features/spans/parquetstore"
	"obzly/internal/ingest"
	"obzly/internal/ingest/ingesttest"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const tailTestTraceID = "0102030405060708090a0b0c0d0e0f10"

// Spans a worker hasn't written yet are in their trace, and once it has
// they are counted once.
func Test_Tail_PendingSpansAreQueryable_AndCountedOnceAfterAWorkerWritesThem(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	client := ingesttest.StartBroker(t, 64<<20)
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tail, err := NewTail(filepath.Join(dir, "tail"), logger)
	require.NoError(t, err)
	store, err := spans_parquetstore.New(dir, spans_parquetstore.WithTail(tail))
	require.NoError(t, err)
	projectID := uuid.New()
	now := time.Now().UTC()
	var spans []*spans_core.Span
	for i := range 3 {
		spans = append(spans, &spans_core.Span{ID: uuid.New(), ProjectID: projectID, TraceID: tailTestTraceID,
			SpanID: uuid.NewString()[:16], Name: "op", ServiceName: "svc",
			StartTime: now.Add(time.Duration(i) * time.Millisecond), EndTime: now.Add(time.Second)})
	}
	require.NoError(t, ingest.Publish(client, broker.SignalSpans, projectID, spans))

	require.Eventually(t, func() bool { return traceSpans(t, store, projectID) == 3 },
		15*time.Second, 100*time.Millisecond, "pending spans are in the trace")

	writer, err := store.NewDurableWriter()
	require.NoError(t, err)
	ingesttest.StartConsumer(t, client, broker.SignalSpans, NewSink(writer, 64<<20, ingesttest.MaxAge, logger))
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		require.LessOrEqual(t, traceSpans(t, store, projectID), 3, "written spans are never counted twice")
		time.Sleep(50 * time.Millisecond)
	}
	require.Eventually(t, func() bool { return ingesttest.StreamMessages(t, client, broker.SignalSpans) == 0 },
		15*time.Second, 100*time.Millisecond, "the worker acknowledged the written spans")
	require.Equal(t, 3, traceSpans(t, store, projectID))
}

// A worker's segment is readable (here on its disk) before it uploads it
// and JetStream confirms its batches' acks: a query in between got the
// spans from both the segment and the tail (a CI run saw 6 of 3). Holding
// the upload holds the worker in that window.
func Test_Tail_SegmentReadableBeforeItsAcks_SpansCountedOnce(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	client := ingesttest.StartBroker(t, 64<<20)
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tail, err := NewTail(filepath.Join(dir, "tail"), logger)
	require.NoError(t, err)
	store, err := spans_parquetstore.New(dir, spans_parquetstore.WithTail(tail))
	require.NoError(t, err)
	projectID := uuid.New()
	now := time.Now().UTC()
	var spans []*spans_core.Span
	for i := range 3 {
		spans = append(spans, &spans_core.Span{ID: uuid.New(), ProjectID: projectID, TraceID: tailTestTraceID,
			SpanID: uuid.NewString()[:16], Name: "op", ServiceName: "svc",
			StartTime: now.Add(time.Duration(i) * time.Millisecond), EndTime: now.Add(time.Second)})
	}
	require.NoError(t, ingest.Publish(client, broker.SignalSpans, projectID, spans))
	require.Eventually(t, func() bool { return traceSpans(t, store, projectID) == 3 },
		15*time.Second, 100*time.Millisecond, "pending spans are in the trace")

	durable, err := store.NewDurableWriter()
	require.NoError(t, err)
	writer := &heldUploads{Writer: durable, started: make(chan struct{}), release: make(chan struct{})}
	ingesttest.StartConsumer(t, client, broker.SignalSpans, NewSink(writer, 64<<20, ingesttest.MaxAge, logger))
	// Cleanups run last first: the consumer's stop waits for the upload.
	t.Cleanup(writer.open)
	select {
	case <-writer.started:
	case <-time.After(15 * time.Second):
		t.Fatal("the worker never flushed")
	}

	for range 5 {
		require.Equal(t, 3, traceSpans(t, store, projectID), "readable segment, acks not confirmed")
		time.Sleep(ingest.TailRefreshAfter / 2)
	}
	// Once the acks are confirmed the segment no longer names its batches,
	// and the tail still held them from a refresh before the acks: a CI run
	// counted 6 here.
	writer.open()
	deadline := time.Now().Add(2 * ingest.TailRefreshAfter)
	for time.Now().Before(deadline) {
		require.Equal(t, 3, traceSpans(t, store, projectID), "acks being confirmed")
		time.Sleep(50 * time.Millisecond)
	}
	require.Zero(t, ingesttest.StreamMessages(t, client, broker.SignalSpans))
	require.Equal(t, 3, traceSpans(t, store, projectID))
}

func traceSpans(t *testing.T, store *spans_parquetstore.SpanParquetStore, projectID uuid.UUID) int {
	t.Helper()
	from, to := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)
	trace, err := store.GetTrace(context.Background(), projectID, tailTestTraceID, &spans_core.TimeRangeDTO{From: &from, To: &to})
	if err != nil || trace == nil {
		return 0
	}
	return len(trace.Spans)
}

// heldUploads holds every Upload until open, telling started on the first.
type heldUploads struct {
	Writer
	started  chan struct{}
	release  chan struct{}
	startOne sync.Once
	openOne  sync.Once
}

func (w *heldUploads) Upload(ctx context.Context, record *segments.SegmentRecord) error {
	w.startOne.Do(func() { close(w.started) })
	<-w.release
	return w.Writer.Upload(ctx, record)
}

func (w *heldUploads) open() {
	w.openOne.Do(func() { close(w.release) })
}
