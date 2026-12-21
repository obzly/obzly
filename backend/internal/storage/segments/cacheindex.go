package segments

import (
	"cmp"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// coldCacheIndex is the last use of every file in one cold cache directory,
// so a download short of room picks what to evict without walking the
// directory: with tens of thousands of cached files that walk ran under
// makeRoomMu, and every other download waited on it. One walk seeds it;
// downloads and cache hits keep it current, and each periodic
// EvictColdCache walk resyncs it (files nothing noted, e.g. token filters,
// join then).
type coldCacheIndex struct {
	mu     sync.Mutex
	seeded bool
	used   map[string]int64 // path -> last use, unix nanos
}

var coldCacheIndexes sync.Map // cacheDir -> *coldCacheIndex

// walkColdCache lists a cache directory (a variable so tests count walks).
var walkColdCache = listColdCache

func cacheIndexFor(cacheDir string) *coldCacheIndex {
	index, _ := coldCacheIndexes.LoadOrStore(cacheDir, &coldCacheIndex{used: map[string]int64{}})
	typed, _ := index.(*coldCacheIndex)
	return typed
}

// noteCacheUse records that path in cacheDir was written or read at.
func noteCacheUse(cacheDir, path string, at time.Time) {
	index := cacheIndexFor(cacheDir)
	index.mu.Lock()
	defer index.mu.Unlock()
	index.used[path] = at.UnixNano()
}

// resync replaces the index with a walk's files, keeping uses noted since
// the walk started (a download it raced).
func (i *coldCacheIndex) resync(files []cachedSegmentFile, walkStarted time.Time) {
	used := make(map[string]int64, len(files))
	for _, file := range files {
		used[file.path] = file.modTime
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for path, at := range i.used {
		if at >= walkStarted.UnixNano() {
			used[path] = max(used[path], at)
		}
	}
	i.used, i.seeded = used, true
}

func (i *coldCacheIndex) forget(path string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.used, path)
}

// leastRecentlyUsed is the indexed paths, least recently used first.
func (i *coldCacheIndex) leastRecentlyUsed() []string {
	i.mu.Lock()
	type entry struct {
		path string
		at   int64
	}
	entries := make([]entry, 0, len(i.used))
	for path, at := range i.used {
		entries = append(entries, entry{path, at})
	}
	i.mu.Unlock()
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.at, b.at), strings.Compare(a.path, b.path))
	})
	paths := make([]string, len(entries))
	for n, e := range entries {
		paths[n] = e.path
	}
	return paths
}

// evictIndexed removes the least recently used indexed files of cacheDir,
// except held ones, until bytes are freed or none are left. Only the
// evicted files are stat'ed (for the disk they take).
func evictIndexed(cacheDir string, bytes int64) error {
	index := cacheIndexFor(cacheDir)
	index.mu.Lock()
	seeded := index.seeded
	index.mu.Unlock()
	if !seeded {
		walkStarted := time.Now()
		files, _, err := walkColdCache(cacheDir)
		if err != nil {
			return err
		}
		index.resync(files, walkStarted)
	}

	var freed int64
	var lastErr error
	for _, path := range index.leastRecentlyUsed() {
		if freed >= bytes {
			break
		}
		if isHeld(path) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			index.forget(path)
			continue
		}
		size := allocatedSize(info)
		if strings.HasSuffix(path, partialSuffix) {
			_ = os.Remove(path + partialMeta)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			lastErr = err
			continue
		}
		index.forget(path)
		freed += size
	}
	return lastErr
}
