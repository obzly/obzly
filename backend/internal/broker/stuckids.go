package broker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"

	"obzly/internal/util/logger"

	"github.com/nats-io/nats.go/jetstream"
)

// jsErrCodeIDInProcess is JSStreamDuplicateMessageConflict: the stream's leader
// has taken a message with this id and not stored it yet. Asked again, it
// either acks the stored one as a duplicate or says this again.
const jsErrCodeIDInProcess jetstream.ErrorCode = 10158

const (
	// idRetryFirst and idRetryMax: how long to wait before asking again for an
	// id in process, doubling. A publish usually takes milliseconds.
	idRetryFirst = 50 * time.Millisecond
	idRetryMax   = 500 * time.Millisecond
	// stepDownEvery: one client asks a stream for a new leader at most this
	// often.
	stepDownEvery = time.Minute
	// pruneRefusedEvery: an overload refuses many ids that never come back.
	pruneRefusedEvery = time.Minute
)

// stuckIDs finds message ids a stream's leader will never let go. A leader
// change drops the messages a leader had taken but not replicated, yet it can
// keep their ids as "in process" for the whole duplicateWindow: whenever it
// leads, it refuses their resends, and a collector gives up before that ends.
type stuckIDs struct {
	mu sync.Mutex
	// refused: when each id was first refused.
	refused  map[string]time.Time
	prunedAt time.Time
	// stored: when the newest publish known to be stored was sent, by signal.
	stored map[string]time.Time
	// steppedDown: when this client last asked for a new leader, by signal.
	steppedDown map[string]time.Time
}

// changeStreamLeader asks signal's stream for another leader, which knows only
// stored ids. Nothing stored is lost, and publishes wait a moment.
func (c *Client) changeStreamLeader(ctx context.Context, signal string) {
	for _, stream := range IngestStreams {
		if stream.Signal != signal {
			continue
		}
		reply, err := c.Conn.RequestWithContext(ctx, "$JS.API.STREAM.LEADER.STEPDOWN."+stream.Name, nil)
		var answer struct {
			Error *jetstream.APIError `json:"error"`
		}
		if err == nil {
			err = json.Unmarshal(reply.Data, &answer)
		}
		if err == nil && answer.Error != nil {
			err = answer.Error
		}
		if err != nil {
			logger.GetLogger().Warn("The stream's leader refuses batches it lost, and it could not be changed",
				"stream", stream.Name, "error", err)
			return
		}
		logger.GetLogger().Warn("The stream's leader refused batches it lost in an earlier leader change; "+
			"asked for a new leader, which takes them", "stream", stream.Name)
	}
}

func newStuckIDs() *stuckIDs {
	return &stuckIDs{
		refused: map[string]time.Time{}, stored: map[string]time.Time{}, steppedDown: map[string]time.Time{},
	}
}

// settle notes that id is stored: now, sent at sent, or by an earlier attempt
// (duplicate), which says nothing about what the leader has since stored.
func (s *stuckIDs) settle(signal, id string, sent time.Time, duplicate bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refused, id)
	if !duplicate && sent.After(s.stored[signal]) {
		s.stored[signal] = sent
	}
}

// refuse notes that id was refused as in process.
func (s *stuckIDs) refuse(id string) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.refused[id]; known {
		return
	}
	if now.Sub(s.prunedAt) >= pruneRefusedEvery {
		maps.DeleteFunc(s.refused, func(_ string, since time.Time) bool { return now.Sub(since) > duplicateWindow })
		s.prunedAt = now
	}
	s.refused[id] = now
}

// overtaken reports whether a message sent after id's first refusal is already
// stored. A leader stores what it takes in order, so when id is still in
// process if asked now, it was lost.
func (s *stuckIDs) overtaken(signal, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first, known := s.refused[id]
	return known && s.stored[signal].After(first)
}

// mayStepDown reports whether signal's stream may be asked for a new leader
// again, and takes the turn.
func (s *stuckIDs) mayStepDown(signal string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.steppedDown[signal]) < stepDownEvery {
		return false
	}
	s.steppedDown[signal] = now
	return true
}

// awaitAck waits for a publish's ack.
func awaitAck(ctx context.Context, future jetstream.PubAckFuture) (*jetstream.PubAck, error) {
	select {
	case ack := <-future.Ok():
		return ack, nil
	case err := <-future.Err():
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func idInProcess(err error) bool {
	var jsErr jetstream.JetStreamError
	return errors.As(err, &jsErr) && jsErr.APIError() != nil && jsErr.APIError().ErrorCode == jsErrCodeIDInProcess
}
