// Package querylimit caps how many queries of one kind a user, and a project,
// run at once across replicas. Each running query is a member of a Valkey
// sorted set per user (and per project) scored by when its lease ends; its
// holder renews the lease while the query runs and removes it when done. A
// replica that dies leaves members that simply expire, so the limit heals by
// itself: no counter to drift, nothing to wipe at startup.
//
// Limiter.Acquire waits for a slot (a dashboard opens many panels at once, and
// they should queue); Slots.TryAcquire refuses at once.
package querylimit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// ErrTooManyQueries: no slot freed up within the wait. Controllers answer 429.
var ErrTooManyQueries = errors.New("too many concurrent queries: wait for the running ones to finish")

const (
	// keyPrefix differs from the INCR counters of v1.3.4 and earlier
	// ("concurrent_queries:"), so old and new replicas in a rolling update
	// never meet a key of the other type.
	keyPrefix = "query_slots:"
	// DefaultLease: a member not renewed for this long is a query whose
	// replica died; a running one renews it every third of it.
	DefaultLease  = 60 * time.Second
	retryInterval = 200 * time.Millisecond
)

// takeScript: KEYS are the sets to join; ARGV now (ms), lease end (ms), the
// member, key TTL (ms), then each key's limit. Drops expired members, then
// joins every set or none: 0 when joined, else the 1-based index of the first
// full set.
var takeScript = valkey.NewLuaScript(`
for i, key in ipairs(KEYS) do
  redis.call('ZREMRANGEBYSCORE', key, '-inf', ARGV[1])
  if not redis.call('ZSCORE', key, ARGV[3]) and redis.call('ZCARD', key) >= tonumber(ARGV[4 + i]) then
    return i
  end
end
for _, key in ipairs(KEYS) do
  redis.call('ZADD', key, ARGV[2], ARGV[3])
  redis.call('PEXPIRE', key, ARGV[4])
end
return 0`)

// Bound is one set a query joins and how many members it may hold.
type Bound struct {
	Key string
	Max int
}

// Slots takes and renews query slots in Valkey.
type Slots struct {
	client valkey.Client
	lease  time.Duration
}

// Slot is a held query slot; Release frees it.
type Slot struct {
	slots *Slots
	keys  []string
	id    string
	stop  chan struct{}
	once  sync.Once
}

// Limiter caps each user's (and, with WithProjectLimit, each project's)
// running queries of one kind, waiting up to wait for a slot.
type Limiter struct {
	slots      *Slots
	kind       string
	max        int
	projectMax int
	wait       time.Duration
}

// NewSlots stores slots on client with leases of lease (DefaultLease when 0).
func NewSlots(client valkey.Client, lease time.Duration) *Slots {
	if lease <= 0 {
		lease = DefaultLease
	}
	return &Slots{client: client, lease: lease}
}

// UserKey is the set holding userID's running queries of kind.
func UserKey(kind string, userID uuid.UUID) string {
	return keyPrefix + "user:" + kind + ":" + userID.String()
}

// ProjectKey is the set holding projectID's running queries of kind.
func ProjectKey(kind string, projectID uuid.UUID) string {
	return keyPrefix + "project:" + kind + ":" + projectID.String()
}

// TryAcquire joins every bound's set, or none: the slot, or (nil, index of the
// first full bound). A bound with Max <= 0 has no limit and is left out.
func (s *Slots) TryAcquire(ctx context.Context, bounds []Bound) (*Slot, int, error) {
	slot := &Slot{slots: s, id: uuid.NewString(), stop: make(chan struct{})}
	now := time.Now().UTC()
	args := []string{
		strconv.FormatInt(now.UnixMilli(), 10), strconv.FormatInt(now.Add(s.lease).UnixMilli(), 10),
		slot.id, strconv.FormatInt(2*s.lease.Milliseconds(), 10),
	}
	var indexes []int
	for i, bound := range bounds {
		if bound.Max <= 0 {
			continue
		}
		slot.keys = append(slot.keys, bound.Key)
		args = append(args, strconv.Itoa(bound.Max))
		indexes = append(indexes, i)
	}
	if len(slot.keys) == 0 {
		return slot, -1, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	full, err := takeScript.Exec(callCtx, s.client, slot.keys, args).AsInt64()
	if err != nil {
		return nil, -1, fmt.Errorf("failed to take a query slot: %w", err)
	}
	if full > 0 {
		return nil, indexes[full-1], nil
	}
	go slot.renew()
	return slot, -1, nil
}

// Count is how many live (unexpired) members key holds.
func (s *Slots) Count(ctx context.Context, key string) (int, error) {
	now := strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
	count, err := s.client.Do(ctx, s.client.B().Zcount().Key(key).Min("("+now).Max("+inf").Build()).AsInt64()
	if valkey.IsValkeyNil(err) {
		return 0, nil
	}
	return int(count), err
}

// Release frees the slot (once; later calls do nothing).
func (s *Slot) Release() {
	s.once.Do(func() {
		if len(s.keys) == 0 {
			return
		}
		close(s.stop)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		commands := make(valkey.Commands, 0, len(s.keys))
		for _, key := range s.keys {
			commands = append(commands, s.slots.client.B().Zrem().Key(key).Member(s.id).Build())
		}
		s.slots.client.DoMulti(ctx, commands...)
	})
}

// New limits each user to maxConcurrent queries of kind, waiting up to
// wait for a slot.
func New(client valkey.Client, kind string, maxConcurrent int, wait time.Duration) *Limiter {
	return &Limiter{slots: NewSlots(client, 0), kind: kind, max: maxConcurrent, wait: wait}
}

// NewWithSlots is New over slots (shared with other limiters); maxConcurrent
// 0 is no per-user limit.
func NewWithSlots(slots *Slots, kind string, maxConcurrent int, wait time.Duration) *Limiter {
	return &Limiter{slots: slots, kind: kind, max: maxConcurrent, wait: wait}
}

// WithProjectLimit also caps each project at maxConcurrent queries of the
// limiter's kind (0: no project limit), for AcquireFor.
func (l *Limiter) WithProjectLimit(maxConcurrent int) *Limiter {
	l.projectMax = maxConcurrent
	return l
}

// Acquire takes a slot for userID, waiting up to the limiter's wait (or
// until ctx ends); release frees it.
func (l *Limiter) Acquire(ctx context.Context, userID uuid.UUID) (func(), error) {
	return l.acquire(ctx, []Bound{{UserKey(l.kind, userID), l.max}})
}

// AcquireFor is Acquire also counting the query against projectID's limit.
func (l *Limiter) AcquireFor(ctx context.Context, userID, projectID uuid.UUID) (func(), error) {
	return l.acquire(ctx, []Bound{{UserKey(l.kind, userID), l.max}, {ProjectKey(l.kind, projectID), l.projectMax}})
}

func (l *Limiter) acquire(ctx context.Context, bounds []Bound) (func(), error) {
	deadline := time.Now().UTC().Add(l.wait)
	for {
		slot, _, err := l.slots.TryAcquire(ctx, bounds)
		if err != nil {
			return nil, err
		}
		if slot != nil {
			return slot.Release, nil
		}
		if time.Now().UTC().After(deadline) {
			return nil, ErrTooManyQueries
		}
		select {
		case <-ctx.Done():
			return nil, ErrTooManyQueries
		case <-time.After(retryInterval):
		}
	}
}

// renew moves the slot's lease end forward until Release.
func (s *Slot) renew() {
	ticker := time.NewTicker(s.slots.lease / 3)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.renewOnce()
		}
	}
}

func (s *Slot) renewOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	end := float64(time.Now().UTC().Add(s.slots.lease).UnixMilli())
	commands := make(valkey.Commands, 0, 2*len(s.keys))
	for _, key := range s.keys {
		// XX: a member released meanwhile (or expired and dropped) stays out.
		commands = append(commands,
			s.slots.client.B().Zadd().Key(key).Xx().ScoreMember().ScoreMember(end, s.id).Build(),
			s.slots.client.B().Pexpire().Key(key).Milliseconds(2*s.slots.lease.Milliseconds()).Build())
	}
	s.slots.client.DoMulti(ctx, commands...)
}
