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
// the tail must leave out.
type TailSource interface {
	TailFiles(ctx context.Context, projectID uuid.UUID, stream string, newestReadable time.Time,
		covered []uint64) []TailFile
}

// TailFile is one tail file and the time range of its rows.
type TailFile struct {
	Path             string
	MinTime, MaxTime time.Time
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
	if tail == nil {
		return files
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
	for _, file := range tail.TailFiles(ctx, projectID, stream, newestReadable, covered) {
		if !file.MaxTime.Before(from) && !file.MinTime.After(to) {
			files = append(files, ResolvedFile{Path: file.Path, MinTime: file.MinTime, MaxTime: file.MaxTime})
		}
	}
	return files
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
