// Package resultcache shares query results across replicas in Valkey: a
// result is computed once per key (a single-flight lock; other replicas and
// requests wait for it) and kept for a short TTL, one step of the window it
// was computed over. Errors are never kept. It is best-effort: when Valkey
// can't be reached, queries run as if there were no cache.
//
// Callers check access before asking, and build keys from the project, the
// normalized query and the window aligned to its step (Align), so requests a
// few seconds apart share one entry.
package resultcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

const (
	keyPrefix = "result_cache:v1:"
	// MinStep and MaxStep bound a window's step, and so an entry's TTL.
	MinStep = 10 * time.Second
	MaxStep = 5 * time.Minute
	// windowSteps: about this many steps per window (a 1 h window has 1 min
	// steps, a day 5 min ones).
	windowSteps = 100
	// maxValueBytes: a larger result (a 10,000-row SQL table) is not kept.
	maxValueBytes = 4 << 20
	// lockTTL outlives any interactive query; waitPoll is how often a
	// request waiting for another's result looks again.
	lockTTL  = 3 * time.Minute
	waitPoll = 100 * time.Millisecond
	// tooBig marks a key whose result was too large to keep: waiters compute
	// it themselves instead of queueing on the lock one by one.
	tooBig = "\x00too-big"
)

// niceSteps are the steps a window's rounds up to.
var niceSteps = []time.Duration{
	10 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, MaxStep,
}

// releaseScript deletes KEYS[1] only while it holds ARGV[1] (this request's lock).
var releaseScript = valkey.NewLuaScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0`)

var enabled atomic.Bool

func init() {
	enabled.Store(true)
}

// Cache keeps results on a Valkey client.
type Cache struct {
	client valkey.Client
	// Computed and Shared count results computed here and results served
	// from the cache (tests and metrics).
	Computed, Shared atomic.Int64
}

// New keeps results on client.
func New(client valkey.Client) *Cache {
	return &Cache{client: client}
}

// SetEnabled turns sharing on or off (QUERY_RESULT_CACHE). Call at startup.
func SetEnabled(on bool) {
	enabled.Store(on)
}

// Key names a result of kind for projectID; parts are what else it depends
// on (the normalized query, the aligned window, the step), JSON-encoded.
func Key(kind string, projectID uuid.UUID, parts ...any) string {
	encoded, _ := json.Marshal(parts)
	sum := sha256.Sum256(encoded)
	return keyPrefix + kind + ":" + projectID.String() + ":" + hex.EncodeToString(sum[:])
}

// Step is a window's cache step: about a hundredth of it, rounded up to a
// nice step from MinStep to MaxStep.
func Step(window time.Duration) time.Duration {
	target := window / windowSteps
	for _, step := range niceSteps {
		if step >= target {
			return step
		}
	}
	return MaxStep
}

// Align moves from back and to forward onto multiples of step, so every
// request within one step asks for the same window.
func Align(from, to time.Time, step time.Duration) (time.Time, time.Time) {
	stepMs := step.Milliseconds()
	if stepMs <= 0 {
		return from, to
	}
	fromMs := floorDiv(from.UnixMilli(), stepMs) * stepMs
	toMs := -floorDiv(-to.UnixMilli(), stepMs) * stepMs
	return time.UnixMilli(fromMs).UTC(), time.UnixMilli(toMs).UTC()
}

// TTL is how long a result over a window ending at alignedTo stays: one
// step, and no longer than until the window's end has passed (a request
// after that asks for the next window anyway).
func TTL(alignedTo time.Time, step time.Duration) time.Duration {
	ttl := min(step, MaxStep)
	if left := time.Until(alignedTo) + time.Second; left > 0 && left < ttl {
		ttl = left
	}
	return ttl
}

// Do returns key's result: kept by any replica, or computed once (others
// asking meanwhile wait for it) and kept for ttl. A ttl under a second, or
// the cache turned off, computes it every time.
func (c *Cache) Do(
	ctx context.Context, key string, ttl time.Duration, compute func(context.Context) ([]byte, error),
) ([]byte, error) {
	if c == nil || !enabled.Load() || ttl < time.Second {
		return compute(ctx)
	}
	lockKey, token := key+":lock", uuid.NewString()
	deadline := time.Now().UTC().Add(lockTTL)
	for {
		value, err := c.client.Do(ctx, c.client.B().Get().Key(key).Build()).AsBytes()
		switch {
		case err == nil && string(value) == tooBig:
			return c.compute(ctx, compute)
		case err == nil:
			c.Shared.Add(1)
			return value, nil
		case !valkey.IsValkeyNil(err):
			return c.compute(ctx, compute)
		}
		taken, err := c.client.Do(ctx, c.client.B().Set().Key(lockKey).Value(token).Nx().
			Px(lockTTL).Build()).AsBool()
		if err != nil && !valkey.IsValkeyNil(err) {
			return c.compute(ctx, compute)
		}
		if taken {
			return c.computeAndKeep(ctx, key, lockKey, token, ttl, compute)
		}
		if time.Now().UTC().After(deadline) {
			return c.compute(ctx, compute)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(waitPoll):
		}
	}
}

// DoJSON is Do for a value kept as JSON.
func DoJSON[T any](
	ctx context.Context, c *Cache, key string, ttl time.Duration, compute func(context.Context) (T, error),
) (T, error) {
	var result T
	var computed *T
	encoded, err := c.Do(ctx, key, ttl, func(ctx context.Context) ([]byte, error) {
		value, err := compute(ctx)
		if err != nil {
			return nil, err
		}
		computed = &value
		return json.Marshal(value)
	})
	if err != nil {
		return result, err
	}
	if computed != nil {
		return *computed, nil
	}
	if err := json.Unmarshal(encoded, &result); err != nil {
		return result, errors.Join(errors.New("failed to read a cached result"), err)
	}
	return result, nil
}

func (c *Cache) compute(ctx context.Context, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	c.Computed.Add(1)
	return compute(ctx)
}

func (c *Cache) computeAndKeep(
	ctx context.Context, key, lockKey, token string, ttl time.Duration,
	compute func(context.Context) ([]byte, error),
) ([]byte, error) {
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		releaseScript.Exec(releaseCtx, c.client, []string{lockKey}, []string{token})
	}()
	value, err := c.compute(ctx, compute)
	if err != nil {
		return nil, err
	}
	kept := string(value)
	if len(value) > maxValueBytes {
		kept = tooBig
	}
	keepCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.client.Do(keepCtx, c.client.B().Set().Key(key).Value(kept).Px(ttl).Build())
	return value, nil
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}
