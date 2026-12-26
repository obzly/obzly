package segments

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"time"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"
)

// DefaultSpillBudget is SPILL_DISK_BUDGET's default: what every DuckDB
// handle of one process may spill together. Each handle had the 8 GB cap of
// its own, and a few spilling at once outgrew an API pod's scratch volume:
// the pod was evicted, and every query on it failed.
const DefaultSpillBudget = "12GB"

const (
	// minSpillGrant: a handle still gets this much with the budget used up,
	// so a small spill works and a big one fails with DuckDB's
	// max_temp_directory_size error instead of waiting. A quarter of a budget
	// smaller than four of them.
	minSpillGrant int64 = 256_000_000
	// spillSlack: a handle spilling this little counts as idle, a full one
	// keeps this much above its use (DuckDB refuses a cap below it), and a
	// cap that would move by less stays.
	spillSlack int64 = 64_000_000
	// spillCheckEvery: how often the long-lived handles' caps follow what
	// is spilled. Between two checks they can pass the budget by what the
	// disk writes in that time.
	spillCheckEvery = 250 * time.Millisecond
	// spillSetTimeout bounds changing one handle's cap.
	spillSetTimeout = time.Second
)

var (
	spillMu sync.Mutex
	// spillBudget is SPILL_DISK_BUDGET in bytes (0: the default).
	spillBudget int64
	// spillGrants: short-lived handles' shares by spill directory.
	spillGrants = map[string]int64{}
	// spillShares: the long-lived handles sharing the budget.
	spillShares = map[*Handle]*spillShare{}
	// spillWatching: watchSpill runs.
	spillWatching bool
	// spillFull: the budget was used up at the last check.
	spillFull bool
)

// spillShare is what a long-lived handle spills and may spill.
type spillShare struct {
	dir  string
	used int64
	cap  int64
}

// SetSpillBudget sets the process's spill budget ("" or a size DuckDB
// can't read keeps the default). Call it at startup.
func SetSpillBudget(size string) {
	if bytes := MemoryLimitBytes(size); bytes > 0 {
		setSpillBudgetBytes(bytes)
	}
}

// ConfigureBudgetedMemory is ConfigureMemory for a short-lived handle, whose
// settings may get locked: its spill files may take a fixed share of what's
// left of the process's spill budget (at most the per-handle cap and most, 0
// for no other cap; at least minSpillGrant). Its share is back in the budget
// once the caller removes the returned directory, as it must on close.
func ConfigureBudgetedMemory(db *sql.DB, limit, spillRoot string, most int64) (string, error) {
	spillDir, err := ConfigureMemory(db, limit, spillRoot)
	if err != nil {
		return spillDir, err
	}
	if err := setSpillCap(context.Background(), db, grantSpill(spillDir, most)); err != nil {
		releaseSpill(spillDir)
		_ = os.RemoveAll(spillDir)
		return "", err
	}
	return spillDir, nil
}

// SpillGrant is the spill share ConfigureBudgetedMemory gave spillDir (0:
// none).
func SpillGrant(spillDir string) int64 {
	spillMu.Lock()
	defer spillMu.Unlock()
	return spillGrants[spillDir]
}

func setSpillBudgetBytes(bytes int64) {
	spillMu.Lock()
	defer spillMu.Unlock()
	spillBudget = bytes
}

// spillBudgetLocked is the budget: an operator who raised one handle's cap
// past the default budget meant a handle to get it.
func spillBudgetLocked() int64 {
	if spillBudget > 0 {
		return spillBudget
	}
	return max(MemoryLimitBytes(DefaultSpillBudget), maxSpillBytes()/2*3)
}

// grantSpill reserves spillDir's share of the budget.
func grantSpill(spillDir string, most int64) int64 {
	spillMu.Lock()
	defer spillMu.Unlock()
	budget, granted := spillBudgetLocked(), grantedSpillLocked()
	left := budget - granted
	for _, share := range spillShares {
		left -= share.used
	}
	// Part of what is left: a grant can't shrink once given, and the first
	// big query took it all, leaving the next ones minSpillGrant. The first
	// gets half of the budget and all together three quarters: queries that
	// reserve and spill nothing would leave searches and merges no room.
	open := budget/4*3 - granted
	grant := min(maxSpillBytes(), max(min(minSpillGrant, budget/4), min(left/2, open/3*2)))
	if most > 0 {
		grant = min(grant, most)
	}
	spillGrants[spillDir] = grant
	return grant
}

// grantedSpillLocked is the sum of the grants, after freeing those of
// directories that are gone (their handle closed).
func grantedSpillLocked() int64 {
	var granted int64
	for dir, grant := range spillGrants {
		if _, err := os.Stat(dir); err != nil {
			delete(spillGrants, dir)
			continue
		}
		granted += grant
	}
	return granted
}

// reservedSpill is what spill files take or have been granted.
func reservedSpill() int64 {
	spillMu.Lock()
	defer spillMu.Unlock()
	reserved := grantedSpillLocked()
	for _, share := range spillShares {
		reserved += share.used
	}
	return reserved
}

func releaseSpill(spillDir string) {
	spillMu.Lock()
	defer spillMu.Unlock()
	delete(spillGrants, spillDir)
}

// shareSpill has handle's spill cap follow the budget until unshareSpill.
func shareSpill(handle *Handle) {
	spillMu.Lock()
	defer spillMu.Unlock()
	spillShares[handle] = &spillShare{}
	if !spillWatching {
		spillWatching = true
		go watchSpill()
	}
}

func unshareSpill(handle *Handle) {
	spillMu.Lock()
	defer spillMu.Unlock()
	delete(spillShares, handle)
}

// watchSpill keeps the long-lived handles within the budget while there are
// any. They can't take a fixed share as the short-lived ones do: open for
// good and mostly idle, a dozen would leave each other nothing.
func watchSpill() {
	ticker := time.NewTicker(spillCheckEvery)
	defer ticker.Stop()
	for range ticker.C {
		if !balanceSpill() {
			return
		}
	}
}

// balanceSpill measures what each long-lived handle spills and caps it there
// plus its part of what is left, so one alone may use it all. It reports
// whether there are any.
func balanceSpill() bool {
	spillMu.Lock()
	if len(spillShares) == 0 {
		spillWatching = false
		spillMu.Unlock()
		return false
	}
	handles := make([]*Handle, 0, len(spillShares))
	for handle := range spillShares {
		handles = append(handles, handle)
	}
	granted := grantedSpillLocked()
	spilled := make([]string, 0, len(spillGrants))
	for dir := range spillGrants {
		spilled = append(spilled, dir)
	}
	spillMu.Unlock()

	// Not under spillMu: a handle that is reopening holds its own lock.
	dirs, used := make([]string, len(handles)), make([]int64, len(handles))
	var usedTotal, onDisk int64
	for i, handle := range handles {
		dirs[i] = handle.SpillDirectory()
		used[i] = directorySize(dirs[i])
		usedTotal += used[i]
	}
	for _, dir := range spilled {
		onDisk += directorySize(dir)
	}

	spillMu.Lock()
	budget := spillBudgetLocked()
	left := budget - granted - usedTotal
	caps := spillCaps(used, left, min(maxSpillBytes(), budget))
	becameFull := left <= 0 && !spillFull
	spillFull = left <= 0
	changed := map[*Handle]int64{}
	for i, handle := range handles {
		share, ok := spillShares[handle]
		if !ok || dirs[i] == "" {
			continue
		}
		if share.dir != dirs[i] {
			// A new database, whose cap isn't known: the statement that
			// opened it may have been the one below, setting an old cap.
			share.dir, share.cap = dirs[i], -spillSlack
		}
		share.used = used[i]
		if moved := caps[i] - share.cap; moved >= spillSlack || moved <= -spillSlack {
			changed[handle] = caps[i]
		}
	}
	spillMu.Unlock()

	telemetry.SpillDiskUsed.Set(float64(usedTotal + onDisk))
	telemetry.SpillDiskBudget.Set(float64(budget))
	if becameFull {
		logger.GetLogger().Warn("The spill budget is used up or reserved; queries that spill more fail",
			"budgetMB", budget/1_000_000, "spilledBySearchesAndMergesMB", usedTotal/1_000_000,
			"reservedForSQLMB", granted/1_000_000)
	}
	for handle, bytes := range changed {
		ctx, cancel := context.WithTimeout(context.Background(), spillSetTimeout)
		err := setSpillCap(ctx, handle.DB, bytes)
		cancel()
		if err != nil {
			continue // closed, or it spilled past the cap meanwhile: the next check measures again
		}
		spillMu.Lock()
		if share, ok := spillShares[handle]; ok {
			share.cap = bytes
		}
		spillMu.Unlock()
	}
	return true
}

// spillCaps are the caps of handles spilling used with left bytes of the
// budget free: the ones spilling share it, an idle one gets what it would if
// it started now.
func spillCaps(used []int64, left, most int64) []int64 {
	left = max(left, 0)
	var spilling int64
	for _, bytes := range used {
		if bytes > spillSlack {
			spilling++
		}
	}
	caps := make([]int64, len(used))
	for i, bytes := range used {
		if bytes > spillSlack {
			caps[i] = min(most, max(minSpillGrant, bytes+max(spillSlack, left/spilling)))
			continue
		}
		caps[i] = min(most, max(minSpillGrant, left/(spilling+1)))
	}
	return caps
}

func setSpillCap(ctx context.Context, db *sql.DB, bytes int64) error {
	// Rounded up: a cap below what is spilled is refused.
	setting := fmt.Sprintf("SET max_temp_directory_size = '%dMB'", (bytes+999_999)/1_000_000)
	if _, err := db.ExecContext(ctx, setting); err != nil {
		return fmt.Errorf("failed to cap the duckdb spill size: %w", err)
	}
	return nil
}

// spilledOnDisk is what all handles' spill files take now.
func spilledOnDisk() int64 {
	spillMu.Lock()
	dirs := make([]string, 0, len(spillGrants)+len(spillShares))
	for dir := range spillGrants {
		dirs = append(dirs, dir)
	}
	for _, share := range spillShares {
		dirs = append(dirs, share.dir)
	}
	spillMu.Unlock()
	var size int64
	for _, dir := range dirs {
		size += directorySize(dir)
	}
	return size
}

// directorySize is the size of the files directly in dir (0 when it is gone).
func directorySize(dir string) int64 {
	if dir == "" {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var size int64
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && !info.IsDir() {
			size += info.Size()
		}
	}
	return size
}
