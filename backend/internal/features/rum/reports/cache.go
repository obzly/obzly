package rum_reports

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	answerTTL  = 30 * time.Second
	maxAnswers = 256
)

// answerCache keeps answers briefly, and works each out once at a time: a
// page's tabs, and several users, ask the same.
type answerCache struct {
	mu      sync.Mutex
	answers map[string]cachedAnswer
	flights singleflight.Group
}

type cachedAnswer struct {
	value   any
	expires time.Time
}

func newAnswerCache() *answerCache { return &answerCache{answers: map[string]cachedAnswer{}} }

func (c *answerCache) do(ctx context.Context, key string, compute func() (any, error)) (any, error) {
	if value, ok := c.get(key); ok {
		return value, nil
	}
	flight := c.flights.DoChan(key, func() (any, error) {
		// The flight before may have ended since the look above.
		if value, ok := c.get(key); ok {
			return value, nil
		}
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
		// The caller that was computing left, and its reads stopped: one of
		// those still waiting takes over.
		if errors.Is(result.Err, context.Canceled) && ctx.Err() == nil {
			return c.do(ctx, key, compute)
		}
		return result.Val, result.Err
	}
}

func (c *answerCache) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.answers[key]
	return entry.value, ok && time.Now().Before(entry.expires)
}

func (c *answerCache) put(key string, value any) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.answers) >= maxAnswers {
		oldest := key
		for k, entry := range c.answers {
			if !now.Before(entry.expires) {
				delete(c.answers, k)
			} else if oldest == key || entry.expires.Before(c.answers[oldest].expires) {
				oldest = k
			}
		}
		if len(c.answers) >= maxAnswers {
			delete(c.answers, oldest)
		}
	}
	c.answers[key] = cachedAnswer{value, now.Add(answerTTL)}
}
