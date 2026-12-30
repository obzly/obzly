package logs_core

import (
	"context"
	"errors"
	"time"

	projects_services "obzly/internal/features/projects/services"

	"github.com/google/uuid"
)

// activeRepository is set once at startup via SetRepository. Never read it in
// package-level var initialization (that runs before main and would capture
// nil); call GetLogCoreRepository lazily.
var activeRepository LogRepository

// SetRepository wires the concrete LogRepository implementation. Call once,
// as one of the first things main() does.
func SetRepository(repo LogRepository) {
	activeRepository = repo
}

// GetLogCoreRepository returns the active LogRepository. Panics before
// SetRepository: a startup-wiring bug.
func GetLogCoreRepository() LogRepository {
	if activeRepository == nil {
		panic("logs_core: LogRepository accessed before SetRepository was called")
	}
	return activeRepository
}

// activeAIRepository stores StreamAILogs; same startup rules as activeRepository.
var activeAIRepository LogRepository

func SetAIRepository(repo LogRepository) {
	activeAIRepository = repo
}

// GetAIRepository returns the repository for AI tool telemetry (StreamAILogs).
func GetAIRepository() LogRepository {
	if activeAIRepository == nil {
		panic("logs_core: AI LogRepository accessed before SetAIRepository was called")
	}
	return activeAIRepository
}

// activeAIContentRepository stores StreamAIContent; nil until wired.
var activeAIContentRepository LogRepository

func SetAIContentRepository(repo LogRepository) {
	activeAIContentRepository = repo
}

// GetAIContentRepository returns the repository for kept LLM prompts and
// responses (StreamAIContent).
func GetAIContentRepository() LogRepository {
	if activeAIContentRepository == nil {
		panic("logs_core: AI content LogRepository accessed before SetAIContentRepository was called")
	}
	return activeAIContentRepository
}

// LookupAIContentRepository is the StreamAIContent repository, if wired.
func LookupAIContentRepository() (LogRepository, bool) {
	return activeAIContentRepository, activeAIContentRepository != nil
}

// activeRUMRepository stores StreamRUM; nil until wired.
var activeRUMRepository LogRepository

func SetRUMRepository(repo LogRepository) {
	activeRUMRepository = repo
}

// GetRUMRepository returns the repository for visitors' browser events
// (StreamRUM).
func GetRUMRepository() LogRepository {
	if activeRUMRepository == nil {
		panic("logs_core: RUM LogRepository accessed before SetRUMRepository was called")
	}
	return activeRUMRepository
}

// LookupRUMRepository is the StreamRUM repository, if wired.
func LookupRUMRepository() (LogRepository, bool) {
	return activeRUMRepository, activeRUMRepository != nil
}

// RepositoryFor is the repository of one of LogSchemaStreams.
func RepositoryFor(stream string) LogRepository {
	switch stream {
	case StreamAILogs:
		return GetAIRepository()
	case StreamAIContent:
		return GetAIContentRepository()
	case StreamRUM:
		return GetRUMRepository()
	}
	return GetLogCoreRepository()
}

// GetAllRepositories is every wired logs-schema repository, for the
// background workers (compaction, upload, retention) that must cover each.
func GetAllRepositories() []LogRepository {
	repositories := []LogRepository{GetLogCoreRepository()}
	if activeAIRepository != nil {
		repositories = append(repositories, activeAIRepository)
	}
	if activeAIContentRepository != nil {
		repositories = append(repositories, activeAIContentRepository)
	}
	if activeRUMRepository != nil {
		repositories = append(repositories, activeRUMRepository)
	}
	return repositories
}

// GetUnavailableLogCoreRepository returns a repository whose every method
// fails, for error-propagation tests.
func GetUnavailableLogCoreRepository() LogRepository {
	return unavailableRepository{}
}

var logCoreService = &LogCoreService{}

func SetupDependencies() {
	projects_services.GetProjectService().AddProjectDeletionListener(logCoreService)
}

var errRepositoryUnavailable = errors.New("logs storage is unavailable")

type unavailableRepository struct{}

func (unavailableRepository) StoreLogsBatch(map[uuid.UUID][]*LogItem) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) ExecuteQueryForProject(
	uuid.UUID,
	*LogQueryRequestDTO,
) (*LogQueryResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) StreamQueryForProject(
	context.Context,
	uuid.UUID,
	*LogQueryRequestDTO,
	SearchEmitter,
) (*LogQueryResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteSQLQuery(
	uuid.UUID,
	*ExecuteSQLQueryRequestDTO,
) (*SQLQueryResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteQueryForProjectContext(
	context.Context,
	uuid.UUID,
	*LogQueryRequestDTO,
) (*LogQueryResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteSQLQueryContext(
	context.Context,
	uuid.UUID,
	*ExecuteSQLQueryRequestDTO,
) (*SQLQueryResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecutePatternsContext(
	context.Context,
	uuid.UUID,
	*PatternsRequestDTO,
) (*PatternsResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteScopedSQL(
	uuid.UUID,
	*ScopedSQLRequestDTO,
) ([]*SQLQueryResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteCounts(context.Context, uuid.UUID, *CountsRequestDTO) ([]int64, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteAggregation(
	context.Context,
	uuid.UUID,
	*AggregationRequestDTO,
) (*AggregationResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecutePatterns(
	uuid.UUID,
	*PatternsRequestDTO,
) (*PatternsResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteFieldValues(
	context.Context,
	uuid.UUID,
	*FieldValuesRequestDTO,
) (*FieldValuesResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) StreamAggregation(
	context.Context,
	uuid.UUID,
	*AggregationRequestDTO,
	AggregationEmitter,
) (*AggregationResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecutePatternChanges(
	context.Context,
	uuid.UUID,
	*PatternChangesRequestDTO,
) (*PatternChangesResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteGroupWindows(
	context.Context,
	uuid.UUID,
	*GroupWindowsRequestDTO,
) (*GroupWindowsResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecutePatternSamples(
	context.Context,
	uuid.UUID,
	*PatternSamplesRequestDTO,
) (map[string]PatternSampleDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) FirstLogTime(uuid.UUID) (time.Time, error) {
	return time.Time{}, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteDeploys(
	context.Context,
	uuid.UUID,
	*DeploysRequestDTO,
) (*DeploysResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ExecuteContext(
	context.Context,
	uuid.UUID,
	*LogContextRequestDTO,
) (*LogContextResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) DiscoverFields(context.Context, uuid.UUID) ([]string, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) GetProjectLogStats(uuid.UUID) (*LogsStatsDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) GetSystemLogStats() (*LogsStatsDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) DeleteLogsByProject(uuid.UUID) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) DeleteOldLogs(uuid.UUID, time.Time) (int, error) {
	return 0, errRepositoryUnavailable
}

func (unavailableRepository) EnforceQuotas(
	uuid.UUID, int64, int, func([]TimeSpan) error,
) (int, error) {
	return 0, errRepositoryUnavailable
}

func (unavailableRepository) CompactSmallSegments(uuid.UUID) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) UploadPendingSegments() error {
	return errRepositoryUnavailable
}

func (unavailableRepository) ReconcileSegments() error {
	return errRepositoryUnavailable
}

func (unavailableRepository) ForceFlush() error {
	return errRepositoryUnavailable
}

func (unavailableRepository) TestConnection() error {
	return errRepositoryUnavailable
}
