package segments

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"
)

// maxHold bounds a hold whose query never ends its context: past the
// longest query job (QUERY_JOB_TIMEOUT_SECONDS is at most an hour).
const maxHold = 70 * time.Minute

// heldFiles counts the running queries that resolved each cached file.
// EvictColdCache skips them: a query job's SQL table resolved its files, then
// lost one to an eviction pass before DuckDB opened it, because a 6-hour
// table needed more than the whole cache.
var heldFiles = struct {
	sync.Mutex
	counts map[string]int
}{counts: map[string]int{}}

// holdUntilDone returns hold(path), which keeps path out of eviction until
// ctx ends (or maxHold passes).
func holdUntilDone(ctx context.Context) func(path string) {
	var mu sync.Mutex
	var paths []string
	released := false
	release := func() {
		mu.Lock()
		if released {
			mu.Unlock()
			return
		}
		released = true
		held := paths
		mu.Unlock()
		heldFiles.Lock()
		defer heldFiles.Unlock()
		for _, path := range held {
			if heldFiles.counts[path]--; heldFiles.counts[path] <= 0 {
				delete(heldFiles.counts, path)
			}
		}
	}
	timer := time.AfterFunc(maxHold, release)
	context.AfterFunc(ctx, func() {
		timer.Stop()
		release()
	})
	return func(path string) {
		mu.Lock()
		defer mu.Unlock()
		if released {
			return
		}
		paths = append(paths, path)
		heldFiles.Lock()
		heldFiles.counts[path]++
		heldFiles.Unlock()
	}
}

// holdWhile keeps paths out of eviction until the returned release is
// called: a file being downloaded or extended, which another download's
// makeRoom would otherwise delete under it when the disk is short of room.
func holdWhile(paths ...string) func() {
	heldFiles.Lock()
	for _, path := range paths {
		heldFiles.counts[path]++
	}
	heldFiles.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			heldFiles.Lock()
			defer heldFiles.Unlock()
			for _, path := range paths {
				if heldFiles.counts[path]--; heldFiles.counts[path] <= 0 {
					delete(heldFiles.counts, path)
				}
			}
		})
	}
}

// removeUnheld deletes a cached file, and a partial file's column list,
// unless a running query reads it. Checked and deleted under one lock: a
// query that holds the file after it finds it gone, and downloads it.
func removeUnheld(path string) (held bool, err error) {
	heldFiles.Lock()
	defer heldFiles.Unlock()
	if heldFiles.counts[strings.TrimSuffix(path, partialMeta)] > 0 {
		return true, nil
	}
	if strings.HasSuffix(path, partialSuffix) {
		_ = os.Remove(path + partialMeta)
	}
	return false, os.Remove(path)
}

// isHeld: a running query reads path (a partial file's column list goes with it).
func isHeld(path string) bool {
	heldFiles.Lock()
	defer heldFiles.Unlock()
	return heldFiles.counts[strings.TrimSuffix(path, partialMeta)] > 0
}
