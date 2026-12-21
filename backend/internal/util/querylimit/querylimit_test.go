package querylimit_test

import (
	"context"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_Acquire_AllSlotsTaken_WaitsForOneThenRefuses(t *testing.T) {
	limiter := querylimit.New(cache.GetCache(), "test", 2, 500*time.Millisecond)
	userID := uuid.New()
	ctx := context.Background()

	first, err := limiter.Acquire(ctx, userID)
	require.NoError(t, err)
	second, err := limiter.Acquire(ctx, userID)
	require.NoError(t, err)

	started := time.Now().UTC()
	_, err = limiter.Acquire(ctx, userID)
	require.ErrorIs(t, err, querylimit.ErrTooManyQueries)
	require.GreaterOrEqual(t, time.Since(started), 500*time.Millisecond, "waited for a slot first")

	go func() {
		time.Sleep(200 * time.Millisecond)
		first()
	}()
	third, err := limiter.Acquire(ctx, userID)
	require.NoError(t, err, "a slot freed during the wait is taken")

	other, err := limiter.Acquire(ctx, uuid.New())
	require.NoError(t, err, "slots are per user")
	for _, release := range []func(){second, third, other} {
		release()
	}
}

// A replica that died mid-query never releases its slot: the slot's lease
// runs out and it stops counting (an INCR counter stayed raised for 30 min).
func Test_Acquire_WhenAHolderDiedWithoutReleasing_ItsSlotExpires(t *testing.T) {
	client := cache.GetCache()
	ctx := context.Background()
	userID := uuid.New()
	key := querylimit.UserKey("test", userID)
	t.Cleanup(func() { client.Do(ctx, client.B().Del().Key(key).Build()) })
	expired := float64(time.Now().UTC().Add(-time.Second).UnixMilli())
	require.NoError(t, client.Do(ctx, client.B().Zadd().Key(key).ScoreMember().
		ScoreMember(expired, "crashed-1").ScoreMember(expired, "crashed-2").Build()).Error())
	limiter := querylimit.New(client, "test", 2, 0)

	first, err := limiter.Acquire(ctx, userID)
	require.NoError(t, err)
	second, err := limiter.Acquire(ctx, userID)
	require.NoError(t, err, "the dead replica's slots no longer count")
	_, err = limiter.Acquire(ctx, userID)
	require.ErrorIs(t, err, querylimit.ErrTooManyQueries)
	first()
	second()

	count, err := querylimit.NewSlots(client, 0).Count(ctx, key)
	require.NoError(t, err)
	require.Zero(t, count, "released slots leave the set")
}

// A query running longer than the lease keeps its slot: its holder renews it.
func Test_TryAcquire_HeldPastItsLease_IsRenewed(t *testing.T) {
	client := cache.GetCache()
	ctx := context.Background()
	slots := querylimit.NewSlots(client, 300*time.Millisecond)
	key := querylimit.UserKey("test", uuid.New())
	t.Cleanup(func() { client.Do(ctx, client.B().Del().Key(key).Build()) })
	bounds := []querylimit.Bound{{Key: key, Max: 1}}

	slot, _, err := slots.TryAcquire(ctx, bounds)
	require.NoError(t, err)
	require.NotNil(t, slot)
	time.Sleep(time.Second)

	other, full, err := slots.TryAcquire(ctx, bounds)
	require.NoError(t, err)
	require.Nil(t, other, "still held after three leases")
	require.Equal(t, 0, full)

	slot.Release()
	other, _, err = slots.TryAcquire(ctx, bounds)
	require.NoError(t, err)
	require.NotNil(t, other)
	other.Release()
}

func Test_AcquireFor_ProjectAtItsLimit_RefusesOtherUsers(t *testing.T) {
	client := cache.GetCache()
	ctx := context.Background()
	projectID := uuid.New()
	limiter := querylimit.New(client, "test", 3, 0).WithProjectLimit(2)
	t.Cleanup(func() {
		client.Do(ctx, client.B().Del().Key(querylimit.ProjectKey("test", projectID)).Build())
	})

	first, err := limiter.AcquireFor(ctx, uuid.New(), projectID)
	require.NoError(t, err)
	second, err := limiter.AcquireFor(ctx, uuid.New(), projectID)
	require.NoError(t, err)
	thirdUser := uuid.New()
	_, err = limiter.AcquireFor(ctx, thirdUser, projectID)
	require.ErrorIs(t, err, querylimit.ErrTooManyQueries, "the project is full whoever asks")

	count, err := querylimit.NewSlots(client, 0).Count(ctx, querylimit.UserKey("test", thirdUser))
	require.NoError(t, err)
	require.Zero(t, count, "a refusal takes no slot of the user's either")

	other, err := limiter.AcquireFor(ctx, thirdUser, uuid.New())
	require.NoError(t, err, "other projects are not affected")
	for _, release := range []func(){first, second, other} {
		release()
	}
}
