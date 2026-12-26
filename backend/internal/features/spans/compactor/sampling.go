package spans_compactor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage/segments"
	obzly_sampling "obzly/internal/util/sampling"

	"github.com/google/uuid"
)

// traceListsDir holds a trace list per segment and condition, under its
// project. To the scratch limit these are segment files without a catalog row:
// the ones unused for two hours go when it needs room.
const traceListsDir = "kept_traces"

// traceListLife: a day is merged within hours of its end, mostly.
const traceListLife = 48 * time.Hour

// traceListSweepEvery: how often the unused ones are looked for.
const traceListSweepEvery = time.Hour

var (
	// siblingColumns are what sampling reads of a day's other files.
	siblingColumns = []string{"trace_id", "status_code", "start_time", "end_time"}
	// errDayChanged: a file of the day was replaced since it was listed, or
	// isn't uploaded yet. The next pass lists it again.
	errDayChanged = errors.New("the day's segments changed")
	errTraceList  = errors.New("failed to list a segment's traces to keep")
)

// samplingFilter keeps a span when its trace hashes under the rate, has no
// id, or - anywhere in its day's files (siblings, every level) - has an
// error or slow span. Every merge of that day, in any pass or replica,
// decides each trace the same way, so a trace is kept or dropped whole.
// The hash (util/sampling) is the one log head sampling uses, and unlike
// DuckDB's hash() the same on every version.
//
// Of files outside group it reads the list of traces they keep, made once: a
// day is several merges, and whole it may be larger than the data volume. The
// ones that can't be read are added to unreadable. Lists are the files the
// condition reads, for deleting them when the merge fails.
func (c *SpanCompactor) samplingFilter(
	siblings, group []*segments.SegmentRecord, unreadable map[uuid.UUID]bool, sampling spans_core.SpanSampling,
) (where string, whereArgs []any, lists []string, err error) {
	own := make(map[uuid.UUID]bool, len(group))
	paths := make([]string, len(group))
	for i, record := range group {
		own[record.ID] = true
		paths[i] = record.Path
	}
	for {
		keep, keepArgs := keepCondition(siblings, unreadable, sampling)
		lists, complete, err := c.traceLists(siblings, own, unreadable, keep, keepArgs)
		if err != nil {
			return "", nil, nil, err
		}
		if !complete {
			continue // the condition depends on what is unreadable
		}
		files, args := segments.ParquetFilesExpr(paths)
		where = "coalesce(trace_id, '') = '' OR " + obzly_sampling.SQLBucket("trace_id") + " < ? " +
			"OR trace_id IN (SELECT trace_id FROM " + files + " WHERE " + keep + ")"
		whereArgs = append(append([]any{obzly_sampling.Threshold(sampling.Rate)}, args...), keepArgs...)
		if len(lists) > 0 {
			files, args := segments.ParquetFilesExpr(lists)
			where += " OR trace_id IN (SELECT trace_id FROM " + files + ")"
			whereArgs = append(whereArgs, args...)
		}
		return where, whereArgs, lists, nil
	}
}

// keepCondition matches the spans that have their whole trace kept.
//
// An unreadable sibling may hold a trace's only error, so every trace with a
// readable span overlapping its time is kept too: failing instead would keep
// the day from ever merging.
func keepCondition(
	siblings []*segments.SegmentRecord, unreadable map[uuid.UUID]bool, sampling spans_core.SpanSampling,
) (string, []any) {
	keep := "status_code = ?"
	args := []any{string(spans_core.StatusCodeError)}
	if sampling.SlowMs > 0 {
		keep += " OR date_diff('millisecond', start_time, end_time) >= ?"
		args = append(args, sampling.SlowMs)
	}
	for _, record := range siblings {
		if unreadable[record.ID] {
			// The catalog's times are rounded to microseconds, start_time isn't.
			keep += " OR (greatest(start_time, end_time) >= ? AND start_time <= ?)"
			args = append(args, record.MinTime.Add(-time.Millisecond), record.MaxTime.Add(time.Millisecond))
		}
	}
	return "(" + keep + ")", args
}

// traceLists is the trace list files of siblings other than own, written
// where missing. Not complete: one more was added to unreadable.
func (c *SpanCompactor) traceLists(
	siblings []*segments.SegmentRecord, own, unreadable map[uuid.UUID]bool, keep string, keepArgs []any,
) (lists []string, complete bool, err error) {
	sum := sha256.Sum256([]byte(keep + fmt.Sprint(keepArgs...)))
	suffix := "_" + hex.EncodeToString(sum[:8]) + ".parquet"
	complete = true
	for _, record := range siblings {
		if own[record.ID] || unreadable[record.ID] {
			continue
		}
		path := filepath.Join(c.traceListDir(record.ProjectID), record.ID.String()+suffix)
		readable, err := c.writeTraceList(record, path, keep, keepArgs)
		if err != nil {
			return nil, false, err
		}
		if !readable {
			markUnreadable(record, unreadable)
			complete = false
			continue
		}
		lists = append(lists, path)
	}
	return lists, complete, nil
}

func (c *SpanCompactor) traceListDir(projectID uuid.UUID) string {
	return filepath.Join(c.dataDir, traceListsDir, projectID.String())
}

// writeTraceList writes the ids of record's traces matching keep to path,
// unless it is there. False: record is damaged or gone for good.
func (c *SpanCompactor) writeTraceList(
	record *segments.SegmentRecord, path, keep string, keepArgs []any,
) (readable bool, err error) {
	now := time.Now()
	if os.Chtimes(path, now, now) == nil {
		return true, nil
	}
	defer segments.HoldLocalFiles(record)()
	source, cleanUp, err := c.traceColumns(record, path)
	defer cleanUp()
	if err != nil {
		return false, err
	}
	if source == nil {
		return false, c.stillListed(record)
	}
	files, args := segments.ParquetFilesExpr([]string{source.Path})
	err = c.compactor.CopyQuery("SELECT DISTINCT trace_id FROM "+files+" WHERE trace_id <> '' AND "+keep,
		append(args, keepArgs...), path)
	if err == nil {
		return true, nil
	}
	if c.compactor.Unreadable(source, siblingColumns...) {
		return false, c.stillListed(record)
	}
	return false, fmt.Errorf("%w: segment %s: %w", errTraceList, record.ID, err)
}

// traceColumns is record with the path of a file holding its siblingColumns:
// its own if that is on this disk, else one fetched beside path, which cleanUp
// (never nil) deletes. Nil: record is gone for good.
func (c *SpanCompactor) traceColumns(
	record *segments.SegmentRecord, path string,
) (source *segments.SegmentRecord, cleanUp func(), err error) {
	cleanUp = func() {}
	if _, err := os.Stat(record.Path); err == nil {
		return record, cleanUp, nil
	}
	if c.objectStore == nil {
		return nil, cleanUp, nil
	}
	if record.ObjectKey == "" {
		return nil, cleanUp, errDayChanged
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, cleanUp, err
	}
	fetched := *record
	// Not shared with another pass, which would cut the file under this one's
	// query. The suffix has CleanupStaleTempFiles delete it after a crash.
	fetched.Path = strings.TrimSuffix(path, ".parquet") + "_" + uuid.NewString()[:8] + ".parquet.tmp"
	ctx, cancel := context.WithTimeout(context.Background(), segments.TransferTimeout(record.SizeBytes))
	defer cancel()
	err = segments.FetchColumns(ctx, c.objectStore, record, siblingColumns, fetched.Path)
	if err == nil {
		return &fetched, func() { _ = os.Remove(fetched.Path) }, nil
	}
	_ = os.Remove(fetched.Path)
	if errors.Is(err, segments.ErrScratchFull) {
		return nil, cleanUp, err
	}
	// Gone, damaged or a failed download: the whole file tells which.
	ready, err := segments.EnsureLocalFiles(context.Background(), c.objectStore, []*segments.SegmentRecord{record})
	switch {
	case segments.IsNotFound(err):
		return nil, cleanUp, nil
	case err != nil:
		return nil, cleanUp, err
	case !ready:
		return nil, cleanUp, segments.ErrScratchFull
	}
	return record, func() { _ = os.Remove(record.Path) }, nil
}

// stillListed is errDayChanged when record was replaced since the day was
// listed (the legacy rewrite deletes its source at once): its spans are in
// another file.
func (c *SpanCompactor) stillListed(record *segments.SegmentRecord) error {
	listed, err := c.segmentRepo.Exists(record)
	if err != nil {
		return fmt.Errorf("failed to look up segment %s: %w", record.ID, err)
	}
	if !listed {
		return errDayChanged
	}
	return nil
}

// deleteOldTraceLists deletes trace lists no merge used lately, of every
// project: one deleted or compacted by another worker now has no pass here.
func (c *SpanCompactor) deleteOldTraceLists() {
	now, last := time.Now(), c.traceListsSwept.Load()
	if now.Sub(time.Unix(0, last)) < traceListSweepEvery || !c.traceListsSwept.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	root := filepath.Join(c.dataDir, traceListsDir)
	projects, err := os.ReadDir(root)
	if err != nil {
		return // none
	}
	for _, project := range projects {
		dir := filepath.Join(root, project.Name())
		lists, _ := os.ReadDir(dir)
		for _, list := range lists {
			if info, err := list.Info(); err == nil && now.Sub(info.ModTime()) > traceListLife {
				_ = os.Remove(filepath.Join(dir, list.Name()))
			}
		}
	}
}
