package metrics_promapi

import (
	"context"
	"time"
)

// replicaLimit is a counting semaphore for one replica's Prometheus API
// calls; slots are taken in no particular order.
type replicaLimit struct {
	slots chan struct{}
}

func newReplicaLimit(size int) *replicaLimit {
	return &replicaLimit{make(chan struct{}, max(size, 1))}
}

// acquire waits up to wait (or until ctx ends) for a slot.
func (l *replicaLimit) acquire(ctx context.Context, wait time.Duration) (func(), error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case l.slots <- struct{}{}:
		return func() { <-l.slots }, nil
	case <-timer.C:
		return nil, errTooManyQueries
	case <-ctx.Done():
		return nil, errTooManyQueries
	}
}
