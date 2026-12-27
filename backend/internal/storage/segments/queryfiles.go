package segments

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"obzly/internal/util/logger"
)

// errResultsFull is ErrScratchFull for what a query writes, not reads.
type errResultsFull struct{}

func (errResultsFull) Error() string {
	return "the results this query collects don't fit on this replica's scratch disk (Out of Memory)"
}

func (errResultsFull) Is(target error) bool { return target == ErrScratchFull }

// ErrResultsFull stopped the query whose results took most of a full data
// volume. In halves it would collect as much, so it isn't split.
var ErrResultsFull error = errResultsFull{}

// queryFiles are the running queries' result files and directories.
var queryFiles = struct {
	sync.Mutex
	running map[*queryFile]struct{}
}{running: map[*queryFile]struct{}{}}

type queryFile struct {
	// query is shared by the files of one query ("" for none).
	query   string
	path    string
	stop    context.CancelCauseFunc
	stopped bool
}

// StopWhenFull returns a context that ends with ErrResultsFull as its cause
// when the data volume is full and path, a file or directory of results the
// query writes, takes the most of it. done must be called once path is no
// longer written. The files of one query are counted and stopped together.
func StopWhenFull(ctx context.Context, query, path string) (stoppable context.Context, done func()) {
	stoppable, stop := context.WithCancelCause(ctx)
	file := &queryFile{query: query, path: path, stop: stop}
	queryFiles.Lock()
	queryFiles.running[file] = struct{}{}
	queryFiles.Unlock()
	return stoppable, func() {
		queryFiles.Lock()
		delete(queryFiles.running, file)
		queryFiles.Unlock()
		stop(nil)
	}
}

// WritingQueryFile: a query is still writing the file at path.
func WritingQueryFile(path string) bool {
	queryFiles.Lock()
	defer queryFiles.Unlock()
	for file := range queryFiles.running {
		if path == file.path || path == unfinished(file.path) {
			return true
		}
	}
	return false
}

// StoppedForRoom is ErrResultsFull when StopWhenFull ended ctx, else err.
func StoppedForRoom(ctx context.Context, err error) error {
	if err != nil && context.Cause(ctx) == ErrResultsFull {
		return ErrResultsFull
	}
	return err
}

// stopLargestQuery stops the query with the most results, unless they are
// less than least: something else fills the volume. One at a time: its files
// go when it ends.
func stopLargestQuery(least int64) {
	queryFiles.Lock()
	defer queryFiles.Unlock()
	files := map[string][]*queryFile{}
	sizes := map[string]int64{}
	for file := range queryFiles.running {
		if file.stopped {
			return
		}
		key := file.query
		if key == "" {
			key = file.path
		}
		files[key] = append(files[key], file)
		sizes[key] += file.size()
	}
	var largest string
	size := least - 1
	for key, bytes := range sizes {
		if bytes > size {
			largest, size = key, bytes
		}
	}
	if len(files[largest]) == 0 {
		return
	}
	logger.GetLogger().Warn("The data volume is full: stopped the query with the largest results",
		"resultsMB", size>>20)
	for _, file := range files[largest] {
		file.stopped = true
		file.stop(ErrResultsFull)
	}
}

// size counts DuckDB's name for a file it is still writing too.
func (f *queryFile) size() int64 {
	size := sizeWithout(f.path, nil)
	if info, err := os.Stat(unfinished(f.path)); err == nil {
		size += allocatedSize(info)
	}
	return size
}

// RemoveQueryFile removes what a failed statement wrote to path.
func RemoveQueryFile(path string) {
	_ = os.Remove(path)
	_ = os.Remove(unfinished(path))
}

// unfinished is DuckDB's name for path until it is complete.
func unfinished(path string) string {
	return filepath.Join(filepath.Dir(path), "tmp_"+filepath.Base(path))
}
