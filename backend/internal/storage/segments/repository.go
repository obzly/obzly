package segments

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrSegmentsGone: a segment being merged was deleted meanwhile (project
// deletion, retention), so the merge result must be discarded.
var ErrSegmentsGone = errors.New("segments were deleted during compaction")

// SegmentRepository is the Postgres catalog of segment files. It knows nothing
// about Parquet or DuckDB; callers record Writer's segments via FromSegment.
type SegmentRepository struct{}

// Create persists one segment row, generating record.ID if unset.
func (r *SegmentRepository) Create(record *SegmentRecord) error {
	if record.ID == uuid.Nil {
		record.ID = uuid.New()
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = time.Now().UTC()
	}
	stampLocalWriter(record)

	return storage.GetDb().Create(record).Error
}

// ListByTimeRange returns a project/stream's segments overlapping [from, to],
// oldest first, without pruning hints (for callers like the SQL sandbox).
func (r *SegmentRepository) ListByTimeRange(
	projectID uuid.UUID,
	stream string,
	from, to time.Time,
) ([]*SegmentRecord, error) {
	return r.PlanSegments(projectID, stream, from, to, PruningHints{})
}

// ListPendingUpload returns up to limit not-yet-uploaded segments of stream.
func (r *SegmentRepository) ListPendingUpload(stream string, limit int) ([]*SegmentRecord, error) {
	var records []*SegmentRecord

	err := storage.GetDb().
		Where("stream = ? AND uploaded_at IS NULL", stream).
		Order("created_at ASC").
		Limit(limit).
		Find(&records).Error

	return records, err
}

// ListPendingUploadForLocalWriter is the uploader's queue: up to limit
// not-yet-uploaded segments whose files are on this process's disk, oldest
// first (plus rows with no writer_id if SetLocalWriter allowed it). Another
// replica's rows would fail every pass and starve this replica's uploads.
// Without SetLocalWriter it behaves like ListPendingUpload.
func (r *SegmentRepository) ListPendingUploadForLocalWriter(stream string, limit int) ([]*SegmentRecord, error) {
	writer := currentLocalWriter.Load()
	if writer == nil {
		return r.ListPendingUpload(stream, limit)
	}

	var records []*SegmentRecord
	err := storage.GetDb().
		Where("stream = ? AND uploaded_at IS NULL", stream).
		Where("writer_id = ? OR (? AND writer_id IS NULL)", writer.id, writer.uploadsUnowned).
		Order("created_at ASC").
		Limit(limit).
		Find(&records).Error

	return records, err
}

// ListUploaded returns up to limit uploaded segments of stream, most recently
// uploaded first, for the reconciliation worker: a fresh upload's local copy
// going missing is the likelier sign of a real problem.
func (r *SegmentRepository) ListUploaded(stream string, limit int) ([]*SegmentRecord, error) {
	var records []*SegmentRecord

	err := storage.GetDb().
		Where("stream = ? AND uploaded_at IS NOT NULL", stream).
		Order("uploaded_at DESC").
		Limit(limit).
		Find(&records).Error

	return records, err
}

// ListUploadedSince returns every uploaded segment, of any stream, with rows
// at or after since, newest first - what a querier warms its cache with.
func (r *SegmentRepository) ListUploadedSince(since time.Time) ([]*SegmentRecord, error) {
	var records []*SegmentRecord
	err := storage.GetDb().
		Where("uploaded_at IS NOT NULL AND object_key <> '' AND max_time >= ?", since).
		Order("max_time DESC").
		Find(&records).Error
	return records, err
}

// MarkUploaded records that a segment has been pushed to object storage
// under objectKey.
func (r *SegmentRepository) MarkUploaded(record *SegmentRecord, objectKey string) error {
	now := time.Now().UTC()

	return byRecords(storage.GetDb().Model(&SegmentRecord{}), []*SegmentRecord{record}).
		Updates(map[string]any{"uploaded_at": now, "object_key": objectKey}).
		Error
}

// ListUploadedWithoutTokenBloom returns up to limit uploaded segments of
// stream without a token filter, newest first - the backfill's queue.
// First-level flushes get none (LogUploader.uploadOne); one relabelled L1
// without a rewrite does.
func (r *SegmentRepository) ListUploadedWithoutTokenBloom(stream string, limit int) ([]*SegmentRecord, error) {
	var records []*SegmentRecord
	err := storage.GetDb().
		Where("stream = ? AND uploaded_at IS NOT NULL AND object_key <> ''", stream).
		Where("stats IS NULL OR stats->>'token_bloom' IS NULL").
		Where("level <> ? OR size_bytes >= ?", LevelFlush, legacyCompactedBytes).
		Order("max_time DESC").
		Limit(limit).
		Find(&records).Error
	return records, err
}

// MarkTokenBloom records that record's token filter is in object storage.
func (r *SegmentRepository) MarkTokenBloom(record *SegmentRecord) error {
	return r.setTokenBloom(record, true)
}

// MarkNoTokenBloom records that record gets no filter (its backfill failed):
// searches scan it, and the backfill doesn't retry it every pass.
func (r *SegmentRepository) MarkNoTokenBloom(record *SegmentRecord) error {
	return r.setTokenBloom(record, false)
}

func (r *SegmentRepository) setTokenBloom(record *SegmentRecord, present bool) error {
	return setStatsFlag(record, "token_bloom", present)
}

// ListUploadedWithoutTraceBloom is ListUploadedWithoutTokenBloom for trace
// filters (legacy files are rewritten first and get one then).
func (r *SegmentRepository) ListUploadedWithoutTraceBloom(stream string, limit int) ([]*SegmentRecord, error) {
	var records []*SegmentRecord
	err := storage.GetDb().
		Where("stream = ? AND uploaded_at IS NOT NULL AND object_key <> '' AND schema_version <> ?",
			stream, SchemaVersionLegacy).
		Where("stats IS NULL OR stats->>'trace_bloom' IS NULL").
		Where("level <> ? OR size_bytes >= ?", LevelFlush, legacyCompactedBytes).
		Order("max_time DESC").
		Limit(limit).
		Find(&records).Error
	return records, err
}

// setStatsFlag sets the boolean stats key (a constant) of record's row.
func setStatsFlag(record *SegmentRecord, key string, value bool) error {
	return byRecords(storage.GetDb().Model(&SegmentRecord{}), []*SegmentRecord{record}).
		UpdateColumn("stats", gorm.Expr(
			"jsonb_set(coalesce(stats, '{}'::jsonb), '{"+key+"}', to_jsonb(?::boolean))", value)).
		Error
}

// SetLevel relabels segments (e.g. a lone old L0 promoted to L1, which needs
// no rewrite).
func (r *SegmentRepository) SetLevel(records []*SegmentRecord, level int) error {
	if len(records) == 0 {
		return nil
	}
	return byRecords(storage.GetDb().Model(&SegmentRecord{}), records).Update("level", level).Error
}

// RecordCompactionAttempt counts a merge of records before it runs, since a
// crash during it can't count it afterwards. A merge that succeeds replaces
// the rows, so only failed attempts stay counted. The next try is set as after
// a crash; RecordCompactionFailure and RecordCompactionOutage bring it forward.
func (r *SegmentRepository) RecordCompactionAttempt(records []*SegmentRecord) error {
	if len(records) == 0 {
		return nil
	}
	return byRecords(storage.GetDb().Model(&SegmentRecord{}), records).
		UpdateColumns(map[string]any{
			"compaction_attempts": gorm.Expr("compaction_attempts + 1"),
			"compaction_retry_at": retryAfter("compaction_attempts + 1", crashedMergeWait, maxCrashedMergeWait),
		}).Error
}

// RecordCompactionFailure sets the next try of records whose counted merge
// failed without taking the process down.
func (r *SegmentRepository) RecordCompactionFailure(records []*SegmentRecord) error {
	if len(records) == 0 {
		return nil
	}
	if err := byRecords(storage.GetDb().Model(&SegmentRecord{}), records).
		UpdateColumn("compaction_retry_at",
			retryAfter("compaction_attempts", failedMergeWait, maxFailedMergeWait)).Error; err != nil {
		return fmt.Errorf("failed to record the failed merge: %w", err)
	}
	return nil
}

// RecordCompactionOutage is RecordCompactionFailure for a merge its files are
// not to blame for (storage or the catalog failed): however long that lasts,
// they are tried again soon and merged whole. With the catalog itself down this
// can't be written either, and the wait stays the one after a crash.
func (r *SegmentRepository) RecordCompactionOutage(records []*SegmentRecord) error {
	if len(records) == 0 {
		return nil
	}
	if err := byRecords(storage.GetDb().Model(&SegmentRecord{}), records).
		UpdateColumns(map[string]any{
			"compaction_attempts": gorm.Expr("least(compaction_attempts, ?)", MaxCompactionAttempts),
			"compaction_retry_at": gorm.Expr("now() + interval '1 second' * ?", failedMergeWait.Seconds()),
		}).Error; err != nil {
		return fmt.Errorf("failed to record the failed merge: %w", err)
	}
	return nil
}

// ResetCompactionAttempts forgets the counted tries of a segment that stays
// (its rollups were built; a merged one's row is gone).
func (r *SegmentRepository) ResetCompactionAttempts(record *SegmentRecord) error {
	if err := byRecords(storage.GetDb().Model(&SegmentRecord{}), []*SegmentRecord{record}).
		UpdateColumns(map[string]any{"compaction_attempts": 0, "compaction_retry_at": nil}).Error; err != nil {
		return fmt.Errorf("failed to reset compaction attempts: %w", err)
	}
	return nil
}

// MarkRollupsAged flags the rollups built from sourceIDs as aged, before
// retention retires those sources.
func (r *SegmentRepository) MarkRollupsAged(projectID uuid.UUID, sourceIDs []string) error {
	if len(sourceIDs) == 0 {
		return nil
	}
	streams := make([]string, 0, len(RollupStreams))
	for stream := range RollupStreams {
		streams = append(streams, stream)
	}
	return storage.GetDb().Exec(
		"UPDATE stream_segments SET stats = jsonb_set(stats, '{aged}', 'true') "+
			"WHERE project_id = ? AND stream IN ? AND stats->>'source' IN ?",
		projectID, streams, sourceIDs,
	).Error
}

// Exists reports whether a segment row is still in the catalog (a merge or
// a deletion removes it).
func (r *SegmentRepository) Exists(record *SegmentRecord) (bool, error) {
	var count int64
	err := byRecords(storage.GetDb().Model(&SegmentRecord{}), []*SegmentRecord{record}).Count(&count).Error
	return count > 0, err
}

// Listed is which of records the catalog still has. Query executors call it,
// so an unreachable Postgres is an error here, never an exit.
func (r *SegmentRepository) Listed(records []*SegmentRecord) (map[uuid.UUID]bool, error) {
	listed := make(map[uuid.UUID]bool, len(records))
	if len(records) == 0 {
		return listed, nil
	}
	db, err := storage.OpenDb()
	if err != nil {
		return nil, err
	}
	var found []uuid.UUID
	if err := byRecords(db.Model(&SegmentRecord{}), records).Pluck("id", &found).Error; err != nil {
		return nil, err
	}
	for _, id := range found {
		listed[id] = true
	}
	return listed, nil
}

// uploadedByPath is whether each of files the catalog lists is uploaded. One
// in lost_segments counts as listed and not uploaded.
func (r *SegmentRepository) uploadedByPath(files []localSegment) (map[string]bool, error) {
	uploaded := make(map[string]bool, len(files))
	db, err := storage.OpenDb()
	if err != nil {
		return nil, err
	}
	type owner struct {
		projectID uuid.UUID
		stream    string
	}
	paths := map[owner][]string{}
	for _, file := range files {
		key := owner{file.projectID, file.stream}
		paths[key] = append(paths[key], file.path)
	}
	for key, own := range paths {
		var rows []struct {
			Path     string
			Uploaded bool
		}
		err := db.Model(&SegmentRecord{}).
			Select("path, uploaded_at IS NOT NULL AND coalesce(object_key, '') <> '' AS uploaded").
			Where("project_id = ? AND stream = ? AND path IN ?", key.projectID, key.stream, own).
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			uploaded[row.Path] = row.Uploaded
		}
		var lost []string
		err = db.Table("lost_segments").
			Where("project_id = ? AND stream = ? AND path IN ?", key.projectID, key.stream, own).
			Pluck("path", &lost).Error
		if err != nil {
			return nil, err
		}
		for _, path := range lost {
			uploaded[path] = false
		}
	}
	return uploaded, nil
}

// DeleteRecords removes segment catalog rows only; callers delete the Parquet
// files and uploaded objects themselves.
func (r *SegmentRepository) DeleteRecords(records []*SegmentRecord) error {
	if len(records) == 0 {
		return nil
	}

	return byRecords(storage.GetDb(), records).Delete(&SegmentRecord{}).Error
}

// ReplaceSegments swaps merged-away segments for their merged result in one
// transaction. If any source row is already gone it changes nothing and
// returns ErrSegmentsGone - otherwise a merge that overlaps a deletion
// would write the deleted rows back.
func (r *SegmentRepository) ReplaceSegments(sources []*SegmentRecord, merged *SegmentRecord) error {
	if merged.ID == uuid.Nil {
		merged.ID = uuid.New()
	}
	if merged.CreatedAt.IsZero() {
		merged.CreatedAt = time.Now().UTC()
	}
	stampLocalWriter(merged)

	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		result := byRecords(tx, sources).Delete(&SegmentRecord{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(sources)) {
			return ErrSegmentsGone
		}
		return tx.Create(merged).Error
	})
}

// DeleteByProject removes every segment row of a project/stream and returns
// them so the caller can delete their files. It repeats until nothing is
// left: a compaction committing while the first DELETE waits on its row
// locks inserts a merged row that DELETE's snapshot can't see.
func (r *SegmentRepository) DeleteByProject(projectID uuid.UUID, stream string) ([]*SegmentRecord, error) {
	var all []*SegmentRecord
	for range 5 {
		var deleted []*SegmentRecord
		err := storage.GetDb().
			Clauses(clause.Returning{}).
			Where("project_id = ? AND stream = ?", projectID, stream).
			Delete(&deleted).Error
		if err != nil {
			return all, err
		}
		if len(deleted) == 0 {
			return all, nil
		}
		all = append(all, deleted...)
	}
	return all, nil
}

// ListByProject returns every segment of a project/stream, oldest first.
// Queries should prefer ListByTimeRange.
func (r *SegmentRepository) ListByProject(projectID uuid.UUID, stream string) ([]*SegmentRecord, error) {
	var records []*SegmentRecord

	err := storage.GetDb().
		Where("project_id = ? AND stream = ?", projectID, stream).
		Order("min_time ASC").
		Find(&records).Error

	return records, err
}

// planningColumns are every catalog column but stats, which stands in with
// only its small keys: the distinct-value lists run to kilobytes a row, and
// compaction and retention plan over thousands of rows without reading them.
// The filter flags are booleans (the filters are files beside the segment),
// kept so a retired segment's filters are deleted with it (objectKeyOf).
// Records listed this way carry slimStats; LoadStats fills in the rest.
const planningColumns = "id, project_id, stream, path, row_count, size_bytes, raw_size_bytes, min_time, " +
	"max_time, created_at, uploaded_at, object_key, schema_version, level, writer_id, compaction_attempts, " +
	"compaction_retry_at, ingest_seqs, acked_at, CASE WHEN stats IS NULL THEN NULL ELSE jsonb_strip_nulls(jsonb_build_object(" +
	"'source', stats->'source', 'aged', stats->'aged', 'token_bloom', stats->'token_bloom', " +
	"'trace_bloom', stats->'trace_bloom', 'promoted_full', stats->'promoted_full')) END AS stats"

func listPlanning(query *gorm.DB) ([]*SegmentRecord, error) {
	var records []*SegmentRecord
	if err := query.Model(&SegmentRecord{}).Select(planningColumns).Order("min_time ASC, id ASC").
		Find(&records).Error; err != nil {
		return nil, err
	}
	for _, record := range records {
		record.slimStats = true
	}
	return records, nil
}

// ListCompactable is what a compaction pass plans with: a project/stream's
// segments below LevelCold (cold files never merge again), oldest first,
// with slim stats.
func (r *SegmentRepository) ListCompactable(projectID uuid.UUID, stream string) ([]*SegmentRecord, error) {
	return listPlanning(storage.GetDb().Where("project_id = ? AND stream = ? AND level < ?",
		projectID, stream, LevelCold))
}

// ListExpired is a project/stream's segments whose newest row is before
// cutoff, oldest first, with slim stats: Postgres reads only the months
// before cutoff, not the whole catalog of the project.
func (r *SegmentRepository) ListExpired(
	projectID uuid.UUID, stream string, cutoff time.Time,
) ([]*SegmentRecord, error) {
	return listPlanning(storage.GetDb().Where("project_id = ? AND stream = ? AND max_time < ?",
		projectID, stream, cutoff))
}

// ListSlim is ListByProject with slim stats: for finding rollups' sources
// and which segments lack rollups, which read no distinct-value lists.
func (r *SegmentRepository) ListSlim(projectID uuid.UUID, stream string) ([]*SegmentRecord, error) {
	return listPlanning(storage.GetDb().Where("project_id = ? AND stream = ?", projectID, stream))
}

// ListSlimBetween is ListSlim for the segments with rows in [from, to).
func (r *SegmentRepository) ListSlimBetween(
	projectID uuid.UUID, stream string, from, to time.Time,
) ([]*SegmentRecord, error) {
	return listPlanning(storage.GetDb().Where(
		"project_id = ? AND stream = ? AND min_time < ? AND max_time >= ?", projectID, stream, to, from))
}

// LoadStats replaces slim stats with the stored ones, before records are
// merged (a merge's stats are its inputs'). A record gone meanwhile gets
// none (unknown); its merge is then discarded on ErrSegmentsGone as before.
func (r *SegmentRepository) LoadStats(records []*SegmentRecord) error {
	var slim []*SegmentRecord
	for _, record := range records {
		if record.slimStats {
			slim = append(slim, record)
		}
	}
	if len(slim) == 0 {
		return nil
	}
	var rows []struct {
		ID    uuid.UUID
		Stats *SegmentStats
	}
	if err := byRecords(storage.GetDb().Model(&SegmentRecord{}), slim).Select("id, stats").
		Find(&rows).Error; err != nil {
		return fmt.Errorf("failed to load segment stats: %w", err)
	}
	byID := make(map[uuid.UUID]*SegmentStats, len(rows))
	for _, row := range rows {
		byID[row.ID] = row.Stats
	}
	for _, record := range slim {
		record.Stats, record.slimStats = byID[record.ID], false
	}
	return nil
}

// CompactionBacklog is each project's segments of stream still to compact
// (below LevelCold), by bytes.
func (r *SegmentRepository) CompactionBacklog(stream string) (map[uuid.UUID]int64, error) {
	var rows []struct {
		ProjectID uuid.UUID
		Bytes     int64
	}
	if err := storage.GetDb().Raw(
		"SELECT project_id, COALESCE(SUM(size_bytes), 0) AS bytes FROM stream_segments "+
			"WHERE stream = ? AND level < ? GROUP BY project_id", stream, LevelCold,
	).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read the compaction backlog: %w", err)
	}
	backlog := make(map[uuid.UUID]int64, len(rows))
	for _, row := range rows {
		backlog[row.ProjectID] = row.Bytes
	}
	return backlog, nil
}

// QuotaMeasure is the stream_segments column a quota counts.
type QuotaMeasure string

const (
	QuotaRows  QuotaMeasure = "row_count"
	QuotaBytes QuotaMeasure = "size_bytes"
)

// ListOldestCovering returns a project/stream's oldest segments (min_time
// order, as ListByProject) up to the first whose measure brings their sum
// to amount: what a quota pass deletes, without loading every row.
func (r *SegmentRepository) ListOldestCovering(
	projectID uuid.UUID, stream string, measure QuotaMeasure, amount int64,
) ([]*SegmentRecord, error) {
	if measure != QuotaRows && measure != QuotaBytes {
		return nil, fmt.Errorf("unknown quota measure %q", measure)
	}
	column := string(measure)
	// One scan: the running sum and the rows come from the same pass.
	var records []*SegmentRecord
	err := storage.GetDb().Raw(
		"SELECT * FROM (SELECT *, SUM("+column+") OVER (ORDER BY min_time, id) - "+column+
			" AS quota_before FROM stream_segments WHERE project_id = ? AND stream = ?) ordered"+
			" WHERE quota_before < ? ORDER BY min_time ASC, id ASC",
		projectID, stream, amount,
	).Find(&records).Error
	return records, err
}

// OldestTime is the oldest row's time in a project/stream's segments, zero
// without any.
func (r *SegmentRepository) OldestTime(projectID uuid.UUID, stream string) (time.Time, error) {
	var oldest sql.NullTime
	err := storage.GetDb().Raw("SELECT min(min_time) FROM stream_segments WHERE project_id = ? AND stream = ?",
		projectID, stream).Row().Scan(&oldest)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to read the oldest segment's time: %w", err)
	}
	return oldest.Time.UTC(), nil
}

// ListNewest returns up to limit of a project/stream's segments with the
// newest rows, newest first.
func (r *SegmentRepository) ListNewest(projectID uuid.UUID, stream string, limit int) ([]*SegmentRecord, error) {
	var records []*SegmentRecord
	err := storage.GetDb().
		Where("project_id = ? AND stream = ?", projectID, stream).
		Order("max_time DESC").
		Limit(limit).
		Find(&records).Error
	return records, err
}

// StreamStats is the row-count/size/time-range summary of a set of segments,
// computed as one SQL aggregate.
type StreamStats struct {
	RowCount     int64
	SizeBytes    int64
	RawSizeBytes int64
	// UploadedSizeBytes: the part of SizeBytes already in object storage;
	// the rest is fresh segments only on the local disk of the replica that
	// wrote them (uploaded once compaction merges them).
	UploadedSizeBytes int64
	// Zero time.Time if there are no matching segments.
	OldestTime time.Time
	NewestTime time.Time
}

// StreamBacklog counts a stream's segments still waiting on a background
// worker: not yet uploaded, or small enough to be compacted. Read from the
// catalog, so it is the same from any replica.
type StreamBacklog struct {
	Total                 int64
	PendingUpload         int64
	SmallSegments         int64
	OldestPendingUploadAt *time.Time
}

func (r *SegmentRepository) CountBacklog(stream string, smallThresholdBytes int64) (StreamBacklog, error) {
	var backlog StreamBacklog
	err := storage.GetDb().Raw(`
		SELECT count(*) AS total,
		       count(*) FILTER (WHERE uploaded_at IS NULL) AS pending_upload,
		       count(*) FILTER (WHERE size_bytes < ?) AS small_segments,
		       min(created_at) FILTER (WHERE uploaded_at IS NULL) AS oldest_pending_upload_at
		FROM stream_segments
		WHERE stream = ?`, smallThresholdBytes, stream).Scan(&backlog).Error
	return backlog, err
}

// PendingUploads is, per stream, the segments not uploaded yet and when the
// oldest was written: one query over the pending-upload index, cheap enough
// to sample every few seconds.
func (r *SegmentRepository) PendingUploads(streams []string) (map[string]StreamBacklog, error) {
	var rows []struct {
		Stream                string
		PendingUpload         int64
		OldestPendingUploadAt *time.Time
	}
	if err := storage.GetDb().Raw(`
		SELECT stream, count(*) AS pending_upload, min(created_at) AS oldest_pending_upload_at
		FROM stream_segments
		WHERE uploaded_at IS NULL AND stream IN ?
		GROUP BY stream`, streams).Scan(&rows).Error; err != nil {
		return nil, err
	}
	backlog := make(map[string]StreamBacklog, len(rows))
	for _, row := range rows {
		backlog[row.Stream] = StreamBacklog{
			PendingUpload: row.PendingUpload, OldestPendingUploadAt: row.OldestPendingUploadAt,
		}
	}
	return backlog, nil
}

// SegmentCounts is, per stream, every segment and those under
// smallThresholdBytes, in one scan of the streams' catalog.
func (r *SegmentRepository) SegmentCounts(
	streams []string, smallThresholdBytes int64,
) (map[string]StreamBacklog, error) {
	var rows []struct {
		Stream        string
		Total         int64
		SmallSegments int64
	}
	if err := storage.GetDb().Raw(`
		SELECT stream, count(*) AS total, count(*) FILTER (WHERE size_bytes < ?) AS small_segments
		FROM stream_segments
		WHERE stream IN ?
		GROUP BY stream`, smallThresholdBytes, streams).Scan(&rows).Error; err != nil {
		return nil, err
	}
	counts := make(map[string]StreamBacklog, len(rows))
	for _, row := range rows {
		counts[row.Stream] = StreamBacklog{Total: row.Total, SmallSegments: row.SmallSegments}
	}
	return counts, nil
}

func (r *SegmentRepository) AggregateStats(stream string) (StreamStats, error) {
	return r.aggregate("stream = ?", stream)
}

// AggregateStatsForProject summarizes every segment for one project's stream.
func (r *SegmentRepository) AggregateStatsForProject(projectID uuid.UUID, stream string) (StreamStats, error) {
	return r.aggregate("project_id = ? AND stream = ?", projectID, stream)
}

func (r *SegmentRepository) aggregate(whereSQL string, args ...any) (StreamStats, error) {
	var row struct {
		RowCount          int64
		SizeBytes         int64
		RawSizeBytes      int64
		UploadedSizeBytes int64
		OldestTime        sql.NullTime
		NewestTime        sql.NullTime
	}

	err := storage.GetDb().Model(&SegmentRecord{}).
		Select(
			"COALESCE(SUM(row_count), 0) AS row_count, COALESCE(SUM(size_bytes), 0) AS size_bytes, "+
				"COALESCE(SUM(raw_size_bytes), 0) AS raw_size_bytes, "+
				"COALESCE(SUM(size_bytes) FILTER (WHERE uploaded_at IS NOT NULL), 0) AS uploaded_size_bytes, "+
				"MIN(min_time) AS oldest_time, MAX(max_time) AS newest_time",
		).
		Where(whereSQL, args...).
		Scan(&row).Error
	if err != nil {
		return StreamStats{}, fmt.Errorf("failed to aggregate segment stats: %w", err)
	}

	stats := StreamStats{
		RowCount: row.RowCount, SizeBytes: row.SizeBytes, RawSizeBytes: row.RawSizeBytes,
		UploadedSizeBytes: row.UploadedSizeBytes,
	}
	if row.OldestTime.Valid {
		stats.OldestTime = row.OldestTime.Time
	}
	if row.NewestTime.Valid {
		stats.NewestTime = row.NewestTime.Time
	}

	return stats, nil
}

// byRecords narrows a statement to records' rows. The catalog is partitioned
// by stream, then by max_time month, and its key is (id, stream, max_time):
// by id alone Postgres probes every partition's index.
func byRecords(db *gorm.DB, records []*SegmentRecord) *gorm.DB {
	ids := make([]uuid.UUID, len(records))
	streams := make([]string, 0, 1)
	seen := map[string]bool{}
	var lowest, highest time.Time
	bounded := true
	for i, record := range records {
		ids[i] = record.ID
		if record.Stream == "" || record.MaxTime.IsZero() {
			bounded = false
			continue
		}
		if !seen[record.Stream] {
			seen[record.Stream] = true
			streams = append(streams, record.Stream)
		}
		if lowest.IsZero() || record.MaxTime.Before(lowest) {
			lowest = record.MaxTime
		}
		if record.MaxTime.After(highest) {
			highest = record.MaxTime
		}
	}
	if !bounded {
		return db.Where("id IN ?", ids)
	}
	// Postgres keeps microseconds; the slack covers a nanosecond time from Go
	// being truncated or rounded on the way in.
	return db.Where("stream IN ? AND max_time BETWEEN ? AND ? AND id IN ?", streams,
		lowest.Truncate(time.Microsecond).Add(-time.Microsecond),
		highest.Truncate(time.Microsecond).Add(time.Microsecond), ids)
}
