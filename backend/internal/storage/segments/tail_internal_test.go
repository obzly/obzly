package segments

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_AppendTail_SegmentNotUploadedOnAnotherReplica_DoesNotHideTheTail(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.parquet")
	require.NoError(t, os.WriteFile(local, []byte("x"), 0o600))
	base := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	uploadedAt := base.Add(time.Minute)
	records := []*SegmentRecord{
		{Path: filepath.Join(dir, "uploaded.parquet"), CreatedAt: base, UploadedAt: &uploadedAt},
		{Path: local, CreatedAt: base.Add(2 * time.Minute)},
		// Another replica's newest segment, only on its own disk.
		{Path: filepath.Join(dir, "elsewhere.parquet"), CreatedAt: base.Add(5 * time.Minute)},
	}
	tail := &recordingTail{}

	files := AppendTail(context.Background(), tail, uuid.New(), "spans", records, base, base.Add(time.Hour), nil)

	assert.Equal(t, base.Add(2*time.Minute), tail.newestReadable,
		"only segments readable here move the tail's cutoff")
	require.Len(t, files, 1, "the tail still serves the pending rows")
}

// Readable segments' unacked batches go to the tail to leave out; those of a
// segment not readable here don't, as the tail is all the query has of them.
func Test_AppendTail_ReadableSegmentsNotAcked_PassTheirBatchesAsCovered(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.parquet")
	require.NoError(t, os.WriteFile(local, []byte("x"), 0o600))
	base := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	uploadedAt := base.Add(time.Minute)
	records := []*SegmentRecord{
		{Path: filepath.Join(dir, "uploaded.parquet"), CreatedAt: base, UploadedAt: &uploadedAt,
			IngestSeqs: IngestSeqs{1, 2}},
		{Path: local, CreatedAt: base.Add(2 * time.Minute), IngestSeqs: IngestSeqs{3}},
		{Path: filepath.Join(dir, "elsewhere.parquet"), CreatedAt: base.Add(5 * time.Minute), IngestSeqs: IngestSeqs{4}},
		{Path: local, CreatedAt: base},
	}
	tail := &recordingTail{}

	AppendTail(context.Background(), tail, uuid.New(), "spans", records, base, base.Add(time.Hour), nil)

	assert.Equal(t, []uint64{1, 2, 3}, tail.covered)
}

// Once its batches' acks are confirmed a segment no longer names them, and a
// tail refreshed before then may still hold them: the segment counts as
// readable from then, so the query has the tail refreshed first.
func Test_AppendTail_SegmentAckedAfterItWasReadable_MovesTheCutoffToTheAck(t *testing.T) {
	base := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	uploadedAt, ackedAt := base.Add(time.Minute), base.Add(2*time.Minute)
	records := []*SegmentRecord{{Path: "uploaded.parquet", CreatedAt: base, UploadedAt: &uploadedAt, AckedAt: &ackedAt}}
	tail := &recordingTail{}

	AppendTail(context.Background(), tail, uuid.New(), "spans", records, base, base.Add(time.Hour), nil)

	assert.Equal(t, ackedAt, tail.newestReadable)
}

// A range no pending row is from leaves the brokers alone, and misses nothing.
func Test_AppendTailNoting_NoPendingRowThatOld_DoesNotReadTheTail(t *testing.T) {
	base := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	tail := &recordingTail{noneUpTo: base}

	files, complete := AppendTailNoting(context.Background(), tail, uuid.New(), "spans", nil,
		base.Add(-time.Hour), base, nil)
	require.False(t, tail.asked)
	require.Empty(t, files)
	require.True(t, complete)

	AppendTail(context.Background(), tail, uuid.New(), "spans", nil, base, base.Add(time.Second), nil)
	require.True(t, tail.asked)
}

// A range read without the tail is computed again soon, when late rows are
// written; the day before a daily panel stays cached.
func Test_CacheTTL_OnlyRangesLateRowsMayStillReachAreKeptShort(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for ago, want := range map[time.Duration]time.Duration{
		0: 24 * time.Hour, 59 * time.Minute: 24 * time.Hour, time.Hour: lateRowsRecheck,
		19 * time.Hour: lateRowsRecheck, 24 * time.Hour: 24 * time.Hour,
	} {
		require.Equal(t, want, CacheTTL(now.Add(-ago), now, 24*time.Hour), "ended %s ago", ago)
	}
	require.Equal(t, time.Minute, CacheTTL(now.Add(-2*time.Hour), now, time.Minute))
}

func Test_ResolveFiles_SegmentNotUploadedYet_IsSkippedAsPending(t *testing.T) {
	dir := t.TempDir()
	record := &SegmentRecord{ID: uuid.New(), Stream: "spans", Path: filepath.Join(dir, "elsewhere.parquet")}

	_, source, err := resolveFile(context.Background(), &ObjectStore{}, dir, record)

	assert.True(t, errors.Is(err, ErrNotUploadedYet))
	assert.Equal(t, "pending", source)
	assert.NotContains(t, err.Error(), "no object storage is configured")
	assert.Empty(t, ResolveFiles(context.Background(), &ObjectStore{}, dir, []*SegmentRecord{record}))
}

// A worker's rollups, inventory and correlation leave the tail alone, and know
// that rows may be missing; an alert rule reads it, or not, as it says.
func Test_AppendTailNoting_TailOnRequest_OnlyReadByQueriesAskingForIt(t *testing.T) {
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		read               *TailRead
		onRequest          bool
		wantAsked, wantAll bool
	}{
		"API query":                      {nil, false, true, true},
		"other worker job":               {nil, true, false, false},
		"rule as of a stored time":       {&TailRead{At: at}, true, false, true},
		"rule as of a stored time, all":  {&TailRead{At: at}, false, false, true},
		"rule reading the pending rows":  {&TailRead{At: at, Pending: true}, true, true, true},
		"rule reading pending rows, all": {&TailRead{At: at, Pending: true}, false, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			recording := &recordingTail{}
			var tail TailSource = recording
			if tc.onRequest {
				tail = OnRequest(tail)
			}
			ctx := context.Background()
			if tc.read != nil {
				ctx = WithTailRead(ctx, tc.read)
			}

			_, complete := AppendTailNoting(ctx, tail, uuid.New(), "logs", nil, at.Add(-time.Hour), at, nil)

			require.Equal(t, tc.wantAsked, recording.asked)
			require.Equal(t, tc.wantAll, complete)
			require.False(t, tc.read.Missed())
		})
	}
}

// Once a rule's query missed rows its result is thrown away, so its other reads
// don't wait for the tail too.
func Test_AppendTailNoting_TailIncomplete_ReportsItAndDoesNotAskAgain(t *testing.T) {
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	read := &TailRead{At: at, Pending: true}
	ctx := WithTailRead(context.Background(), read)

	_, complete := AppendTailNoting(ctx, OnRequest(&recordingTail{incomplete: true}), uuid.New(), "metrics", nil,
		at.Add(-time.Hour), at, nil)
	require.False(t, complete)
	require.True(t, read.Missed())

	second := &recordingTail{}
	_, complete = AppendTailNoting(ctx, OnRequest(second), uuid.New(), "metrics", nil, at.Add(-time.Hour), at, nil)
	require.False(t, complete)
	require.False(t, second.asked)
}

// Object storage failing isn't silence: SQL mode skips the segment for people,
// who are told, but fails an alert rule. One not uploaded yet is still pending.
func Test_ResolveFilesReading_SegmentNotFetched_FailsOnlyQueriesThatMustNotMissRows(t *testing.T) {
	dir := t.TempDir()
	uploadedAt := time.Now().UTC()
	broken := &SegmentRecord{ID: uuid.New(), Stream: "logs", Path: filepath.Join(dir, "a.parquet"),
		ObjectKey: "logs/a.parquet", UploadedAt: &uploadedAt, SizeBytes: 10}
	notUploaded := &SegmentRecord{ID: uuid.New(), Stream: "logs", Path: filepath.Join(dir, "b.parquet")}
	rule := WithTailRead(context.Background(), &TailRead{At: uploadedAt})
	store, err := NewObjectStore(context.Background(), "file://"+t.TempDir())
	require.NoError(t, err)
	require.NoError(t, store.Close())

	files, err := ResolveFilesReading(context.Background(), store, dir, []*SegmentRecord{broken}, nil)
	require.NoError(t, err)
	require.Empty(t, files)
	_, err = ResolveFilesReading(rule, store, dir, []*SegmentRecord{broken}, nil)
	require.Error(t, err)
	_, err = ResolveFilesReading(rule, store, dir, []*SegmentRecord{notUploaded}, nil)
	require.NoError(t, err)
}

type recordingTail struct {
	incomplete     bool
	newestReadable time.Time
	covered        []uint64
	// noneUpTo: no pending row is from then or before; asked: TailFiles ran.
	noneUpTo time.Time
	asked    bool
}

func (r *recordingTail) MayHoldRows(_ context.Context, _ uuid.UUID, to time.Time) bool {
	return to.After(r.noneUpTo)
}

func (r *recordingTail) TailFiles(
	_ context.Context,
	_ uuid.UUID,
	_ string,
	newestReadable time.Time,
	covered []uint64,
) ([]TailFile, bool) {
	r.asked = true
	r.newestReadable = newestReadable
	r.covered = covered
	return []TailFile{{Path: "tail.parquet", MinTime: newestReadable, MaxTime: newestReadable.Add(time.Minute)}}, !r.incomplete
}
