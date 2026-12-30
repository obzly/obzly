package control_plane_services

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// age makes the value (and a remembered failure) look d older.
func (v *refreshedValue[T]) age(d time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loadedAt = v.loadedAt.Add(-d)
	if !v.failedAt.IsZero() {
		v.failedAt = v.failedAt.Add(-d)
	}
}

func (v *refreshedValue[T]) idle() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.loading == nil
}

func Test_RefreshedValue_ManyFirstRequests_OneLoad(t *testing.T) {
	var loads atomic.Int64
	value := &refreshedValue[int]{name: "test", ttl: time.Minute, load: func(context.Context) (int, error) {
		time.Sleep(50 * time.Millisecond)
		return int(loads.Add(1)), nil
	}}

	var wg sync.WaitGroup
	for range refreshedMaxWaiting {
		wg.Go(func() {
			got, ok := value.get(t.Context())
			assert.True(t, ok)
			assert.Equal(t, 1, got)
		})
	}
	wg.Wait()
	assert.EqualValues(t, 1, loads.Load())
	assert.Zero(t, value.waiting)
}

func Test_RefreshedValue_WhenALoadPanics_ItCountsAsFailed(t *testing.T) {
	value := &refreshedValue[int]{name: "test", ttl: time.Minute, load: func(context.Context) (int, error) {
		var none []int
		return none[len(none)-1], nil
	}}

	_, ok := value.get(t.Context())

	assert.False(t, ok)
	assert.True(t, value.idle())
	assert.False(t, value.failedAt.IsZero())
}

func Test_RefreshedValue_RequestsHeldBackAreBounded(t *testing.T) {
	release := make(chan struct{})
	value := &refreshedValue[int]{name: "test", ttl: time.Minute, load: func(context.Context) (int, error) {
		<-release
		return 1, nil
	}}
	var wg sync.WaitGroup
	for range refreshedMaxWaiting {
		wg.Go(func() { value.get(t.Context()) })
	}
	assert.Eventually(t, func() bool {
		value.mu.Lock()
		defer value.mu.Unlock()
		return value.waiting == refreshedMaxWaiting
	}, time.Second, time.Millisecond)

	started := time.Now()
	_, ok := value.get(t.Context())

	assert.False(t, ok)
	assert.Less(t, time.Since(started), time.Second, "one more isn't held")
	close(release)
	wg.Wait()
}

func Test_RefreshedValue_SourceDown_KeepsTheLastValueTenMinutesAndRetriesRarely(t *testing.T) {
	var loads atomic.Int64
	down := atomic.Bool{}
	value := &refreshedValue[string]{name: "test", ttl: 30 * time.Second, load: func(context.Context) (string, error) {
		loads.Add(1)
		if down.Load() {
			return "", errors.New("unreachable")
		}
		return "list", nil
	}}
	_, ok := value.get(t.Context())
	assert.True(t, ok)
	down.Store(true)

	value.age(40 * time.Second)
	got, ok := value.get(t.Context())
	assert.True(t, ok, "served while it refreshes in the background")
	assert.Equal(t, "list", got)
	assert.Eventually(t, value.idle, time.Second, time.Millisecond)
	for range 1000 {
		got, ok = value.get(t.Context())
		assert.True(t, ok)
		assert.Equal(t, "list", got)
	}
	assert.EqualValues(t, 2, loads.Load(), "a failed load isn't repeated by the next request")

	value.age(refreshedMaxStale)
	_, ok = value.get(t.Context())
	assert.False(t, ok, "too old to trust")
	assert.Eventually(t, value.idle, time.Second, time.Millisecond)

	down.Store(false)
	value.age(refreshedRetryAfter)
	_, ok = value.get(t.Context())
	assert.True(t, ok, "back as soon as the source is")
}

// A quiet Site's first visitor after a while shouldn't be judged by an old list.
func Test_RefreshedValue_LongUnused_WaitsForTheNewValue(t *testing.T) {
	var loads atomic.Int64
	value := &refreshedValue[int64]{name: "test", ttl: 30 * time.Second, load: func(context.Context) (int64, error) {
		return loads.Add(1), nil
	}}
	value.get(t.Context())
	value.age(5 * time.Minute)

	got, ok := value.get(t.Context())

	assert.True(t, ok)
	assert.EqualValues(t, 2, got)
}
