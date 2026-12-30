// Package ingest is the signal-agnostic half of the JetStream ingest path:
// receivers publish encoded batches, and a worker's Sink writes them to L0
// segments and acks a batch only once its rows are in an uploaded, catalogued
// segment.
package ingest

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/broker"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
)

// uploadTimeout bounds one segment upload.
const uploadTimeout = 2 * time.Minute

const (
	// AckWait is the shard consumers' ack wait. A batch held longer (up to
	// INGEST_L0_MAX_AGE for a quiet project) is kept alive with InProgress
	// every ackProgressEvery. It used to be the max-age plus 10 minutes: a
	// delivery lost while a broker restarted then stayed unseen for 70
	// minutes.
	AckWait          = 5 * time.Minute
	ackProgressEvery = 2 * time.Minute
	// laneIdleFlush: a buffer only extra lanes carry, with no batch for this
	// long, lost its lane (the lane count came down) and is flushed rather
	// than held until max-age.
	laneIdleFlush = time.Minute
	// queuedFlushes: flushed batches of a project waiting for their upload
	// before its next flush waits. Uploads run beside the shard's fetch
	// loop; in the homelab a metrics shard spent a fifth of its time
	// blocked on them (4-5 s per 3.6 MB segment).
	queuedFlushes = 2
	// concurrentUploads: segment uploads one sink runs at once.
	concurrentUploads = 8
	// ackRetryEvery: every owned shard ticks, but while a consumer has no
	// leader the broker refuses its acks at once.
	ackRetryEvery = time.Second
	// storedMemory: how long a written batch is known, to only ack a second
	// delivery of it: past the ack wait of one given up after AckWait.
	storedMemory = 3 * AckWait
)

// ErrUndecodable marks a payload that redelivery can never fix.
var ErrUndecodable = errors.New("undecodable ingest payload")

// Writer is one stream's durable writer: it buffers rows in RAM until
// Flush, and never flushes on its own. Flush records ingestSeqs, the
// batches whose rows the segment holds, until Acked says their acks are
// confirmed (see segments.IngestSeqs).
type Writer interface {
	Flush(projectID uuid.UUID, ingestSeqs segments.IngestSeqs) (*segments.SegmentRecord, error)
	Upload(ctx context.Context, record *segments.SegmentRecord) error
	Acked(records []*segments.SegmentRecord) error
}

// AppendFunc decodes one message and appends its rows to the writers.
type AppendFunc func(projectID uuid.UUID, data []byte) error

// Sink is a broker.ShardHandler. A project's rows flush to L0 segments (one
// per writer with rows) at targetBytes of buffered payload or after maxAge.
type Sink struct {
	signal      string
	appendRows  AppendFunc
	writers     map[string]Writer
	targetBytes int64
	maxAge      time.Duration
	log         *slog.Logger

	mu       sync.Mutex
	projects map[uuid.UUID]*projectBuffer

	// unacked: batches written whose ack JetStream hasn't confirmed,
	// retried every tick until it does or, after AckWait, has redelivered
	// them anyway.
	ackMu      sync.Mutex
	unacked    []unconfirmedAck
	ackFailing bool
	ackRetried time.Time

	uploads chan struct{}

	// budget caps the bytes this worker's sinks hold unflushed (nil: none).
	budget *Budget
	// flushAtPending: a shard holding this many unflushed batches has its
	// largest project buffer flushed, so the consumer's MaxAckPending never
	// stops deliveries while rows wait for size or age (0: never).
	flushAtPending int
	// shardHeld: unflushed batches per shard.
	countMu   sync.Mutex
	shardHeld map[int]int

	// batches: those held here (zero time) or written (when). A consumer that
	// changes leader can forget what it delivered and send a batch again while
	// its first copy is still held: in a drill that stored 4,650 rows twice.
	batchMu       sync.Mutex
	batches       map[broker.BatchID]time.Time
	batchesPruned time.Time
}

// Budget caps the payload bytes several sinks (a worker's signals) hold
// unflushed: past it the project buffer holding the most, of any signal, is
// written first. Each sink capped a project at targetBytes but nothing
// capped their sum, and a worker with many busy projects was OOM-killed.
type Budget struct {
	limit int64
	used  atomic.Int64
	// relief: one goroutine flushes at a time; the others wait for it, which
	// holds their shard's fetch until memory is back under the limit.
	relief  sync.Mutex
	sinksMu sync.Mutex
	sinks   []*Sink
}

// Reasons a buffer is flushed early (ingest_forced_flushes_total).
const (
	forcedByBudget  = "budget"
	forcedByPending = "pending"
)

type unconfirmedAck struct {
	ack   broker.Ack
	since time.Time
	batch *ackedBatch
}

// ackedBatch is one flush's segments and its acks JetStream hasn't
// confirmed yet; when none are left, its segments' IngestSeqs are cleared.
// An ack given up after AckWait never is: its batch is redelivered, and the
// query-time tail must keep leaving it out where this segment is readable.
type ackedBatch struct {
	segments []*segments.SegmentRecord
	left     int
}

// projectBuffer is one project's batches on this worker since its last
// flush. With lanes (docs/INGEST_LANES.md) several of this worker's shards
// can carry the project, and its rows share one writer buffer, so one
// project buffer serves them all: mu serializes them, shards lists them.
// A batch's rows are appended and its ack added under mu, as a flush takes
// the acks and flushes the writer, so a flush covers exactly the batches
// whose rows it writes.
type projectBuffer struct {
	mu     sync.Mutex
	shards map[int]bool
	bytes  int64
	oldest time.Time
	// newest: when the last batch arrived; progressed: when the held
	// batches' ack wait was last restarted.
	newest     time.Time
	progressed time.Time
	acks       []broker.Ack
	flushed    []flushedBatch
	// uploading: a background uploader owns flushed[0] and removes batches
	// as they are acked; nothing else uploads meanwhile. uploaded is
	// signalled (on mu) whenever it removes one or stops.
	uploading bool
	uploaded  *sync.Cond
	// gone: removed from the sink; a goroutine that finds it gone takes a
	// new one.
	gone bool
	// size mirrors bytes for the budget, which reads it without mu.
	size atomic.Int64
	// shardHeld: unflushed batches per shard (lanes put several here).
	shardHeld map[int]int
}

// flushedBatch: segments written but not all uploaded yet (records), and
// the messages whose rows they hold. written: all of its segments.
type flushedBatch struct {
	records []*segments.SegmentRecord
	written []*segments.SegmentRecord
	acks    []broker.Ack
}

// NewSink writes signal's messages through appendRows into writers, keyed
// by the stream name their segments carry.
func NewSink(
	signal string,
	appendRows AppendFunc,
	writers map[string]Writer,
	targetBytes int64,
	maxAge time.Duration,
	log *slog.Logger,
) *Sink {
	return &Sink{
		signal:      signal,
		appendRows:  appendRows,
		writers:     writers,
		targetBytes: targetBytes,
		maxAge:      maxAge,
		log:         log.With("signal", signal),
		projects:    map[uuid.UUID]*projectBuffer{},
		uploads:     make(chan struct{}, concurrentUploads),
		shardHeld:   map[int]int{},
		batches:     map[broker.BatchID]time.Time{},
	}
}

// NewBudget caps the bytes the sinks given it hold unflushed; limit <= 0 is
// no cap.
func NewBudget(limit int64) *Budget {
	return &Budget{limit: limit}
}

// DefaultBufferBudget is INGEST_BUFFER_MAX_BYTES's default: an eighth of the
// container's memory limit, at least 128 MB, or 1 GB without a limit. Rows
// take a few times their JSON in memory until written.
func DefaultBufferBudget(containerBytes int64) int64 {
	const floor, withoutLimit = 128 << 20, 1 << 30
	if containerBytes <= 0 {
		return withoutLimit
	}
	return max(containerBytes/8, floor)
}

// SetBudget makes s hold its unflushed bytes within budget, shared with the
// other sinks given it. Call before the sink handles anything.
func (s *Sink) SetBudget(budget *Budget) {
	if budget == nil {
		return
	}
	s.budget = budget
	budget.sinksMu.Lock()
	budget.sinks = append(budget.sinks, s)
	budget.sinksMu.Unlock()
}

// SetMaxAckPending is the shard consumers' MaxAckPending (<= 0: none): s
// flushes a shard's largest project buffer once half of it is held.
func (s *Sink) SetMaxAckPending(maxAckPending int) {
	s.flushAtPending = max(maxAckPending/2, 0)
}

// Used is the bytes the budget's sinks hold unflushed.
func (b *Budget) Used() int64 {
	return b.used.Load()
}

// Handle buffers one message, then, outside the project's lock, flushes
// early what the shard's pending cap or the worker's budget needs.
func (s *Sink) Handle(shard int, projectID uuid.UUID, data []byte, ack broker.Ack) error {
	held, err := s.buffer(shard, projectID, data, ack)
	if err != nil {
		return err
	}
	if s.flushAtPending > 0 && held >= s.flushAtPending {
		s.relieveShard(shard)
	}
	s.budget.relieve()
	return nil
}

// buffer appends one message's rows and returns how many unflushed batches
// shard holds. Its rows are appended under the project buffer's lock: with
// lanes another shard's flush could otherwise write them before their ack
// is added, and a failed flush would drop them while the ack survives.
func (s *Sink) buffer(shard int, projectID uuid.UUID, data []byte, ack broker.Ack) (int, error) {
	buf := s.lockedBuffer(shard, projectID)
	defer buf.mu.Unlock()
	if s.alreadyHere(buf, ack) {
		return s.countHeld(shard, 0), nil
	}
	started := time.Now()
	err := s.appendRows(projectID, data)
	s.observe("append", started)
	if err != nil {
		if errors.Is(err, ErrUndecodable) {
			s.log.Error("Dropping undecodable batch", "project", projectID, "error", err)
			return 0, ack.Term()
		}
		return 0, err
	}

	now := time.Now().UTC()
	if len(buf.acks) == 0 {
		buf.oldest = now
		if len(buf.flushed) == 0 {
			buf.progressed = now
		}
	}
	buf.newest = now
	size := int64(len(data))
	buf.bytes += size
	buf.size.Store(buf.bytes)
	s.budget.add(size)
	s.bufferedBytes().Add(float64(size))
	buf.acks = append(buf.acks, ack)
	s.remember([]broker.Ack{ack}, time.Time{})
	if buf.shardHeld == nil {
		buf.shardHeld = map[int]int{}
	}
	buf.shardHeld[shard]++
	held := s.countHeld(shard, 1)
	s.held().Inc()

	if buf.bytes >= s.targetBytes {
		s.flush(projectID, buf)
		s.awaitUploads(projectID, buf)
		held = s.countHeld(shard, 0)
	}
	return held, nil
}

// Tick flushes shard's projects past maxAge (or left by their lane),
// retries failed uploads, and keeps held batches from being redelivered.
func (s *Sink) Tick(_ context.Context, shard int) {
	s.retryAcksIfDue()
	now := time.Now().UTC()
	s.pruneBatches(now)
	cutoff := now.Add(-s.maxAge)
	for projectID, buf := range s.buffers() {
		buf.mu.Lock()
		if buf.gone || !buf.shards[shard] {
			buf.mu.Unlock()
			continue
		}
		if len(buf.acks) > 0 && (buf.oldest.Before(cutoff) || laneLeft(projectID, buf, now)) {
			s.flush(projectID, buf)
		} else {
			s.startUpload(projectID, buf)
		}
		if len(buf.acks) == 0 && len(buf.flushed) == 0 && !buf.uploading {
			s.forget(projectID, buf)
		} else if now.Sub(buf.progressed) >= ackProgressEvery {
			for _, ack := range buf.acks {
				_ = ack.InProgress()
			}
			for _, batch := range buf.flushed {
				for _, ack := range batch.acks {
					_ = ack.InProgress()
				}
			}
			buf.progressed = now
		}
		buf.mu.Unlock()
	}
}

// laneLeft: buf is carried only by extra lanes of the project and has had
// no batch for laneIdleFlush. A busy project's lanes get batches round-robin
// all the time; an idle one was dropped, and its last batches would wait
// for max-age (an hour by default) under target bytes.
func laneLeft(projectID uuid.UUID, buf *projectBuffer, now time.Time) bool {
	return !buf.shards[broker.ShardFor(projectID)] && now.Sub(buf.newest) >= laneIdleFlush
}

// Release flushes and uploads everything in shard. Batches whose upload
// still fails stay unacked and are redelivered after AckWait.
//
// A project buffer another of this worker's shards still carries (lanes) is
// flushed too, acking that shard's batches as well, and kept for it.
func (s *Sink) Release(_ context.Context, shard int) {
	s.retryAcksIfDue()
	for projectID, buf := range s.buffers() {
		buf.mu.Lock()
		if buf.gone || !buf.shards[shard] {
			buf.mu.Unlock()
			continue
		}
		if len(buf.acks) > 0 {
			s.flush(projectID, buf)
		}
		for buf.uploading {
			buf.uploaded.Wait()
		}
		if len(buf.flushed) > 0 {
			s.uploadFlushed(projectID, buf)
		}
		delete(buf.shards, shard)
		if len(buf.shards) > 0 {
			buf.mu.Unlock()
			continue
		}
		if len(buf.flushed) > 0 {
			s.log.Warn("Releasing shard with segments not yet uploaded; their batches will be redelivered",
				"shard", shard, "project", projectID)
			held := 0
			for _, batch := range buf.flushed {
				held += len(batch.acks)
				s.forgetBatches(batch.acks)
			}
			s.held().Sub(float64(held))
		}
		s.forget(projectID, buf)
		buf.mu.Unlock()
	}
}

// flush writes the project's rows in every stream to segments and starts
// their upload; batches are acked once it is done.
func (s *Sink) flush(projectID uuid.UUID, buf *projectBuffer) {
	acks := buf.acks
	s.budget.add(-buf.bytes)
	s.bufferedBytes().Sub(float64(buf.bytes))
	for shard, held := range buf.shardHeld {
		s.countHeld(shard, -held)
	}
	clear(buf.shardHeld)
	buf.acks, buf.bytes, buf.oldest = nil, 0, time.Time{}
	buf.size.Store(0)
	started := time.Now()
	defer s.observe("flush", started)

	seqs := ingestSeqs(acks)
	var records []*segments.SegmentRecord
	for _, writer := range s.writers {
		record, err := writer.Flush(projectID, seqs)
		if err != nil {
			// The writer dropped these rows; leaving the messages unacked
			// redelivers them after AckWait (rows of another stream that
			// did flush are then written twice).
			s.log.Error("Failed to flush L0 segment; its batches will be redelivered",
				"project", projectID, "messages", len(acks), "error", err)
			s.held().Sub(float64(len(acks)))
			s.forgetBatches(acks)
			return
		}
		if record != nil {
			records = append(records, record)
		}
	}

	buf.flushed = append(buf.flushed, flushedBatch{records: records, written: records, acks: acks})
	s.startUpload(projectID, buf)
}

// awaitUploads holds the caller (a shard's fetch loop) while more than
// queuedFlushes batches wait for their upload. With uploads failing nothing
// runs in the background, and it retries them itself as before.
func (s *Sink) awaitUploads(projectID uuid.UUID, buf *projectBuffer) {
	started := time.Now()
	waited := false
	for len(buf.flushed) > queuedFlushes {
		if !buf.uploading {
			s.uploadFlushed(projectID, buf)
			break
		}
		waited = true
		buf.uploaded.Wait()
	}
	if waited {
		s.observe("wait", started)
	}
}

// startUpload uploads buf's flushed batches in the background, unless that
// already runs. Call with buf.mu held.
func (s *Sink) startUpload(projectID uuid.UUID, buf *projectBuffer) {
	if buf.uploading || len(buf.flushed) == 0 {
		return
	}
	buf.uploading = true
	go s.uploadInBackground(projectID, buf)
}

// uploadInBackground uploads and acks buf's flushed batches in order, with
// buf.mu released while it waits on object storage, and stops when none are
// left or an upload fails (the next tick starts it again).
func (s *Sink) uploadInBackground(projectID uuid.UUID, buf *projectBuffer) {
	buf.mu.Lock()
	defer func() {
		buf.uploading = false
		buf.uploaded.Broadcast()
		buf.mu.Unlock()
	}()
	for len(buf.flushed) > 0 {
		for len(buf.flushed[0].records) > 0 {
			record := buf.flushed[0].records[0]
			buf.mu.Unlock()
			err := s.upload(projectID, record)
			buf.mu.Lock()
			if err != nil {
				for _, ack := range buf.flushed[0].acks {
					_ = ack.InProgress()
				}
				return
			}
			buf.flushed[0].records = buf.flushed[0].records[1:]
		}
		acks, written := buf.flushed[0].acks, buf.flushed[0].written
		buf.mu.Unlock()
		s.ackAll(acks, written)
		buf.mu.Lock()
		s.held().Sub(float64(len(acks)))
		buf.flushed = buf.flushed[1:]
		buf.uploaded.Broadcast()
	}
}

// uploadFlushed uploads pending segments in order, holding buf.mu, and acks
// each batch once all of its segments are durable. Only while no background
// upload runs.
func (s *Sink) uploadFlushed(projectID uuid.UUID, buf *projectBuffer) {
	for len(buf.flushed) > 0 {
		batch := &buf.flushed[0]
		for len(batch.records) > 0 {
			if err := s.upload(projectID, batch.records[0]); err != nil {
				for _, ack := range batch.acks {
					_ = ack.InProgress()
				}
				return
			}
			batch.records = batch.records[1:]
		}

		s.ackAll(batch.acks, batch.written)
		s.held().Sub(float64(len(batch.acks)))
		buf.flushed = buf.flushed[1:]
	}
}

// ConfirmAcks retries acks JetStream hasn't confirmed until none are left or
// ctx ends. For a worker that stops: no tick follows, and an upgrade restarts
// the brokers too, so its last acks can find a consumer without a leader. Their
// rows are already written and would be written again after AckWait.
func (s *Sink) ConfirmAcks(ctx context.Context) {
	for {
		s.retryAcks()
		s.ackMu.Lock()
		left := len(s.unacked)
		s.ackMu.Unlock()
		if left == 0 {
			return
		}
		select {
		case <-ctx.Done():
			s.log.Warn("Stopping with unconfirmed acks; these batches are redelivered and written twice",
				"messages", left)
			return
		case <-time.After(ackRetryEvery / 2):
		}
	}
}

// upload makes one segment durable, at most concurrentUploads at once.
func (s *Sink) upload(projectID uuid.UUID, record *segments.SegmentRecord) error {
	s.uploads <- struct{}{}
	defer func() { <-s.uploads }()
	ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout)
	defer cancel()
	started := time.Now()
	err := s.writers[record.Stream].Upload(ctx, record)
	s.observe("upload", started)
	if err != nil {
		s.log.Warn("Failed to upload L0 segment; retrying next tick",
			"project", projectID, "segment", record.ID, "error", err)
	}
	return err
}

// ackAll acks batches whose rows are durable in written, keeping those
// JetStream didn't confirm for the next tick.
func (s *Sink) ackAll(acks []broker.Ack, written []*segments.SegmentRecord) {
	s.remember(acks, time.Now().UTC())
	batch := &ackedBatch{segments: written, left: len(acks)}
	if len(acks) == 0 {
		s.settled([]*ackedBatch{batch})
		return
	}
	now := time.Now().UTC()
	pending := make([]unconfirmedAck, len(acks))
	for i, ack := range acks {
		pending[i] = unconfirmedAck{ack: ack, since: now, batch: batch}
	}
	s.confirm(pending)
}

func (s *Sink) retryAcksIfDue() {
	s.ackMu.Lock()
	due := time.Since(s.ackRetried) >= ackRetryEvery
	s.ackMu.Unlock()
	if due {
		s.retryAcks()
	}
}

// retryAcks acks again the batches whose ack wasn't confirmed.
func (s *Sink) retryAcks() {
	s.ackMu.Lock()
	pending := s.unacked
	s.unacked = nil
	s.ackRetried = time.Now()
	s.ackMu.Unlock()
	if len(pending) > 0 {
		s.confirm(pending)
	}
}

func (s *Sink) confirm(pending []unconfirmedAck) {
	acks := make([]broker.Ack, len(pending))
	since := make(map[broker.Ack]time.Time, len(pending))
	for i, item := range pending {
		acks[i] = item.ack
		since[item.ack] = item.since
	}
	started := time.Now()
	unconfirmed := broker.AckAll(acks)
	s.observe("ack", started)
	cutoff := time.Now().UTC().Add(-AckWait)
	var kept []unconfirmedAck
	failed := make(map[broker.Ack]bool, len(unconfirmed))
	expired := 0
	for _, ack := range unconfirmed {
		failed[ack] = true
		if since[ack].Before(cutoff) {
			expired++
		}
	}

	s.ackMu.Lock()
	var done []*ackedBatch
	for _, item := range pending {
		if failed[item.ack] {
			if !item.since.Before(cutoff) {
				kept = append(kept, item)
			}
			continue
		}
		if item.batch == nil {
			continue
		}
		item.batch.left--
		if item.batch.left == 0 {
			done = append(done, item.batch)
		}
	}
	defer func() {
		s.ackMu.Unlock()
		s.settled(done)
	}()
	switch {
	case len(kept) > 0 && !s.ackFailing:
		s.log.Warn("JetStream didn't confirm acks of written batches; retrying them", "messages", len(kept))
		s.ackFailing = true
	case len(unconfirmed) == 0 && s.ackFailing && len(s.unacked) == 0:
		s.log.Info("JetStream confirms acks again")
		s.ackFailing = false
	}
	if expired > 0 {
		s.log.Warn("Gave up acking written batches after AckWait; they are redelivered, and another worker writes "+
			"them twice",
			"messages", expired)
	}
	s.unacked = append(s.unacked, kept...)
}

// settled clears the IngestSeqs of batches whose acks are all confirmed. A
// clear that fails only delays their compaction (segments.IngestAckGrace).
func (s *Sink) settled(batches []*ackedBatch) {
	byStream := map[string][]*segments.SegmentRecord{}
	for _, batch := range batches {
		for _, record := range batch.segments {
			if len(record.IngestSeqs) > 0 {
				byStream[record.Stream] = append(byStream[record.Stream], record)
			}
		}
	}
	for stream, records := range byStream {
		writer := s.writers[stream]
		if writer == nil {
			continue
		}
		if err := writer.Acked(records); err != nil {
			s.log.Warn("Failed to record acked segments", "stream", stream, "segments", len(records), "error", err)
		}
	}
}

// relieve flushes the largest project buffers of its sinks until the budget
// holds no more than its limit. Call with no buffer lock held.
func (b *Budget) relieve() {
	if b == nil || b.limit <= 0 || b.used.Load() <= b.limit {
		return
	}
	b.relief.Lock()
	defer b.relief.Unlock()
	for b.used.Load() > b.limit {
		sink, projectID, buf := b.largest()
		if buf == nil || !sink.flushEarly(projectID, buf, forcedByBudget) {
			return
		}
	}
}

func (b *Budget) add(bytes int64) {
	if b != nil {
		b.used.Add(bytes)
	}
}

// largest is the project buffer holding the most bytes over every sink.
func (b *Budget) largest() (*Sink, uuid.UUID, *projectBuffer) {
	b.sinksMu.Lock()
	sinks := b.sinks
	b.sinksMu.Unlock()
	var bestSink *Sink
	var bestID uuid.UUID
	var best *projectBuffer
	var bestSize int64
	for _, sink := range sinks {
		for projectID, buf := range sink.buffers() {
			if size := buf.size.Load(); size > bestSize {
				bestSink, bestID, best, bestSize = sink, projectID, buf, size
			}
		}
	}
	return bestSink, bestID, best
}

// relieveShard flushes the project buffer holding the most of shard's
// unflushed batches. Buffers another goroutine has locked are passed over.
func (s *Sink) relieveShard(shard int) {
	var bestID uuid.UUID
	var best *projectBuffer
	bestHeld := 0
	for projectID, buf := range s.buffers() {
		if !buf.mu.TryLock() {
			continue
		}
		if held := buf.shardHeld[shard]; held > bestHeld && !buf.gone {
			bestID, best, bestHeld = projectID, buf, held
		}
		buf.mu.Unlock()
	}
	if best != nil {
		s.flushEarly(bestID, best, forcedByPending)
	}
}

// flushEarly flushes buf if it still holds batches; false if it held none.
func (s *Sink) flushEarly(projectID uuid.UUID, buf *projectBuffer, reason string) bool {
	buf.mu.Lock()
	defer buf.mu.Unlock()
	if buf.gone || len(buf.acks) == 0 {
		return false
	}
	telemetry.IngestForcedFlushes.WithLabelValues(s.signal, reason).Inc()
	s.flush(projectID, buf)
	return true
}

// countHeld adds delta to shard's unflushed batches and returns them.
func (s *Sink) countHeld(shard, delta int) int {
	s.countMu.Lock()
	defer s.countMu.Unlock()
	held := s.shardHeld[shard] + delta
	if held <= 0 {
		delete(s.shardHeld, shard)
		return 0
	}
	s.shardHeld[shard] = held
	return held
}

func (s *Sink) bufferedBytes() prometheus.Gauge {
	return telemetry.IngestBufferedBytes.WithLabelValues(s.signal)
}

func (s *Sink) held() prometheus.Gauge {
	return telemetry.IngestHeldMessages.WithLabelValues(s.signal)
}

func (s *Sink) observe(step string, started time.Time) {
	telemetry.IngestStepDuration.WithLabelValues(s.signal, step).Observe(time.Since(started).Seconds())
}

// alreadyHere reports whether ack's batch is a second delivery of one held or
// written here, whose rows must not be added again. A held one is acked through
// its newest delivery from now on; a written one is acked again. Call with
// buf.mu held.
func (s *Sink) alreadyHere(buf *projectBuffer, ack broker.Ack) bool {
	id, ok := ack.Batch()
	if !ok {
		return false
	}
	s.batchMu.Lock()
	written, known := s.batches[id]
	s.batchMu.Unlock()
	if !known {
		return false
	}
	if !written.IsZero() {
		s.ackMu.Lock()
		s.unacked = append(s.unacked, unconfirmedAck{ack: ack, since: time.Now().UTC()})
		s.ackMu.Unlock()
		return true
	}
	_ = ack.InProgress()
	buf.acks = withNewestAck(buf.acks, ack)
	for i := range buf.flushed {
		buf.flushed[i].acks = withNewestAck(buf.flushed[i].acks, ack)
	}
	return true
}

// remember notes acks' batches as held (zero written) or written.
func (s *Sink) remember(acks []broker.Ack, written time.Time) {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	for _, ack := range acks {
		if id, ok := ack.Batch(); ok {
			s.batches[id] = written
		}
	}
}

// forgetBatches forgets batches whose rows are gone: they must be written when
// they are delivered again.
func (s *Sink) forgetBatches(acks []broker.Ack) {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	for _, ack := range acks {
		if id, ok := ack.Batch(); ok {
			delete(s.batches, id)
		}
	}
}

// pruneBatches forgets, once a minute, batches written longer than storedMemory
// ago.
func (s *Sink) pruneBatches(now time.Time) {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	if now.Sub(s.batchesPruned) < time.Minute {
		return
	}
	s.batchesPruned = now
	for id, written := range s.batches {
		if !written.IsZero() && now.Sub(written) > storedMemory {
			delete(s.batches, id)
		}
	}
}

// withNewestAck is acks with ack in place of the one for the same batch, if
// there is one. A copy: an uploader may be reading acks without the lock.
func withNewestAck(acks []broker.Ack, ack broker.Ack) []broker.Ack {
	id, _ := ack.Batch()
	for i, held := range acks {
		if heldID, _ := held.Batch(); heldID == id {
			acks = slices.Clone(acks)
			acks[i] = ack
			break
		}
	}
	return acks
}

// ingestSeqs are the stream sequences of acks' batches (those known).
func ingestSeqs(acks []broker.Ack) segments.IngestSeqs {
	seqs := make(segments.IngestSeqs, 0, len(acks))
	for _, ack := range acks {
		if seq := ack.Seq(); seq > 0 {
			seqs = append(seqs, seq)
		}
	}
	return seqs
}

// lockedBuffer is projectID's buffer, locked and carrying shard. s.mu is
// never held while taking a buffer's lock.
func (s *Sink) lockedBuffer(shard int, projectID uuid.UUID) *projectBuffer {
	for {
		s.mu.Lock()
		buf, ok := s.projects[projectID]
		if !ok {
			buf = &projectBuffer{shards: map[int]bool{}}
			buf.uploaded = sync.NewCond(&buf.mu)
			s.projects[projectID] = buf
		}
		s.mu.Unlock()
		buf.mu.Lock()
		if buf.gone {
			buf.mu.Unlock()
			continue
		}
		buf.shards[shard] = true
		return buf
	}
}

// buffers is every project buffer; callers check under each buffer's lock
// which shards it carries.
func (s *Sink) buffers() map[uuid.UUID]*projectBuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	buffers := map[uuid.UUID]*projectBuffer{}
	for projectID, buf := range s.projects {
		buffers[projectID] = buf
	}
	return buffers
}

// forget removes buf from the sink. Call with buf.mu held.
func (s *Sink) forget(projectID uuid.UUID, buf *projectBuffer) {
	buf.gone = true
	s.mu.Lock()
	if s.projects[projectID] == buf {
		delete(s.projects, projectID)
	}
	s.mu.Unlock()
}
