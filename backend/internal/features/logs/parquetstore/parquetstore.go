// Package logs_parquetstore implements logs_core.LogRepository on the Parquet
// storage engine (ingester, querier, compactor). It is a separate package
// because those import logs_core, so logs_core sees it only via the interface.
package logs_parquetstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	logs_compactor "obzly/internal/features/logs/compactor"
	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	logs_querier "obzly/internal/features/logs/querier"
	logs_uploader "obzly/internal/features/logs/uploader"
	"obzly/internal/query/partcache"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// uploadBatchLimit/uploadTimeout bound one UploadPendingSegments call, so a
// large backlog uploads across passes instead of blocking the worker's tick.
const (
	uploadBatchLimit = 50
	uploadTimeout    = 5 * time.Minute
)

type LogParquetStore struct {
	dataDir     string
	stream      string
	ingester    *logs_ingester.LogIngester
	querier     *logs_querier.LogQuerier
	compactor   *logs_compactor.LogCompactor
	segmentRepo *segments.SegmentRepository
	// uploader is nil without object storage (WithObjectStore); uploads are then
	// a no-op.
	uploader *logs_uploader.LogUploader
	// rollupUploaders upload the logs stream's rollups (logs_1m and the
	// tiers derived from it, built by the compactor); none for other streams.
	rollupUploaders []*logs_uploader.LogUploader
	aliases         patternAliases
}

type Option func(*options)

type options struct {
	objectStore *segments.ObjectStore
	cacheDir    string
	stream      string
	tail        segments.TailSource
	memoryLimit string
	threads     int
	partitions  *partcache.Cache
}

// WithPartitionCache caches time-bucketed aggregations per partition
// (logs_querier.WithPartitionCache).
func WithPartitionCache(cache *partcache.Cache) Option {
	return func(o *options) {
		o.partitions = cache
	}
}

// WithQuerierMemoryLimit caps the querier's DuckDB (logs_querier.WithMemoryLimit).
func WithQuerierMemoryLimit(limit string) Option {
	return func(o *options) {
		o.memoryLimit = limit
	}
}

// WithQuerierThreads caps the querier's DuckDB threads (logs_querier.WithThreads).
func WithQuerierThreads(threads int) Option {
	return func(o *options) {
		o.threads = threads
	}
}

// WithStream stores this repository's segments under another stream name
// with the same logs schema (logs_core.StreamAILogs).
func WithStream(stream string) Option {
	return func(o *options) {
		o.stream = stream
	}
}

// WithTail makes queries include rows still pending in JetStream.
func WithTail(tail segments.TailSource) Option {
	return func(o *options) {
		o.tail = tail
	}
}

// WithObjectStore enables the cold-tier read path: a segment missing locally
// is downloaded into cacheDir on demand instead of failing the query.
func WithObjectStore(store *segments.ObjectStore, cacheDir string) Option {
	return func(o *options) {
		o.objectStore = store
		o.cacheDir = cacheDir
	}
}

func New(dataDir string, opts ...Option) (*LogParquetStore, error) {
	cfg := options{stream: logs_core.StreamLogs}
	for _, opt := range opts {
		opt(&cfg)
	}

	// Direct writes: these rows exist nowhere else, so a failed flush keeps
	// them (the JetStream DurableWriter doesn't, see durable.go).
	ingester, err := logs_ingester.NewLogIngesterForStream(dataDir, cfg.stream, segments.WithRequeueOnFlushFailure())
	if err != nil {
		return nil, fmt.Errorf("failed to create log ingester: %w", err)
	}

	compactorOpts := []logs_compactor.Option{logs_compactor.WithStream(cfg.stream)}
	if cfg.objectStore != nil {
		compactorOpts = append(compactorOpts, logs_compactor.WithObjectStore(cfg.objectStore))
	}
	compactor, err := logs_compactor.NewLogCompactor(dataDir, compactorOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create log compactor: %w", err)
	}

	querierOpts := []logs_querier.QuerierOption{
		logs_querier.WithStream(cfg.stream),
		logs_querier.WithQueryDir(filepath.Join(dataDir, "query", cfg.stream)),
	}
	if cfg.threads > 0 {
		querierOpts = append(querierOpts, logs_querier.WithThreads(cfg.threads))
	}
	if cfg.memoryLimit != "" {
		querierOpts = append(querierOpts, logs_querier.WithMemoryLimit(cfg.memoryLimit))
	}
	if cfg.tail != nil {
		querierOpts = append(querierOpts, logs_querier.WithTail(cfg.tail))
	}
	if cfg.objectStore != nil {
		querierOpts = append(querierOpts, logs_querier.WithObjectStore(cfg.objectStore, cfg.cacheDir))
	}
	if cfg.partitions != nil {
		querierOpts = append(querierOpts, logs_querier.WithPartitionCache(cfg.partitions))
	}
	querier, err := logs_querier.NewLogQuerier(querierOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create log querier: %w", err)
	}

	var uploader *logs_uploader.LogUploader
	var rollupUploaders []*logs_uploader.LogUploader
	if cfg.objectStore != nil {
		uploader = logs_uploader.NewLogUploaderForStream(cfg.objectStore, cfg.stream)
		if cfg.stream == logs_core.StreamLogs {
			for _, stream := range logs_core.LogRollupStreams {
				rollupUploader := logs_uploader.NewLogUploaderForStream(cfg.objectStore, stream)
				rollupUploaders = append(rollupUploaders, rollupUploader)
			}
		}
		if _, ok := segments.TokenBloomColumns[cfg.stream]; ok {
			blooms, err := segments.NewTokenBlooms(filepath.Join(dataDir, "spill", "token-bloom-"+cfg.stream))
			if err != nil {
				return nil, fmt.Errorf("failed to set up token filters: %w", err)
			}
			uploader.SetTokenBlooms(blooms)
		}
		compactor.SetPublisher(uploader)
	}

	return &LogParquetStore{
		dataDir:         dataDir,
		stream:          cfg.stream,
		ingester:        ingester,
		querier:         querier,
		compactor:       compactor,
		segmentRepo:     &segments.SegmentRepository{},
		uploader:        uploader,
		rollupUploaders: rollupUploaders,
	}, nil
}

func (s *LogParquetStore) StoreLogsBatch(entries map[uuid.UUID][]*logs_core.LogItem) error {
	return s.ingester.StoreLogsBatch(entries)
}

func (s *LogParquetStore) ExecuteQueryForProject(
	projectID uuid.UUID,
	request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(context.Background(), projectID, request.Query)
	return s.querier.ExecuteQuery(projectID, &resolved)
}

func (s *LogParquetStore) StreamQueryForProject(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.LogQueryRequestDTO,
	emit logs_core.SearchEmitter,
) (*logs_core.LogQueryResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteQueryStream(ctx, projectID, &resolved, emit)
}

func (s *LogParquetStore) ExecuteSQLQuery(
	projectID uuid.UUID,
	request *logs_core.ExecuteSQLQueryRequestDTO,
) (*logs_core.SQLQueryResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Filter); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Filter = s.withPatternAliases(context.Background(), projectID, request.Filter)
	return s.querier.ExecuteSQLQuery(projectID, &resolved)
}

func (s *LogParquetStore) ExecuteQueryForProjectContext(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteQueryContext(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecuteSQLQueryContext(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.ExecuteSQLQueryRequestDTO,
) (*logs_core.SQLQueryResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Filter); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Filter = s.withPatternAliases(ctx, projectID, request.Filter)
	return s.querier.ExecuteSQLQueryContext(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecutePatternsContext(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.PatternsRequestDTO,
) (*logs_core.PatternsResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecutePatternsContext(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecuteScopedSQL(
	projectID uuid.UUID,
	request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	return s.querier.ExecuteScopedSQL(projectID, request)
}

func (s *LogParquetStore) ExecuteCounts(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.CountsRequestDTO,
) ([]int64, error) {
	resolved := *request
	resolved.Queries = make([]*logs_core.QueryNode, len(request.Queries))
	for i, node := range request.Queries {
		if err := logs_core.CheckStorageQueryComplexity(node); err != nil {
			return nil, err
		}
		resolved.Queries[i] = s.withPatternAliases(ctx, projectID, node)
	}
	return s.querier.ExecuteCounts(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecuteAggregation(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
) (*logs_core.AggregationResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteAggregation(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecutePatterns(
	projectID uuid.UUID,
	request *logs_core.PatternsRequestDTO,
) (*logs_core.PatternsResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(context.Background(), projectID, request.Query)
	return s.querier.ExecutePatterns(projectID, &resolved)
}

func (s *LogParquetStore) ExecuteFieldValues(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.FieldValuesRequestDTO,
) (*logs_core.FieldValuesResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteFieldValues(ctx, projectID, &resolved)
}

func (s *LogParquetStore) StreamAggregation(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
	emit logs_core.AggregationEmitter,
) (*logs_core.AggregationResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.StreamAggregation(ctx, projectID, &resolved, emit)
}

func (s *LogParquetStore) ExecutePatternChanges(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.PatternChangesRequestDTO,
) (*logs_core.PatternChangesResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecutePatternChanges(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecuteGroupWindows(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.GroupWindowsRequestDTO,
) (*logs_core.GroupWindowsResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteGroupWindows(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecutePatternSamples(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.PatternSamplesRequestDTO,
) (map[string]logs_core.PatternSampleDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecutePatternSamples(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecuteDeploys(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.DeploysRequestDTO,
) (*logs_core.DeploysResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteDeploys(ctx, projectID, &resolved)
}

func (s *LogParquetStore) ExecuteContext(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.LogContextRequestDTO,
) (*logs_core.LogContextResponseDTO, error) {
	if err := logs_core.CheckStorageQueryComplexity(request.Query); err != nil {
		return nil, err
	}
	resolved := *request
	resolved.Query = s.withPatternAliases(ctx, projectID, request.Query)
	return s.querier.ExecuteContext(ctx, projectID, &resolved)
}

func (s *LogParquetStore) DiscoverFields(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	return s.querier.DiscoverFields(ctx, projectID)
}

func (s *LogParquetStore) FirstLogTime(projectID uuid.UUID) (time.Time, error) {
	return s.querier.FirstLogTime(projectID)
}

func (s *LogParquetStore) GetProjectLogStats(projectID uuid.UUID) (*logs_core.LogsStatsDTO, error) {
	stats, err := s.segmentRepo.AggregateStatsForProject(projectID, s.stream)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate project log stats: %w", err)
	}
	return toStatsDTO(stats), nil
}

func (s *LogParquetStore) GetSystemLogStats() (*logs_core.LogsStatsDTO, error) {
	stats, err := s.segmentRepo.AggregateStats(s.stream)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate system log stats: %w", err)
	}
	return toStatsDTO(stats), nil
}

func (s *LogParquetStore) DeleteLogsByProject(projectID uuid.UUID) error {
	_, err := s.compactor.DeleteAllForProject(projectID)
	if err != nil {
		return fmt.Errorf("failed to delete project logs: %w", err)
	}
	if s.stream == logs_core.StreamLogs {
		if err := storage.GetDb().
			Exec("DELETE FROM log_source_index WHERE project_id = ?", projectID).
			Error; err != nil {
			return fmt.Errorf("failed to delete project log sources: %w", err)
		}
		if err := storage.GetDb().
			Exec("DELETE FROM log_pattern_aliases WHERE project_id = ?", projectID).
			Error; err != nil {
			return fmt.Errorf("failed to delete project pattern aliases: %w", err)
		}
	}
	return nil
}

func (s *LogParquetStore) DeleteOldLogs(projectID uuid.UUID, olderThan time.Time) (int, error) {
	deleted, err := s.compactor.DeleteSegmentsOlderThan(projectID, olderThan)
	if err != nil {
		return deleted, fmt.Errorf("failed to delete old logs: %w", err)
	}
	return deleted, s.pruneSources(projectID, olderThan)
}

// EnforceQuotas deletes a project's oldest segments over its row-count and
// size quotas (0 is unlimited), deciding from catalog sums alone.
func (s *LogParquetStore) EnforceQuotas(
	projectID uuid.UUID, maxLogs int64, maxSizeMB int, deleting func([]logs_core.TimeSpan) error,
) (int, error) {
	deleted, err := s.compactor.EnforceCountQuota(projectID, maxLogs, deleting)
	if err != nil {
		return deleted, fmt.Errorf("failed to enforce the log count quota: %w", err)
	}
	bySize, err := s.compactor.EnforceSizeQuota(projectID, maxSizeMB, deleting)
	deleted += bySize
	if err != nil {
		return deleted, fmt.Errorf("failed to enforce the log size quota: %w", err)
	}
	if deleted == 0 || s.stream != logs_core.StreamLogs {
		return deleted, nil
	}
	stats, err := s.segmentRepo.AggregateStatsForProject(projectID, s.stream)
	if err != nil || stats.OldestTime.IsZero() {
		return deleted, err
	}
	return deleted, s.pruneSources(projectID, stats.OldestTime)
}

// pruneSources makes the source index forget sources none of the logs from
// olderThan on came from.
func (s *LogParquetStore) pruneSources(projectID uuid.UUID, olderThan time.Time) error {
	if s.stream != logs_core.StreamLogs {
		return nil
	}
	// A stored last_seen can trail the real one by SourceLastSeenStep.
	if err := storage.GetDb().Exec("DELETE FROM log_source_index WHERE project_id = ? AND last_seen < ?",
		projectID, olderThan.Add(-logs_core.SourceLastSeenStep)).Error; err != nil {
		return fmt.Errorf("failed to prune log sources: %w", err)
	}
	return nil
}

// CompactSmallSegments merges (each merge is uploaded before it replaces its
// sources), then builds per-minute counts.
func (s *LogParquetStore) CompactSmallSegments(projectID uuid.UUID) error {
	_, err := s.compactor.CompactSmallSegments(projectID)
	if err != nil {
		err = fmt.Errorf("failed to compact segments: %w", err)
	}
	if rollupErr := s.compactor.RollupSegments(projectID); rollupErr != nil {
		err = errors.Join(err, fmt.Errorf("failed to build per-minute counts: %w", rollupErr))
	}
	return err
}

// UploadPendingSegments pushes pending segments to object storage (no-op
// without it). Run after compaction, so object storage mostly sees merged,
// full-sized segments.
func (s *LogParquetStore) UploadPendingSegments() error {
	if s.uploader == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout)
	defer cancel()

	// Rollups upload even when a segment fails: returning first left them on
	// this worker's disk behind a segment that kept timing out, and a
	// restart lost them.
	var uploadErr error
	if _, err := s.uploader.UploadPending(ctx, uploadBatchLimit); err != nil {
		uploadErr = fmt.Errorf("failed to upload pending segments: %w", err)
	}
	for _, rollupUploader := range s.rollupUploaders {
		if _, err := rollupUploader.UploadPending(ctx, uploadBatchLimit); err != nil {
			uploadErr = errors.Join(uploadErr, fmt.Errorf("failed to upload pending log rollups: %w", err))
		}
	}
	return uploadErr
}

// ReconcileSegments retires orphaned catalog rows, checks uploaded segments
// whose local copy is gone (see LogUploader.ReconcileSegments) and backfills
// token and trace filters. No-op without object storage.
func (s *LogParquetStore) ReconcileSegments() error {
	if s.uploader == nil {
		return nil
	}

	// Only with object storage (s.uploader): without it nothing is ever
	// uploaded, so every row would look orphaned.
	streams := []string{s.stream}
	if s.stream == logs_core.StreamLogs {
		// A lost rollup's row marks its source rolled up, so it is never
		// rebuilt and queries undercount; retired, the next pass rebuilds it.
		streams = append(streams, logs_core.LogRollupStreams...)
	}
	for _, stream := range streams {
		if _, err := (&segments.SegmentRepository{}).MarkOrphansLost(stream, time.Now().UTC()); err != nil {
			return fmt.Errorf("failed to retire orphaned %s segments: %w", stream, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout)
	defer cancel()
	var reconcileErr error
	if _, err := s.uploader.ReconcileSegments(ctx, uploadBatchLimit); err != nil {
		reconcileErr = fmt.Errorf("failed to reconcile segments: %w", err)
	}

	// Filter backfill gets its own budget, so a slow or failing reconcile can't
	// starve it.
	backfillCtx, cancelBackfill := context.WithTimeout(context.Background(), tokenBloomBackfillTimeout)
	defer cancelBackfill()
	workDir := filepath.Join(s.dataDir, "spill", "token-bloom-backfill-"+s.stream)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return errors.Join(reconcileErr, err)
	}
	done, err := s.uploader.BackfillTokenBlooms(backfillCtx, tokenBloomBackfillBatch, workDir)
	if done > 0 {
		logger.GetLogger().Info("Backfilled token filters", "stream", s.stream, "segments", done)
	}
	reconcileErr = errors.Join(reconcileErr, err)

	traceCtx, cancelTraces := context.WithTimeout(context.Background(), segments.FilterBackfillTimeout)
	defer cancelTraces()
	done, err = s.uploader.BackfillTraceBlooms(traceCtx, segments.FilterBackfillBatch, workDir)
	if done > 0 {
		logger.GetLogger().Info("Backfilled trace filters", "stream", s.stream, "segments", done)
	}
	return errors.Join(reconcileErr, err)
}

// tokenBloomBackfillBatch: segments given a token filter per reconcile pass
// (every 10 minutes), at most; tokenBloomBackfillTimeout bounds the pass
// (a large cold file takes about a minute: download and build).
const (
	tokenBloomBackfillBatch   = 20
	tokenBloomBackfillTimeout = 5 * time.Minute
)

// ForceFlush flushes every buffered project to disk now; a segment file is
// queryable as soon as it exists.
func (s *LogParquetStore) ForceFlush() error {
	if _, err := s.ingester.FlushAll(); err != nil {
		return fmt.Errorf("failed to flush pending logs: %w", err)
	}
	return nil
}

// CleanupStaleTempFiles removes "*.parquet.tmp" files left by a crash. Call
// once at startup, before ingestion resumes.
func (s *LogParquetStore) CleanupStaleTempFiles() (int, error) {
	return s.ingester.CleanupStaleTempFiles()
}

// TestConnection verifies the hot-tier data directory is writable, the
// startup pre-flight check.
func (s *LogParquetStore) TestConnection() error {
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return fmt.Errorf("logs data directory %q is not writable: %w", s.dataDir, err)
	}

	probePath := filepath.Join(s.dataDir, ".write-test")
	if err := os.WriteFile(probePath, []byte("ok"), 0o644); err != nil {
		return fmt.Errorf("logs data directory %q is not writable: %w", s.dataDir, err)
	}
	_ = os.Remove(probePath)

	return nil
}

func toStatsDTO(stats segments.StreamStats) *logs_core.LogsStatsDTO {
	return &logs_core.LogsStatsDTO{
		TotalLogs:           stats.RowCount,
		TotalSizeMB:         float64(stats.SizeBytes) / (1024 * 1024),
		RawSizeMB:           float64(stats.RawSizeBytes) / (1024 * 1024),
		ObjectStorageSizeMB: float64(stats.UploadedSizeBytes) / (1024 * 1024),
		OldestLogTime:       stats.OldestTime,
		NewestLogTime:       stats.NewestTime,
	}
}

// MigrateLegacySegment rewrites one version 1 segment with normalized names.
func (s *LogParquetStore) MigrateLegacySegment(ctx context.Context, record *segments.SegmentRecord) error {
	return s.compactor.MigrateLegacySegment(ctx, record)
}
