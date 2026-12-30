package leaderlock_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/telemetry"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/recovery"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func uniqueName(t *testing.T) string {
	t.Helper()
	return "test-" + t.Name() + "-" + time.Now().Format("150405.000000000")
}

func Test_TryAcquire_SecondOwnerCannotAcquireWhileHeld(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	lockA := leaderlock.New(client, name, 5*time.Second)
	lockB := leaderlock.New(client, name, 5*time.Second)

	acquiredA, err := lockA.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquiredA, "first owner should acquire the free lock")

	acquiredB, err := lockB.TryAcquire(context.Background())
	require.NoError(t, err)
	require.False(t, acquiredB, "second owner must not acquire a lock already held by another owner")

	require.NoError(t, lockA.Release(context.Background()))

	acquiredB, err = lockB.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquiredB, "lock should be acquirable once the holder releases it")
}

func Test_TryAcquire_SameOwnerRenewsItsOwnLock(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	lock := leaderlock.New(client, name, 2*time.Second)

	for i := 0; i < 3; i++ {
		acquired, err := lock.TryAcquire(context.Background())
		require.NoError(t, err)
		require.True(t, acquired, "the same owner must keep renewing its own lock on every call")
	}
}

func Test_TryAcquire_ExpiresAndIsPickedUpByAnotherOwner(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	lockA := leaderlock.New(client, name, 200*time.Millisecond)
	lockB := leaderlock.New(client, name, 200*time.Millisecond)

	acquiredA, err := lockA.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquiredA)

	// Simulate lockA's process dying without releasing - no more renewals.
	time.Sleep(400 * time.Millisecond)

	acquiredB, err := lockB.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquiredB, "an expired lease (holder never renewed) must become acquirable by another owner")
}

func Test_Release_DoesNotDeleteALockTakenOverByAnotherOwner(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	lockA := leaderlock.New(client, name, 100*time.Millisecond)
	lockB := leaderlock.New(client, name, 5*time.Second)

	acquiredA, err := lockA.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquiredA)

	time.Sleep(200 * time.Millisecond) // let lockA's lease expire without renewing

	acquiredB, err := lockB.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquiredB, "lockB should have taken over the expired lease")

	// lockA's stale Release must be a no-op, not delete lockB's live lock.
	require.NoError(t, lockA.Release(context.Background()))

	stillHeldByB, err := lockB.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, stillHeldByB, "lockB's lock must survive lockA's stale release call")
}

func Test_RunExclusive_OnlyOneOfManyConcurrentCallersRuns(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	var runCount int64
	const callers = 10

	results := make(chan bool, callers)
	for i := 0; i < callers; i++ {
		go func() {
			ran, err := leaderlock.RunExclusive(context.Background(), client, name, 5*time.Second,
				func(ctx context.Context) error {
					atomic.AddInt64(&runCount, 1)
					time.Sleep(50 * time.Millisecond) // widen the contention window
					return nil
				})
			require.NoError(t, err)
			results <- ran
		}()
	}

	ranCount := 0
	for i := 0; i < callers; i++ {
		if <-results {
			ranCount++
		}
	}

	require.Equal(t, 1, ranCount, "exactly one of the concurrent callers should have won the lock and run fn")
	require.Equal(t, int64(1), atomic.LoadInt64(&runCount))
}

func Test_RunExclusiveBlocking_SecondCallerWaitsThenRunsAfterFirstReleases(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	go func() {
		_ = leaderlock.RunExclusiveBlocking(
			context.Background(),
			client,
			name,
			5*time.Second,
			5*time.Second,
			20*time.Millisecond,
			func(ctx context.Context) error {
				close(firstStarted)
				<-releaseFirst
				return nil
			},
		)
	}()

	<-firstStarted

	secondRan := make(chan bool, 1)
	go func() {
		var ran bool
		err := leaderlock.RunExclusiveBlocking(
			context.Background(),
			client,
			name,
			5*time.Second,
			5*time.Second,
			20*time.Millisecond,
			func(ctx context.Context) error {
				ran = true
				return nil
			},
		)
		require.NoError(t, err)
		secondRan <- ran
	}()

	select {
	case <-secondRan:
		t.Fatal("second caller must not run fn while the first still holds the lock")
	case <-time.After(150 * time.Millisecond):
		// expected: second caller is still blocked/polling
	}

	close(releaseFirst)

	select {
	case ran := <-secondRan:
		require.True(t, ran, "second caller should run fn once the first releases the lock")
	case <-time.After(5 * time.Second):
		t.Fatal("second caller never acquired the lock after it was released")
	}
}

// Regression: the lock wasn't renewed, so a second pod ran the migrations
// beside one that took longer than the ttl.
func Test_RunExclusiveBlocking_WhenFnOutlastsTheTTL_KeepsTheLock(t *testing.T) {
	client, name, ttl := cache.GetCache(), uniqueName(t), 600*time.Millisecond
	started, finished := make(chan struct{}), make(chan error, 1)
	var running atomic.Bool
	go func() {
		finished <- leaderlock.RunExclusiveBlocking(context.Background(), client, name, ttl, time.Second, ttl/30,
			func(context.Context) error {
				running.Store(true)
				close(started)
				time.Sleep(3 * ttl)
				running.Store(false)
				return nil
			})
	}()
	<-started

	err := leaderlock.RunExclusiveBlocking(context.Background(), client, name, ttl, 20*ttl, ttl/30,
		func(context.Context) error {
			require.False(t, running.Load(), "the first still runs")
			return nil
		})

	require.NoError(t, err)
	require.NoError(t, <-finished)
}

// Regression: after an outage of Valkey the lock wasn't renewed any more,
// though fn still ran.
func Test_RunExclusiveBlocking_WhenTheLockWasLostForAWhile_TakesItAgain(t *testing.T) {
	ctx, client, name, ttl := context.Background(), cache.GetCache(), uniqueName(t), 300*time.Millisecond
	key := leaderlock.Key(name)
	held := func() string {
		owner, _ := client.Do(ctx, client.B().Get().Key(key).Build()).ToString()
		return owner
	}

	err := leaderlock.RunExclusiveBlocking(ctx, client, name, ttl, time.Second, ttl/30, func(context.Context) error {
		owner := held()
		require.NoError(t, client.Do(ctx, client.B().Set().Key(key).Value("another").Px(ttl).Build()).Error())
		require.Eventually(t, func() bool { return held() == owner }, 10*ttl, ttl/10)
		return nil
	})

	require.NoError(t, err)
	require.Empty(t, held())
}

func Test_RunExclusiveBlocking_TimesOutIfLockNeverFrees(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	holder := leaderlock.New(client, name, 5*time.Second)
	acquired, err := holder.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquired)
	// Deliberately never released within the test.

	err = leaderlock.RunExclusiveBlocking(
		context.Background(),
		client,
		name,
		5*time.Second,
		150*time.Millisecond,
		20*time.Millisecond,
		func(ctx context.Context) error {
			t.Fatal("fn must not run when the lock is never released within maxWait")
			return nil
		},
	)
	require.Error(t, err)
}

func Test_RunUnlocked_RecordsEachPassByResult(t *testing.T) {
	name := uniqueName(t)
	failure := errors.New("pass failed")

	err := leaderlock.RunUnlocked(context.Background(), name, func(context.Context) error { return failure })
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, telemetry.ResultError)))
	require.Equal(t, 0.0, testutil.ToFloat64(telemetry.LeaderTaskLastSuccess.WithLabelValues(name)))

	require.NoError(t, leaderlock.RunUnlocked(context.Background(), name, func(context.Context) error { return nil }))
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, telemetry.ResultOK)))
	require.Greater(t, testutil.ToFloat64(telemetry.LeaderTaskLastSuccess.WithLabelValues(name)), 0.0)
}

func Test_RunExclusive_RecordsEachPassByResult(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	runs := func(result string) float64 {
		return testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, result))
	}

	var heldDuringRun float64
	ran, err := leaderlock.RunExclusive(context.Background(), client, name, 5*time.Second,
		func(context.Context) error {
			heldDuringRun = testutil.ToFloat64(telemetry.LeaderLockHeld.WithLabelValues(name))
			return nil
		})
	require.NoError(t, err)
	require.True(t, ran)
	require.Equal(t, 1.0, heldDuringRun, "leader_lock_held is 1 while the pass runs")
	require.Equal(t, 0.0, testutil.ToFloat64(telemetry.LeaderLockHeld.WithLabelValues(name)))
	require.Equal(t, 1.0, runs(telemetry.ResultOK))
	require.Greater(t, testutil.ToFloat64(telemetry.LeaderTaskLastSuccess.WithLabelValues(name)), 0.0)

	_, err = leaderlock.RunExclusive(context.Background(), client, name, 5*time.Second,
		func(context.Context) error { return errors.New("pass failed") })
	require.Error(t, err)
	require.Equal(t, 1.0, runs(telemetry.ResultError))

	other := leaderlock.New(client, name, 5*time.Second)
	acquired, err := other.TryAcquire(context.Background())
	require.NoError(t, err)
	require.True(t, acquired)
	defer func() { _ = other.Release(context.Background()) }()

	ran, err = leaderlock.RunExclusive(context.Background(), client, name, 5*time.Second,
		func(context.Context) error { return nil })
	require.NoError(t, err)
	require.False(t, ran)
	require.Equal(t, 1.0, runs(telemetry.ResultSkipped))
}

func Test_RunExclusive_PassLongerThanTTL_KeepsTheLockAndASecondRunnerSkips(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	const ttl = 300 * time.Millisecond

	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := leaderlock.RunExclusive(context.Background(), client, name, ttl, func(ctx context.Context) error {
			close(started)
			select {
			case <-time.After(4 * ttl):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		result <- err
	}()
	<-started

	deadline := time.Now().Add(3 * ttl)
	for time.Now().Before(deadline) {
		ran, err := leaderlock.RunExclusive(context.Background(), client, name, ttl,
			func(context.Context) error { return nil })
		require.NoError(t, err)
		require.False(t, ran, "the lock must stay held past its TTL while the first pass runs")
		time.Sleep(ttl / 4)
	}
	require.NoError(t, <-result, "the first pass is not cancelled while it keeps the lock")
}

// The holder keeps the lock between its passes, also from a RunExclusive caller
// of the same name, until it releases it.
func Test_RunHolding_BetweenPasses_KeepsTheLockUntilReleased(t *testing.T) {
	client, ctx := cache.GetCache(), context.Background()
	name := uniqueName(t)
	holder, other := leaderlock.New(client, name, 5*time.Second), leaderlock.New(client, name, 5*time.Second)
	passes := 0
	pass := func(context.Context) error { passes++; return nil }
	failing := errors.New("failed")

	for range 2 {
		ran, err := holder.RunHolding(ctx, pass)
		require.NoError(t, err)
		require.True(t, ran)
	}
	ran, err := holder.RunHolding(ctx, func(context.Context) error { return failing })
	require.ErrorIs(t, err, failing)
	require.True(t, ran)
	ran, err = other.RunHolding(ctx, pass)
	require.NoError(t, err)
	require.False(t, ran)
	ran, err = leaderlock.RunExclusive(ctx, client, name, 5*time.Second, pass)
	require.NoError(t, err)
	require.False(t, ran)
	require.Equal(t, 2, passes)

	require.NoError(t, holder.Release(ctx))
	ran, err = other.RunHolding(ctx, pass)
	require.NoError(t, err)
	require.True(t, ran)
	require.NoError(t, other.Release(ctx))
}

func Test_RunExclusive_LockTakenOver_CancelsThePass(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	const ttl = 300 * time.Millisecond

	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := leaderlock.RunExclusive(context.Background(), client, name, ttl, func(ctx context.Context) error {
			close(started)
			select {
			case <-time.After(10 * time.Second):
				return errors.New("never cancelled")
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		result <- err
	}()
	<-started

	// Another owner takes the key over, as if the lease had expired.
	key := "obzly:leaderlock:" + name
	require.NoError(t, client.Do(context.Background(),
		client.B().Set().Key(key).Value("someone-else").Px(5*time.Second).Build()).Error())
	defer func() { _ = client.Do(context.Background(), client.B().Del().Key(key).Build()).Error() }()

	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("a pass that lost its lock must be cancelled")
	}
}

func Test_RunAtMostEvery_ManyReplicasTickingWithinOneInterval_RunOnce(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	var runCount int64
	pass := func(context.Context) error {
		atomic.AddInt64(&runCount, 1)
		time.Sleep(20 * time.Millisecond)
		return nil
	}

	const replicas = 10
	results := make(chan bool, replicas)
	for range replicas {
		go func() {
			ran, err := leaderlock.RunAtMostEvery(context.Background(), client, name, time.Minute, 5*time.Second, pass)
			require.NoError(t, err)
			results <- ran
		}()
	}
	ranCount := 0
	for range replicas {
		if <-results {
			ranCount++
		}
	}
	// The same replicas ticking again, after the first pass released its lock.
	for range replicas {
		ran, err := leaderlock.RunAtMostEvery(context.Background(), client, name, time.Minute, 5*time.Second, pass)
		require.NoError(t, err)
		require.False(t, ran, "a later tick within the interval must skip")
	}

	require.Equal(t, 1, ranCount)
	require.Equal(t, int64(1), atomic.LoadInt64(&runCount))
	require.Equal(t, float64(1), testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, telemetry.ResultOK)))
	require.Equal(t, float64(2*replicas-1),
		testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, telemetry.ResultSkipped)))
}

func Test_RunAtMostEvery_OnceTheIntervalPassed_RunsAgain(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	const interval = 400 * time.Millisecond
	pass := func(context.Context) error { return nil }

	ran, err := leaderlock.RunAtMostEvery(context.Background(), client, name, interval, 5*time.Second, pass)
	require.NoError(t, err)
	require.True(t, ran)
	ran, err = leaderlock.RunAtMostEvery(context.Background(), client, name, interval, 5*time.Second, pass)
	require.NoError(t, err)
	require.False(t, ran)

	time.Sleep(interval)

	ran, err = leaderlock.RunAtMostEvery(context.Background(), client, name, interval, 5*time.Second, pass)
	require.NoError(t, err)
	require.True(t, ran, "a tick one interval after the last run must run")
}

func Test_RunAtMostEvery_FailedPass_KeepsItsIntervalAndCountsAsError(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)

	ran, err := leaderlock.RunAtMostEvery(context.Background(), client, name, time.Minute, 5*time.Second,
		func(context.Context) error { return errors.New("pass failed") })
	require.Error(t, err)
	require.True(t, ran)
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, telemetry.ResultError)))

	ran, err = leaderlock.RunAtMostEvery(context.Background(), client, name, time.Minute, 5*time.Second,
		func(context.Context) error { return nil })
	require.NoError(t, err)
	require.False(t, ran, "a failed pass is retried next interval, not by every other replica now")
}

// Outside a request nothing else stops a panic, and it ends the whole process.
func Test_RunAtMostEvery_WhenThePassPanics_ReturnsAnErrorAndReleasesTheLock(t *testing.T) {
	name := uniqueName(t)
	var none []float64

	ran, err := leaderlock.RunAtMostEvery(context.Background(), cache.GetCache(), name, time.Hour, time.Minute,
		func(context.Context) error { return fmt.Errorf("median %v", none[len(none)-1]) })

	require.True(t, ran)
	require.ErrorIs(t, err, recovery.ErrPanicked)
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.LeaderTaskRuns.WithLabelValues(name, telemetry.ResultError)))
	ran, err = leaderlock.RunExclusive(context.Background(), cache.GetCache(), name, time.Minute,
		func(context.Context) error { return nil })
	require.NoError(t, err)
	require.True(t, ran)
}

func Test_RunAtMostEvery_PassLongerThanTheInterval_OthersSkipUntilItEnds(t *testing.T) {
	client := cache.GetCache()
	name := uniqueName(t)
	const interval = 200 * time.Millisecond

	started := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = leaderlock.RunAtMostEvery(context.Background(), client, name, interval, 5*time.Second,
			func(context.Context) error {
				close(started)
				<-finish
				return nil
			})
	}()
	<-started

	time.Sleep(2 * interval)
	ran, err := leaderlock.RunAtMostEvery(context.Background(), client, name, interval, 5*time.Second,
		func(context.Context) error { return nil })
	require.NoError(t, err)
	require.False(t, ran, "passes never overlap, even past the interval")

	close(finish)
	<-done
	ran, err = leaderlock.RunAtMostEvery(context.Background(), client, name, interval, 5*time.Second,
		func(context.Context) error { return nil })
	require.NoError(t, err)
	require.True(t, ran, "the interval passed during the long pass, so the next tick runs")
}
