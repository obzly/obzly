package segments

import (
	"database/sql"
	"errors"
	"os"
	"sync"
	"time"

	"obzly/internal/telemetry"
)

// sharedHandle is one DuckDB database every user of a kind in this process
// shares: one memory cap for the kind instead of one per user. A worker held
// a writer per stream and path (10), a compactor per stream (4) and a token
// filter builder per logs stream (2), each with its own cap; their sum could
// never fit the pod. Queries on the shared database still run side by side
// (each on its caller's thread, past the cap they spill).
type sharedHandle struct {
	kind    string
	limit   string
	threads int
	// setup runs once on a newly opened database.
	setup func(db *sql.DB) error
	// idleAfter: the database closes this long after its last release
	// (0: at once). A quiet worker kept its writer and token filter
	// databases, and the memory DuckDB had cached, open for good.
	idleAfter time.Duration

	mu       sync.Mutex
	db       *sql.DB
	spillDir string
	refs     int
	idle     *time.Timer
}

// Allocator settings of the shared handles: hand freed memory back to the
// OS after a task instead of keeping up to 128 MB (512 MB after a bulk
// free) cached per database, and on background threads.
var allocatorSettings = []string{
	"SET allocator_flush_threshold = '32MB'",
	"SET allocator_bulk_deallocation_flush_threshold = '64MB'",
	"SET allocator_background_threads = true",
}

func setAllocator(db *sql.DB) error {
	for _, setting := range allocatorSettings {
		if _, err := db.Exec(setting); err != nil {
			return err
		}
	}
	return nil
}

// acquire returns the shared database, opening it on the first reference
// with its spill directory under spillRoot. Pair each acquire with release.
func (h *sharedHandle) acquire(spillRoot string) (*sql.DB, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idle != nil {
		h.idle.Stop()
		h.idle = nil
	}
	if h.db != nil {
		h.refs++
		return h.db, nil
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	spillDir, err := ConfigureMemory(db, h.limit, spillRoot)
	if err == nil {
		err = SetHandleLimits(db, "", h.threads)
	}
	if err == nil {
		err = setAllocator(db)
	}
	if err == nil && h.setup != nil {
		err = h.setup(db)
	}
	if err != nil {
		_ = db.Close()
		if spillDir != "" {
			_ = os.RemoveAll(spillDir)
		}
		return nil, err
	}
	telemetry.RegisterDuckDB(h.kind, db, MemoryLimitBytes(h.limit))
	h.db, h.spillDir, h.refs = db, spillDir, 1
	return db, nil
}

// release drops one reference and closes the database with the last, or
// idleAfter later if no acquire comes first.
func (h *sharedHandle) release() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refs == 0 {
		return errors.New("duckdb shared handle released more often than acquired")
	}
	h.refs--
	if h.refs > 0 {
		return nil
	}
	if h.idleAfter > 0 {
		db := h.db
		h.idle = time.AfterFunc(h.idleAfter, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.refs == 0 && h.db == db {
				_ = h.closeLocked()
			}
		})
		return nil
	}
	return h.closeLocked()
}

func (h *sharedHandle) closeLocked() error {
	h.idle = nil
	telemetry.UnregisterDuckDB(h.db)
	err := h.db.Close()
	// After Close: DuckDB deletes its spill files only on a clean Close.
	_ = os.RemoveAll(h.spillDir)
	h.db, h.spillDir = nil, ""
	return err
}

// spillDirectory is the open database's spill directory ("" when closed).
func (h *sharedHandle) spillDirectory() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.spillDir
}
