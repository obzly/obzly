package rate_limit

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func Test_KeyedLimiter_BurstThenRefillsPerKey(t *testing.T) {
	limiter := NewKeyedLimiter[string](10, 3, 100)
	now := time.Now()

	for range 3 {
		assert.True(t, limiter.allowAt("a", now))
	}
	assert.False(t, limiter.allowAt("a", now), "burst used up")
	assert.True(t, limiter.allowAt("b", now), "another key has its own bucket")
	assert.True(t, limiter.allowAt("a", now.Add(100*time.Millisecond)), "one token back after 1/10 s")
	assert.False(t, limiter.allowAt("a", now.Add(100*time.Millisecond)))
	assert.True(t, limiter.allowAt("a", now.Add(time.Hour)))
	assert.LessOrEqual(t, limiter.buckets["a"].tokens, 3.0, "never more than the burst")
}

func Test_KeyedLimiter_NeverHoldsMoreThanMaxKeys_DroppingTheOldest(t *testing.T) {
	limiter := NewKeyedLimiter[int](1, 1, 100)
	now := time.Now()
	assert.True(t, limiter.allowAt(-1, now))

	for i := range 10_000 {
		limiter.allowAt(i, now)
		assert.False(t, limiter.allowAt(-1, now), "a key in use keeps its bucket")
		if len(limiter.buckets) > 100 {
			t.Fatalf("%d buckets", len(limiter.buckets))
		}
	}

	assert.True(t, limiter.allowAt(0, now), "dropped long ago, so it starts full")
	assert.False(t, limiter.allowAt(9_999, now), "still held")
	ring := 0
	for bucket := limiter.recent.next; bucket != &limiter.recent; bucket = bucket.next {
		ring++
	}
	assert.Equal(t, len(limiter.buckets), ring)
}

func Benchmark_KeyedLimiter_EveryKeyNew(b *testing.B) {
	limiter := NewKeyedLimiter[int](20, 60, 50_000)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		limiter.Allow(i)
	}
}

// A share of a daily limit comes back over the day, far slower than one a second.
func Test_KeyedLimiter_TakeN_MayOweButKeepsTheAverage(t *testing.T) {
	limiter := NewKeyedLimiter[string](0, 0, 100)
	const perSecond, burst = 0.01, 100
	now := time.Now()
	take := func(n int, at time.Time) bool { return limiter.takeAt("a", n, perSecond, burst, at, false) }

	assert.Zero(t, limiter.waitAt("a", perSecond, burst, now))
	assert.Empty(t, limiter.buckets, "asking keeps nothing")
	assert.True(t, take(80, now))
	assert.True(t, take(50, now), "20 left, so it passes and owes 30")
	assert.False(t, take(1, now))
	assert.Equal(t, 3100*time.Second, limiter.waitAt("a", perSecond, burst, now).Round(time.Second))
	assert.False(t, take(1, now.Add(3090*time.Second)), "refused ones aren't charged")
	assert.Zero(t, limiter.waitAt("a", perSecond, burst, now.Add(3101*time.Second)))
	assert.True(t, take(1, now.Add(3101*time.Second)))
}

func Test_KeyedLimiter_Debit_ChargesAnEmptyBucketToo(t *testing.T) {
	limiter := NewKeyedLimiter[string](0, 0, 100)
	for range 3 {
		limiter.Debit("a", 50, 0.5, 60)
	}

	assert.False(t, limiter.TakeN("a", 1, 0.5, 60))
	assert.InDelta(t, 182, limiter.Wait("a", 0.5, 60).Seconds(), 1, "90 owed and one more, at 2 s each")
	assert.Equal(t, maxWait, limiter.Wait("a", 0, 60), "a rate of nothing doesn't overflow")
}

func Test_KeyedLimiter_WhoOwes_IsNotForgottenForOthers(t *testing.T) {
	const keys, perSecond, burst = 1000, 0.01, 100
	for name, asksAgain := range map[string]bool{"keeps trying": true, "stays silent": false} {
		t.Run(name, func(t *testing.T) {
			limiter := NewKeyedLimiter[int](0, 0, keys)
			now := time.Now()
			limiter.takeAt(-1, 2*burst, perSecond, burst, now, true)
			for i := range 4 * keys {
				limiter.takeAt(i, 1, perSecond, burst, now, true)
				if asksAgain {
					assert.Positive(t, limiter.waitAt(-1, perSecond, burst, now), i)
				}
			}
			assert.Positive(t, limiter.waitAt(-1, perSecond, burst, now))
			assert.Len(t, limiter.buckets, keys)
		})
	}
}

// Without half full buckets among the oldest, asking again is what keeps one.
func Test_KeyedLimiter_WhoKeepsTrying_IsHeldBackAmongManyWhoOwe(t *testing.T) {
	limiter := NewKeyedLimiter[int](0, 0, 100)
	now := time.Now()
	for i := range 1000 {
		limiter.takeAt(i, 100, 0.01, 100, now, true)
		if i > 0 {
			assert.Positive(t, limiter.waitAt(0, 0.01, 100, now), i)
		}
	}
	assert.Len(t, limiter.buckets, 100)
	assert.Zero(t, limiter.waitAt(0, 0.01, 100, now.Add(3*time.Hour)), "until it has waited")
}

func Benchmark_KeyedLimiter_EveryKeyNewAndOwing(b *testing.B) {
	limiter := NewKeyedLimiter[int](0, 0, 50_000)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		limiter.Debit(i, 100, 0.01, 100)
	}
}
