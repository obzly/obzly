package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"obzly/internal/broker"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

const (
	testStream  = "rows"
	otherStream = "other_rows"
)

// fakeDeltas is a DeltaWriter recording each delta's payloads in its file
// name (no file is written; a payload's name ends at its first "|", so a
// test can pad it); a payload starting with "slow" blocks until release is
// closed. largest is the most payload bytes one write got.
type fakeDeltas struct {
	dir     string
	release chan struct{}
	mu      sync.Mutex
	largest int
	// alsoOther: every delta has a file of otherStream too.
	alsoOther bool
	// failures: how many of the next writes fail.
	failures int
}

// A query on a tail that is still usable but older than TailRefreshAfter
// gets the batches published since: it used to be served the old files
// while a refresh ran in the background, missing everything since the
// replica was last queried.
func Test_TailFiles_StaleTail_QueryGetsBatchesPublishedJustBefore(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "first")
	require.Equal(t, []string{"first"}, tailPayloads(t, tail, project, time.Time{}))

	time.Sleep(TailRefreshAfter + 100*time.Millisecond)
	publish(t, client, project, "second")

	require.Equal(t, []string{"first", "second"}, tailPayloads(t, tail, project, time.Time{}))
}

// A segment uploaded after the tail's last refresh holds rows of it: the
// query waits for a refresh that drops the batches a worker acked and reads
// what is pending now, so nothing is counted twice or missed.
func Test_TailFiles_SegmentNewerThanTheTail_DropsAckedBatchesAndAddsNewOnes(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "first")
	require.Equal(t, []string{"first"}, tailPayloads(t, tail, project, time.Time{}))

	ackOldest(t, client, project)
	uploaded := time.Now().UTC()
	publish(t, client, project, "second")

	require.Equal(t, []string{"second"}, tailPayloads(t, tail, project, uploaded))
}

// A refresh writing a long pending window serves each chunk once written: a
// query waits past TailWaitForRefresh while chunks are being written, up to
// TailMaxWaitForRefresh, then gets the chunks done rather than nothing; the
// next query gets the rest.
func Test_TailFiles_ChunkStillWriting_QueryGetsTheChunksDoneAfterTheLongerWait(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{release: make(chan struct{})}
	tail := newTestTail(t, deltas)
	tail.wait, tail.maxWait, tail.minChunk = 50*time.Millisecond, 400*time.Millisecond, 1
	project := uuid.New()
	for _, payload := range []string{"one", "two", "slow-three", "four"} {
		publish(t, client, project, payload)
	}

	started := time.Now()
	got := tailPayloads(t, tail, project, time.Time{})

	require.Equal(t, []string{"one", "two", "four"}, got)
	require.GreaterOrEqual(t, time.Since(started), tail.maxWait, "waited the longer wait while writing")
	close(deltas.release)
	require.Eventually(t, func() bool {
		return slices.Equal(tailPayloads(t, tail, project, time.Time{}), []string{"one", "two", "slow-three", "four"})
	}, 5*time.Second, 20*time.Millisecond)
}

// A refresh still running from before a segment became readable may serve
// rows of it: the query waits for it to end and for a new one, which drops
// the batches the worker acked.
func Test_TailFiles_RefreshRunningFromBeforeASegment_WaitsForTheNextOne(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{release: make(chan struct{})}
	tail := newTestTail(t, deltas)
	tail.wait, tail.maxWait, tail.minChunk = 50*time.Millisecond, 100*time.Millisecond, 1
	project := uuid.New()
	publish(t, client, project, "slow-first")
	require.Empty(t, tailPayloads(t, tail, project, time.Time{}), "still writing")

	ackOldest(t, client, project)
	uploaded := time.Now().UTC()
	publish(t, client, project, "second")
	tail.wait, tail.maxWait = 5*time.Second, 5*time.Second
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(deltas.release)
	}()

	require.Equal(t, []string{"second"}, tailPayloads(t, tail, project, uploaded))
}

// A refresh splits a long pending window into one chunk per writer, in
// order, none under the minimum.
// A pending window bigger than a page is read and written a page at a time,
// in chunks of at most maxChunk: a fresh API replica used to read all of it
// and decode four quarters of it at once, which OOM-killed a 4 GiB pod.
func Test_TailFiles_BacklogOfSeveralPages_ServesEveryBatchWithoutAnOversizedWrite(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{}
	tail := newTestTail(t, deltas)
	tail.maxChunk = 450_000
	// The smallest page (broker.MaxIngestPayload) holds two batches. No more
	// than TailMaxDeltas batches: past that the refresh merges the fake files,
	// which fails, and the query only got them if it read before the merge.
	tail.page = 1
	project := uuid.New()
	var want []string
	for i := range TailMaxDeltas {
		name := fmt.Sprintf("p%02d", i)
		publish(t, client, project, name+"|"+strings.Repeat("x", 400_000))
		want = append(want, name)
	}

	require.Equal(t, want, tailPayloads(t, tail, project, time.Time{}))
	require.LessOrEqual(t, deltas.largest, 450_000, "no write gets more than maxChunk of payload")
}

// The refresh stops at its byte budget, oldest batches first, as one read
// up to tailMaxBytes did.
func Test_TailFiles_BacklogOverTheBudget_ServesTheOldestBatchesThatFit(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	tail.maxBytes = 3 * 400_010
	project := uuid.New()
	for i := range 6 {
		publish(t, client, project, fmt.Sprintf("p%02d|%s", i, strings.Repeat("x", 400_000)))
	}

	require.Equal(t, []string{"p00", "p01", "p02"}, tailPayloads(t, tail, project, time.Time{}))
}

// A worker's segment is readable before JetStream confirms its batches'
// acks, so the tail still has them: a query reading that segment used to
// count its rows twice (a CI run of the spans tail test saw 6 spans of 3).
// The query now gets every other batch, and none of the segment's.
func Test_TailFiles_BatchInAReadableSegmentNotAckedYet_IsLeftOutAndTheRestServed(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "one")
	inSegment := publish(t, client, project, "two")
	publish(t, client, project, "three")
	require.Equal(t, []string{"one", "two", "three"}, tailPayloads(t, tail, project, time.Time{}))

	readable := time.Now().UTC()

	require.ElementsMatch(t, []string{"one", "three"}, tailPayloads(t, tail, project, readable, inSegment))
	require.ElementsMatch(t, []string{"one", "two", "three"}, tailPayloads(t, tail, project, time.Time{}),
		"a query not reading that segment still gets the batch")
}

// With two streams, a batch whose segment of one is readable is still served
// for the other until that one's segment is.
func Test_TailFiles_BatchCoveredForOneStream_IsStillServedForTheOther(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{alsoOther: true})
	project := uuid.New()
	publish(t, client, project, "one")
	inSegment := publish(t, client, project, "two")
	require.Equal(t, []string{"one", "two"}, tailPayloads(t, tail, project, time.Time{}))

	readable := time.Now().UTC()

	require.Equal(t, []string{"one"}, tailPayloads(t, tail, project, readable, inSegment))
	require.ElementsMatch(t, []string{"one", "two"}, streamPayloads(t, tail, project, otherStream, readable))
	require.Equal(t, []string{"one"}, streamPayloads(t, tail, project, otherStream, readable, inSegment))
}

// A worker can write and upload a batch before this replica's tail has read
// it: it is left out when first read.
func Test_TailFiles_CoveredBatchNotReadYet_IsLeftOutWhenRead(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "one")
	require.Equal(t, []string{"one"}, tailPayloads(t, tail, project, time.Time{}))
	inSegment := publish(t, client, project, "two")
	publish(t, client, project, "three")

	readable := time.Now().UTC()

	require.ElementsMatch(t, []string{"one", "three"}, tailPayloads(t, tail, project, readable, inSegment))
}

// A flood of batches of the separate stream is neither decoded nor returned
// for a query on the others, and those read once are not read again; the
// separate stream's own tail has only them.
// A refresh still running when the replica closed its broker connection
// crashed the process, with the requests it was finishing.
func Test_TailRead_AfterTheBrokerConnectionClosed_ReturnsAnError(t *testing.T) {
	client := startTailBroker(t)
	project := uuid.New()
	publish(t, client, project, "a")
	tail := newTestTail(t, &fakeDeltas{})
	broker.ShutdownDefault()

	_, _, err := tail.read(context.Background(), project, 1, 0, 1<<20)

	require.ErrorIs(t, err, errBrokerClosed)
}

func Test_TailFiles_SeparateStream_EachTailHoldsOnlyItsOwnBatches(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{alsoOther: true}
	tail := newTestTail(t, deltas)
	WithSeparateStream(otherStream, func(payload []byte) bool {
		return strings.HasPrefix(string(payload), "visitor")
	})(tail)
	project := uuid.New()
	for i := range 5 {
		publish(t, client, project, fmt.Sprintf("visitor%d", i))
	}
	publish(t, client, project, "log1")
	last := publish(t, client, project, "visitor5")

	require.Equal(t, []string{"log1"}, tailPayloads(t, tail, project, time.Time{}))
	require.Equal(t, len("log1"), deltas.largest, "no visitor's batch is decoded")
	require.Equal(t, last, tail.entry(project, testStream).skipped.lastSeq, "the next refresh reads on after it")
	require.Equal(t, []string{"visitor0", "visitor1", "visitor2", "visitor3", "visitor4", "visitor5"},
		streamPayloads(t, tail, project, otherStream, time.Time{}))

	time.Sleep(TailRefreshAfter + 100*time.Millisecond)
	publish(t, client, project, "log2")
	publish(t, client, project, "visitor6")
	require.Equal(t, []string{"log1", "log2"}, tailPayloads(t, tail, project, time.Time{}))
	require.Len(t, streamPayloads(t, tail, project, otherStream, time.Time{}), 7)
}

// Sequences start over when the stream is recreated: batches skipped before
// must not hide the new ones.
func Test_TailFiles_SkippedBatchesGone_ReadsFromTheStartAgain(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	WithSeparateStream(otherStream, func(payload []byte) bool {
		return strings.HasPrefix(string(payload), "visitor")
	})(tail)
	project := uuid.New()
	publish(t, client, project, "log1")
	entry := tail.entry(project, testStream)
	entry.skipped = tailDelta{lastSeq: 1000, subjects: map[string]seqRange{"ingest.logs.0.gone": {900, 1000}}}

	require.Eventually(t, func() bool {
		return slices.Equal(tailPayloads(t, tail, project, time.Time{}), []string{"log1"})
	}, 5*time.Second, 50*time.Millisecond)
}

// A query told that the tail is complete got every pending row.
func Test_TailFiles_BacklogOverTheBudget_IsReportedIncompleteUntilReadThrough(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	tail.maxBytes = 3 * 400_010
	project := uuid.New()
	for i := range 5 {
		publish(t, client, project, fmt.Sprintf("p%02d|%s", i, strings.Repeat("x", 400_000)))
	}

	_, complete := tail.TailFiles(context.Background(), project, testStream, time.Time{}, nil)
	require.False(t, complete)

	time.Sleep(TailRefreshAfter + 100*time.Millisecond)
	require.Equal(t, []string{"p00", "p01", "p02", "p03", "p04"}, tailPayloads(t, tail, project, time.Time{}))
	_, complete = tail.TailFiles(context.Background(), project, testStream, time.Time{}, nil)
	require.True(t, complete)
}

func Test_TailFiles_RefreshNotDoneInTime_IsReportedIncomplete(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{release: make(chan struct{})}
	tail := newTestTail(t, deltas)
	tail.wait, tail.maxWait, tail.minChunk = 50*time.Millisecond, 200*time.Millisecond, 1
	project := uuid.New()
	publish(t, client, project, "slow-one")

	_, complete := tail.TailFiles(context.Background(), project, testStream, time.Time{}, nil)
	require.False(t, complete)

	close(deltas.release)
	require.Eventually(t, func() bool {
		files, complete := tail.TailFiles(context.Background(), project, testStream, time.Time{}, nil)
		return complete && len(files) == 1
	}, 5*time.Second, 20*time.Millisecond)
}

func Test_TailFiles_NothingPending_IsComplete(t *testing.T) {
	startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})

	files, complete := tail.TailFiles(context.Background(), uuid.New(), testStream, time.Time{}, nil)

	require.Empty(t, files)
	require.True(t, complete)
}

func Test_Chunks_WriterShareOverTheMax_SplitsIntoMoreChunksThanWriters(t *testing.T) {
	tail := &Tail{minChunk: 10, maxChunk: 25}
	var batches []broker.PendingMessage
	for seq := range uint64(20) {
		batches = append(batches, broker.PendingMessage{Seq: seq + 1, Data: make([]byte, 10)})
	}

	chunks := tail.chunks(batches)

	require.GreaterOrEqual(t, len(chunks), 8, "200 bytes in chunks of at most 25")
	next := uint64(1)
	for _, chunk := range chunks {
		size := 0
		for _, msg := range chunk {
			require.Equal(t, next, msg.Seq, "in order")
			next++
			size += len(msg.Data)
		}
		require.LessOrEqual(t, size, 25)
	}
	require.Equal(t, uint64(21), next, "every batch once")
}

func Test_Chunks_SplitsByPayloadSizeInOrder(t *testing.T) {
	tail := &Tail{minChunk: 10}
	var batches []broker.PendingMessage
	for seq := range uint64(9) {
		batches = append(batches, broker.PendingMessage{Seq: seq + 1, Data: make([]byte, 10)})
	}

	chunks := tail.chunks(batches)

	require.Len(t, chunks, tailWriters)
	var seqs []uint64
	for _, chunk := range chunks {
		require.NotEmpty(t, chunk)
		for _, msg := range chunk {
			seqs = append(seqs, msg.Seq)
		}
	}
	require.Equal(t, []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9}, seqs)
	require.Len(t, (&Tail{minChunk: 100}).chunks(batches), 1, "under two chunks' worth: one")
}

func (f *fakeDeltas) write(projectID uuid.UUID, payloads [][]byte) (map[string]*segments.Segment, error) {
	names := make([]string, len(payloads))
	size := 0
	for i, payload := range payloads {
		size += len(payload)
		names[i], _, _ = strings.Cut(string(payload), "|")
		if strings.HasPrefix(names[i], "slow") {
			<-f.release
		}
	}
	f.mu.Lock()
	f.largest = max(f.largest, size)
	fails := f.failures > 0
	f.failures--
	f.mu.Unlock()
	if fails {
		return nil, errors.New("disk full")
	}
	now := time.Now().UTC()
	files := map[string]*segments.Segment{testStream: {
		ProjectID: projectID, Path: filepath.Join(f.dir, strings.Join(names, ",")), MinTime: now, MaxTime: now,
	}}
	if f.alsoOther {
		files[otherStream] = &segments.Segment{ProjectID: projectID,
			Path: filepath.Join(f.dir, otherStream, strings.Join(names, ",")), MinTime: now, MaxTime: now}
	}
	return files, nil
}

// Rows are taken to arrive within lateMargin of their time, so only a range
// that ended longer than that before the oldest pending batch can't have any.
func Test_MayHoldRows_OnlyForRangesReachingTheOldestPendingBatch(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	tail.lateMargin = time.Second
	ctx, project := context.Background(), uuid.New()
	may := func(to time.Time) bool { return tail.MayHoldRows(ctx, project, to) }

	require.False(t, may(time.Now().Add(-time.Hour)), "nothing is pending")
	published := time.Now()
	publish(t, client, project, "first")
	time.Sleep(2 * tail.lateMargin)
	publish(t, client, project, "second")

	require.True(t, may(time.Now()))
	require.True(t, may(published), "a backlog: the range is over, its batch still waits")
	require.False(t, may(published.Add(-2*tail.lateMargin)))

	ackOldest(t, client, project)
	require.Eventually(t, func() bool { return !may(published) }, 5*time.Second, 20*time.Millisecond)
}

// Brokers that don't answer hold a query up once, not again for every panel.
func Test_MayHoldRows_BrokersDontAnswer_ReadsTheTailAndAsksAgainLater(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	client.Conn.Close()
	old := time.Now().Add(-24 * time.Hour)

	require.True(t, tail.MayHoldRows(context.Background(), uuid.New(), old))
	require.True(t, tail.probeAgain.After(time.Now()))
	started := time.Now()
	require.True(t, tail.MayHoldRows(context.Background(), uuid.New(), old))
	require.Less(t, time.Since(started), tailProbeWait/2)
}

// A replica that isn't connected can't tell what is pending: a query taking
// that for "nothing" would have an alert rule fire for silence.
func Test_TailFiles_NoBrokerConnection_IsReportedIncomplete(t *testing.T) {
	tail := newTestTail(t, &fakeDeltas{})
	broker.SetDefault(nil)

	files, complete := tail.TailFiles(context.Background(), uuid.New(), testStream, time.Time{}, nil)
	require.Empty(t, files)
	require.False(t, complete)
	_, _, err := tail.OldestPending(context.Background(), uuid.New())
	require.Error(t, err)
	complete, _ = tail.Refresh(context.Background(), uuid.New())
	require.False(t, complete)
}

// The queries of a rule, and the rules of a project judged as of one time, share
// a refresh, unless a segment became readable since.
func Test_TailFiles_RefreshedSinceTheTimeAskedAbout_IsNotRefreshedAgain(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "first")
	at := time.Now().UTC()
	complete, overBudget := tail.Refresh(context.Background(), project)
	require.True(t, complete)
	require.False(t, overBudget)
	publish(t, client, project, "second")
	time.Sleep(TailRefreshAfter + 100*time.Millisecond)
	ctx := segments.WithTailRead(context.Background(), &segments.TailRead{At: at, Pending: true})

	files, complete := tail.TailFiles(ctx, project, testStream, time.Time{}, nil)
	require.True(t, complete)
	require.Len(t, files, 1)

	files, complete = tail.TailFiles(ctx, project, testStream, time.Now().UTC(), nil)
	require.True(t, complete)
	require.Len(t, files, 2)
}

// While another query's refresh runs, a rule waits for it rather than take the
// tail for incomplete.
func Test_TailFiles_AnotherRefreshRunning_RuleWaitsForItAndGetsEveryRow(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{release: make(chan struct{})}
	tail := newTestTail(t, deltas)
	project := uuid.New()
	publish(t, client, project, "first")
	at := time.Now().UTC()
	complete, _ := tail.Refresh(context.Background(), project)
	require.True(t, complete)
	time.Sleep(TailRefreshAfter + 100*time.Millisecond)
	publish(t, client, project, "slow-second")
	startSlowRefresh(t, tail, project)
	time.AfterFunc(200*time.Millisecond, func() { close(deltas.release) })
	ctx := segments.WithTailRead(context.Background(), &segments.TailRead{At: at, Pending: true})

	files, complete := tail.TailFiles(ctx, project, testStream, time.Time{}, nil)

	require.True(t, complete)
	require.Len(t, files, 2)
}

// A refresh that read the batches before the time a rule is judged at isn't
// enough: rows accepted in between are only in the next one.
func Test_TailFiles_RefreshRunningFromBeforeTheTimeAskedAbout_WaitsForTheNextOne(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{release: make(chan struct{})}
	tail := newTestTail(t, deltas)
	project := uuid.New()
	publish(t, client, project, "slow-first")
	startSlowRefresh(t, tail, project)
	publish(t, client, project, "second")
	time.AfterFunc(200*time.Millisecond, func() { close(deltas.release) })
	ctx := segments.WithTailRead(context.Background(), &segments.TailRead{At: time.Now().UTC(), Pending: true})

	files, complete := tail.TailFiles(ctx, project, testStream, time.Time{}, nil)

	require.True(t, complete)
	require.Len(t, files, 2)
}

// A worker writes and acks batches after a rule's query listed its segments:
// once a refresh dropped them the query has their rows from neither. The next
// try, which lists the segments again, is fine.
func Test_TailFiles_BatchesAckedSinceTheQueryStarted_AreReportedMissing(t *testing.T) {
	for name, tc := range map[string]struct {
		acked    int
		inListed bool // the first batch is in a segment the query listed
		want     bool
	}{
		"none": {0, false, true}, "one of a file": {1, false, false}, "all": {2, false, false},
		"none, one in a listed segment": {0, true, true}, "one in a listed segment": {1, true, true},
		"all, one in a listed segment": {2, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			client := startTailBroker(t)
			tail := newTestTail(t, &fakeDeltas{})
			project := uuid.New()
			var covered []uint64
			if first := publish(t, client, project, "first"); tc.inListed {
				covered = []uint64{first}
			}
			publish(t, client, project, "second")
			at := time.Now().UTC()
			complete, _ := tail.Refresh(context.Background(), project)
			require.True(t, complete)
			ctx := segments.WithTailRead(context.Background(), &segments.TailRead{At: at, Pending: true})
			for range tc.acked {
				ackOldest(t, client, project)
			}

			// Another segment it did list makes it refresh.
			_, complete = tail.TailFiles(ctx, project, testStream, time.Now().UTC(), covered)
			require.Equal(t, tc.want, complete)

			ctx = segments.WithTailRead(context.Background(), &segments.TailRead{At: at, Pending: true})
			_, complete = tail.TailFiles(ctx, project, testStream, time.Time{}, nil)
			require.True(t, complete)
		})
	}
}

// Only a refresh that has ended knows which batches are gone: one still merging
// files when the wait is over isn't enough for a rule.
func Test_TailFiles_RefreshNotEndedInTime_RuleGetsItAsIncomplete(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "first")
	at := time.Now().UTC()
	complete, _ := tail.Refresh(context.Background(), project)
	require.True(t, complete)
	entry := tail.entry(project, testStream)
	require.Eventually(t, func() bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if entry.refreshed != nil {
			return false
		}
		entry.refreshed = make(chan struct{}) // another one, its chunks written
		return true
	}, 5*time.Second, time.Millisecond)
	tail.wait, tail.maxWait = 50*time.Millisecond, 50*time.Millisecond
	ctx := segments.WithTailRead(context.Background(), &segments.TailRead{At: at, Pending: true})

	files, complete := tail.TailFiles(ctx, project, testStream, time.Time{}, nil)

	require.Len(t, files, 1)
	require.False(t, complete)
}

// A failed refresh starts over, so the next one reads every batch again: one
// acked since the query started is gone, though no refresh found it in a file.
func Test_TailFiles_BatchAckedBeforeItIsReadAgain_IsReportedMissing(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{}
	tail := newTestTail(t, deltas)
	project := uuid.New()
	publish(t, client, project, "first")
	at := time.Now().UTC()
	complete, _ := tail.Refresh(context.Background(), project)
	require.True(t, complete)
	publish(t, client, project, "second")
	deltas.failures = 1
	_, complete = tail.TailFiles(context.Background(), project, testStream, time.Now().UTC(), nil)
	require.False(t, complete)
	ctx := segments.WithTailRead(context.Background(), &segments.TailRead{At: at, Pending: true})
	ackOldest(t, client, project)

	files, complete := tail.TailFiles(ctx, project, testStream, time.Now().UTC(), nil)

	require.Len(t, files, 1)
	require.False(t, complete)
}

// Deleting and creating the stream starts its sequences over: batches a tail
// would take for ones it read long ago are new, also in a lane it knows nothing
// of.
func Test_TailFiles_StreamCreatedAgain_ReadsItsBatches(t *testing.T) {
	for name, lanes := range map[string][]int{
		"same lane": {0, 0}, "another lane": {1, 1}, "another lane first": {1, 0, 0, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			client := startTailBroker(t)
			tail := newTestTail(t, &fakeDeltas{})
			project := uuid.New()
			for _, payload := range []string{"old-1", "old-2", "old-3"} {
				publish(t, client, project, payload)
			}
			require.Len(t, tailPayloads(t, tail, project, time.Time{}), 3)

			require.NoError(t, client.JetStream.DeleteStream(context.Background(), "INGEST_LOGS"))
			require.NoError(t, client.EnsureIngestStreams(context.Background(),
				broker.StreamSettings{Replicas: 1, MaxBytes: 64 << 20}))
			var want []string
			for i, lane := range lanes {
				want = append(want, fmt.Sprintf("new-%d", i))
				subject := broker.IngestSubject(broker.SignalLogs, project)
				if lane == 1 {
					subject = fmt.Sprintf("ingest.logs.%d.%s", (broker.ShardFor(project)+1)%4, project)
				}
				_, err := client.JetStream.Publish(context.Background(), subject, []byte(want[i]))
				require.NoError(t, err)
			}

			require.Equal(t, want, tailPayloads(t, tail, project, time.Now().UTC()))
		})
	}
}

func Test_Tail_WorkerLimits_SmallWritesNoMergerAndTheOldestBatchesWithinTheBudget(t *testing.T) {
	client := startTailBroker(t)
	deltas := &fakeDeltas{}
	tail := newTestTail(t, deltas, WithWorkerLimits(10<<20, make(chan struct{}, 1)))
	project := uuid.New()
	padding := strings.Repeat("x", 900_000)
	for i := range 14 {
		publish(t, client, project, fmt.Sprintf("p%02d|%s", i, padding))
	}

	complete, overBudget := tail.Refresh(context.Background(), project)

	require.False(t, complete)
	require.True(t, overBudget)
	require.LessOrEqual(t, deltas.largest, workerTailChunkBytes)
	require.Nil(t, tail.merger)
	require.Equal(t, 1, cap(tail.writers))
	time.Sleep(TailRefreshAfter + 100*time.Millisecond)
	complete, overBudget = tail.Refresh(context.Background(), project)
	require.True(t, complete, "the next refresh reads on")
	require.False(t, overBudget)
}

// Without a merger the files add up: past workerTailMaxDeltas the pending
// batches are read again, into few files, and each is served once.
func Test_TailFiles_WorkerWithManyFiles_ReadsThePendingBatchesAgain(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{}, WithWorkerLimits(10<<20, make(chan struct{}, 1)))
	project := uuid.New()
	var want []string
	for i := range workerTailMaxDeltas + 2 {
		want = append(want, fmt.Sprintf("p%02d", i))
		publish(t, client, project, want[i])
		require.Equal(t, want, tailPayloads(t, tail, project, time.Now().UTC()))
	}
	require.Len(t, tail.entries[tailKey{project, false}].deltas, 1)
}

// One refresh of a large budget writes more files than that: reading them all
// again at each refresh would never end.
func Test_TailFiles_WorkerWithALargeBudget_KeepsTheFilesOfOneFullRefresh(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{}, WithWorkerLimits(300<<20, make(chan struct{}, 1)))
	tail.minChunk, tail.maxChunk = 1, 1 // a file per batch
	project := uuid.New()
	const files = 300 << 20 / workerTailChunkBytes
	for i := range files {
		publish(t, client, project, fmt.Sprintf("p%02d", i))
	}
	require.Len(t, tailPayloads(t, tail, project, time.Now().UTC()), files)
	first := tail.entries[tailKey{project, false}].deltas[0].files[testStream]
	publish(t, client, project, "new")

	require.Len(t, tailPayloads(t, tail, project, time.Now().UTC()), files+1)

	require.Same(t, first, tail.entries[tailKey{project, false}].deltas[0].files[testStream])
}

// A worker's tails share its little memory: while one refreshes the others
// wait, and say they are incomplete if that takes too long.
func Test_Tail_TailsSharingAGate_RefreshOneAtATime(t *testing.T) {
	client := startTailBroker(t)
	gate := make(chan struct{}, 1)
	slow, other := &fakeDeltas{release: make(chan struct{})}, &fakeDeltas{release: make(chan struct{})}
	close(other.release)
	first, second := newTestTail(t, slow, WithWorkerLimits(1<<20, gate)), newTestTail(t, other, WithWorkerLimits(1<<20, gate))
	first.wait, first.maxWait = 300*time.Millisecond, 300*time.Millisecond
	second.wait, second.maxWait = 300*time.Millisecond, 300*time.Millisecond
	project := uuid.New()
	publish(t, client, project, "slow-one")

	complete, _ := first.Refresh(context.Background(), project)
	require.False(t, complete)
	complete, _ = second.Refresh(context.Background(), project)
	require.False(t, complete)
	require.Zero(t, other.largest, "waited for the first refresh")

	close(slow.release)
	require.Eventually(t, func() bool {
		complete, _ := second.Refresh(context.Background(), project)
		return complete
	}, 5*time.Second, 20*time.Millisecond)
}

func Test_DropIdle_ProjectNotAskedAbout_IsForgotten(t *testing.T) {
	client := startTailBroker(t)
	tail := newTestTail(t, &fakeDeltas{})
	project := uuid.New()
	publish(t, client, project, "first")
	require.Len(t, tailPayloads(t, tail, project, time.Time{}), 1)

	tail.DropIdle(time.Minute)
	require.Len(t, tail.entries, 1)
	time.Sleep(10 * time.Millisecond)
	tail.DropIdle(time.Millisecond)

	require.Empty(t, tail.entries)
	require.Len(t, tail.retired, 1, "its file goes once no query can still read it")
	require.Len(t, tailPayloads(t, tail, project, time.Time{}), 1, "read again when asked for")
}

// startSlowRefresh has another query start a refresh that is writing a "slow"
// batch when it returns.
func startSlowRefresh(t *testing.T, tail *Tail, project uuid.UUID) {
	t.Helper()
	go tail.TailFiles(context.Background(), project, testStream, time.Time{}, nil)
	entry := tail.entry(project, testStream)
	require.Eventually(t, func() bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		return entry.writing > 0
	}, 5*time.Second, 5*time.Millisecond)
}

func newTestTail(t *testing.T, deltas *fakeDeltas, options ...TailOption) *Tail {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	deltas.dir = t.TempDir()
	tail, err := NewTail(broker.SignalLogs, filepath.Join(t.TempDir(), "tail"),
		func() (DeltaWriter, error) { return deltas.write, nil }, log, options...)
	require.NoError(t, err)
	// A query waits 3 s for a refresh in production; a slow CI runner reading a
	// multi-MB backlog overran that and got no rows. Tests about the wait set
	// their own.
	tail.wait, tail.maxWait = 20*time.Second, 20*time.Second
	return tail
}

func startTailBroker(t *testing.T) *broker.Client {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client, err := broker.StartInProcess("tail-"+uuid.NewString()[:8], t.TempDir(), log)
	require.NoError(t, err)
	require.NoError(t, client.EnsureIngestStreams(context.Background(),
		broker.StreamSettings{Replicas: 1, MaxBytes: 64 << 20}))
	broker.SetDefault(client)
	t.Cleanup(broker.ShutdownDefault)
	return client
}

// publish returns the batch's stream sequence.
func publish(t *testing.T, client *broker.Client, project uuid.UUID, payload string) uint64 {
	t.Helper()
	ack, err := client.JetStream.Publish(context.Background(), broker.IngestSubject(broker.SignalLogs, project),
		[]byte(payload))
	require.NoError(t, err)
	return ack.Sequence
}

// ackOldest acks project's oldest batch as its shard's worker would.
func ackOldest(t *testing.T, client *broker.Client, project uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	consumer, err := client.JetStream.CreateOrUpdateConsumer(ctx, "INGEST_LOGS", jetstream.ConsumerConfig{
		Durable: "tail-test-" + uuid.NewString()[:8], AckPolicy: jetstream.AckExplicitPolicy,
		FilterSubject: broker.IngestSubject(broker.SignalLogs, project),
	})
	require.NoError(t, err)
	batch, err := consumer.Fetch(1, jetstream.FetchMaxWait(2*time.Second))
	require.NoError(t, err)
	for msg := range batch.Messages() {
		require.NoError(t, msg.DoubleAck(ctx))
	}
	// The stream allows one consumer per subject.
	require.NoError(t, client.JetStream.DeleteConsumer(ctx, "INGEST_LOGS", consumer.CachedInfo().Name))
}

// tailPayloads is the payloads the query's tail files hold, in order.
func tailPayloads(t *testing.T, tail *Tail, project uuid.UUID, newestReadable time.Time, covered ...uint64) []string {
	t.Helper()
	return streamPayloads(t, tail, project, testStream, newestReadable, covered...)
}

// streamPayloads is tailPayloads for stream.
func streamPayloads(
	t *testing.T,
	tail *Tail,
	project uuid.UUID,
	stream string,
	newestReadable time.Time,
	covered ...uint64,
) []string {
	t.Helper()
	var payloads []string
	files, _ := tail.TailFiles(context.Background(), project, stream, newestReadable, covered)
	for _, file := range files {
		payloads = append(payloads, strings.Split(filepath.Base(file.Path), ",")...)
	}
	return payloads
}
