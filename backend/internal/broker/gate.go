package broker

import (
	"context"
	"sync"
	"time"
)

// gate counts calls under way and can hold new ones back for a moment, so the
// connection can be replaced without cutting one off (zoneFollower.move). The
// zero gate is open.
type gate struct {
	mu      sync.Mutex
	running int
	// opened is non-nil while the gate is closed, and closed when it opens.
	opened chan struct{}
	// drained is signalled when the last call under way ends.
	drained chan struct{}
}

// enter waits while the gate is closed, and refuses once ctx has ended. Without
// an error, call leave once.
func (g *gate) enter(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		g.mu.Lock()
		opened := g.opened
		if opened == nil {
			g.running++
			g.mu.Unlock()
			return nil
		}
		g.mu.Unlock()
		select {
		case <-opened:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *gate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
	if g.running == 0 && g.drained != nil {
		close(g.drained)
		g.drained = nil
	}
}

// shut holds new calls back and waits for those under way. When they take
// longer than wait it opens again and returns false.
func (g *gate) shut(wait time.Duration) bool {
	g.mu.Lock()
	g.opened = make(chan struct{})
	if g.running == 0 {
		g.mu.Unlock()
		return true
	}
	drained := make(chan struct{})
	g.drained = drained
	g.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-drained:
		return true
	case <-timer.C:
		g.open()
		return false
	}
}

func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.opened != nil {
		close(g.opened)
		g.opened = nil
	}
	g.drained = nil
}
