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
// cacheDir when that is less.
func ColdCacheLimit(cacheDir string, maxBytes int64) int64 {
	if total, _, ok := diskSpaceOf(existingDir(cacheDir)); ok && total > 0 {
		return min(maxBytes, int64(float64(total)*coldCacheVolumeShare))
	}
	return maxBytes
}

// makeRoom evicts the least recently used cached files when downloading
// need bytes would leave less than the reserve free. The periodic eviction
// runs every 10 minutes; a querier's warm-up downloads gigabytes in seconds.
func makeRoom(cacheDir string, need int64) {
	short := shortOfRoom(cacheDir, need)
	if short <= 0 {
		return
	}
	makeRoomMu.Lock()
	defer makeRoomMu.Unlock()
	// Another download may have made room while this one waited.
	if short = shortOfRoom(cacheDir, need); short <= 0 {
		return
	}
	if err := freeColdCache(cacheDir, short); err != nil {
		logger.GetLogger().Warn("Failed to make room in the cold cache", "error", err)
	}
}

// shortOfRoom is how many bytes must go for need to fit and leave the
// reserve free (0 or less: it fits, or the disk can't be read).
func shortOfRoom(cacheDir string, need int64) int64 {
	total, free, ok := diskSpaceOf(existingDir(cacheDir))
	if !ok {
		return 0
	}
	reserve := max(minDownloadReserve, int64(float64(total)*downloadReserveShare))
	return need + reserve - free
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
