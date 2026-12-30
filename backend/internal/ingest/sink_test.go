package ingest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"obzly/internal/broker"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

type countingWriter struct {
	mu      sync.Mutex
	flushes int
	// release, when set, holds every Upload until it is closed.
	release chan struct{}
	uploads int
	// seqs: what each Flush recorded; acked: the segments Acked.
	seqs  []segments.IngestSeqs
	acked []uuid.UUID
	// failFlush: Flush drops the rows and fails.
	failFlush bool
}

// A buffer only an extra lane carries, idle past laneIdleFlush, is flushed at
// once instead of waiting for max-age: its lane was dropped.
func Test_SinkTick_ExtraLaneIdle_FlushesBeforeMaxAge(t *testing.T) {
	writer := &countingWriter{}
	sink := newTestSink(writer)
	projectID := uuid.New()
	extraLane := broker.LaneShard(projectID, 1)
	require.NoError(t, sink.Handle(extraLane, projectID, []byte("rows"), broker.Ack{}))

	sink.Tick(context.Background(), extraLane)
	require.Zero(t, writer.count(), "still getting batches")

	sink.projects[projectID].newest = time.Now().UTC().Add(-laneIdleFlush)
	sink.Tick(context.Background(), extraLane)

	require.Equal(t, 1, writer.count())
}

// The project's own shard (lane 0) waits for max-age however quiet it is.
func Test_SinkTick_ProjectsOwnShardIdle_WaitsForMaxAge(t *testing.T) {
	writer := &countingWriter{}
	sink := newTestSink(writer)
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.Ack{}))

	sink.projects[projectID].newest = time.Now().UTC().Add(-time.Hour / 2)
	sink.Tick(context.Background(), shard)

	require.Zero(t, writer.count())
}

// Held batches get their ack wait restarted every ackProgressEvery, well
// within AckWait.
func Test_SinkTick_BatchesHeldPastProgressInterval_RestartsTheirAckWait(t *testing.T) {
	require.Less(t, 2*ackProgressEvery, AckWait+time.Second, "one lost InProgress is survivable")
	sink := newTestSink(&countingWriter{})
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.Ack{}))
	held := time.Now().UTC().Add(-ackProgressEvery)
	sink.projects[projectID].progressed = held

	sink.Tick(context.Background(), shard)

	require.True(t, sink.projects[projectID].progressed.After(held))
}

// A slow upload doesn't hold the shard: batches keep being taken and
// flushed while up to queuedFlushes wait for theirs, the next flush waits,
// and every batch is acked once its segment is uploaded.
func Test_SinkHandle_UploadsSlow_KeepsTakingBatchesUntilTooManyWait(t *testing.T) {
	writer := &countingWriter{release: make(chan struct{})}
	sink := NewSink("logs", func(uuid.UUID, []byte) error { return nil },
		map[string]Writer{"logs": writer}, 1, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)

	for range queuedFlushes {
		require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.Ack{}))
	}
	require.Equal(t, queuedFlushes, writer.count(), "flushed while the first upload hangs")

	handled := make(chan struct{})
	go func() {
		_ = sink.Handle(shard, projectID, []byte("rows"), broker.Ack{})
		close(handled)
	}()
	select {
	case <-handled:
		t.Fatal("a flush beyond queuedFlushes waits for uploads")
	case <-time.After(200 * time.Millisecond):
	}

	close(writer.release)
	<-handled
	require.Eventually(t, func() bool {
		sink.projects[projectID].mu.Lock()
		defer sink.projects[projectID].mu.Unlock()
		return len(sink.projects[projectID].flushed) == 0
	}, 5*time.Second, 10*time.Millisecond, "every batch uploaded and acked")
	require.Equal(t, queuedFlushes+1, writer.uploadCount())
}

// Releasing a shard waits for its background uploads, so nothing is left
// unacked when another worker takes it.
func Test_SinkRelease_WaitsForBackgroundUploads(t *testing.T) {
	writer := &countingWriter{release: make(chan struct{})}
	sink := NewSink("logs", func(uuid.UUID, []byte) error { return nil },
		map[string]Writer{"logs": writer}, 1, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.Ack{}))

	released := make(chan struct{})
	go func() {
		sink.Release(context.Background(), shard)
		close(released)
	}()
	select {
	case <-released:
		t.Fatal("released before the upload finished")
	case <-time.After(200 * time.Millisecond):
	}
	close(writer.release)
	<-released

	require.Equal(t, 1, writer.uploadCount())
	require.Empty(t, sink.buffers())
}

// A flushed segment records its batches' stream sequences, so a query can
// leave them out of the tail while it is readable and not acked, and they
// are cleared once JetStream confirms the acks.
func Test_SinkRelease_FlushedBatches_RecordTheirSeqsUntilTheAcksAreConfirmed(t *testing.T) {
	writer := &countingWriter{}
	sink := newTestSink(writer)
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.NewAck(nil, "", 7)))
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.NewAck(nil, "", 9)))

	sink.Release(context.Background(), shard)

	writer.mu.Lock()
	defer writer.mu.Unlock()
	require.Equal(t, []segments.IngestSeqs{{7, 9}}, writer.seqs)
	require.Len(t, writer.acked, 1, "the segment is marked acked")
}

// A worker that stops while a consumer has no leader (brokers restart in the
// same upgrade) keeps acking until there is one.
func Test_SinkConfirmAcks_ConsumerGetsItsLeaderLater_ConfirmsTheAcks(t *testing.T) {
	srv, err := broker.StartServer(broker.ServerConfig{Name: "all-1", StoreDir: t.TempDir(), InProcess: true},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})
	client, err := broker.ConnectInProcess(srv, "test")
	require.NoError(t, err)
	t.Cleanup(client.Close)

	writer := &countingWriter{}
	sink := newTestSink(writer)
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), broker.NewAck(client, "acks.1", 7)))
	sink.Release(context.Background(), shard)
	require.Len(t, sink.unacked, 1, "nobody answered the ack")

	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	sink.ConfirmAcks(short)
	require.Len(t, sink.unacked, 1, "gave up in time")

	_, err = client.Conn.Subscribe("acks.1", func(msg *nats.Msg) { _ = msg.Respond(nil) })
	require.NoError(t, err)
	ctx, cancelLong := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelLong()
	sink.ConfirmAcks(ctx)
	require.Empty(t, sink.unacked)
	require.Len(t, writer.acked, 1, "the segment is marked acked")
}

// A consumer that changed leader forgot what it had delivered and sent held
// batches again: a drill stored 4,650 rows twice.
func Test_SinkHandle_BatchDeliveredAgainWhileHeldOrWritten_IsWrittenOnce(t *testing.T) {
	appended := 0
	writer := &countingWriter{}
	sink := NewSink("logs", func(uuid.UUID, []byte) error { appended++; return nil },
		map[string]Writer{"logs": writer}, 1<<30, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	first, second := broker.NewAck(nil, "first", 7), broker.NewAck(nil, "second", 7)

	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), first))
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), second))

	require.Equal(t, 1, appended)
	require.Equal(t, []broker.Ack{second}, sink.projects[projectID].acks, "the consumer knows its newest delivery")
	sink.Release(context.Background(), shard)
	require.Equal(t, []segments.IngestSeqs{{7}}, writer.seqs)

	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), first))
	require.Equal(t, 1, appended, "written already")
	require.Len(t, sink.unacked, 1, "and acked again")
	sink.pruneBatches(time.Now().UTC().Add(storedMemory + time.Minute))
	require.Empty(t, sink.batches)
}

// The uploader reads a flushed batch's acks without the project's lock, so a
// second delivery must not write into them.
func Test_SinkHandle_BatchDeliveredAgainDuringItsUpload_LeavesTheUploadersAcksAlone(t *testing.T) {
	sink := newTestSink(&countingWriter{})
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	first, second := broker.NewAck(nil, "first", 7), broker.NewAck(nil, "second", 7)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), first))
	buf := sink.projects[projectID]
	buf.uploading = true // its uploader is at work
	sink.flush(projectID, buf)
	uploaders := buf.flushed[0].acks

	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), second))

	require.Equal(t, []broker.Ack{first}, uploaders)
	require.Equal(t, []broker.Ack{second}, buf.flushed[0].acks)
}

// Rows a failed flush dropped must be written when their batch comes back.
func Test_SinkHandle_BatchDeliveredAgainAfterAFailedFlush_IsWrittenAgain(t *testing.T) {
	appended := 0
	writer := &countingWriter{failFlush: true}
	sink := NewSink("logs", func(uuid.UUID, []byte) error { appended++; return nil },
		map[string]Writer{"logs": writer}, 1, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	ack := broker.NewAck(nil, "first", 7)
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), ack))

	writer.failFlush = false
	require.NoError(t, sink.Handle(shard, projectID, []byte("rows"), ack))

	require.Equal(t, 2, appended)
	require.Equal(t, 1, writer.count())
}

// A broker back from a power loss without its last writes gives their sequences
// to new batches, which must not be taken for the old ones and only acked.
func Test_SinkHandle_NewBatchWithAReusedSequence_IsWritten(t *testing.T) {
	var appended []string
	writer := &countingWriter{}
	sink := NewSink("logs", func(_ uuid.UUID, data []byte) error { appended = append(appended, string(data)); return nil },
		map[string]Writer{"logs": writer}, 1<<30, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	projectID := uuid.New()
	shard := broker.ShardFor(projectID)
	stored := time.Now().UTC()
	lost := broker.NewAck(nil, "lost", 7).StoredAt(stored)
	stillHeld := broker.NewAck(nil, "held", 7).StoredAt(stored.Add(time.Minute))
	newest := broker.NewAck(nil, "newest", 7).StoredAt(stored.Add(2 * time.Minute))

	require.NoError(t, sink.Handle(shard, projectID, []byte("lost"), lost))
	sink.Release(context.Background(), shard)
	require.NoError(t, sink.Handle(shard, projectID, []byte("held"), stillHeld))
	require.NoError(t, sink.Handle(shard, projectID, []byte("newest"), newest))
	require.NoError(t, sink.Handle(shard, projectID, []byte("newest"), newest))

	require.Equal(t, []string{"lost", "held", "newest"}, appended)
	require.Equal(t, []broker.Ack{stillHeld, newest}, sink.projects[projectID].acks)
}

func newTestSink(writer *countingWriter) *Sink {
	return NewSink("logs", func(uuid.UUID, []byte) error { return nil },
		map[string]Writer{"logs": writer}, 1<<30, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func (w *countingWriter) Flush(projectID uuid.UUID, seqs segments.IngestSeqs) (*segments.SegmentRecord, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failFlush {
		return nil, errors.New("disk full")
	}
	w.flushes++
	w.seqs = append(w.seqs, seqs)
	return &segments.SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", IngestSeqs: seqs}, nil
}

func (w *countingWriter) Upload(context.Context, *segments.SegmentRecord) error {
	if w.release != nil {
		<-w.release
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.uploads++
	return nil
}

func (w *countingWriter) Acked(records []*segments.SegmentRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, record := range records {
		w.acked = append(w.acked, record.ID)
	}
	return nil
}

func (w *countingWriter) uploadCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.uploads
}

func (w *countingWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushes
}
