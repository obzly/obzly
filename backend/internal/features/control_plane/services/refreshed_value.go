package control_plane_services

import (
	"context"
	"sync"
	"time"

	"obzly/internal/util/logger"
	"obzly/internal/util/recovery"
)

const (
	// refreshedMaxStale: how long a value outlives the source it came from.
	refreshedMaxStale = 10 * time.Minute
	// refreshedLoadTimeout bounds one load, refreshedRetryAfter how soon a failed
	// one is tried again, whatever the traffic.
	refreshedLoadTimeout = 10 * time.Second
	refreshedRetryAfter  = 5 * time.Second
	// refreshedWait and refreshedMaxWaiting bound the requests held back for a first
	// load; the rest are told to retry.
	refreshedWait       = 3 * time.Second
	refreshedMaxWaiting = 64
)

// refreshedValue answers from memory and reloads in the background, one load at a
// time, so the number of requests never decides how often the source is asked.
type refreshedValue[T any] struct {
	name string
	ttl  time.Duration
	load func(ctx context.Context) (T, error)

	mu       sync.Mutex
	value    T
	loadedAt time.Time // zero until the first load succeeded
	failedAt time.Time // zero unless the last load failed
	loading  chan struct{}
	waiting  int
}

// get returns the value, and false when there is none young enough to use.
func (v *refreshedValue[T]) get(ctx context.Context) (T, bool) {
	now := time.Now()
	v.mu.Lock()
	defer v.mu.Unlock()
	age := now.Sub(v.loadedAt)
	if age < v.ttl {
		return v.value, true
	}
	if v.loading == nil && now.Sub(v.failedAt) >= refreshedRetryAfter {
		v.loading = make(chan struct{})
		go v.refresh(v.loading)
	}

	usable := age < refreshedMaxStale
	// A value nobody asked for in a while may be long out of date: worth a short
	// wait, unless the source is known to be down.
	upToDate := age < 2*v.ttl || !v.failedAt.IsZero()
	if v.loading == nil || (usable && upToDate) || v.waiting >= refreshedMaxWaiting {
		return v.value, usable
	}

	loading := v.loading
	v.waiting++
	v.mu.Unlock()
	timer := time.NewTimer(refreshedWait)
	select {
	case <-loading:
	case <-timer.C:
	case <-ctx.Done():
	}
	timer.Stop()
	v.mu.Lock()
	v.waiting--
	return v.value, time.Since(v.loadedAt) < refreshedMaxStale
}

func (v *refreshedValue[T]) refresh(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), refreshedLoadTimeout)
	defer cancel()
	var value T
	err := recovery.Error(logger.GetLogger(), v.name, func() (err error) {
		value, err = v.load(ctx)
		return err
	})

	v.mu.Lock()
	defer v.mu.Unlock()
	v.loading = nil
	close(done)
	if err != nil {
		if v.failedAt.IsZero() {
			logger.GetLogger().Warn("could not refresh "+v.name, "error", err)
		}
		v.failedAt = time.Now()
		return
	}
	if !v.failedAt.IsZero() {
		logger.GetLogger().Info("refreshed " + v.name + " again")
	}
	v.value, v.loadedAt, v.failedAt = value, time.Now(), time.Time{}
}
