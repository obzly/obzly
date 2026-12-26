package segments

import (
	"os"
	"path/filepath"
	"sync"

	"obzly/internal/util/logger"
)

const (
	// coldCacheVolumeShare caps the cold cache at this share of its volume,
	// whatever COLD_CACHE_MAX_SIZE_MB says: the rest is spill files and query
	// results. A 32 GiB cap on a 40 GiB querier volume left too little, and
	// searches failed with "no space left on device".
	coldCacheVolumeShare = 0.7
	// downloadReserveShare of the volume (at least minDownloadReserve) is
	// kept free when a download needs room, by evicting older cached files.
	downloadReserveShare       = 0.1
	minDownloadReserve   int64 = 1 << 30
)

// diskSpaceOf is diskSpace; a test fakes a nearly full disk with it.
var diskSpaceOf = diskSpace

// makeRoomMu: one eviction at a time when downloads run short of room.
var makeRoomMu sync.Mutex

// ColdCacheLimit is maxBytes, or coldCacheVolumeShare of the volume holding
// cacheDir or its part of the scratch limit when that is less.
func ColdCacheLimit(cacheDir string, maxBytes int64) int64 {
	if shares := scratch.Load(); shares != nil {
		maxBytes = min(maxBytes, shares.Cache)
	}
	if total, _, ok := diskSpaceOf(existingDir(cacheDir)); ok && total > 0 {
		return min(maxBytes, int64(float64(total)*coldCacheVolumeShare))
	}
	return maxBytes
}

// makeRoom evicts the least recently used cached files when downloading
// need bytes would leave less than the reserve free, or take the cache past
// its part of the scratch limit. The periodic eviction runs every 10
// minutes; a querier's warm-up downloads gigabytes in seconds. The download
// counts as in the cache until the caller calls done. ErrScratchFull: what
// running queries hold can't be evicted, and leaves no room for it.
func makeRoom(cacheDir string, need int64) (done func(), err error) {
	index := cacheIndexFor(cacheDir)
	index.expect(need)
	admitted := func() (func(), error) {
		index.admit(need)
		return func() {
			index.admit(-need)
			index.expect(-need)
		}, nil
	}
	if shortOfRoom(cacheDir, need) <= 0 {
		return admitted()
	}
	makeRoomMu.Lock()
	defer makeRoomMu.Unlock()
	// Another download may have made room while this one waited.
	short := shortOfRoom(cacheDir, need)
	if short <= 0 {
		return admitted()
	}
	if err := freeColdCache(cacheDir, short); err != nil {
		logger.GetLogger().Warn("Failed to make room in the cold cache", "error", err)
	}
	if shares := scratch.Load(); shares != nil && shares.overflow(index.total()) > 0 {
		index.expect(-need)
		return nil, ErrScratchFull
	}
	return admitted()
}

// shortOfRoom is how many bytes must go for need to fit and leave the
// reserve free (0 or less: it fits, or the disk can't be read). Under a
// scratch limit the cache with its downloads must fit its part too.
func shortOfRoom(cacheDir string, need int64) int64 {
	var short int64
	if shares := scratch.Load(); shares != nil {
		index := cacheIndexFor(cacheDir)
		if err := index.seed(cacheDir); err != nil {
			logger.GetLogger().Warn("Failed to list the cold cache", "error", err)
		}
		// Spill files can pass their part too (every handle gets a minimum):
		// the cache then gives way below its own.
		total := index.total()
		short = max(total-shares.Cache, shares.overflow(total))
	}
	total, free, ok := diskSpaceOf(existingDir(cacheDir))
	if !ok {
		return short
	}
	reserve := max(minDownloadReserve, int64(float64(total)*downloadReserveShare))
	return max(short, need+reserve-free)
}

// existingDir is dir or its nearest ancestor that exists.
func existingDir(dir string) string {
	for {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}
