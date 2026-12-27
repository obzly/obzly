package segments

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// coldCacheLowWaterMarkRatio: eviction frees down to this fraction of
// maxBytes, so a cache sitting at the limit doesn't run a pass on every call.
const coldCacheLowWaterMarkRatio = 0.9

const (
	downloadSuffix = ".parquet.tmp"
	// downloadGrace is longer than any pause of a running download.
	downloadGrace = 2 * detachedFetchTimeout
)

// cachedSegmentFile is one entry EvictColdCache considers for eviction.
type cachedSegmentFile struct {
	path    string
	size    int64
	modTime int64 // unix nanos - os.FileInfo.ModTime().UnixNano()
}

// EvictColdCache enforces maxBytes on cacheDir, the local cache of
// object-storage segments. Every file there is a re-downloadable copy, so
// deleting one is always safe.
//
// LRU by mtime, not atime (often disabled): resolveFile touches mtime on
// download and on every hit. With download time alone, the newest data was
// evicted first, even a file a running query had just resolved.
//
// Safe to run concurrently with itself and with downloads: a deleted file
// re-requested by a query is just a cache miss. Files a running query has
// resolved are never deleted (isHeld), so the cache can stay over maxBytes
// by what running queries read; each query's scan budget bounds that.
func EvictColdCache(cacheDir string, maxBytes int64) error {
	if maxBytes <= 0 {
		return fmt.Errorf("maxBytes must be positive, got %d", maxBytes)
	}
	walkStarted := time.Now()
	files, totalSize, err := listColdCache(cacheDir)
	if err != nil {
		return err
	}
	index := cacheIndexFor(cacheDir)
	index.resync(files, walkStarted)
	if totalSize <= maxBytes {
		return nil
	}
	return evictOldest(files, totalSize, int64(float64(maxBytes)*coldCacheLowWaterMarkRatio), index.forget)
}

// freeColdCache evicts the least recently used files until bytes are freed
// (or only held files are left), from the cache's index (coldCacheIndex).
func freeColdCache(cacheDir string, bytes int64) error {
	return evictIndexed(cacheDir, bytes)
}

// listColdCache is every file in cacheDir with the disk it takes.
func listColdCache(cacheDir string) ([]cachedSegmentFile, int64, error) {
	var files []cachedSegmentFile
	var totalSize int64

	err := filepath.WalkDir(cacheDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil // cacheDir (or a file within it) vanished mid-walk - nothing to do
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil // deleted between being listed and stat'd (e.g. raced with another evictor) - skip it
			}
			return err
		}

		// A download being written: makeRoom counts it, and evicting it would
		// fail the query waiting for it. One left by a crash ages into view.
		if strings.HasSuffix(path, downloadSuffix) && time.Since(info.ModTime()) < downloadGrace {
			return nil
		}

		// A column-only (sparse) file takes only the disk its fetched
		// columns do (partial.go).
		size := allocatedSize(info)
		files = append(files, cachedSegmentFile{
			path:    path,
			size:    size,
			modTime: info.ModTime().UnixNano(),
		})
		totalSize += size
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil // cold tier configured but nothing downloaded into it yet
		}
		return nil, 0, fmt.Errorf("failed to walk cold cache directory %q: %w", cacheDir, err)
	}
	return files, totalSize, nil
}

// evictOldest removes files, least recently used first, until totalSize is
// at most targetSize, calling removed for each. Files a running query holds
// stay.
func evictOldest(files []cachedSegmentFile, totalSize, targetSize int64, removed func(string)) error {
	sort.Slice(files, func(i, j int) bool { return files[i].modTime < files[j].modTime })

	var lastErr error
	for _, f := range files {
		if totalSize <= targetSize {
			break
		}
		held, err := removeUnheld(f.path)
		if held {
			continue
		}
		if err != nil {
			if os.IsNotExist(err) {
				removed(f.path)
				totalSize -= f.size // already gone (a concurrent evictor, or a fresh redownload's Rename raced this one) - still counts as freed
				continue
			}
			lastErr = fmt.Errorf("failed to remove cached segment %q: %w", f.path, err)
			continue
		}
		removed(f.path)
		totalSize -= f.size
	}

	return lastErr
}
