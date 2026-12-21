// Package spans_uploader is the spans stream's cold-tier upload path (see
// logs_uploader).
package spans_uploader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"obzly/internal/storage/segments"
)

const streamSpans = "spans"

const perSegmentTimeout = 30 * time.Second

type SpanUploader struct {
	store       *segments.ObjectStore
	segmentRepo *segments.SegmentRepository
	stream      string

	// DeleteLocalAfterUpload reclaims local disk once a segment is durably
	// uploaded; off by default.
	DeleteLocalAfterUpload bool

	// blooms builds each segment's trace filter before its upload (nil:
	// none - tests, the rollup streams).
	blooms *segments.TokenBlooms
}

// SetTokenBlooms uploads a trace filter with every segment above the first
// level.
func (u *SpanUploader) SetTokenBlooms(blooms *segments.TokenBlooms) {
	u.blooms = blooms
}

func NewSpanUploader(store *segments.ObjectStore) *SpanUploader {
	return NewSpanUploaderForStream(store, streamSpans)
}

// NewSpanUploaderForStream uploads another stream's segments (the span
// rollups).
func NewSpanUploaderForStream(store *segments.ObjectStore, stream string) *SpanUploader {
	return &SpanUploader{store: store, segmentRepo: &segments.SegmentRepository{}, stream: stream}
}

// UploadPending uploads up to limit not-yet-uploaded segments; one
// segment's failure does not stop the rest.
func (u *SpanUploader) UploadPending(ctx context.Context, limit int) (int, error) {
	pending, err := u.segmentRepo.ListPendingUploadForLocalWriter(u.stream, limit)
	if err != nil {
		return 0, fmt.Errorf("failed to list pending segments: %w", err)
	}

	uploaded := 0
	var failures []error
	for _, record := range pending {
		if err := u.uploadOne(ctx, record); err != nil {
			failures = append(failures, fmt.Errorf("segment %s: %w", record.ID, err))
			continue
		}
		uploaded++
	}

	if len(failures) > 0 {
		return uploaded, fmt.Errorf("failed to upload %d of %d pending segments: %w",
			len(failures), len(pending), errors.Join(failures...))
	}
	return uploaded, nil
}

// Upload pushes one segment now, verifies it and marks it uploaded.
func (u *SpanUploader) Upload(ctx context.Context, record *segments.SegmentRecord) error {
	return u.uploadOne(ctx, record)
}

func (u *SpanUploader) uploadOne(ctx context.Context, record *segments.SegmentRecord) error {
	key := segments.ObjectKeyFor(record)
	// A first-level flush gets no trace filter (as logs get no token filter):
	// it is merged soon, and there are only a few small ones to read.
	var traces *bool
	if segments.EffectiveLevel(record) != segments.LevelFlush {
		traces = segments.UploadTraceBloom(ctx, u.blooms, u.store, record, record.Path, key, perSegmentTimeout)
	}
	if err := segments.UploadVerified(ctx, u.store, key, record, perSegmentTimeout); err != nil {
		return err
	}
	if err := u.segmentRepo.MarkUploaded(record, key); err != nil {
		return fmt.Errorf("uploaded but failed to record it (will re-upload next pass): %w", err)
	}
	uploaded := *record
	uploaded.ObjectKey = key
	u.segmentRepo.SaveTraceBloom(&uploaded, traces)
	return u.Published(&uploaded)
}

// Publish uploads a segment before its catalog row exists (a merge, before
// it replaces its sources).
func (u *SpanUploader) Publish(ctx context.Context, record *segments.SegmentRecord) error {
	record.ObjectKey = segments.ObjectKeyFor(record)
	// Set before the upload, so discarding a failed one deletes the filter too.
	segments.SetTraceBloom(record,
		segments.UploadTraceBloom(ctx, u.blooms, u.store, record, record.Path, record.ObjectKey, perSegmentTimeout))
	if err := segments.UploadVerified(ctx, u.store, record.ObjectKey, record, perSegmentTimeout); err != nil {
		return err
	}
	now := time.Now().UTC()
	record.UploadedAt = &now
	return nil
}

// Published tells queriers about an uploaded, recorded segment and frees its
// local disk if configured.
func (u *SpanUploader) Published(record *segments.SegmentRecord) error {
	segments.NotifyUploaded(record)
	if !u.DeleteLocalAfterUpload {
		return nil
	}
	if err := os.Remove(record.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("uploaded and recorded, but failed to reclaim local disk space: %w", err)
	}
	return nil
}

// BackfillTraceBlooms gives up to limit uploaded segments without a trace
// filter one (segments.BackfillTraceBlooms); returns the count.
func (u *SpanUploader) BackfillTraceBlooms(ctx context.Context, limit int, workDir string) (int, error) {
	return segments.BackfillTraceBlooms(ctx, u.blooms, u.store, u.stream, limit, workDir, perSegmentTimeout)
}

// PendingCount is how many segments (up to limit) await upload.
func (u *SpanUploader) PendingCount(limit int) (int, error) {
	pending, err := u.segmentRepo.ListPendingUploadForLocalWriter(u.stream, limit)
	if err != nil {
		return 0, fmt.Errorf("failed to list pending segments: %w", err)
	}
	return len(pending), nil
}

type ReconcileResult = segments.UploadedCheck

// ReconcileSegments checks that uploaded segments missing locally still
// exist in object storage, and errors on any lost from both.
func (u *SpanUploader) ReconcileSegments(ctx context.Context, limit int) (ReconcileResult, error) {
	uploaded, err := u.segmentRepo.ListUploaded(u.stream, limit)
	if err != nil {
		return ReconcileResult{}, fmt.Errorf("failed to list uploaded segments: %w", err)
	}
	return segments.VerifyUploaded(ctx, u.store, u.segmentRepo, uploaded, perSegmentTimeout)
}
