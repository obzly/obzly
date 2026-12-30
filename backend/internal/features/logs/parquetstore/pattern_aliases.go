package logs_parquetstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"
	"obzly/internal/util/attrnames"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

const (
	// patternAliasReach: how far before the current pattern version a
	// pattern's last lines are looked for.
	patternAliasReach = 31 * 24 * time.Hour
	// patternAliasSample: the lines read of the pattern's last hour. An older
	// pattern can have become several.
	patternAliasSample = 500
	maxPatternAliases  = 50
	// patternAliasTimeout bounds what a search waits for all of its hashes: a
	// filter may list thousands. Those it didn't get to are looked up by the
	// next search. One that failed is tried again after patternAliasRetry, and
	// so is one that found nothing until patternAliasSettled after the version
	// started: late logs and a rollback still add older hashes until then.
	patternAliasTimeout = 5 * time.Second
	patternAliasRetry   = time.Hour
	patternAliasSettled = 24 * time.Hour
	maxAliasesInMemory  = 10_000
)

// patternAliases remembers, per project and hash a query filters on, what the
// pattern is called under the current version.
type patternAliases struct {
	mu    sync.Mutex
	found map[patternAliasKey]patternAlias
}

type patternAliasKey struct {
	projectID uuid.UUID
	hash      string
}

type patternAlias struct {
	hashes []string
	// retryAt is zero for an answer that stays.
	retryAt time.Time
}

// withPatternAliases lets a filter on a pattern stored under an earlier
// version (a saved search, dashboard or alert) also match the pattern's logs
// since: their hash changed with the version.
func (s *LogParquetStore) withPatternAliases(
	ctx context.Context, projectID uuid.UUID, node *logs_core.QueryNode,
) *logs_core.QueryNode {
	if s.stream != logs_core.StreamLogs || !filtersOnPattern(node) || logs_core.PatternVersionSince().IsZero() {
		return node
	}
	ctx, cancel := context.WithTimeout(ctx, patternAliasTimeout)
	defer cancel()
	return s.addPatternAliases(ctx, projectID, node)
}

func (s *LogParquetStore) addPatternAliases(
	ctx context.Context, projectID uuid.UUID, node *logs_core.QueryNode,
) *logs_core.QueryNode {
	if !filtersOnPattern(node) {
		return node
	}
	if node.Type == logs_core.QueryNodeTypeLogical {
		logic := *node.Logic
		logic.Children = make([]logs_core.QueryNode, len(node.Logic.Children))
		for i := range node.Logic.Children {
			logic.Children[i] = *s.addPatternAliases(ctx, projectID, &node.Logic.Children[i])
		}
		return &logs_core.QueryNode{Type: node.Type, Logic: &logic}
	}

	condition := *node.Condition
	var hashes []string
	switch condition.Operator {
	case logs_core.ConditionOperatorEquals, logs_core.ConditionOperatorNotEquals:
		hashes = []string{fmt.Sprintf("%v", condition.Value)}
	case logs_core.ConditionOperatorIn, logs_core.ConditionOperatorNotIn:
		switch values := condition.Value.(type) {
		case []string:
			hashes = slices.Clone(values)
		case []any:
			for _, value := range values {
				hashes = append(hashes, fmt.Sprintf("%v", value))
			}
		}
	}
	all := slices.Clone(hashes)
	for _, hash := range hashes {
		all = append(all, s.aliasesOf(ctx, projectID, hash)...)
	}
	if len(all) == len(hashes) {
		return node
	}
	values := make([]any, len(all))
	for i, hash := range all {
		values[i] = hash
	}
	condition.Value = values
	switch condition.Operator {
	case logs_core.ConditionOperatorEquals:
		condition.Operator = logs_core.ConditionOperatorIn
	case logs_core.ConditionOperatorNotEquals:
		condition.Operator = logs_core.ConditionOperatorNotIn
	}
	return &logs_core.QueryNode{Type: node.Type, Condition: &condition}
}

// filtersOnPattern: like the storage engine, by the field's old names too.
func filtersOnPattern(node *logs_core.QueryNode) bool {
	switch {
	case node == nil:
		return false
	case node.Type == logs_core.QueryNodeTypeCondition:
		return node.Condition != nil &&
			attrnames.Normalize(strings.TrimSpace(node.Condition.Field)) == logs_core.PatternHashField
	case node.Type == logs_core.QueryNodeTypeLogical && node.Logic != nil:
		return slices.ContainsFunc(node.Logic.Children, func(child logs_core.QueryNode) bool {
			return filtersOnPattern(&child)
		})
	}
	return false
}

// aliasesOf is the current hashes of an earlier version's pattern: remembered,
// stored, or told from its last lines; none for a current pattern.
func (s *LogParquetStore) aliasesOf(ctx context.Context, projectID uuid.UUID, hash string) []string {
	if len(hash) != logs_core.PatternHashLength {
		return nil
	}
	key := patternAliasKey{projectID, hash}
	if alias, ok := s.aliases.get(key); ok {
		return alias.hashes
	}
	if ctx.Err() != nil {
		return nil
	}
	started := time.Now()
	hashes, err := storedPatternAliases(ctx, projectID, hash)
	if err == nil && hashes == nil {
		if hashes, err = s.findPatternAliases(ctx, projectID, hash); err == nil && len(hashes) > 0 {
			err = storePatternAliases(ctx, projectID, hash, hashes)
		}
	}
	alias := patternAlias{hashes: hashes}
	settled := time.Since(logs_core.PatternVersionSince()) > patternAliasSettled
	if err != nil || len(hashes) == 0 && !settled {
		alias.retryAt = time.Now().UTC().Add(patternAliasRetry)
	}
	if err != nil {
		logger.GetLogger().Warn("failed to look up what a saved pattern is called now",
			slog.String("projectId", projectID.String()), slog.String("patternHash", hash),
			slog.String("error", err.Error()))
		// The client left, or the hashes before it took the time: nothing to remember.
		if errors.Is(ctx.Err(), context.Canceled) ||
			ctx.Err() != nil && time.Since(started) < patternAliasTimeout/2 {
			return hashes
		}
	}
	s.aliases.set(key, alias)
	return hashes
}

func (s *LogParquetStore) findPatternAliases(
	ctx context.Context, projectID uuid.UUID, hash string,
) ([]string, error) {
	until := logs_core.PatternVersionSince().Add(logs_core.PatternVersionMargin)
	from := until.Add(-patternAliasReach)
	pattern := &logs_core.QueryNode{
		Type: logs_core.QueryNodeTypeCondition,
		Condition: &logs_core.ConditionNode{
			Field: logs_core.PatternHashField, Operator: logs_core.ConditionOperatorEquals, Value: hash,
		},
	}
	hours, err := s.querier.ExecuteAggregation(ctx, projectID, &logs_core.AggregationRequestDTO{
		Query: pattern, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &until},
		BucketMs: time.Hour.Milliseconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to count the pattern's hours: %w", err)
	}
	var newest time.Time
	for _, bucket := range hours.Buckets {
		if bucket.Count > 0 && bucket.Timestamp != nil && bucket.Timestamp.After(newest) {
			newest = *bucket.Timestamp
		}
	}
	if newest.IsZero() {
		return nil, nil
	}
	end := newest.Add(time.Hour)
	lines, err := s.querier.ExecuteQueryContext(ctx, projectID, &logs_core.LogQueryRequestDTO{
		Query: pattern, TimeRange: &logs_core.TimeRangeDTO{From: &newest, To: &end}, Limit: patternAliasSample,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read the pattern's last lines: %w", err)
	}
	var hashes []string
	for _, line := range lines.Logs {
		if current := logs_core.PatternHash(line.Message); current != hash &&
			!slices.Contains(hashes, current) && len(hashes) < maxPatternAliases {
			hashes = append(hashes, current)
		}
	}
	return hashes, nil
}

func (a *patternAliases) get(key patternAliasKey) (patternAlias, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	alias, ok := a.found[key]
	return alias, ok && (alias.retryAt.IsZero() || time.Now().UTC().Before(alias.retryAt))
}

func (a *patternAliases) set(key patternAliasKey, alias patternAlias) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.found == nil || len(a.found) >= maxAliasesInMemory {
		a.found = map[patternAliasKey]patternAlias{}
	}
	a.found[key] = alias
}

func storedPatternAliases(ctx context.Context, projectID uuid.UUID, hash string) ([]string, error) {
	var joined string
	err := storage.GetDb().WithContext(ctx).Raw(
		"SELECT array_to_string(hashes, ',') FROM log_pattern_aliases WHERE project_id = ? AND old_hash = ? AND version = ?",
		projectID, hash, logs_core.PatternVersion,
	).
		Row().Scan(&joined)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read stored pattern aliases: %w", err)
	}
	return strings.Split(joined, ","), nil
}

func storePatternAliases(ctx context.Context, projectID uuid.UUID, hash string, hashes []string) error {
	err := storage.GetDb().WithContext(ctx).Exec(
		"INSERT INTO log_pattern_aliases (project_id, old_hash, version, hashes) "+
			"VALUES (?, ?, ?, string_to_array(?, ',')) ON CONFLICT DO NOTHING",
		projectID, hash, logs_core.PatternVersion, strings.Join(hashes, ","),
	).Error
	if err != nil {
		return fmt.Errorf("failed to store pattern aliases: %w", err)
	}
	return nil
}
