package aiusage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"obzly/internal/features/aicontent"
	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

// The AI pages' overviews read every event or LLM span of their range; the
// page asks the same ones again on each tab switch, group-by change and
// "compare" window, and several users ask at once. Answers are kept briefly
// on this replica, and asked once at a time.
const (
	queryCacheTTL        = 30 * time.Second
	queryCacheMaxEntries = 256
)

var overviewQueries = newQueryCache(queryCacheTTL, queryCacheMaxEntries)

type queryCache struct {
	ttl     time.Duration
	max     int
	mu      sync.Mutex
	entries map[string]cachedQuery
	flights singleflight.Group
}

type cachedQuery struct {
	value any
	at    time.Time
}

func newQueryCache(ttl time.Duration, maxEntries int) *queryCache {
	return &queryCache{ttl: ttl, max: maxEntries, entries: map[string]cachedQuery{}}
}

// do is compute's answer for key: kept for ttl, failures not kept, one
// computation per key at a time. A caller that leaves stops waiting; the
// others then compute on their own.
func (c *queryCache) do(ctx context.Context, key string, compute func() (any, error)) (any, error) {
	now := time.Now().UTC()
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if ok && now.Sub(entry.at) < c.ttl {
		return entry.value, nil
	}

	flight := c.flights.DoChan(key, func() (any, error) {
		value, err := compute()
		if err == nil {
			c.put(key, value)
		}
		return value, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-flight:
		if result.Err != nil && ctx.Err() == nil &&
			(errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded)) {
			return compute()
		}
		return result.Val, result.Err
	}
}

func (c *queryCache) put(key string, value any) {
	now := time.Now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		oldestKey, oldest := "", now
		for k, entry := range c.entries {
			if now.Sub(entry.at) >= c.ttl {
				delete(c.entries, k)
			} else if entry.at.Before(oldest) {
				oldestKey, oldest = k, entry.at
			}
		}
		if len(c.entries) >= c.max {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = cachedQuery{value: value, at: now}
}

// queryKey identifies a query by everything that shapes its answer.
func queryKey(kind string, projectID uuid.UUID, parts ...any) string {
	encoded, _ := json.Marshal(parts)
	sum := sha256.Sum256(encoded)
	return kind + ":" + projectID.String() + ":" + hex.EncodeToString(sum[:])
}

// cachedQueryLLM is queryLLM through overviewQueries. The rows are shared:
// callers only read them.
func cachedQueryLLM(
	ctx context.Context, projectID uuid.UUID, from, to time.Time, scanBudget int64, statement string, args ...any,
) ([][]any, error) {
	settings := aicontent.Cached(projectID)
	key := queryKey("llm", projectID, from.UnixNano(), to.UnixNano(), scanBudget, statement, args,
		settings.CustomerAttribute, settings.FeatureAttribute)
	value, err := overviewQueries.do(ctx, key, func() (any, error) {
		return queryLLM(ctx, projectID, from, to, scanBudget, statement, args...)
	})
	if err != nil {
		return nil, err
	}
	rows, _ := value.([][]any)
	return rows, nil
}

// cachedScopedSQL is ExecuteScopedSQL over AI events through
// overviewQueries.
func cachedScopedSQL(
	ctx context.Context, projectID uuid.UUID, request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	key := queryKey("events", projectID, request.From.UnixNano(), request.To.UnixNano(), request.MessagePrefix,
		request.ScanBudget, request.Statements)
	value, err := overviewQueries.do(ctx, key, func() (any, error) {
		return logs_core.GetAIRepository().ExecuteScopedSQL(projectID, request)
	})
	if err != nil {
		return nil, err
	}
	results, _ := value.([]*logs_core.SQLQueryResponseDTO)
	return results, nil
}
