package logs_core

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// TimeSpan is the times From to To, both included.
type TimeSpan struct{ From, To time.Time }

// LogRepository is the logs stream's storage abstraction. The implementation
// lives in logs/parquetstore (importing it here would be a cycle) and is wired
// in at startup via SetRepository.
type LogRepository interface {
	StoreLogsBatch(entries map[uuid.UUID][]*LogItem) error
	ExecuteQueryForProject(projectID uuid.UUID, request *LogQueryRequestDTO) (*LogQueryResponseDTO, error)
	// StreamQueryForProject is ExecuteQueryForProject handing emit each
	// search window's rows as they are read; ctx ending stops the search.
	StreamQueryForProject(
		ctx context.Context, projectID uuid.UUID, request *LogQueryRequestDTO, emit SearchEmitter,
	) (*LogQueryResponseDTO, error)
	ExecuteSQLQuery(projectID uuid.UUID, request *ExecuteSQLQueryRequestDTO) (*SQLQueryResponseDTO, error)
	// The ...Context variants stop when ctx ends: a REST client or an MCP
	// tool call that left or timed out no longer holds executors.
	ExecuteQueryForProjectContext(
		ctx context.Context, projectID uuid.UUID, request *LogQueryRequestDTO,
	) (*LogQueryResponseDTO, error)
	ExecuteSQLQueryContext(
		ctx context.Context, projectID uuid.UUID, request *ExecuteSQLQueryRequestDTO,
	) (*SQLQueryResponseDTO, error)
	ExecutePatternsContext(
		ctx context.Context, projectID uuid.UUID, request *PatternsRequestDTO,
	) (*PatternsResponseDTO, error)
	ExecuteScopedSQL(projectID uuid.UUID, request *ScopedSQLRequestDTO) ([]*SQLQueryResponseDTO, error)
	// ExecuteAggregation stops when ctx ends (the client left), freeing executors.
	// ExecuteCounts counts the logs matching each of request.Queries in one
	// scan, in their order.
	ExecuteCounts(ctx context.Context, projectID uuid.UUID, request *CountsRequestDTO) ([]int64, error)
	ExecuteAggregation(
		ctx context.Context, projectID uuid.UUID, request *AggregationRequestDTO,
	) (*AggregationResponseDTO, error)
	ExecutePatterns(projectID uuid.UUID, request *PatternsRequestDTO) (*PatternsResponseDTO, error)
	ExecuteFieldValues(
		ctx context.Context, projectID uuid.UUID, request *FieldValuesRequestDTO,
	) (*FieldValuesResponseDTO, error)
	// StreamAggregation is ExecuteAggregation emitting counts as read, bucketed
	// ones by partition group, newest first; each call's buckets add to earlier ones.
	StreamAggregation(
		ctx context.Context, projectID uuid.UUID, request *AggregationRequestDTO, emit AggregationEmitter,
	) (*AggregationResponseDTO, error)
	ExecutePatternChanges(
		ctx context.Context, projectID uuid.UUID, request *PatternChangesRequestDTO,
	) (*PatternChangesResponseDTO, error)
	// ExecuteGroupWindows: grouped counts over several windows, of which only
	// the selected keys come back.
	ExecuteGroupWindows(
		ctx context.Context, projectID uuid.UUID, request *GroupWindowsRequestDTO,
	) (*GroupWindowsResponseDTO, error)
	// FirstLogTime is the time of the project's oldest stored log, zero without one.
	FirstLogTime(projectID uuid.UUID) (time.Time, error)
	ExecuteDeploys(
		ctx context.Context, projectID uuid.UUID, request *DeploysRequestDTO,
	) (*DeploysResponseDTO, error)
	// ExecutePatternSamples: each wanted pattern's template and newest log.
	ExecutePatternSamples(
		ctx context.Context, projectID uuid.UUID, request *PatternSamplesRequestDTO,
	) (map[string]PatternSampleDTO, error)
	ExecuteContext(
		ctx context.Context, projectID uuid.UUID, request *LogContextRequestDTO,
	) (*LogContextResponseDTO, error)
	DiscoverFields(ctx context.Context, projectID uuid.UUID) ([]string, error)
	GetProjectLogStats(projectID uuid.UUID) (*LogsStatsDTO, error)
	GetSystemLogStats() (*LogsStatsDTO, error)
	DeleteLogsByProject(projectID uuid.UUID) error
	// DeleteOldLogs deletes a project's segments whose newest row is older than
	// olderThan and returns how many it deleted.
	DeleteOldLogs(projectID uuid.UUID, olderThan time.Time) (int, error)
	// EnforceQuotas deletes a project's oldest segments over maxLogs rows and
	// maxSizeMB (0 is unlimited) and returns how many it deleted. deleting,
	// unless nil, gets each segment's times before they go; its error keeps them.
	EnforceQuotas(
		projectID uuid.UUID, maxLogs int64, maxSizeMB int, deleting func([]TimeSpan) error,
	) (int, error)
	// CompactSmallSegments merges a project's small segments into larger ones.
	// It runs before upload, so object storage only sees full-sized segments.
	CompactSmallSegments(projectID uuid.UUID) error
	// UploadPendingSegments pushes not-yet-uploaded segments to object storage (a
	// no-op without it). Always run after CompactSmallSegments.
	UploadPendingSegments() error
	// ReconcileSegments re-downloads an uploaded segment whose local copy is
	// missing (no-op without object storage). Safe at any point: it never deletes.
	ReconcileSegments() error
	ForceFlush() error
	TestConnection() error
}
