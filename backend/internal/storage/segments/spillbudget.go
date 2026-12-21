package segments

import (
	"database/sql"
	"fmt"
	"os"
	"sync"
)

// DefaultSpillBudget is SPILL_DISK_BUDGET's default: what the short-lived
// handles of one process (SQL sandboxes, query results, reconcile) may spill
// together. Each handle had the 8 GB cap of its own, and a few SQL panels
// spilling at once outgrew an API pod's 20 GiB scratch volume: the pod was
// evicted, and every query on it failed.
const DefaultSpillBudget = "12GB"

// minSpillGrant: a handle opened with the budget used up still gets this
// much, so a small spill works and a big one fails with DuckDB's
// max_temp_directory_size error instead of waiting.
const minSpillGrant int64 = 256_000_000

var (
	spillBudget   = MemoryLimitBytes(DefaultSpillBudget)
	spillGrants   = map[string]int64{}
	spillGrantsMu sync.Mutex
)

// SetSpillBudget sets the process's spill budget ("" or a size DuckDB
// can't read keeps the default). Call it at startup.
func SetSpillBudget(size string) {
	if bytes := MemoryLimitBytes(size); bytes > 0 {
		spillGrantsMu.Lock()
		spillBudget = bytes
		spillGrantsMu.Unlock()
	}
}

// ConfigureBudgetedMemory is ConfigureMemory for a short-lived handle: its
// spill files may take what's left of the process's spill budget (at most
// the per-handle cap, at least minSpillGrant). Its share is back in the
// budget once the caller removes the returned directory, as it must on close.
func ConfigureBudgetedMemory(db *sql.DB, limit, spillRoot string) (string, error) {
	spillDir, err := ConfigureMemory(db, limit, spillRoot)
	if err != nil || spillDir == "" {
		return spillDir, err
	}
	grant := grantSpill(spillDir)
	if _, err := db.Exec(fmt.Sprintf("SET max_temp_directory_size = '%dMB'", grant/1_000_000)); err != nil {
		releaseSpill(spillDir)
		_ = os.RemoveAll(spillDir)
		return "", fmt.Errorf("failed to cap the duckdb spill size: %w", err)
	}
	return spillDir, nil
}

// grantSpill reserves spillDir's share of the budget. Grants of directories
// that are gone (their handle closed) are freed first.
func grantSpill(spillDir string) int64 {
	spillGrantsMu.Lock()
	defer spillGrantsMu.Unlock()
	var reserved int64
	for dir, grant := range spillGrants {
		if _, err := os.Stat(dir); err != nil {
			delete(spillGrants, dir)
			continue
		}
		reserved += grant
	}
	// At most half of what is left: grants can't shrink once given, and the
	// first big query took it all, leaving the next ones minSpillGrant.
	grant := min(MemoryLimitBytes(maxSpillSize), max(minSpillGrant, (spillBudget-reserved)/2))
	spillGrants[spillDir] = grant
	return grant
}

// SpillGrant is the spill share ConfigureBudgetedMemory gave spillDir (0:
// none).
func SpillGrant(spillDir string) int64 {
	spillGrantsMu.Lock()
	defer spillGrantsMu.Unlock()
	return spillGrants[spillDir]
}

func releaseSpill(spillDir string) {
	spillGrantsMu.Lock()
	delete(spillGrants, spillDir)
	spillGrantsMu.Unlock()
}
