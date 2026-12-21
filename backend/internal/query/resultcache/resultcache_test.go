package resultcache_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/query/resultcache"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Requests for one key at once (as replicas loading one dashboard) compute
// it once; the others get that result.
func Test_Do_ConcurrentRequestsForOneKey_ComputeOnce(t *testing.T) {
	results := resultcache.New(cache.GetCache())
	key := resultcache.Key("test", uuid.New(), "SELECT 1")
	var computed atomic.Int64
	var wg sync.WaitGroup
	answers := make([]string, 10)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := results.Do(context.Background(), key, time.Minute, func(context.Context) ([]byte, error) {
				computed.Add(1)
				time.Sleep(300 * time.Millisecond)
				return []byte("42"), nil
			})
			require.NoError(t, err)
			answers[i] = string(value)
		}()
	}
	wg.Wait()

	require.Equal(t, int64(1), computed.Load())
	for _, answer := range answers {
		require.Equal(t, "42", answer)
	}
	require.Equal(t, int64(9), results.Shared.Load())
}

// A failed query is not kept: the next request runs it again.
func Test_Do_ComputeFails_IsNotKept(t *testing.T) {
	results := resultcache.New(cache.GetCache())
	key := resultcache.Key("test", uuid.New(), "SELECT 1")
	_, err := results.Do(context.Background(), key, time.Minute, func(context.Context) ([]byte, error) {
		return nil, errors.New("out of memory")
	})
	require.Error(t, err)

	value, err := results.Do(context.Background(), key, time.Minute, func(context.Context) ([]byte, error) {
		return []byte("ok"), nil
	})
	require.NoError(t, err)
	require.Equal(t, "ok", string(value))
	require.Equal(t, int64(2), results.Computed.Load())
}

func Test_DoJSON_SecondRequest_ReadsTheKeptResult(t *testing.T) {
	results := resultcache.New(cache.GetCache())
	key := resultcache.Key("test", uuid.New(), "q")
	compute := func(context.Context) ([]int, error) { return []int{1, 2, 3}, nil }
	first, err := resultcache.DoJSON(context.Background(), results, key, time.Minute, compute)
	require.NoError(t, err)
	second, err := resultcache.DoJSON(context.Background(), results, key, time.Minute, compute)
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.Equal(t, int64(1), results.Computed.Load())
	require.Equal(t, int64(1), results.Shared.Load())
}

func Test_Align_RequestsWithinOneStep_AskForOneWindow(t *testing.T) {
	step := resultcache.Step(24 * time.Hour)
	require.Equal(t, 5*time.Minute, step)
	require.Equal(t, time.Minute, resultcache.Step(time.Hour))
	now := time.Date(2026, 12, 21, 10, 7, 13, 0, time.UTC)
	from1, to1 := resultcache.Align(now.Add(-24*time.Hour), now, step)
	later := now.Add(2 * time.Minute)
	from2, to2 := resultcache.Align(later.Add(-24*time.Hour), later, step)
	require.Equal(t, from1, from2)
	require.Equal(t, to1, to2)
	require.Equal(t, time.Date(2026, 12, 21, 10, 10, 0, 0, time.UTC), to1)
	require.Equal(t, time.Date(2026, 12, 20, 10, 5, 0, 0, time.UTC), from1)
}
