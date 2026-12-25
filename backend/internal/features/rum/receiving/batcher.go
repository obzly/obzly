package rum_receiving

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/ingest"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
)

const (
	batchMaxAge   = time.Second
	batchMaxBytes = 256 << 10
	// heldMaxBytes: encoded events waiting here or being queued, all projects
	// together. More is refused, so a flood can't take the replica's memory.
	heldMaxBytes = 16 << 20
	// publishers bound how much of the queue's attention RUM takes from OTLP.
	publishers      = 4
	publishAttempts = 3
	publishRetry    = time.Second
	batcherTick     = 100 * time.Millisecond
	stopTimeout     = 10 * time.Second
)

// batcher joins the events of many small requests into few messages for the
// logs queue. Up to a second of events is lost if the process is killed.
type batcher struct {
	publish func(projectID uuid.UUID, ids []rowID, encoded [][]byte) error
	log     *slog.Logger
	maxHeld int

	mu       sync.Mutex
	wake     *sync.Cond
	open     map[uuid.UUID]*batch
	ready    []*batch
	held     int
	stopping bool
	stop     chan struct{}
	done     sync.WaitGroup
}

type batch struct {
	projectID uuid.UUID
	since     time.Time
	ids       []rowID
	encoded   [][]byte
	bytes     int
}

// rowID is all the queue needs of a row beside its JSON.
type rowID uuid.UUID

func (id rowID) RowID() uuid.UUID { return uuid.UUID(id) }

func newBatcher(
	publish func(uuid.UUID, []rowID, [][]byte) error, maxHeld int, log *slog.Logger,
) *batcher {
	b := &batcher{
		publish: publish, log: log, maxHeld: maxHeld, open: map[uuid.UUID]*batch{}, stop: make(chan struct{}),
	}
	b.wake = sync.NewCond(&b.mu)
	return b
}

// start runs the publishers until Stop.
func (b *batcher) start() {
	b.done.Add(publishers)
	for range publishers {
		go b.runPublisher()
	}
	go func() {
		ticker := time.NewTicker(batcherTick)
		defer ticker.Stop()
		for {
			select {
			case <-b.stop:
				return
			case now := <-ticker.C:
				b.release(now.Add(batcherTick - batchMaxAge))
			}
		}
	}()
}

// add takes all rows or none, and says how many bytes they are encoded: false
// when as much as may be held already is.
func (b *batcher) add(projectID uuid.UUID, rows []*logs_core.LogItem) (taken bool, size int, err error) {
	encoded, err := ingest.EncodeItems(rows)
	if err != nil {
		return false, 0, err
	}
	for _, row := range encoded {
		size += len(row)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping || b.held+size > b.maxHeld {
		return false, size, nil
	}
	current := b.open[projectID]
	if current == nil {
		current = &batch{projectID: projectID, since: time.Now()}
		b.open[projectID] = current
	}
	for i, row := range rows {
		current.ids = append(current.ids, rowID(row.ID))
		current.encoded = append(current.encoded, encoded[i])
	}
	current.bytes += size
	b.hold(size)
	if current.bytes >= batchMaxBytes {
		b.moveToReady(current)
	}
	return true, size, nil
}

// Stop queues everything held and waits for it, up to stopTimeout. Nothing is
// taken afterwards.
func (b *batcher) Stop() {
	b.mu.Lock()
	if b.stopping {
		b.mu.Unlock()
		return
	}
	b.stopping = true
	for _, current := range b.open {
		b.moveToReady(current)
	}
	b.wake.Broadcast()
	b.mu.Unlock()
	close(b.stop)

	finished := make(chan struct{})
	go func() {
		b.done.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(stopTimeout):
		b.log.Warn("Some visitor data was not queued before the shutdown")
	}
}

// release hands over the batches opened before then.
func (b *batcher) release(then time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, current := range b.open {
		if current.since.Before(then) {
			b.moveToReady(current)
		}
	}
}

// moveToReady and hold need b.mu.
func (b *batcher) moveToReady(current *batch) {
	delete(b.open, current.projectID)
	b.ready = append(b.ready, current)
	b.wake.Signal()
}

func (b *batcher) hold(bytes int) {
	b.held += bytes
	telemetry.RUMBufferedBytes.Set(float64(b.held))
}

func (b *batcher) runPublisher() {
	defer b.done.Done()
	for {
		b.mu.Lock()
		for len(b.ready) == 0 && !b.stopping {
			b.wake.Wait()
		}
		if len(b.ready) == 0 {
			b.mu.Unlock()
			return
		}
		next := b.ready[0]
		b.ready[0] = nil
		b.ready = b.ready[1:]
		b.mu.Unlock()

		b.publishWithRetry(next)

		b.mu.Lock()
		b.hold(-next.bytes)
		b.mu.Unlock()
	}
}

// publishWithRetry gives up on a full queue at once: visitor data goes first.
func (b *batcher) publishWithRetry(next *batch) {
	var err error
	for attempt := range publishAttempts {
		if attempt > 0 {
			select {
			case <-b.stop:
			case <-time.After(publishRetry):
			}
		}
		if err = b.publish(next.projectID, next.ids, next.encoded); err == nil {
			return
		}
		if errors.Is(err, broker.ErrIngestFull) {
			break
		}
	}
	telemetry.RUMEvents.WithLabelValues("lost").Add(float64(len(next.ids)))
	b.log.Warn("Visitor data could not be queued and is lost",
		"projectId", next.projectID, "events", len(next.ids), "error", err)
}

// publishRows sends a batch the way logs go: to the ingest buffer, or without
// one straight into this replica's segment writer.
func publishRows(projectID uuid.UUID, ids []rowID, encoded [][]byte) error {
	if client := broker.Default(); client != nil {
		return ingest.PublishEncoded(client, broker.SignalLogs, projectID, ids, encoded)
	}
	rows := make([]*logs_core.LogItem, len(encoded))
	for i := range encoded {
		if err := json.Unmarshal(encoded[i], &rows[i]); err != nil {
			return fmt.Errorf("failed to decode a RUM row: %w", err)
		}
	}
	return logs_core.RepositoryFor(logs_core.StreamRUM).
		StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: rows})
}
