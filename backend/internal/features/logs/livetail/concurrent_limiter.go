package logs_livetail

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// ConcurrentTailLimiter caps one user's open Live Tail connections over all
// replicas: each tail holds a subscription and matches every published log in
// process. Each open tail is a leased member of a Valkey sorted set
// (querylimit.Slots), renewed while it runs, so a crashed replica's tails free
// their slots on their own.
type ConcurrentTailLimiter struct {
	slots  *querylimit.Slots
	logger *slog.Logger
}

func NewConcurrentTailLimiter(client valkey.Client, logger *slog.Logger) *ConcurrentTailLimiter {
	return &ConcurrentTailLimiter{querylimit.NewSlots(client, tailSlotLease), logger}
}

const (
	// maxConcurrentTails is above the query limit (3): a tail is cheap (an idle
	// subscription) but held open indefinitely.
	maxConcurrentTails = 5
	tailKind           = "live_tails"
	// tailSlotLease: a crashed replica's tail frees its slot within about one
	// missed heartbeat.
	tailSlotLease = 2 * defaultHeartbeatInterval
)

// ErrTooManyConcurrentTails is returned once a user is at maxConcurrentTails
// (mapped to 429).
var ErrTooManyConcurrentTails = errors.New("too many concurrent live tail connections")

// AcquireTailSlot takes one of the user's tail slots; release frees it.
func (l *ConcurrentTailLimiter) AcquireTailSlot(userID uuid.UUID) (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	slot, _, err := l.slots.TryAcquire(ctx,
		[]querylimit.Bound{{Key: querylimit.UserKey(tailKind, userID), Max: maxConcurrentTails}})
	if err != nil {
		return nil, err
	}
	if slot == nil {
		return nil, ErrTooManyConcurrentTails
	}
	return slot.Release, nil
}
