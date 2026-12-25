package rum_receiving

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/broker"
)

const (
	// pressureLimit: from half full on, the logs queue is left to the logs.
	pressureLimit   = 0.5
	pressureEvery   = time.Second
	pressureTimeout = time.Second
)

// pressure tells whether the logs queue is too full for visitor data, asking
// it at most once a second.
type pressure struct {
	// fill is how full the queue is, 0 to 1.
	fill func(ctx context.Context) (float64, error)
	now  func() time.Time

	checking  sync.Mutex
	checkedAt atomic.Int64
	high      atomic.Bool
}

// isHigh is also true when the queue doesn't answer: it couldn't take the
// events either. While one request asks, the others go by the last answer.
func (p *pressure) isHigh() bool {
	now := p.now().UnixNano()
	if now-p.checkedAt.Load() >= int64(pressureEvery) && p.checking.TryLock() {
		defer p.checking.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), pressureTimeout)
		defer cancel()
		fill, err := p.fill(ctx)
		p.high.Store(err != nil || fill >= pressureLimit)
		p.checkedAt.Store(p.now().UnixNano())
	}
	return p.high.Load()
}

// logsQueueFill is 0 without an ingest buffer.
func logsQueueFill(ctx context.Context) (float64, error) {
	client := broker.Default()
	if client == nil {
		return 0, nil
	}
	for _, stream := range broker.IngestStreams {
		if stream.Signal != broker.SignalLogs {
			continue
		}
		handle, err := client.JetStream.Stream(ctx, stream.Name)
		if err != nil {
			return 0, err
		}
		info := handle.CachedInfo()
		if info.Config.MaxBytes > 0 {
			return float64(info.State.Bytes) / float64(info.Config.MaxBytes), nil
		}
	}
	return 0, nil
}
