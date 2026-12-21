package aiusage

import (
	"context"
	"errors"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
)

// WithRollups is this service with rollups on or off (tests).
func (s *AIUsageService) WithRollups(on bool) *AIUsageService {
	clone := *s
	clone.rollups = s.rollups.with(func() bool { return on }, s.rollups.maxRows)
	return &clone
}

func (r *usageRollups) with(enabled func() bool, maxRows int) *usageRollups {
	return &usageRollups{store: r.store, enabled: enabled, listSegments: r.listSegments, maxRows: maxRows, log: r.log}
}

// eventResults are statements' results over filter's range (shared through
// overviewQueries): from rollups when the range holds built hours, then
// fromState builds them in the statements' shapes; else raw.
func (s *AIUsageService) eventResults(
	ctx context.Context,
	projectID uuid.UUID,
	filter *UsageFilter,
	bucketSeconds int64,
	statements []logs_core.ScopedSQLStatement,
	fromState func(*eventsState) []*logs_core.SQLQueryResponseDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	raw := &logs_core.ScopedSQLRequestDTO{
		From: filter.From, To: filter.To, MessagePrefix: eventPrefix, Statements: statements,
		ScanBudget: s.scanBudget(),
	}
	if !s.rollups.applies(filter.From, filter.To, bucketSeconds) {
		return cachedScopedSQL(ctx, projectID, raw)
	}
	key := queryKey("events-rollup", projectID, filter.From.UnixNano(), filter.To.UnixNano(), raw.ScanBudget,
		statements)
	value, err := overviewQueries.do(ctx, key, func() (any, error) {
		state, ok, err := s.rollups.eventsState(ctx, projectID, filter.From, filter.To, raw.ScanBudget)
		if ok {
			return fromState(state), nil
		}
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		s.rollups.fallingBack(projectID, rollupKindEvents, err)
		return logs_core.GetAIRepository().ExecuteScopedSQL(projectID, raw)
	})
	if err != nil {
		return nil, err
	}
	results, _ := value.([]*logs_core.SQLQueryResponseDTO)
	return results, nil
}

// llmRows are statement's rows over [from, to] (llmOverviewSQL's or
// llmSummarySQL's shape), from rollups when the range holds built hours.
// groupColumn "" is the summary only.
func (s *AIUsageService) llmRows(
	ctx context.Context,
	projectID uuid.UUID,
	from, to time.Time,
	groupColumn string,
	bucketSeconds int64,
	statement string,
	args ...any,
) ([][]any, error) {
	if !s.rollups.applies(from, to, bucketSeconds) {
		return cachedQueryLLM(ctx, projectID, from, to, s.scanBudget(), statement, args...)
	}
	budget := s.scanBudget()
	fingerprint, _ := llmSettings(projectID)
	key := queryKey("llm-rollup", projectID, from.UnixNano(), to.UnixNano(), budget, groupColumn, bucketSeconds,
		fingerprint)
	value, err := overviewQueries.do(ctx, key, func() (any, error) {
		state, ok, err := s.rollups.llmState(ctx, projectID, from, to, groupColumn, budget)
		if ok {
			return state.overviewRows(groupColumn, bucketSeconds), nil
		}
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		s.rollups.fallingBack(projectID, rollupKindLLM, err)
		return queryLLM(ctx, projectID, from, to, budget, statement, args...)
	})
	if err != nil {
		return nil, err
	}
	rows, _ := value.([][]any)
	return rows, nil
}

// fallingBack logs why a rollup couldn't answer (nothing when there was
// simply none to use); the view then reads its range raw.
func (r *usageRollups) fallingBack(projectID uuid.UUID, kind string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	r.log.Warn("AI usage rollup unusable - reading raw", "projectId", projectID, "kind", kind, "error", err)
}
