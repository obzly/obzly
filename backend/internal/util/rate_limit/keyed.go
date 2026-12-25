package rate_limit

import (
	"sync"
	"time"
)

const (
	maxWait = 24 * time.Hour
	// evictionTries bounds the search for a bucket that may go, and so its cost.
	evictionTries = 8
)

// KeyedLimiter is a token bucket per key in this process's memory, for keys strangers
// choose (a visitor's address): it never holds more than maxKeys buckets. A new key
// over that takes the place of the one unused the longest, which starts full again.
// A few that are less than half full are passed over for one that is fuller.
type KeyedLimiter[K comparable] struct {
	perSecond float64
	burst     float64
	maxKeys   int

	mu      sync.Mutex
	buckets map[K]*keyedBucket[K]
	// recent is a ring's fixed point: next is the last used, prev the oldest.
	recent keyedBucket[K]
}

type keyedBucket[K comparable] struct {
	key    K
	tokens float64
	last   time.Time
	// perSecond and burst are those of its last use.
	perSecond, burst float64
	prev, next       *keyedBucket[K]
}

func NewKeyedLimiter[K comparable](perSecond, burst, maxKeys int) *KeyedLimiter[K] {
	l := &KeyedLimiter[K]{
		perSecond: float64(perSecond), burst: float64(burst), maxKeys: maxKeys, buckets: map[K]*keyedBucket[K]{},
	}
	l.recent.prev, l.recent.next = &l.recent, &l.recent
	return l
}

// Allow takes one token from key's bucket.
func (l *KeyedLimiter[K]) Allow(key K) bool {
	return l.allowAt(key, time.Now())
}

func (l *KeyedLimiter[K]) allowAt(key K, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	bucket := l.use(key, now, l.perSecond, l.burst)
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

// TakeN takes n tokens from key's bucket, which has the given rates instead of the
// limiter's (as for Wait and Debit: don't use Allow on the same key). It refuses, and takes nothing, only
// when the bucket is empty. Otherwise the bucket may end up owing tokens, so an n over
// burst still passes once and the average rate holds.
func (l *KeyedLimiter[K]) TakeN(key K, n int, perSecond, burst float64) bool {
	return l.takeAt(key, n, perSecond, burst, time.Now(), false)
}

// Debit takes n tokens even from an empty bucket, for what was already let through.
func (l *KeyedLimiter[K]) Debit(key K, n int, perSecond, burst float64) {
	l.takeAt(key, n, perSecond, burst, time.Now(), true)
}

func (l *KeyedLimiter[K]) takeAt(key K, n int, perSecond, burst float64, now time.Time, always bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	bucket := l.use(key, now, perSecond, burst)
	if !always && bucket.tokens < min(1, burst) {
		return false
	}
	bucket.tokens -= float64(n)
	return true
}

// Wait is how long until TakeN passes again, 0 for now. It takes nothing and makes no
// bucket, but counts as a use of key's: who keeps trying isn't forgotten.
func (l *KeyedLimiter[K]) Wait(key K, perSecond, burst float64) time.Duration {
	return l.waitAt(key, perSecond, burst, time.Now())
}

func (l *KeyedLimiter[K]) waitAt(key K, perSecond, burst float64, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets[key] == nil {
		return 0
	}
	missing := min(1, burst) - l.use(key, now, perSecond, burst).tokens
	if missing <= 0 {
		return 0
	}
	// Bounded, since a very small rate would overflow a Duration.
	return max(1, time.Duration(min(missing/perSecond, maxWait.Seconds())*float64(time.Second)))
}

// use finds or makes key's bucket, refills it and marks it as the last used.
func (l *KeyedLimiter[K]) use(key K, now time.Time, perSecond, burst float64) *keyedBucket[K] {
	bucket := l.buckets[key]
	switch {
	case bucket != nil:
		bucket.unlink()
		if passed := now.Sub(bucket.last).Seconds(); passed > 0 {
			bucket.tokens = min(burst, bucket.tokens+passed*perSecond)
			bucket.last = now
		}
	case len(l.buckets) >= l.maxKeys:
		bucket = l.evict(now)
		*bucket = keyedBucket[K]{key: key, tokens: burst, last: now}
		l.buckets[key] = bucket
	default:
		bucket = &keyedBucket[K]{key: key, tokens: burst, last: now}
		l.buckets[key] = bucket
	}
	bucket.perSecond, bucket.burst = perSecond, burst
	l.pushFront(bucket)
	return bucket
}

// evict removes the oldest bucket that is at least half full, or just the oldest if there
// is none among the first evictionTries.
func (l *KeyedLimiter[K]) evict(now time.Time) *keyedBucket[K] {
	evicted := l.recent.prev
	for tried := 1; !evicted.halfFull(now); tried++ {
		if evicted = evicted.prev; tried == evictionTries || evicted == &l.recent {
			evicted = l.recent.prev
			break
		}
	}
	// Those passed over count as just used, or the next search would meet them again.
	for l.recent.prev != evicted {
		passed := l.recent.prev
		passed.unlink()
		l.pushFront(passed)
	}
	evicted.unlink()
	delete(l.buckets, evicted.key)
	return evicted
}

func (b *keyedBucket[K]) halfFull(now time.Time) bool {
	return b.tokens+now.Sub(b.last).Seconds()*b.perSecond >= b.burst/2
}

func (l *KeyedLimiter[K]) pushFront(bucket *keyedBucket[K]) {
	bucket.prev, bucket.next = &l.recent, l.recent.next
	bucket.next.prev, l.recent.next = bucket, bucket
}

func (b *keyedBucket[K]) unlink() {
	b.prev.next, b.next.prev = b.next, b.prev
}
