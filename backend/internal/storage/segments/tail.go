package segments

import (
	"context"
	"os"
	"time"

	"github.com/google/uuid"
)

// TailSource gives a query the project's rows not in any readable segment
// yet, as Parquet files: with JetStream ingest, the batches a worker hasn't
// written yet (ingest.Tail). covered: the batches (stream sequences) the
// query's readable segments hold whose acks may not be confirmed yet, which
// the tail must leave out. complete: the files hold every such row.
//
// MayHoldRows: some of those rows can be from to or before. False saves the
// query TailFiles, which reads the batches from the brokers.
type TailSource interface {
	MayHoldRows(ctx context.Context, projectID uuid.UUID, to time.Time) bool
	TailFiles(ctx context.Context, projectID uuid.UUID, stream string, newestReadable time.Time,
		covered []uint64) (files []TailFile, complete bool)
}

// TailFile is one tail file and the time range of its rows.
type TailFile struct {
	Path             string
	MinTime, MaxTime time.Time
}

// LateRowsMargin: a range that ended longer than this before the oldest
// pending batch arrived is read without the tail (TailSource.MayHoldRows).
const LateRowsMargin = time.Hour

const (
	lateRowsRecheck = 30 * time.Minute
	// lateRowsUntil stays under a day: a daily panel with trend reads the day
	// before from the cache, and would compute it again every lateRowsRecheck.
	lateRowsUntil = 20 * time.Hour
)

// CacheTTL is how long to keep a result over a range ending at to, at most
// ttl. One read without the tail lacks rows that arrived late and weren't
// written yet, so it is computed again once they are.
func CacheTTL(to, now time.Time, ttl time.Duration) time.Duration {
	if age := now.Sub(to); age >= LateRowsMargin && age < lateRowsUntil {
		return min(ttl, lateRowsRecheck)
	}
	return ttl
}

// AppendTail adds tail's files for [from, to] to files. newestReadable,
// passed to the tail, is when the newest planned segment became readable
// (created on this disk or without object storage, or uploaded): a tail
// built before then may hold rows that segment has too. Readable segments'
// IngestSeqs go to the tail as covered, so a segment readable before its
// batches' acks are confirmed doesn't have its rows counted twice.
func AppendTail(
	ctx context.Context,
	tail TailSource,
	projectID uuid.UUID,
	stream string,
	records []*SegmentRecord,
	from, to time.Time,
	files []ResolvedFile,
) []ResolvedFile {
	files, _ = AppendTailNoting(ctx, tail, projectID, stream, records, from, to, files)
	return files
}

// AppendTailNoting is AppendTail that also reports whether the tail could
// give all of the project's rows that aren't in a readable segment yet.
func AppendTailNoting(
	ctx context.Context,
	tail TailSource,
	projectID uuid.UUID,
	stream string,
	records []*SegmentRecord,
	from, to time.Time,
	files []ResolvedFile,
) (all []ResolvedFile, complete bool) {
	if tail == nil || !tail.MayHoldRows(ctx, projectID, to) {
		return files, true
	}
	var newestReadable time.Time
	var covered []uint64
	for _, record := range records {
		readableAt := readableSince(record)
		if readableAt == nil {
			continue
		}
		if readableAt.After(newestReadable) {
			newestReadable = *readableAt
		}
		covered = append(covered, record.IngestSeqs...)
	}
	pending, complete := tail.TailFiles(ctx, projectID, stream, newestReadable, covered)
	for _, file := range pending {
		if !file.MaxTime.Before(from) && !file.MinTime.After(to) {
			files = append(files, ResolvedFile{Path: file.Path, MinTime: file.MinTime, MaxTime: file.MaxTime})
		}
	}
	return files, complete
}

// readableSince is when record became readable on this replica: when it was
// uploaded, or when it was written if it's on this disk. A segment another
// replica wrote and hasn't uploaded isn't readable here; its batches are
// still pending in JetStream, so the tail must keep serving them. One whose
// batches' acks were confirmed later counts from then (AckedAt): until then
// it named them in IngestSeqs, and a tail refreshed before may hold them.
func readableSince(record *SegmentRecord) *time.Time {
	var since *time.Time
	if record.UploadedAt != nil {
		since = record.UploadedAt
	} else if _, err := os.Stat(record.Path); err == nil {
		since = &record.CreatedAt
	}
	if since != nil && record.AckedAt != nil && record.AckedAt.After(*since) {
		return record.AckedAt
	}
	return since
}
