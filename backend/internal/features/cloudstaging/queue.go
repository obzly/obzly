package cloudstaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"obzly/internal/cache"
	"obzly/internal/storage"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

// How much uncompressed JSON of each kind a project may have waiting. Cost is
// stored a chunk at a time, the others need their whole batch in memory.
const (
	CostMaxBytes    = 2 << 30
	AdviceMaxBytes  = 64 << 20
	PostureMaxBytes = 128 << 20
	// minItemBytes: what one decoded finding takes at least, however short its
	// JSON is.
	minItemBytes = 512
)

const (
	// answerWithin: how long the request that completed a batch waits for it to
	// be applied. Probes before v1.3.11 give up after 30 seconds.
	answerWithin = 15 * time.Second
	// applyTimeout bounds one connection's batches being applied.
	applyTimeout = 30 * time.Minute
	// orphanAfter: a complete batch nobody applied by then lost its pod.
	orphanAfter = time.Minute
	// staleAfter: a batch that got no chunk for this long won't be completed (a
	// probe tries a chunk for under half an hour), or can't be applied.
	staleAfter = time.Hour
	// appliedFor: how long an applied batch's ID is remembered.
	appliedFor = 48 * time.Hour
)

// ErrIncomplete: a batch lost a chunk while it was being applied.
var ErrIncomplete = errors.New("a chunk of the batch is missing")

// ErrUnusable marks an Apply error that would come back at every try.
var ErrUnusable = errors.New("the batch can't be stored")

// Chunk is one part of a batch, as validated by the receiver.
type Chunk struct {
	BatchID      string
	Seq          int
	Total        int
	ConnectionID uuid.UUID
	Payload      []byte
	// Items: the rows or findings it carries; small ones take more memory than
	// their JSON does.
	Items int
}

// Batch is a complete batch being applied.
type Batch struct {
	ID           string
	ProjectID    uuid.UUID
	ConnectionID uuid.UUID
	Total        int
	table        string
}

// Result is what a receiver answers: Applied once the batch is stored for good,
// Applying while a complete one still is.
type Result struct {
	Applied  bool `json:"applied"`
	Applying bool `json:"applying,omitempty"`
}

// Queue keeps the chunks of one kind of batch and applies complete batches, one
// connection at a time and oldest first, outside the probe's request.
type Queue struct {
	Table string
	// MaxBytes: how much uncompressed JSON a project may have waiting.
	MaxBytes int64
	// Locks are the advisory locks an apply holds, the ones older versions take.
	Locks func(projectID, connectionID uuid.UUID) []string
	// Apply stores a batch inside tx; it must be safe to repeat. What it returns
	// (nil for nothing) runs after the commit.
	Apply func(tx *gorm.DB, batch Batch) (func(ctx context.Context), error)
	Log   *slog.Logger

	// running lets one pod apply one batch of this kind at a time, so the
	// memory it takes doesn't grow with the number of connections.
	running chan struct{}
	flights singleflight.Group
	// answerWithin is shortened by tests.
	answerWithin time.Duration
}

// NewQueue needs every exported field set.
func NewQueue(queue *Queue) *Queue {
	return &Queue{
		Table: queue.Table, MaxBytes: queue.MaxBytes, Locks: queue.Locks, Apply: queue.Apply,
		Log: queue.Log, running: make(chan struct{}, 1), answerWithin: answerWithin,
	}
}

// Receive stages a chunk and, when it completes its batch, applies the batch. A
// chunk of a batch that was applied before is answered as applied.
func (q *Queue) Receive(ctx context.Context, projectID uuid.UUID, chunk Chunk) (Result, error) {
	complete, applied, err := q.stage(ctx, projectID, chunk)
	if err != nil || applied || !complete {
		return Result{Applied: applied}, err
	}
	// Detached: the apply finishes even when the probe stops waiting for it.
	done := make(chan error, 1)
	go func() {
		applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applyTimeout)
		defer cancel()
		done <- q.applyConnection(applyCtx, projectID, chunk.ConnectionID, chunk.BatchID, true)
	}()
	timer := time.NewTimer(q.answerWithin)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return Result{}, err
		}
		applied, err := q.wasApplied(ctx, projectID, chunk.BatchID)
		return Result{Applied: applied}, err
	case <-timer.C:
	case <-ctx.Done():
	}
	go func() {
		if err := <-done; err != nil {
			q.Log.Error("Applying a cloud batch failed", "table", q.Table, "project", projectID, "error", err)
		}
	}()
	return Result{Applying: true}, nil
}

// stage stores the chunk if the project has room for it. A batch that is too large on its own is
// dropped, so it doesn't take the room of the project's other batches until it is stale.
func (q *Queue) stage(ctx context.Context, projectID uuid.UUID, chunk Chunk) (complete, applied bool, err error) {
	payload := withoutNUL(chunk.Payload)
	weight := max(int64(len(payload)), int64(chunk.Items)*minItemBytes)
	tooLarge := false
	err = storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Chunks sent side by side would each see room for themselves.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "cloud-stage:"+q.Table+":"+projectID.String()).
			Error; err != nil {
			return err
		}
		if applied, err = wasApplied(tx, projectID, chunk.BatchID); err != nil || applied {
			return err
		}
		var staged struct {
			Chunks int64
			Bytes  int64
			Raw    int64
			Own    int64
			Batch  int64
			Known  bool
		}
		if err := tx.Raw(fmt.Sprintf(`SELECT count(*) AS chunks, COALESCE(sum(pg_column_size(payload)), 0) AS bytes,
				COALESCE(sum(GREATEST(raw_bytes, pg_column_size(payload))), 0) AS raw,
				COALESCE(sum(GREATEST(raw_bytes, pg_column_size(payload))) FILTER (WHERE batch_id = ?), 0) AS own,
				count(*) FILTER (WHERE batch_id = ?) AS batch,
				COALESCE(bool_or(batch_id = ? AND seq = ?), FALSE) AS known
			FROM %s WHERE project_id = ?`, q.Table), chunk.BatchID, chunk.BatchID, chunk.BatchID, chunk.Seq,
			projectID).Scan(&staged).Error; err != nil {
			return err
		}
		if !staged.Known {
			if staged.Own+weight > q.MaxBytes {
				tooLarge = true
				return tx.Exec(fmt.Sprintf(`DELETE FROM %s WHERE batch_id = ? AND project_id = ?`, q.Table),
					chunk.BatchID, projectID).Error
			}
			if staged.Chunks >= MaxStagedChunksPerProject || staged.Bytes >= MaxStagedBytesPerProject ||
				staged.Raw+weight > q.MaxBytes {
				return ErrStagingFull
			}
			inserted := tx.Exec(fmt.Sprintf(`INSERT INTO %s (batch_id, seq, project_id, total, payload, raw_bytes,
					connection_id) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (batch_id, seq) DO NOTHING`, q.Table),
				chunk.BatchID, chunk.Seq, projectID, chunk.Total, string(payload), weight, chunk.ConnectionID)
			if inserted.Error != nil {
				return inserted.Error
			}
			staged.Batch += inserted.RowsAffected
		}
		complete = staged.Batch >= int64(chunk.Total)
		return nil
	})
	if err == nil && tooLarge {
		err = fmt.Errorf("%w (up to %d MiB uncompressed)", ErrTooLarge, q.MaxBytes>>20)
	}
	return complete, applied, err
}

// applyConnection applies the connection's complete batches, oldest first, until
// batchID is among them (all of them when batchID is empty). Without wait it
// leaves a connection another pod is busy with alone.
func (q *Queue) applyConnection(
	ctx context.Context, projectID, connectionID uuid.UUID, batchID string, wait bool,
) error {
	key := projectID.String() + ":" + connectionID.String()
	// A flight that was about to end may have looked before this batch completed.
	for range 2 {
		_, err, _ := q.flights.Do(key, func() (any, error) {
			for {
				applied, err := q.applyInTurn(ctx, projectID, connectionID, wait)
				if err != nil {
					// One that can never be stored must not hold back the ones after it.
					if applied == "" || !unusable(err) {
						return nil, err
					}
					if dropErr := q.drop(ctx, projectID, applied); dropErr != nil {
						return nil, errors.Join(err, dropErr)
					}
					q.Log.Error("Dropped a cloud batch that can't be stored", "table", q.Table, "project", projectID,
						"connection", connectionID, "error", err)
					if applied == batchID {
						return nil, err
					}
					continue
				}
				if applied == "" {
					return nil, nil
				}
			}
		})
		if err != nil || batchID == "" {
			return err
		}
		if applied, err := q.wasApplied(ctx, projectID, batchID); err != nil || applied {
			return err
		}
	}
	return nil
}

// applyInTurn is applyOldest once the pod is free. The turn ends with each batch: a connection that
// keeps sending must not hold up the other projects'.
func (q *Queue) applyInTurn(ctx context.Context, projectID, connectionID uuid.UUID, wait bool) (string, error) {
	select {
	case q.running <- struct{}{}:
		defer func() { <-q.running }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return q.applyOldest(ctx, projectID, connectionID, wait)
}

// applyOldest applies the connection's oldest complete batch in one transaction:
// all of it is stored and its chunks are gone, or nothing changed. It returns the
// batch it worked on, "" without one.
func (q *Queue) applyOldest(ctx context.Context, projectID, connectionID uuid.UUID, wait bool) (string, error) {
	batch := Batch{ProjectID: projectID, ConnectionID: connectionID, table: q.Table}
	var after func(ctx context.Context)
	err := storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, lock := range q.Locks(projectID, connectionID) {
			if wait {
				if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, lock).Error; err != nil {
					return err
				}
				continue
			}
			var free bool
			if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, lock).Scan(&free).Error; err != nil ||
				!free {
				return err
			}
		}
		var oldest []struct {
			BatchID string
			Total   int
		}
		// Chunks staged by an older version name their connection in the payload only.
		if err := tx.Raw(fmt.Sprintf(`SELECT batch_id, max(total) AS total FROM %s
			WHERE project_id = ? AND COALESCE(connection_id::text, lower(payload->>'connectionId')) = ?
			GROUP BY batch_id HAVING count(*) >= max(total) ORDER BY min(received_at), batch_id LIMIT 1`, q.Table),
			projectID, connectionID.String()).Scan(&oldest).Error; err != nil {
			return err
		}
		if len(oldest) == 0 {
			return nil
		}
		batch.ID, batch.Total = oldest[0].BatchID, oldest[0].Total
		var err error
		if after, err = q.applySafely(tx, batch); err != nil {
			return err
		}
		if err := tx.Exec(fmt.Sprintf(`DELETE FROM %s WHERE batch_id = ? AND project_id = ?`, q.Table), batch.ID,
			projectID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO cloud_batches_applied (project_id, batch_id) VALUES (?, ?) ON CONFLICT DO NOTHING`,
			projectID, batch.ID).Error
	})
	if err == nil && after != nil {
		// The batch is stored: only what follows from it is lost.
		func() {
			defer recovery.Log(q.Log, "cloud-staging:"+q.Table)
			after(ctx)
		}()
	}
	return batch.ID, err
}

// applySafely turns a panic into an error: outside a request nothing else would
// catch it, and the pod serves everyone.
func (q *Queue) applySafely(tx *gorm.DB, batch Batch) (after func(context.Context), err error) {
	err = recovery.Error(q.Log, "cloud-staging:"+q.Table, func() (err error) {
		after, err = q.Apply(tx, batch)
		return err
	})
	if errors.Is(err, recovery.ErrPanicked) {
		return nil, fmt.Errorf("%w: %w", ErrUnusable, err)
	}
	return after, err
}

func (q *Queue) drop(ctx context.Context, projectID uuid.UUID, batchID string) error {
	return storage.GetDb().WithContext(ctx).Exec(fmt.Sprintf(`DELETE FROM %s WHERE batch_id = ? AND project_id = ?`,
		q.Table), batchID, projectID).Error
}

// unusable: the batch's own content is refused (Postgres classes 22 and 23), so
// trying again can't help.
func unusable(err error) bool {
	if errors.Is(err, ErrUnusable) || errors.Is(err, ErrIncomplete) {
		return true
	}
	var refused *pgconn.PgError
	return errors.As(err, &refused) && (strings.HasPrefix(refused.Code, "22") || strings.HasPrefix(refused.Code, "23"))
}

// Each reads the batch's chunks one at a time, so a large batch never sits in
// memory whole.
func (b Batch) Each(tx *gorm.DB, read func(payload []byte) error) error {
	for seq := 1; seq <= b.Total; seq++ {
		var payloads []string
		if err := tx.Raw(fmt.Sprintf(`SELECT payload FROM %s WHERE batch_id = ? AND project_id = ? AND seq = ?`,
			b.table), b.ID, b.ProjectID, seq).Scan(&payloads).Error; err != nil {
			return err
		}
		if len(payloads) == 0 {
			return ErrIncomplete
		}
		if err := read([]byte(payloads[0])); err != nil {
			return err
		}
	}
	return nil
}

// StartSweep sweeps every minute, on one replica at a time.
func (q *Queue) StartSweep(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(orphanAfter)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := leaderlock.RunAtMostEvery(
					ctx,
					cache.GetCache(),
					"cloud-staging:"+q.Table,
					orphanAfter,
					2*orphanAfter,
					func(ctx context.Context) error { return q.Sweep(ctx, time.Now().UTC()) },
				); err != nil {
					q.Log.Warn("Sweeping staged cloud batches failed", "table", q.Table, "error", err)
				}
			}
		}
	}()
}

// Sweep applies complete batches whose pod went away and drops the ones that
// will never be complete or can't be applied.
func (q *Queue) Sweep(ctx context.Context, now time.Time) error {
	var waiting []struct {
		ProjectID    uuid.UUID
		ConnectionID string
	}
	db := storage.GetDb().WithContext(ctx)
	if err := db.Raw(fmt.Sprintf(`SELECT DISTINCT project_id, connection_id FROM (
			SELECT project_id, batch_id, max(COALESCE(connection_id::text, payload->>'connectionId')) AS connection_id
			FROM %s GROUP BY project_id, batch_id
			HAVING count(*) >= max(total) AND max(received_at) < ?) complete`, q.Table), now.Add(-orphanAfter)).
		Scan(&waiting).Error; err != nil {
		return err
	}
	for _, connection := range waiting {
		connectionID, err := uuid.Parse(connection.ConnectionID)
		if err != nil {
			continue
		}
		if err := q.applyConnection(ctx, connection.ProjectID, connectionID, "", false); err != nil {
			q.Log.Error("Applying a waiting cloud batch failed", "table", q.Table, "project", connection.ProjectID,
				"connection", connectionID, "error", err)
		}
	}
	return db.Exec(fmt.Sprintf(`DELETE FROM %s WHERE (project_id, batch_id) IN (SELECT project_id, batch_id FROM %s
		GROUP BY project_id, batch_id HAVING max(received_at) < ?)`, q.Table, q.Table), now.Add(-staleAfter)).Error
}

// ForgetApplied drops the IDs of batches applied long ago.
func ForgetApplied(ctx context.Context, now time.Time) error {
	return storage.GetDb().WithContext(ctx).
		Exec(`DELETE FROM cloud_batches_applied WHERE applied_at < ?`, now.Add(-appliedFor)).Error
}

func (q *Queue) wasApplied(ctx context.Context, projectID uuid.UUID, batchID string) (bool, error) {
	return wasApplied(storage.GetDb().WithContext(ctx), projectID, batchID)
}

func wasApplied(db *gorm.DB, projectID uuid.UUID, batchID string) (bool, error) {
	var count int64
	err := db.Raw(`SELECT count(*) FROM cloud_batches_applied WHERE project_id = ? AND batch_id = ?`, projectID,
		batchID).Scan(&count).Error
	return count > 0, err
}
