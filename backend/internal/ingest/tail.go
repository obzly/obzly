package ingest

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"obzly/internal/broker"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	_ "github.com/marcboeker/go-duckdb/v2"
)

// Query-time tail: rows not yet in an uploaded segment are still JetStream
// batches, so queries scan them as a few extra Parquet files; otherwise the
// newest INGEST_L0_MAX_AGE would be missing everywhere.
//
// Nothing runs in the background: a query finding its tail older than
// TailRefreshAfter refreshes it and waits for that, so it sees what was
// acked up to then. A refresh decodes only batches newer than the last one
// it saw, so on a replica queried often it is a few seconds of ingest; on a
// replica nobody queried since the project's last segment upload it is the
// whole pending window (at most about INGEST_L0_TARGET_BYTES), decoded in
// chunks by several writers at once and served chunk by chunk as they are
// written. Keeping tails warm in the background instead cost every API
// replica 1.3-1.9 cores in the homelab.
// errBrokerClosed: the replica is shutting down.
var errBrokerClosed = errors.New("the broker connection is closed")

const (
	// TailRefreshAfter: a tail older than this is refreshed before a query
	// uses it.
	TailRefreshAfter   = 2 * time.Second
	tailRefreshTimeout = 30 * time.Second
	// TailMaxDeltas: more delta files than this are merged into one.
	TailMaxDeltas = 8
	// TailWaitForRefresh: how long a query waits for its tail's refresh.
	// Until 2026-11-26 a query used a stale tail without waiting (missing
	// everything since), and skipped it after this wait when a segment it
	// planned was newer (missing the newest minute or two on a replica not
	// queried since the project's last upload).
	TailWaitForRefresh = 3 * time.Second
	// TailMaxWaitForRefresh: a query whose refresh has read its batches and
	// is still writing them keeps waiting up to this long in all (the work
	// left is known and finite; a refresh still waiting on the broker isn't
	// waited for longer), then takes the chunks written so far.
	TailMaxWaitForRefresh = 8 * time.Second
	// tailProbeWait and tailProbeRetry: how long MayHoldRows waits for the
	// brokers, and how long after they didn't answer it doesn't ask again.
	tailProbeWait  = 500 * time.Millisecond
	tailProbeRetry = 2 * time.Second
	// tailWriters: writers per signal, so a refresh decodes this many chunks
	// at once (and every project's refreshes together no more).
	tailWriters = 4
	// tailMinChunkBytes: a refresh splits its new batches into chunks of at
	// least this much payload, one per writer.
	tailMinChunkBytes = 4 << 20
	// tailMaxChunkBytes: no chunk has more payload than this. A writer
	// decodes its whole chunk (JSON into log items, 2-3x the payload) before
	// writing it: four 64 MB chunks of a 256 MB pending window OOM-killed a
	// fresh 4 GiB API replica on its first query.
	tailMaxChunkBytes = 8 << 20
	// tailPageBytes: a refresh reads this much payload, writes it, then
	// reads on, so it never holds the whole pending window at once.
	tailPageBytes = 32 << 20
	// tailMaxBytes bounds one refresh; a worker flushes a project at
	// INGEST_L0_TARGET_BYTES, so pending batches rarely exceed it.
	tailMaxBytes = 256 << 20
	// A worker's tail (WithWorkerLimits) serves only its alert rules, in a pod
	// sized for writing segments: a refresh of 60 MB of logs grew a process by
	// about 170 MB with these settings, and by 550 MB with those above. Rules
	// can wait longer than people.
	workerTailChunkBytes = 4 << 20
	workerTailPageBytes  = 8 << 20
	workerTailWait       = 10 * time.Second
	// workerTailMaxDeltas: a worker has no merger. Past this many files, or
	// twice what one refresh writes if that is more, it reads the pending
	// batches again, into few larger ones.
	workerTailMaxDeltas = 64
	// tailFileGrace keeps a replaced file for queries already reading it.
	tailFileGrace = time.Minute
)

// DeltaWriter decodes one project's pending batches and writes their rows to
// Parquet files that are not in the catalog, one per stream with rows.
type DeltaWriter func(projectID uuid.UUID, payloads [][]byte) (map[string]*segments.Segment, error)

// Tail builds and caches per-project tail files for one signal.
type Tail struct {
	signal  string
	dir     string
	log     *slog.Logger
	writers chan DeltaWriter
	// merger is nil on a worker, gate nil elsewhere: see WithWorkerLimits.
	merger *sql.DB
	gate   chan struct{}
	// wait, maxWait, minChunk, maxChunk, page, maxBytes: TailWaitForRefresh,
	// TailMaxWaitForRefresh, tailMinChunkBytes, tailMaxChunkBytes,
	// tailPageBytes and tailMaxBytes, smaller in tests.
	wait, maxWait                      time.Duration
	minChunk, maxChunk, page, maxBytes int
	// maxDeltas: see workerTailMaxDeltas.
	maxDeltas int
	// lateMargin: segments.LateRowsMargin, shorter in tests.
	lateMargin time.Duration

	// apart and holdsOnly: see WithSeparateStream ("" and nil without it).
	apart     string
	holdsOnly func(payload []byte) bool

	mu      sync.Mutex
	entries map[tailKey]*tailEntry
	// pendingFrom: per project, a time no batch still pending arrived before
	// (it only ever grows; see MayHoldRows).
	pendingFrom map[uuid.UUID]time.Time
	// probeAgain: the brokers didn't answer MayHoldRows; not asked before then.
	probeAgain time.Time
	retired    []retiredFile
}

// tailKey: a project's rows of the separate stream have a tail of their own.
type tailKey struct {
	projectID uuid.UUID
	apart     bool
}

// TailOption configures NewTail.
type TailOption func(*Tail)

// WithSeparateStream keeps stream's batches out of the other streams' tail
// and theirs out of its own, so a query decodes only batches that can hold
// its rows: a flood of visitors' events made every log search of the project
// wait for them. holdsOnly reports a batch of only stream's rows; any other
// batch must have none of them.
func WithSeparateStream(stream string, holdsOnly func(payload []byte) bool) TailOption {
	return func(t *Tail) { t.apart, t.holdsOnly = stream, holdsOnly }
}

// WithWorkerLimits makes the tail one of a worker: a refresh reads at most
// maxBytes of new payload with little memory and without a merger, and only one
// runs at a time among the tails given the same gate (of capacity 1).
func WithWorkerLimits(maxBytes int, gate chan struct{}) TailOption {
	return func(t *Tail) {
		t.gate, t.maxBytes = gate, maxBytes
		t.minChunk, t.maxChunk, t.page = workerTailChunkBytes, workerTailChunkBytes, workerTailPageBytes
		t.wait, t.maxWait = workerTailWait, workerTailWait
		t.maxDeltas = max(workerTailMaxDeltas, 2*maxBytes/workerTailChunkBytes)
	}
}

type tailEntry struct {
	// usedAt: when a query last asked for it. Guarded by Tail.mu.
	usedAt time.Time

	// apart: this is the tail of the separate stream (WithSeparateStream).
	apart bool

	mu     sync.Mutex
	deltas []tailDelta
	// skipped: the batches read that are not this tail's, so that the next
	// refresh reads on after them. No rows, so only lastSeq and subjects.
	skipped tailDelta
	// cut: the last refresh stopped at its budget with batches left to read;
	// failed: it ended with an error.
	cut, failed bool
	// refreshedAt: when the last refresh that finished started. checkedAt:
	// when the latest refresh started that has dropped every delta whose
	// batches were acked by then; the deltas held since were all pending
	// after it, so none has rows of a segment readable before it.
	refreshedAt time.Time
	checkedAt   time.Time
	// held: the batches in deltas when the last refresh that finished ended.
	// gone: when a later one no longer had them. They are acked, and a query that
	// listed its segments before then may have their rows from neither.
	held map[uint64]bool
	gone map[uint64]time.Time
	// refreshed is closed when the running refresh ends (nil: none runs);
	// progress is closed and replaced whenever writing changes. writing:
	// the running refresh's chunks not written yet, -1 until it has read
	// its batches.
	refreshed chan struct{}
	progress  chan struct{}
	writing   int
	// covered: per batch (stream sequence), the streams whose readable
	// segments queries saw holding it before its ack was confirmed. A
	// refresh writes such batches as deltas of their own (see tailDelta),
	// so a query leaves out only those. readUpTo: the newest sequence a
	// refresh has read; a covered batch at or before it in no delta is
	// acked.
	covered  map[uint64]map[string]bool
	readUpTo uint64
	// readUpToAt: when the brokers stored batch readUpTo.
	readUpToAt time.Time
}

// tailDelta holds the rows of batches seqs (firstSeq..lastSeq), one file
// per stream that has any. subjects is the sequence range of its batches
// per subject: with lanes a project's batches are on several shards, each
// acked on its own, so whether a delta is still pending is decided per
// subject. covers: the streams (coverKey) with a readable segment holding
// every one of its batches, "" for none; a delta's batches all have the
// same, so a query leaving out a delta for a segment it reads loses no
// other batch.
type tailDelta struct {
	firstSeq, lastSeq uint64
	seqs              map[uint64]bool
	covers            string
	subjects          map[string]seqRange
	files             map[string]*segments.Segment
}

// tailJob is batches to write as one delta.
type tailJob struct {
	batches []broker.PendingMessage
	covers  string
}

type seqRange struct {
	first, last uint64
}

type retiredFile struct {
	path string
	at   time.Time
}

// NewTail serves signal's pending rows, written under dir (which it empties
// first) by tailWriters writers from newWriter.
func NewTail(signal, dir string, newWriter func() (DeltaWriter, error), log *slog.Logger,
	options ...TailOption,
) (*Tail, error) {
	if err := os.RemoveAll(dir); err != nil {
		return nil, fmt.Errorf("failed to clear tail directory: %w", err)
	}
	tail := &Tail{signal: signal, dir: dir, log: log.With("signal", signal),
		wait: TailWaitForRefresh, maxWait: TailMaxWaitForRefresh, minChunk: tailMinChunkBytes,
		maxChunk: tailMaxChunkBytes, page: tailPageBytes, maxBytes: tailMaxBytes, lateMargin: segments.LateRowsMargin,
		entries: map[tailKey]*tailEntry{}, pendingFrom: map[uuid.UUID]time.Time{}}
	for _, option := range options {
		option(tail)
	}
	writers := tailWriters
	if tail.gate != nil {
		writers = 1
	}
	tail.writers = make(chan DeltaWriter, writers)
	for range writers {
		write, err := newWriter()
		if err != nil {
			return nil, fmt.Errorf("failed to create tail writer: %w", err)
		}
		tail.writers <- write
	}
	if tail.gate != nil {
		return tail, nil
	}
	merger, err := segments.OpenHandle(segments.HandleOptions{
		Kind: "tail_merger_" + signal, MemoryLimit: segments.TailMergerMemoryLimit(),
		SpillRoot: filepath.Join(dir, "spill"), Threads: segments.TailMergerThreads,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open tail merge handle: %w", err)
	}
	tail.merger = merger.DB
	return tail, nil
}

// OldestPending is when the project's oldest pending batch arrived; ok is
// false when none is pending.
func (t *Tail) OldestPending(ctx context.Context, projectID uuid.UUID) (at time.Time, ok bool, err error) {
	client := broker.Default()
	if client == nil {
		return time.Time{}, false, errBrokerClosed
	}
	return client.OldestPending(ctx, t.signal, projectID)
}

// Refresh reads the project's pending rows ahead of the queries that need
// them. complete: it got them all; overBudget: there are more than one refresh
// reads, so trying again soon would mostly cost.
func (t *Tail) Refresh(ctx context.Context, projectID uuid.UUID) (complete, overBudget bool) {
	_, complete = t.TailFiles(ctx, projectID, "", time.Time{}, nil)
	entry := t.entry(projectID, "")
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return complete, entry.cut
}

// DropIdle forgets the projects no query asked about for maxIdle, whose files
// would stay on this disk.
func (t *Tail) DropIdle(maxIdle time.Duration) {
	var dropped []tailDelta
	t.mu.Lock()
	for key, entry := range t.entries {
		if time.Since(entry.usedAt) < maxIdle {
			continue
		}
		delete(t.entries, key)
		entry.mu.Lock()
		dropped = append(dropped, entry.deltas...)
		entry.mu.Unlock()
	}
	t.mu.Unlock()
	t.retire(dropped)
}

// MayHoldRows reports whether the project's pending batches can hold rows from
// to or before. A query over finished hours used to refresh the tail like any
// other, reading every batch since the last query from the brokers, only to
// leave all of its files out.
//
// It goes by when the batches arrived, so rows sent more than lateMargin after
// their own time aren't found until a worker has written them.
func (t *Tail) MayHoldRows(ctx context.Context, projectID uuid.UUID, to time.Time) bool {
	client, now := broker.Default(), time.Now().UTC()
	if client == nil || !to.Before(now.Add(-t.lateMargin)) {
		return true
	}
	t.mu.Lock()
	from, failing := t.pendingFrom[projectID], now.Before(t.probeAgain)
	t.mu.Unlock()
	if to.Before(from.Add(-t.lateMargin)) {
		return false
	}
	if failing {
		return true
	}
	probe, cancel := context.WithTimeout(ctx, tailProbeWait)
	defer cancel()
	oldest, pending, err := client.OldestPending(probe, t.signal, projectID)
	if err != nil {
		if ctx.Err() == nil {
			t.mu.Lock()
			t.probeAgain = time.Now().UTC().Add(tailProbeRetry)
			t.mu.Unlock()
		}
		return true
	}
	if !pending {
		return false
	}
	t.mu.Lock()
	if oldest.After(t.pendingFrom[projectID]) {
		t.pendingFrom[projectID] = oldest
	}
	t.mu.Unlock()
	return !to.Before(oldest.Add(-t.lateMargin))
}

// TailFiles returns the project's pending rows of stream. A tail older than
// TailRefreshAfter, or built before a segment the query planned became
// readable (newestReadable, so it may hold that segment's rows), is
// refreshed first, waiting as long as TailWaitForRefresh and
// TailMaxWaitForRefresh allow; the query then gets every delta checked
// after newestReadable, all of them unless the refresh is still writing.
//
// covered: batches the query's readable segments hold, their acks maybe not
// confirmed (segments.IngestSeqs). The query gets no delta holding one of
// them; a delta that also holds other batches is rewritten first, so it
// loses no rows.
//
// With a segments.TailRead in ctx, a tail refreshed since TailRead.At is new
// enough: the queries of one alert rule, and the rules of one project, share it.
// It gets complete false when batches its segments don't hold were acked, and
// left the tail, since TailRead.Started.
//
// complete is false when the project may have pending rows the files don't
// hold: they could not be read or written in time, or are over the budget.
func (t *Tail) TailFiles(
	ctx context.Context,
	projectID uuid.UUID,
	stream string,
	newestReadable time.Time,
	covered []uint64,
) (files []segments.TailFile, complete bool) {
	if broker.Default() == nil {
		return nil, false
	}
	entry := t.entry(projectID, stream)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	skip := entry.cover(stream, covered)

	since, read := time.Now().Add(-TailRefreshAfter), segments.TailReadOf(ctx)
	if read != nil {
		// A refresh that started before At may lack rows accepted by then.
		if read.At.After(newestReadable) {
			newestReadable = read.At
		}
		if read.At.Before(since) {
			since = read.At
		}
	}
	// While a refresh runs the deltas may be half of what the last one left.
	fresh := entry.refreshed == nil && !entry.refreshedAt.Before(since) &&
		newestReadable.Before(entry.refreshedAt) && !entry.mixed()
	// A refresh that was already running may have checked its deltas before
	// newestReadable, or written them before covered: then the next one is
	// waited for too.
	for attempt := 0; !fresh && attempt < 2; attempt++ {
		t.startRefresh(projectID, entry)
		t.waitForRefresh(ctx, entry, newestReadable, read != nil)
		if ctx.Err() != nil {
			break
		}
		if !entry.mixed() && (newestReadable.Before(entry.checkedAt) || entry.refreshed != nil) {
			break
		}
	}
	if entry.checkedAt.IsZero() || !newestReadable.Before(entry.checkedAt) {
		return nil, false
	}

	for _, delta := range entry.deltas {
		file := delta.files[stream]
		if file == nil || delta.holdsAny(skip) {
			continue
		}
		files = append(files, segments.TailFile{Path: file.Path, MinTime: file.MinTime, MaxTime: file.MaxTime})
	}
	complete = entry.writing == 0 && !entry.cut && !entry.failed
	if read != nil {
		complete = complete && entry.refreshed == nil && !entry.lost(read.Started, skip)
	}
	return files, complete
}

// waitForRefresh waits until the running refresh has checked its deltas
// after newestReadable and written every chunk (a merge after that changes
// no rows), and no delta mixes covered batches with others: up to t.wait,
// or t.maxWait once it is writing. toTheEnd: also until it has ended (noteGone).
// Call with entry.mu held; it is released while waiting.
func (t *Tail) waitForRefresh(ctx context.Context, entry *tailEntry, newestReadable time.Time, toTheEnd bool) {
	start := time.Now()
	deadline := start.Add(t.wait)
	for entry.refreshed != nil &&
		(toTheEnd || entry.writing != 0 || !newestReadable.Before(entry.checkedAt) || entry.mixed()) {
		refreshed, progress := entry.refreshed, entry.progress
		entry.mu.Unlock()
		timer := time.NewTimer(time.Until(deadline))
		timedOut := false
		select {
		case <-refreshed:
		case <-progress:
		case <-timer.C:
			timedOut = true
		case <-ctx.Done():
		}
		timer.Stop()
		entry.mu.Lock()
		if ctx.Err() != nil {
			return
		}
		if timedOut {
			if entry.writing <= 0 || !deadline.Before(start.Add(t.maxWait)) {
				return
			}
			deadline = start.Add(t.maxWait)
		}
	}
}

// startRefresh runs one refresh at a time per project. Call with entry.mu
// held.
func (t *Tail) startRefresh(projectID uuid.UUID, entry *tailEntry) {
	if entry.refreshed != nil {
		return
	}
	refreshed := make(chan struct{})
	entry.refreshed = refreshed
	entry.progress = make(chan struct{})
	entry.writing, entry.failed = -1, false
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), tailRefreshTimeout)
		defer cancel()
		err := t.enterGate(ctx)
		if err == nil {
			err = t.refresh(ctx, projectID, entry)
			t.leaveGate()
		}
		if err != nil {
			t.log.Warn("Failed to refresh live rows", "project", projectID, "error", err)
		}
		entry.mu.Lock()
		entry.refreshed = nil
		entry.writing = 0
		entry.failed = err != nil
		entry.mu.Unlock()
		close(refreshed)
	}()
}

func (t *Tail) enterGate(ctx context.Context) error {
	if t.gate == nil {
		return nil
	}
	select {
	case t.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for other refreshes: %w", ctx.Err())
	}
}

func (t *Tail) leaveGate() {
	if t.gate != nil {
		<-t.gate
	}
}

// refresh drops deltas whose batches workers have acked (written to a
// segment), re-reads a delta that is only partly acked, and adds deltas for
// batches newer than the last one seen. The deltas still pending are served
// as soon as that is checked, and each new one as soon as it is written.
func (t *Tail) refresh(ctx context.Context, projectID uuid.UUID, entry *tailEntry) error {
	client := broker.Default()
	if client == nil {
		return errBrokerClosed
	}
	startedAt := time.Now().UTC()

	entry.mu.Lock()
	old, skipped := entry.deltas, entry.skipped
	entry.mu.Unlock()

	subjects := map[string]bool{}
	for _, delta := range append(slices.Clone(old), skipped) {
		for subject := range delta.subjects {
			subjects[subject] = true
		}
	}
	if len(subjects) > 0 {
		// Also the oldest of all lanes: after a restart (see restarted) the first
		// batches can be in one this tail holds nothing of.
		subjects[broker.ProjectSubjects(t.signal, projectID)] = true
	}
	firsts, err := client.FirstPending(ctx, t.signal, slices.Sorted(maps.Keys(subjects)))
	if err != nil {
		return err
	}
	restarted := entry.restarted(firsts)
	if restarted || t.merger == nil && len(old) > t.maxDeltas {
		entry.mu.Lock()
		entry.deltas, entry.skipped = nil, tailDelta{}
		if restarted {
			entry.covered, entry.readUpTo = nil, 0
		}
		entry.mu.Unlock()
		t.retire(old)
		old, skipped = nil, tailDelta{}
	}

	var kept, partial, dropped []tailDelta
	from := skipped.lastSeq + 1
	entry.mu.Lock()
	if deltaPending(skipped, firsts) == nonePending {
		entry.skipped = tailDelta{}
	}
	for _, delta := range old {
		from = max(from, delta.lastSeq+1)
		state := deltaPending(delta, firsts)
		if state == allPending && entry.regroup(delta) {
			state = somePending
		}
		switch state {
		case allPending:
			kept = append(kept, delta)
		case somePending:
			partial = append(partial, delta)
			dropped = append(dropped, delta)
		default:
			dropped = append(dropped, delta)
		}
	}
	entry.deltas = kept
	entry.checkedAt = startedAt
	entry.mu.Unlock()
	t.retire(dropped)

	if err := t.extend(ctx, projectID, entry, partial, from); err != nil {
		// A range not re-read now would be skipped by the next refresh,
		// which reads on from the newest delta: start over instead.
		entry.mu.Lock()
		cleared := entry.deltas
		entry.deltas, entry.skipped = nil, tailDelta{}
		entry.mu.Unlock()
		t.retire(cleared)
		return err
	}
	entry.mu.Lock()
	entry.refreshedAt = startedAt
	entry.forgetAcked()
	entry.noteGone(time.Now())
	entry.mu.Unlock()
	return nil
}

// extend re-reads the pending batches of partly acked (or regrouped)
// deltas, adds the batches from seq from on (at most t.maxBytes), and
// merges past TailMaxDeltas.
func (t *Tail) extend(ctx context.Context, projectID uuid.UUID, entry *tailEntry, partial []tailDelta,
	from uint64,
) error {
	// Acked batches are gone from the stream: re-reading a partly acked
	// delta's range keeps only its pending ones, and of those only its own
	// (another delta's batches can be in the same range). A re-read isn't
	// held to the budget: a batch left out would never be read again.
	for _, delta := range partial {
		unlimited := math.MaxInt
		if err := t.writeRange(ctx, projectID, entry, seqRange{delta.firstSeq, delta.lastSeq}, delta.seqs,
			&unlimited, true); err != nil {
			return err
		}
	}
	budget := t.maxBytes
	if err := t.writeRange(ctx, projectID, entry, seqRange{from, 0}, nil, &budget, false); err != nil {
		return err
	}

	entry.mu.Lock()
	deltas := slices.Clone(entry.deltas)
	entry.mu.Unlock()
	if len(deltas) <= TailMaxDeltas || t.merger == nil {
		return nil
	}
	// Deltas of covered batches stay apart: they are few and acked soon.
	var plain, apart []tailDelta
	for _, delta := range deltas {
		if delta.covers == "" {
			plain = append(plain, delta)
		} else {
			apart = append(apart, delta)
		}
	}
	if len(plain) < 2 {
		return nil
	}
	merged, err := t.merge(projectID, plain)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	entry.deltas = append(apart, merged)
	slices.SortFunc(entry.deltas, func(a, b tailDelta) int { return cmp.Compare(a.firstSeq, b.firstSeq) })
	entry.mu.Unlock()
	t.retire(plain)
	return nil
}

// writeRange writes the pending batches r.first..r.last (last 0: to the end)
// a page at a time, each page's chunks before the next page is read, so a
// refresh holds one page and the chunks being decoded, whatever the backlog.
// only: if set, the batches to keep. It stops when *budget (bytes of
// payload left for this refresh) runs out. moreRanges: another range
// follows, so the refresh isn't done after this one.
func (t *Tail) writeRange(ctx context.Context, projectID uuid.UUID, entry *tailEntry, r seqRange,
	only map[uint64]bool, budget *int, moreRanges bool,
) error {
	next := r.first
	for *budget > 0 {
		page, truncated, err := t.read(ctx, projectID, next, r.last, min(max(t.page, broker.MaxIngestPayload), *budget))
		if err != nil {
			return err
		}
		if len(page) == 0 {
			// The next batch is larger than what is left of the budget.
			entry.mu.Lock()
			entry.cut = truncated
			entry.mu.Unlock()
			return nil
		}
		for _, msg := range page {
			*budget -= len(msg.Data)
		}
		last := page[len(page)-1]
		next = last.Seq + 1
		if only != nil {
			page = slices.DeleteFunc(page, func(msg broker.PendingMessage) bool { return !only[msg.Seq] })
		}
		page = t.ownBatches(entry, page)
		more := (truncated && *budget > 0) || moreRanges
		entry.mu.Lock()
		entry.cut = truncated && *budget <= 0
		entry.mu.Unlock()
		if err := t.writeAll(projectID, entry, t.jobs(entry, page), more); err != nil {
			return err
		}
		entry.mu.Lock()
		if last.Seq > entry.readUpTo {
			entry.readUpTo, entry.readUpToAt = last.Seq, last.StoredAt
		}
		entry.mu.Unlock()
		if !truncated {
			return nil
		}
	}
	return nil
}

// ownBatches is page without the batches of the project's other tail
// (WithSeparateStream), which entry notes as skipped.
func (t *Tail) ownBatches(entry *tailEntry, page []broker.PendingMessage) []broker.PendingMessage {
	if t.apart == "" {
		return page
	}
	var skipped []broker.PendingMessage
	page = slices.DeleteFunc(page, func(msg broker.PendingMessage) bool {
		if t.holdsOnly(msg.Data) == entry.apart {
			return false
		}
		skipped = append(skipped, broker.PendingMessage{Seq: msg.Seq, Subject: msg.Subject})
		return true
	})
	entry.mu.Lock()
	defer entry.mu.Unlock()
	for _, msg := range skipped {
		if entry.skipped.subjects == nil {
			entry.skipped.subjects = map[string]seqRange{}
		}
		entry.skipped.lastSeq = max(entry.skipped.lastSeq, msg.Seq)
		entry.skipped.subjects[msg.Subject] = widen(entry.skipped.subjects[msg.Subject], seqRange{msg.Seq, msg.Seq})
	}
	return page
}

// jobs splits batches into deltas to write: by what covers them, then each
// group in chunks.
func (t *Tail) jobs(entry *tailEntry, batches []broker.PendingMessage) []tailJob {
	entry.mu.Lock()
	var order []string
	groups := map[string][]broker.PendingMessage{}
	for _, msg := range batches {
		key := entry.coverKey(msg.Seq)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], msg)
	}
	entry.mu.Unlock()
	var jobs []tailJob
	for _, key := range order {
		for _, chunk := range t.chunks(groups[key]) {
			jobs = append(jobs, tailJob{batches: chunk, covers: key})
		}
	}
	return jobs
}

// writeAll writes each job's batches as a delta on the writers, adding each
// to entry as it is done. more: the refresh reads on after these, so the
// last one done leaves entry writing at -1 (reading), not 0, and a waiting
// query doesn't take the deltas so far as the whole tail.
func (t *Tail) writeAll(projectID uuid.UUID, entry *tailEntry, jobs []tailJob, more bool) error {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
	)
	entry.mu.Lock()
	switch {
	case len(jobs) > 0:
		entry.setWriting(len(jobs))
	case more:
		entry.setWriting(-1)
	default:
		entry.setWriting(0)
	}
	entry.mu.Unlock()
	if len(jobs) == 0 {
		return nil
	}
	for _, job := range jobs {
		wg.Go(func() {
			write := <-t.writers
			delta, err := t.writeDelta(write, projectID, job)
			t.writers <- write
			mu.Lock()
			defer mu.Unlock()
			entry.mu.Lock()
			defer entry.mu.Unlock()
			if err != nil {
				failed = errors.Join(failed, err)
				entry.failed = true // before a waiting query sees that writing ended
			} else {
				entry.deltas = append(entry.deltas, delta)
				slices.SortFunc(entry.deltas, func(a, b tailDelta) int { return cmp.Compare(a.firstSeq, b.firstSeq) })
			}
			left := entry.writing - 1
			if left == 0 && more {
				left = -1
			}
			entry.setWriting(left)
		})
	}
	wg.Wait()
	return failed
}

// chunks splits batches, in order, into about equal parts by payload size:
// one per writer, none under t.minChunk, and more when a writer's share
// would be over t.maxChunk.
func (t *Tail) chunks(batches []broker.PendingMessage) [][]broker.PendingMessage {
	if len(batches) == 0 {
		return nil
	}
	total := 0
	for _, msg := range batches {
		total += len(msg.Data)
	}
	parts := min(tailWriters, max(1, total/max(t.minChunk, 1)))
	if t.maxChunk > 0 {
		parts = max(parts, (total+t.maxChunk-1)/t.maxChunk)
	}
	parts = min(parts, len(batches))
	var chunks [][]broker.PendingMessage
	start, size := 0, 0
	for i, msg := range batches {
		size += len(msg.Data)
		// Chunk k ends once (k+1)/parts of the bytes are in.
		if len(chunks) < parts-1 && size*parts >= total*(len(chunks)+1) {
			chunks = append(chunks, batches[start:i+1])
			start = i + 1
		}
	}
	if start < len(batches) {
		chunks = append(chunks, batches[start:])
	}
	if t.maxChunk <= 0 {
		return chunks
	}
	// An even share can end one batch past maxChunk: split such a chunk.
	capped := make([][]broker.PendingMessage, 0, len(chunks))
	for _, chunk := range chunks {
		begin, bytes := 0, 0
		for i, msg := range chunk {
			if bytes > 0 && bytes+len(msg.Data) > t.maxChunk {
				capped = append(capped, chunk[begin:i])
				begin, bytes = i, 0
			}
			bytes += len(msg.Data)
		}
		capped = append(capped, chunk[begin:])
	}
	return capped
}

// read returns the project's pending batches fromSeq..upToSeq (0: to the
// end), up to maxBytes of payload; truncated: it stopped there with more left.
func (t *Tail) read(ctx context.Context, projectID uuid.UUID, fromSeq, upToSeq uint64, maxBytes int) (
	[]broker.PendingMessage, bool, error,
) {
	client := broker.Default()
	if client == nil {
		return nil, false, errBrokerClosed
	}
	pending, err := client.PendingIngestRange(ctx, t.signal, projectID, fromSeq, upToSeq, maxBytes)
	if errors.Is(err, broker.ErrPendingTooLarge) {
		return pending, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return pending, false, nil
}

type pendingState int

const (
	nonePending pendingState = iota
	somePending
	allPending
)

// deltaPending: how many of delta's batches are still pending, given each
// subject's oldest pending sequence (a shard acks oldest first).
func deltaPending(delta tailDelta, firsts map[string]broker.PendingMessage) pendingState {
	acked, pending := false, false
	for subject, seqs := range delta.subjects {
		first, ok := firsts[subject]
		switch {
		case !ok || seqs.last < first.Seq:
			acked = true
		case seqs.first < first.Seq:
			acked, pending = true, true
		default:
			pending = true
		}
	}
	switch {
	case !pending:
		return nonePending
	case acked:
		return somePending
	default:
		return allPending
	}
}

// writeDelta writes job's batches (at least one) to files with write.
func (t *Tail) writeDelta(write DeltaWriter, projectID uuid.UUID, job tailJob) (tailDelta, error) {
	pending := job.batches
	payloads := make([][]byte, len(pending))
	subjects := map[string]seqRange{}
	seqs := make(map[uint64]bool, len(pending))
	for i, msg := range pending {
		payloads[i] = msg.Data
		subjects[msg.Subject] = widen(subjects[msg.Subject], seqRange{msg.Seq, msg.Seq})
		seqs[msg.Seq] = true
	}
	files, err := write(projectID, payloads)
	if err != nil {
		return tailDelta{}, err
	}
	return tailDelta{firstSeq: pending[0].Seq, lastSeq: pending[len(pending)-1].Seq, seqs: seqs,
		covers: job.covers, subjects: subjects, files: files}, nil
}

// merge combines deltas into one per stream with a Parquet-to-Parquet copy,
// so a query opens a handful of files at most.
func (t *Tail) merge(projectID uuid.UUID, deltas []tailDelta) (tailDelta, error) {
	merged := tailDelta{firstSeq: deltas[0].firstSeq, lastSeq: deltas[len(deltas)-1].lastSeq,
		seqs: map[uint64]bool{}, subjects: map[string]seqRange{}, files: map[string]*segments.Segment{}}
	streams := map[string]bool{}
	for _, delta := range deltas {
		merged.firstSeq = min(merged.firstSeq, delta.firstSeq)
		merged.lastSeq = max(merged.lastSeq, delta.lastSeq)
		maps.Copy(merged.seqs, delta.seqs)
		for stream := range delta.files {
			streams[stream] = true
		}
		for subject, seqs := range delta.subjects {
			merged.subjects[subject] = widen(merged.subjects[subject], seqs)
		}
	}
	for stream := range streams {
		var paths []string
		file := &segments.Segment{ProjectID: projectID, Stream: stream}
		for _, delta := range deltas {
			part := delta.files[stream]
			if part == nil {
				continue
			}
			paths = append(paths, "'"+strings.ReplaceAll(part.Path, "'", "''")+"'")
			if file.MinTime.IsZero() || part.MinTime.Before(file.MinTime) {
				file.MinTime = part.MinTime
			}
			if part.MaxTime.After(file.MaxTime) {
				file.MaxTime = part.MaxTime
			}
		}
		if len(paths) == 0 {
			continue
		}
		file.Path = filepath.Join(t.dir, stream, projectID.String(),
			fmt.Sprintf("merged_%d_%s.parquet", time.Now().UnixNano(), uuid.NewString()[:8]))
		// Small row groups: the Parquet writer holds a whole row group in
		// memory and can't spill it, and long messages made one outgrow the cap.
		query := fmt.Sprintf("COPY (SELECT * FROM read_parquet([%s], union_by_name=true)) TO '%s' "+
			"(FORMAT PARQUET, ROW_GROUP_SIZE 16384)",
			strings.Join(paths, ","), strings.ReplaceAll(file.Path, "'", "''"))
		if _, err := t.merger.Exec(query); err != nil {
			return tailDelta{}, fmt.Errorf("failed to merge tail files: %w", err)
		}
		merged.files[stream] = file
	}
	return merged, nil
}

// restarted: the stream was deleted and created again, so its sequences
// started over: a pending batch has one this tail has read past, but was stored
// later than those. Its rows, and all after them, would otherwise be taken for
// read until the new sequences pass the old ones.
func (e *tailEntry) restarted(firsts map[string]broker.PendingMessage) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, first := range firsts {
		if first.Seq <= e.readUpTo && first.StoredAt.After(e.readUpToAt) {
			return true
		}
	}
	return false
}

// setWriting records the chunks left to write and wakes the waiting
// queries. Call with e.mu held.
func (e *tailEntry) setWriting(chunks int) {
	e.writing = chunks
	close(e.progress)
	e.progress = make(chan struct{})
}

// cover records that readable segments of stream hold batches seqs, and
// returns them as a set. Call with e.mu held.
func (e *tailEntry) cover(stream string, seqs []uint64) map[uint64]bool {
	if len(seqs) == 0 {
		return nil
	}
	if e.covered == nil {
		e.covered = map[uint64]map[string]bool{}
	}
	set := make(map[uint64]bool, len(seqs))
	for _, seq := range seqs {
		set[seq] = true
		streams := e.covered[seq]
		if streams == nil {
			streams = map[string]bool{}
			e.covered[seq] = streams
		}
		streams[stream] = true
	}
	return set
}

// coverKey names the streams covering batch seq ("" for none). Call with
// e.mu held.
func (e *tailEntry) coverKey(seq uint64) string {
	streams := e.covered[seq]
	if len(streams) == 0 {
		return ""
	}
	return strings.Join(slices.Sorted(maps.Keys(streams)), ",")
}

// regroup: delta holds a batch covered differently from the delta, so it
// must be rewritten. Call with e.mu held.
func (e *tailEntry) regroup(delta tailDelta) bool {
	for seq := range e.covered {
		if delta.seqs[seq] && e.coverKey(seq) != delta.covers {
			return true
		}
	}
	return false
}

// mixed: some delta must be rewritten (regroup). Call with e.mu held.
func (e *tailEntry) mixed() bool {
	for _, delta := range e.deltas {
		if e.regroup(delta) {
			return true
		}
	}
	return false
}

// forgetAcked drops covered batches a refresh has read past that are in no
// delta: they are acked. Call with e.mu held.
func (e *tailEntry) forgetAcked() {
	for seq := range e.covered {
		if seq > e.readUpTo {
			continue
		}
		held := false
		for _, delta := range e.deltas {
			if delta.seqs[seq] {
				held = true
				break
			}
		}
		if !held {
			delete(e.covered, seq)
		}
	}
}

// noteGone notes which batches this refresh, which ended now, has no more. Call
// with e.mu held.
func (e *tailEntry) noteGone(now time.Time) {
	held := map[uint64]bool{}
	for _, delta := range e.deltas {
		maps.Copy(held, delta.seqs)
	}
	// No query a rule runs takes as long as a file is kept for it.
	maps.DeleteFunc(e.gone, func(_ uint64, at time.Time) bool { return now.Sub(at) > tailFileGrace })
	if e.gone == nil {
		e.gone = map[uint64]time.Time{}
	}
	for seq := range e.held {
		if !held[seq] {
			e.gone[seq] = now
		}
	}
	e.held = held
}

// lost: a query that started then, whose segments hold the batches covered, can
// miss a batch that is gone since. Call with e.mu held.
func (e *tailEntry) lost(started time.Time, covered map[uint64]bool) bool {
	for seq, at := range e.gone {
		if !at.Before(started) && !covered[seq] {
			return true
		}
	}
	return false
}

// holdsAny: one of delta's batches is in seqs.
func (d tailDelta) holdsAny(seqs map[uint64]bool) bool {
	for seq := range seqs {
		if d.seqs[seq] {
			return true
		}
	}
	return false
}

func (t *Tail) entry(projectID uuid.UUID, stream string) *tailEntry {
	key := tailKey{projectID: projectID, apart: t.apart != "" && stream == t.apart}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[key]
	if !ok {
		entry = &tailEntry{apart: key.apart}
		t.entries[key] = entry
	}
	entry.usedAt = time.Now()
	return entry
}

// retire schedules dropped deltas' files for deletion and deletes those
// past the grace period.
func (t *Tail) retire(deltas []tailDelta) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for _, delta := range deltas {
		for _, file := range delta.files {
			t.retired = append(t.retired, retiredFile{path: file.Path, at: now})
		}
	}
	kept := t.retired[:0]
	for _, file := range t.retired {
		if now.Sub(file.at) < tailFileGrace {
			kept = append(kept, file)
			continue
		}
		if err := os.Remove(file.path); err != nil && !os.IsNotExist(err) {
			t.log.Warn("Failed to remove an old tail file", "path", filepath.Base(file.path), "error", err)
		}
	}
	t.retired = kept
}

// widen is the range covering both (an unset range is zero).
func widen(current, more seqRange) seqRange {
	if current == (seqRange{}) {
		return more
	}
	return seqRange{min(current.first, more.first), max(current.last, more.last)}
}
