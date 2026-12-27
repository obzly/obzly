package segments

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"
)

const (
	// localCopyGrace: a local segment file used this recently stays; the next
	// merge often reads it again. What reads one also holds it (HoldLocalFiles).
	localCopyGrace = 15 * time.Minute
	// shortCopyGrace is the same when the volume is short: 15 minutes of
	// ingest can be more than it holds. A merge or query that comes for the
	// file just then downloads it.
	shortCopyGrace = time.Minute
	// unlistedGrace: a file without a catalog row may be a merge still being
	// uploaded (TransferTimeout), which gets its row afterwards.
	unlistedGrace = 2 * time.Hour
	// localLowWater: a sweep frees down to this part of the segments' share.
	localLowWater = 0.9
	// scratchCheckEvery: how often the cache gives way to what grew.
	scratchCheckEvery = time.Second
	// scratchMeasureEvery: how often the other files are measured. Without
	// segments they are few and mostly query results, which grow fast: those
	// replicas measure at every check.
	scratchMeasureEvery = 10 * time.Second
	// scratchWarnEvery: a volume that stays too small is logged this often.
	scratchWarnEvery = 10 * time.Minute
	localCopyBatch   = 500
)

var (
	// otherScratch is what the data volume holds besides the cold cache, query
	// job results and tracked spill files, when last measured.
	otherScratch atomic.Int64
	// keptResults is what query job results take, measured with it.
	keptResults atomic.Int64
	// segmentsMu: one merge at a time makes room, and segmentsExpected is what
	// the running ones may still download and write.
	segmentsMu       sync.Mutex
	segmentsExpected atomic.Int64
	lastScratchWarn  atomic.Int64
)

// WatchScratch keeps the data volume under the scratch limit until ctx ends:
// the cold cache gives way when spill files or segments grow, and a worker's
// local copies of uploaded segments go once they outgrow their share. A worker
// kept every segment it had written or merged until retention, and was evicted
// when they filled its volume.
func WatchScratch(ctx context.Context) {
	shares := scratch.Load()
	if shares == nil || shares.dataDir == "" {
		return
	}
	telemetry.ScratchDiskLimit.Set(float64(shares.Limit))
	cacheDir := CacheDir(shares.dataDir)
	ticker := time.NewTicker(scratchCheckEvery)
	defer ticker.Stop()
	var measured time.Time
	for {
		if shares.Segments == 0 || time.Since(measured) >= scratchMeasureEvery {
			measured = time.Now()
			shares.trimSegments(ctx)
		}
		giveWay(shares, cacheDir)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// trimSegments measures the volume, and frees local copies once the segments
// outgrow their share.
func (s *ScratchShares) trimSegments(ctx context.Context) {
	size := measureOthers(s.dataDir)
	if s.Segments == 0 || size <= s.Segments {
		return
	}
	excess := size - int64(float64(s.Segments)*localLowWater)
	err := freeLocalSegments(ctx, s.dataDir, excess, localCopyGrace)
	if over := measureOthers(s.dataDir) - s.segmentRoom(); over > 0 {
		err = errors.Join(err, freeLocalSegments(ctx, s.dataDir, over, shortCopyGrace))
		measureOthers(s.dataDir)
	}
	if err != nil && ctx.Err() == nil {
		logger.GetLogger().Warn("Failed to delete local copies of uploaded segments", "error", err)
	}
}

// segmentRoom is what segment files can take at most: the volume without the
// cache, which gives way to them.
func (s *ScratchShares) segmentRoom() int64 {
	return s.Limit - s.Results - s.Limit/scratchReserveShare - s.Spill
}

// giveWay evicts cached files while the volume holds more than it may, and
// stops the query with the largest results when that isn't enough: an api
// pod collected more of them than its volume holds.
func giveWay(shares *ScratchShares, cacheDir string) {
	index := cacheIndexFor(cacheDir)
	if err := index.seed(cacheDir); err != nil {
		return // makeRoom logs it
	}
	cached := index.total()
	telemetry.ScratchDiskUsed.WithLabelValues("cache").Set(float64(cached))
	telemetry.ScratchDiskUsed.WithLabelValues("spill").Set(float64(reservedSpill()))
	telemetry.ScratchDiskUsed.WithLabelValues("other").Set(float64(otherScratch.Load()))
	telemetry.ScratchDiskUsed.WithLabelValues("results").Set(float64(keptResults.Load()))
	if shares.overflow(cached) <= 0 {
		return
	}
	makeRoomMu.Lock()
	if over := shares.overflow(index.total()); over > 0 && cached > 0 {
		if err := freeColdCache(cacheDir, over); err != nil {
			logger.GetLogger().Warn("Failed to make room in the cold cache", "error", err)
		}
	}
	makeRoomMu.Unlock()
	// Counted by what is on disk: room that is only reserved doesn't get a
	// pod evicted.
	headroom := shares.Limit / scratchHeadroomShare
	full := func() bool {
		used := index.onDisk() + spilledOnDisk() + keptResults.Load() + otherScratch.Load()
		return used+headroom > shares.Limit
	}
	if !full() {
		return
	}
	// Measured again: a query that ended since took its files with it.
	measureOthers(shares.dataDir)
	if full() {
		stopLargestQuery(headroom)
	}
}

// HoldLocalFiles keeps records' files, where local, from being deleted to make
// room until release is called. Queries hold theirs (holdUntilDone); a merge, a
// rollup or a filter build would otherwise lose them while it reads.
func HoldLocalFiles(records ...*SegmentRecord) (release func()) {
	paths := make([]string, len(records))
	for i, record := range records {
		paths[i] = record.Path
	}
	return holdWhile(paths...)
}

// makeRoomForSegments makes room for bytes of segment files about to be
// written, which count until release is called. False: they don't fit now.
// Spill files' whole share stays free, as the merges start to spill later.
func makeRoomForSegments(ctx context.Context, bytes int64) (release func(), fits bool) {
	shares := scratch.Load()
	if shares == nil || shares.Segments == 0 || bytes == 0 {
		return func() {}, true
	}
	segmentsMu.Lock()
	defer segmentsMu.Unlock()
	cacheDir := CacheDir(shares.dataDir)
	index := cacheIndexFor(cacheDir)
	if err := index.seed(cacheDir); err != nil {
		logger.GetLogger().Warn("Failed to list the cold cache", "error", err)
	}
	needed := bytes + segmentsExpected.Load() + shares.Limit/scratchReserveShare
	short := func() int64 {
		taken := measureOthers(shares.dataDir) + index.total() + max(reservedSpill(), shares.Spill)
		return taken + needed - (shares.Limit - shares.Results)
	}
	if over := short(); over > 0 {
		makeRoomMu.Lock()
		if err := freeColdCache(cacheDir, over); err != nil {
			logger.GetLogger().Warn("Failed to make room in the cold cache", "error", err)
		}
		makeRoomMu.Unlock()
	}
	for _, grace := range []time.Duration{localCopyGrace, shortCopyGrace} {
		if over := short(); over > 0 {
			if err := freeLocalSegments(ctx, shares.dataDir, over, grace); err != nil {
				logger.GetLogger().Warn("Failed to delete local copies of uploaded segments", "error", err)
			}
		}
	}
	if over := short(); over > 0 {
		warnScratchFull(bytes, over, shares.Limit)
		return func() {}, false
	}
	segmentsExpected.Add(bytes)
	return sync.OnceFunc(func() { segmentsExpected.Add(-bytes) }), true
}

// ReserveRoom is makeRoomForSegments for a file downloaded beside them.
func ReserveRoom(ctx context.Context, bytes int64) (release func(), err error) {
	release, fits := makeRoomForSegments(ctx, bytes)
	if !fits {
		return nil, ErrScratchFull
	}
	return release, nil
}

// neverFits: not even an otherwise empty volume has room for bytes of
// segment files.
func neverFits(bytes int64) bool {
	shares := scratch.Load()
	return shares != nil && shares.Segments > 0 && bytes > shares.segmentRoom()
}

func warnScratchFull(needed, short, limit int64) {
	now, last := time.Now().UnixNano(), lastScratchWarn.Load()
	if now-last < int64(scratchWarnEvery) || !lastScratchWarn.CompareAndSwap(last, now) {
		return
	}
	logger.GetLogger().Warn("A merge waits: its segments don't fit on the data volume "+
		"(raise worker.dataSizeLimit or SCRATCH_DISK_LIMIT if this repeats)",
		"segmentsMB", needed>>20, "shortMB", short>>20, "limitMB", limit>>20)
}

// measureOthers measures otherScratch.
func measureOthers(dataDir string) int64 {
	skip := map[string]bool{CacheDir(dataDir): true}
	spillMu.Lock()
	for dir := range spillGrants {
		skip[dir] = true
	}
	for _, share := range spillShares {
		skip[share.dir] = true
	}
	spillMu.Unlock()
	results := sizeWithout(QueryJobsDir(dataDir), skip)
	keptResults.Store(results)
	skip[QueryJobsDir(dataDir)] = true
	size := sizeWithout(dataDir, skip)
	otherScratch.Store(size)
	return size
}

// sizeWithout is what the files under dir take, without the directories skip.
func sizeWithout(dir string, skip map[string]bool) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // files come and go during the walk
		}
		if entry.IsDir() {
			if skip[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := entry.Info(); err == nil {
			size += allocatedSize(info)
		}
		return nil
	})
	return size
}

// useLocalSegments marks records' files used: the ones a merge has just read
// are the last to go.
func useLocalSegments(records []*SegmentRecord) {
	if shares := scratch.Load(); shares == nil || shares.Segments == 0 {
		return
	}
	now := time.Now()
	for _, record := range records {
		_ = os.Chtimes(record.Path, now, now)
	}
}

// localSegment is a segment file at its catalog path.
type localSegment struct {
	path      string
	stream    string
	projectID uuid.UUID
	size      int64
	usedAt    time.Time
}

// freeLocalSegments deletes local segment files that are only copies of an
// uploaded one, or whose segment is gone from the catalog (another worker
// merged it), the least recently used first, until bytes are freed. One used
// within grace stays. One in
// lost_segments was never uploaded: its file is the only copy, and stays.
func freeLocalSegments(ctx context.Context, dataDir string, bytes int64, grace time.Duration) error {
	files, err := listLocalSegments(dataDir)
	if err != nil {
		return err
	}
	now := time.Now()
	files = slices.DeleteFunc(files, func(file localSegment) bool { return now.Sub(file.usedAt) < grace })
	slices.SortFunc(files, func(a, b localSegment) int {
		return cmp.Or(a.usedAt.Compare(b.usedAt), strings.Compare(a.path, b.path))
	})
	var freed int64
	var deleted int
	var errs []error
	for batch := range slices.Chunk(files, localCopyBatch) {
		if freed >= bytes || ctx.Err() != nil {
			break
		}
		uploaded, err := (&SegmentRepository{}).uploadedByPath(batch)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, file := range batch {
			if freed >= bytes {
				break
			}
			isUploaded, listed := uploaded[file.path]
			if listed && !isUploaded || !listed && now.Sub(file.usedAt) < unlistedGrace {
				continue
			}
			removed, err := removeLocalSegment(file.path, grace)
			if err != nil {
				errs = append(errs, err)
			}
			if removed {
				freed += file.size
				deleted++
			}
		}
	}
	if deleted > 0 {
		telemetry.LocalSegmentsFreed.Add(float64(freed))
		logger.GetLogger().Info("Deleted local copies of uploaded segments", "files", deleted, "freedMB", freed>>20)
	}
	return errors.Join(errs...)
}

// removeLocalSegment deletes a segment file and its filters unless something
// reads it (heldFiles) or did within grace.
func removeLocalSegment(path string, grace time.Duration) (bool, error) {
	heldFiles.Lock()
	defer heldFiles.Unlock()
	if heldFiles.counts[path] > 0 {
		return false, nil
	}
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) < grace {
		return false, nil //nolint:nilerr // gone already
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	_ = os.Remove(BloomPath(path))
	_ = os.Remove(TraceBloomPath(path))
	return true, nil
}

// listLocalSegments is every <stream>/<project id>/<name>.parquet of dataDir.
func listLocalSegments(dataDir string) ([]localSegment, error) {
	paths, err := filepath.Glob(filepath.Join(globEscape(dataDir), "*", "*", "*.parquet"))
	if err != nil {
		return nil, err
	}
	files := make([]localSegment, 0, len(paths))
	for _, path := range paths {
		projectDir := filepath.Dir(path)
		projectID, err := uuid.Parse(filepath.Base(projectDir))
		if err != nil || filepath.Dir(projectDir) == QueryJobsDir(filepath.Clean(dataDir)) {
			continue // not a segment: the cache, a query's directory or kept result
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		files = append(files, localSegment{
			path: path, stream: filepath.Base(filepath.Dir(projectDir)), projectID: projectID,
			size: allocatedSize(info), usedAt: info.ModTime(),
		})
	}
	return files, nil
}

// globEscape is path as a pattern that matches only itself.
func globEscape(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}
