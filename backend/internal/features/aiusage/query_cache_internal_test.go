package aiusage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_QueryCache_ConcurrentCallersOfOneKey_ComputeOnce(t *testing.T) {
	cache := newQueryCache(time.Minute, 8)
	var computed atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			value, err := cache.do(context.Background(), "k", func() (any, error) {
				computed.Add(1)
				time.Sleep(200 * time.Millisecond)
				return 42, nil
			})
			assert.NoError(t, err)
			assert.Equal(t, 42, value)
		})
	}
	wg.Wait()
	assert.Equal(t, int64(1), computed.Load())
}

func Test_QueryCache_KeepsAnswersForTheTTL_NotFailures(t *testing.T) {
	cache := newQueryCache(50*time.Millisecond, 8)
	calls := 0
	compute := func() (any, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("executor gone")
		}
		return calls, nil
	}
	_, err := cache.do(context.Background(), "k", compute)
	require.Error(t, err)
	value, err := cache.do(context.Background(), "k", compute)
	require.NoError(t, err)
	assert.Equal(t, 2, value, "a failure isn't kept")
	value, _ = cache.do(context.Background(), "k", compute)
	assert.Equal(t, 2, value, "kept")
	time.Sleep(60 * time.Millisecond)
	value, _ = cache.do(context.Background(), "k", compute)
	assert.Equal(t, 3, value, "expired")
}

func Test_QueryCache_AtItsSize_DropsTheOldest(t *testing.T) {
	cache := newQueryCache(time.Minute, 2)
	for _, key := range []string{"a", "b", "c"} {
		_, _ = cache.do(context.Background(), key, func() (any, error) { return key, nil })
		time.Sleep(time.Millisecond)
	}
	assert.Len(t, cache.entries, 2)
	assert.NotContains(t, cache.entries, "a")
}
