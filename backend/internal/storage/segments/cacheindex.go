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
// EvictColdCache walk resyncs it (files nothing noted join then).
type coldCacheIndex struct {
	// seeding is held while the first walk runs.
	seeding sync.Mutex

	mu     sync.Mutex
	seeded bool
	files  map[string]cacheUse
	// bytes is the files' sizes; expected, what is being downloaded or waits
	// for room; admitted, the part of it that got room.
	bytes, expected, admitted int64
}

// cacheUse is one cached file's last use (unix nanos) and the disk it takes.
type cacheUse struct {
	at, size int64
}

var coldCacheIndexes sync.Map // cacheDir -> *coldCacheIndex

// walkColdCache lists a cache directory (a variable so tests count walks).
var walkColdCache = listColdCache

func cacheIndexFor(cacheDir string) *coldCacheIndex {
	index, _ := coldCacheIndexes.LoadOrStore(cacheDir, &coldCacheIndex{files: map[string]cacheUse{}})
	typed, _ := index.(*coldCacheIndex)
	return typed
}

// noteCacheUse records that path in cacheDir was read at.
func noteCacheUse(cacheDir, path string, at time.Time) {
	index := cacheIndexFor(cacheDir)
	index.mu.Lock()
	defer index.mu.Unlock()
	index.setLocked(path, cacheUse{at.UnixNano(), index.files[path].size})
}

// noteCacheWrite records that path in cacheDir was written, grew or was
// removed at.
func noteCacheWrite(cacheDir, path string, at time.Time) {
	index := cacheIndexFor(cacheDir)
	info, err := os.Stat(path)
	if err != nil {
		index.forget(path)
		return
	}
	size := allocatedSize(info)
	index.mu.Lock()
	defer index.mu.Unlock()
	index.setLocked(path, cacheUse{at.UnixNano(), size})
}

func (i *coldCacheIndex) setLocked(path string, use cacheUse) {
	i.bytes += use.size - i.files[path].size
	i.files[path] = use
}

// expect adds a download's bytes until its file is noted (then -bytes).
func (i *coldCacheIndex) expect(bytes int64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.expected += bytes
}

// total is the disk the cache takes, with what is being downloaded.
// admit counts bytes expected before as sure to be written.
func (i *coldCacheIndex) admit(bytes int64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.admitted += bytes
}

// onDisk is total without the downloads still waiting for room, which may
// all be refused.
func (i *coldCacheIndex) onDisk() int64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.bytes + i.admitted
}

func (i *coldCacheIndex) total() int64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.bytes + i.expected
}

// seed walks cacheDir if nothing has yet: until then the files an earlier
// run left behind (a container restart keeps the volume) aren't known.
func (i *coldCacheIndex) seed(cacheDir string) error {
	i.seeding.Lock()
	defer i.seeding.Unlock()
	i.mu.Lock()
	seeded := i.seeded
	i.mu.Unlock()
	if seeded {
		return nil
	}
	walkStarted := time.Now()
	files, _, err := walkColdCache(cacheDir)
	if err != nil {
		return err
	}
	i.resync(files, walkStarted)
	return nil
}

// resync replaces the index with a walk's files, keeping uses noted since
// the walk started (a download it raced).
func (i *coldCacheIndex) resync(files []cachedSegmentFile, walkStarted time.Time) {
	walked := make(map[string]cacheUse, len(files))
	for _, file := range files {
		walked[file.path] = cacheUse{file.modTime, file.size}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for path, use := range walked {
		// Columns being fetched into it are in expected until its fetch ends
		// and notes its size.
		if i.seeded && strings.HasSuffix(path, partialSuffix) && isHeld(path) {
			walked[path] = cacheUse{use.at, i.files[path].size}
		}
	}
	for path, use := range i.files {
		if use.at >= walkStarted.UnixNano() {
			walked[path] = cacheUse{max(walked[path].at, use.at), max(walked[path].size, use.size)}
		}
	}
	i.files, i.bytes, i.seeded = walked, 0, true
	for _, use := range walked {
		i.bytes += use.size
	}
}

func (i *coldCacheIndex) forget(path string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.bytes -= i.files[path].size
	delete(i.files, path)
}

// leastRecentlyUsed is the indexed paths, least recently used first.
func (i *coldCacheIndex) leastRecentlyUsed() []string {
	i.mu.Lock()
	type entry struct {
		path string
		at   int64
	}
	entries := make([]entry, 0, len(i.files))
	for path, use := range i.files {
		entries = append(entries, entry{path, use.at})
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
	if err := index.seed(cacheDir); err != nil {
		return err
	}

	var freed int64
	var lastErr error
	for _, path := range index.leastRecentlyUsed() {
		if freed >= bytes {
			break
		}
		info, err := os.Stat(path)
		if err != nil {
			index.forget(path)
			continue
		}
		size := allocatedSize(info)
		held, err := removeUnheld(path)
		if held {
			continue
		}
		if err != nil && !os.IsNotExist(err) {
			lastErr = err
			continue
		}
		index.forget(path)
		freed += size
	}
	return lastErr
}
