package segments

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

const (
	// scratchReserveShare of the scratch limit stays free for what no share
	// covers: the tail's files, results on their way to an api pod.
	scratchReserveShare = 10
	// scratchHeadroomShare of it stays free beside files that have outgrown
	// that: they grow on until the next check.
	scratchHeadroomShare = 20
	// segmentsShare of it (after query results) is kept for segment files on
	// a worker: ones not uploaded yet, and what merges read and write (up to
	// 2 GB each).
	segmentsShare = 2
	// scratchReserveMost: however large the query results may get, half of
	// the limit is left for the cache and spill files.
	scratchReserveMost = 2
)

// ErrScratchFull: the cold segments that running queries read leave no room
// under the scratch limit for another. Its text says "Out of Memory", which
// is how a query's caller recognises one that should be split or narrowed,
// also from another replica.
var ErrScratchFull = errors.New(
	"not enough scratch disk left on this replica for the stored segments this query reads (Out of Memory)")

// ScratchOptions is what a process keeps on its data volume.
type ScratchOptions struct {
	// Size is the volume's limit ("20Gi", "20GB").
	Size    string
	DataDir string
	// CacheMax and Results are the most the cold cache and query results may
	// take without a limit.
	CacheMax, Results int64
	// WritesSegments: a worker. Local copies of uploaded segments are then
	// deleted when they outgrow their share, so it needs object storage.
	WritesSegments bool
	// OneSpillingHandle: a querier runs everything on one DuckDB, which can't
	// use more than one handle's spill cap.
	OneSpillingHandle bool
}

// ScratchShares is how a scratch limit is split.
type ScratchShares struct {
	Limit, Spill, Cache, Results int64
	// Segments is the share of segment files (0: not a worker).
	Segments int64

	dataDir string
}

// scratch is the split SetScratchLimit made (nil: no limit).
var scratch atomic.Pointer[ScratchShares]

// SetScratchLimit fits what this process keeps on its data volume into
// options.Size: the spill budget, the cold cache and query results are cut so
// that together they stay under it. A pod can't see its emptyDir's sizeLimit
// (the volume reports the node's disk), and kubelet evicts it for passing it.
// Call it at startup, after SetSpillBudget; WatchScratch then keeps to it.
func SetScratchLimit(options ScratchOptions) (ScratchShares, error) {
	limit := diskSizeBytes(options.Size)
	if limit <= 0 {
		return ScratchShares{}, fmt.Errorf("%q is not a size such as 20Gi or 20GB", options.Size)
	}
	spillMu.Lock()
	budget := spillBudgetLocked()
	spillMu.Unlock()
	if options.OneSpillingHandle {
		budget = min(budget, maxSpillBytes())
	}
	shares := fitScratch(limit, budget, options.CacheMax, options.Results, options.WritesSegments)
	shares.dataDir = options.DataDir
	setSpillBudgetBytes(shares.Spill)
	scratch.Store(&shares)
	return shares, nil
}

// ScratchResultsLimit is maxBytes, or the query results' part of the scratch
// limit when that is less.
func ScratchResultsLimit(maxBytes int64) int64 {
	if shares := scratch.Load(); shares != nil {
		return min(maxBytes, shares.Results)
	}
	return maxBytes
}

// fitScratch splits limit: each of spill and cache gets what it asks for up
// to half of the room, and what the other leaves.
func fitScratch(limit, spill, cache, results int64, writesSegments bool) ScratchShares {
	reserve := limit / scratchReserveShare
	results = min(results, limit/scratchReserveMost-reserve)
	var segments int64
	if writesSegments {
		segments = (limit - results) / segmentsShare
		reserve = segments
	}
	room := limit - reserve - results
	spill = min(spill, room-min(cache, room/2))
	return ScratchShares{
		Limit: limit, Spill: spill, Cache: min(cache, room-spill), Results: results, Segments: segments,
	}
}

// overflow is how far the cache at cacheBytes, with what spill files have or
// may take and the other files on the volume, outgrows the limit (0 or less:
// it fits). The cache may pass its part by files queries hold while the
// others leave theirs unused.
func (s *ScratchShares) overflow(cacheBytes int64) int64 {
	others := max(otherScratch.Load()+segmentsExpected.Load()+s.Limit/scratchHeadroomShare, s.Limit/scratchReserveShare)
	return cacheBytes + reservedSpill() + others - (s.Limit - s.Results)
}

// CacheDir is where the cold segment cache is under a data directory.
func CacheDir(dataDir string) string {
	return filepath.Join(dataDir, "cache")
}

// QueryJobsDir is where query job results are under a data directory.
func QueryJobsDir(dataDir string) string {
	return filepath.Join(dataDir, "query-jobs")
}

// diskSizeBytes reads a size as DuckDB does ("20GB") or as Kubernetes does
// ("20Gi", "20G", a number of bytes, which Helm may print as 2.1e+10); 0 for
// anything else.
func diskSizeBytes(size string) int64 {
	size = strings.TrimSpace(size)
	if bytes, err := strconv.ParseFloat(size, 64); err == nil {
		if bytes > 0 && bytes < math.MaxInt64/2 {
			return int64(bytes)
		}
		return 0
	}
	if size != "" && strings.ContainsRune("KkMGTi", rune(size[len(size)-1])) {
		size += "B"
	}
	return MemoryLimitBytes(size)
}
