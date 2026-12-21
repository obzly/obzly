package segments

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"obzly/internal/storage"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// DeleteGrace is how long the data of a segment whose catalog row is gone
// (merged away, retired) stays readable. A query lists its segments when it
// starts and reads them over the next minutes (fragmentTimeout, retries); an
// object deleted in between was skipped, so the query silently lost those
// rows - a week-long chart missed four hours.
const DeleteGrace = 15 * time.Minute

// sweepBatch: deletions done per sweep.
const sweepBatch = 1000

// refusedRetryAfter: when a sweep tries an object again that the store refused
// to delete. Kept at the head of the queue, such objects would fill every sweep.
const refusedRetryAfter = time.Hour

// SegmentDeletion is one object or local file to delete once DeleteAfter
// has passed.
type SegmentDeletion struct {
	ID          uuid.UUID `gorm:"column:id;type:uuid;primaryKey"`
	Stream      string    `gorm:"column:stream"`
	ObjectKey   string    `gorm:"column:object_key"`
	Path        string    `gorm:"column:path"`
	DeleteAfter time.Time `gorm:"column:delete_after"`
	CreatedAt   time.Time `gorm:"column:created_at"`
}

func (SegmentDeletion) TableName() string {
	return "segment_deletions"
}

// DeleteLater removes the data of segments whose catalog rows are already
// gone, after DeleteGrace. With object storage the local files go now
// (readers fetch the object meanwhile) and the objects later - keysOf a
// record (nil: objectKeyOf, its object and filters) gives them; without object
// storage only this disk holds the files, so they wait.
func DeleteLater(
	compactor *Compactor, store *ObjectStore, records []*SegmentRecord, keysOf func(*SegmentRecord) []string,
) error {
	if len(records) == 0 {
		return nil
	}
	if keysOf == nil {
		keysOf = objectKeyOf
	}
	now := time.Now().UTC()
	var deletions []SegmentDeletion
	add := func(stream, key, path string) {
		deletions = append(deletions, SegmentDeletion{
			ID: uuid.New(), Stream: stream, ObjectKey: key, Path: path,
			DeleteAfter: now.Add(DeleteGrace), CreatedAt: now,
		})
	}
	if store == nil {
		for _, record := range records {
			add(record.Stream, "", record.Path)
		}
	} else {
		if err := compactor.DeleteSegmentFiles(records); err != nil {
			return err
		}
		for _, record := range records {
			for _, key := range keysOf(record) {
				add(record.Stream, key, "")
			}
		}
	}
	if len(deletions) == 0 {
		return nil
	}
	if err := storage.GetDb().CreateInBatches(deletions, 500).Error; err != nil {
		return fmt.Errorf("failed to queue the deletion of %d segment files: %w", len(deletions), err)
	}
	return nil
}

// DeleteNow removes segments' local files and objects (keysOf as for
// DeleteLater) at once: for data no query can have been planned with, such
// as a merge discarded before it reached the catalog.
func DeleteNow(
	ctx context.Context, compactor *Compactor, store *ObjectStore, records []*SegmentRecord,
	keysOf func(*SegmentRecord) []string,
) error {
	if err := compactor.DeleteSegmentFiles(records); err != nil {
		return err
	}
	if store == nil {
		return nil
	}
	if keysOf == nil {
		keysOf = objectKeyOf
	}
	var keys []string
	for _, record := range records {
		keys = append(keys, keysOf(record)...)
	}
	if err := store.DeleteBatch(ctx, keys); err != nil {
		return fmt.Errorf("failed to delete object storage copies of %d segments: %w", len(records), err)
	}
	return nil
}

// SweepDeletions deletes the queued files of streams whose grace has
// passed by now, up to sweepBatch, and returns how many. Every replica may
// sweep: deleting a missing object or file is not an error, so two sweeps
// of one row only repeat a delete. An object the store refuses to delete (a
// legal hold, a retention lock) waits refusedRetryAfter; the rest still go.
func SweepDeletions(ctx context.Context, store *ObjectStore, streams []string, now time.Time) (int, error) {
	var due []SegmentDeletion
	rows := storage.GetDb().Where("stream IN ? AND delete_after <= ?", streams, now)
	if store == nil {
		// Without object storage nothing queues objects; local files only.
		rows = rows.Where("object_key = ''")
	}
	err := rows.Order("delete_after").Limit(sweepBatch).Find(&due).Error
	if err != nil {
		return 0, fmt.Errorf("failed to list queued segment deletions: %w", err)
	}
	if len(due) == 0 {
		return 0, nil
	}
	var keys []string
	var errs []error
	done := make([]uuid.UUID, 0, len(due))
	var refused []uuid.UUID
	for _, deletion := range due {
		if deletion.Path != "" {
			if err := os.Remove(deletion.Path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("failed to delete segment file %s: %w", deletion.Path, err))
				continue
			}
			_ = os.Remove(BloomPath(deletion.Path))
			_ = os.Remove(TraceBloomPath(deletion.Path))
		}
		if deletion.ObjectKey != "" {
			keys = append(keys, deletion.ObjectKey)
		}
		done = append(done, deletion.ID)
	}
	if len(keys) > 0 {
		err := store.DeleteBatch(ctx, keys)
		var partial *RefusedDeletesError
		if err != nil && !errors.As(err, &partial) {
			return 0, fmt.Errorf("failed to delete %d segment objects: %w", len(keys), err)
		}
		if partial != nil {
			errs = append(errs, err)
			done, refused = splitRefused(due, done, partial)
		}
	}
	if len(refused) > 0 {
		err := storage.GetDb().Model(&SegmentDeletion{}).Where("id IN ?", refused).
			Update("delete_after", now.Add(refusedRetryAfter)).Error
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to postpone refused segment deletions: %w", err))
		}
	}
	if len(done) > 0 {
		if err := storage.GetDb().Where("id IN ?", done).Delete(&SegmentDeletion{}).Error; err != nil {
			return 0, fmt.Errorf("failed to clear swept segment deletions: %w", err)
		}
	}
	return len(done), errors.Join(errs...)
}

// SweepDue runs SweepDeletions now for a compaction pass. A failure only
// delays deletion: the next pass sweeps again.
func SweepDue(store *ObjectStore, streams []string) {
	if _, err := SweepDeletions(context.Background(), store, streams, time.Now().UTC()); err != nil {
		logger.GetLogger().Warn("failed to delete retired segment data", "streams", streams, "error", err)
	}
}

// pendingDeletionKeys is every object key queued for deletion.
func pendingDeletionKeys() (map[string]bool, error) {
	var keys []string
	err := storage.GetDb().Model(&SegmentDeletion{}).Where("object_key <> ''").Pluck("object_key", &keys).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list queued segment deletions: %w", err)
	}
	pending := make(map[string]bool, len(keys))
	for _, key := range keys {
		pending[key] = true
	}
	return pending, nil
}

// splitRefused parts the deletions in done whose object the store refused to
// delete from the others.
func splitRefused(
	due []SegmentDeletion,
	done []uuid.UUID,
	partial *RefusedDeletesError,
) (deleted, refused []uuid.UUID) {
	keyOf := make(map[uuid.UUID]string, len(due))
	for _, deletion := range due {
		keyOf[deletion.ID] = deletion.ObjectKey
	}
	for _, id := range done {
		if _, ok := partial.Refused[keyOf[id]]; ok {
			refused = append(refused, id)
		} else {
			deleted = append(deleted, id)
		}
	}
	return deleted, refused
}

// objectKeyOf is record's object and the filters uploaded beside it.
func objectKeyOf(record *SegmentRecord) []string {
	if record.ObjectKey == "" {
		return nil
	}
	keys := []string{record.ObjectKey}
	if record.Stats.HasTokenBloom() {
		keys = append(keys, record.ObjectKey+BloomSuffix)
	}
	if record.Stats.HasTraceBloom() {
		keys = append(keys, record.ObjectKey+TraceBloomSuffix)
	}
	return keys
}
