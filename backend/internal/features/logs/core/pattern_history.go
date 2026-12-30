package logs_core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// retiredPatternsLimit bounds the baseline patterns looked up; past it
	// the smallest are missing, and a pattern that could be one is unknown.
	retiredPatternsLimit = 100
	// maxKnownPatterns bounds the patterns remembered (about 200 bytes each).
	maxKnownPatterns = 20_000
	// patternHistoryRetry: a lookup that failed isn't tried again for so
	// long, so that a slow one doesn't run on every count.
	patternHistoryRetry = 10 * time.Minute
)

// PatternSource is what PatternHistoryOf reads: LogRepository, or the
// querier under it.
type PatternSource interface {
	ExecuteGroupWindows(
		ctx context.Context, projectID uuid.UUID, request *GroupWindowsRequestDTO,
	) (*GroupWindowsResponseDTO, error)
	ExecutePatternSamples(
		ctx context.Context, projectID uuid.UUID, request *PatternSamplesRequestDTO,
	) (map[string]PatternSampleDTO, error)
}

type PatternHistoryRequest struct {
	Query *QueryNode
	// Current must start after PatternVersion did.
	Current, Baseline CountWindowDTO
	// Added: patterns of the current range the baseline doesn't have.
	Added      []string
	ScanBudget int64
}

// PatternHistory is what a baseline from before PatternVersion says about
// patterns that seem new against it, because their lines had other hashes.
type PatternHistory struct {
	// Counts is, per current pattern, the baseline's lines of the older
	// patterns that became it.
	Counts map[string]int64
	// New: the added patterns whose lines the baseline has under no hash.
	New map[string]bool
	// Complete: no older pattern was left out of Counts.
	Complete bool
}

// PatternHistoryOf looks the other way round from a pattern's own sample,
// which has one of the many hashes its lines had: it takes the baseline's
// patterns that are gone, and finds from a line of each what that is called
// now. An older pattern that became several counts for one of them; the
// others are not New.
func PatternHistoryOf(
	ctx context.Context, source PatternSource, projectID uuid.UUID, request *PatternHistoryRequest,
) (*PatternHistory, error) {
	if !knownPatterns.mayLookUp(projectID) {
		return nil, fmt.Errorf("pattern history failed less than %s ago", patternHistoryRetry)
	}
	history, err := patternHistoryOf(ctx, source, projectID, request)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) { // the caller left: not a slow lookup
			knownPatterns.failed(projectID)
		}
		return nil, fmt.Errorf("failed to read pattern history: %w", err)
	}
	return history, nil
}

func patternHistoryOf(
	ctx context.Context, source PatternSource, projectID uuid.UUID, request *PatternHistoryRequest,
) (*PatternHistory, error) {
	counted, err := source.ExecuteGroupWindows(ctx, projectID, &GroupWindowsRequestDTO{
		Query: request.Query, GroupField: PatternHashField,
		Windows: []CountWindowDTO{request.Current, request.Baseline},
		Selections: []GroupSelectionDTO{{
			Where: "length(key) > 0 AND w0 = 0 AND w1 > 0", OrderBy: "w1 DESC", Limit: retiredPatternsLimit,
		}},
		ScanBudget: request.ScanBudget,
	})
	if err != nil {
		return nil, err
	}
	retired := counted.Selections[0]
	retiredHashes := make([]string, len(retired.Rows))
	for i, row := range retired.Rows {
		retiredHashes[i] = row.Key
	}

	history := &PatternHistory{
		Counts: map[string]int64{}, New: map[string]bool{}, Complete: !retired.Truncated(),
	}
	older, err := PatternVersionHashes(ctx, source, projectID, request.Query, retiredHashes, request.Baseline)
	if err != nil {
		return nil, err
	}
	for _, row := range retired.Rows {
		if hashes, ok := older[row.Key]; ok {
			history.Counts[hashes[0]] += row.Counts[1]
		} else {
			history.Complete = false
		}
	}

	added, err := PatternVersionHashes(ctx, source, projectID, request.Query, request.Added, request.Current)
	if err != nil {
		return nil, err
	}
	var before []string
	for _, hashes := range added {
		before = append(before, hashes[1:]...)
	}
	slices.Sort(before)
	before = slices.Compact(before)
	inBaseline := map[string]bool{}
	if len(before) > 0 {
		found, err := source.ExecuteGroupWindows(ctx, projectID, &GroupWindowsRequestDTO{
			Query: request.Query, GroupField: PatternHashField, Keys: before,
			Windows:    []CountWindowDTO{request.Baseline},
			Selections: []GroupSelectionDTO{{Where: "w0 > 0", Limit: len(before)}},
			ScanBudget: request.ScanBudget,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range found.Selections[0].Rows {
			inBaseline[row.Key] = true
		}
	}
	for hash, hashes := range added {
		switch {
		case history.Counts[hash] > 0 || slices.ContainsFunc(hashes[1:], func(old string) bool { return inBaseline[old] }):
		case len(hashes) == 1 || history.Complete:
			// Never had another hash, or none of the older patterns is it.
			history.New[hash] = true
		}
	}
	return history, nil
}

// PatternVersionHashes is each pattern's PatternHashes, from its newest line
// in window; patterns without one are left out. What a pattern's line gave is
// remembered per project.
func PatternVersionHashes(
	ctx context.Context, source PatternSource, projectID uuid.UUID, query *QueryNode, patterns []string,
	window CountWindowDTO,
) (map[string][]string, error) {
	known := map[string][]string{}
	var unknown []string
	for _, pattern := range patterns {
		if hashes, ok := knownPatterns.get(projectID, pattern); ok {
			known[pattern] = hashes
		} else {
			unknown = append(unknown, pattern)
		}
	}
	if len(unknown) == 0 {
		return known, nil
	}
	samples, err := source.ExecutePatternSamples(ctx, projectID, &PatternSamplesRequestDTO{
		Query: query, TimeRange: &TimeRangeDTO{From: &window.From, To: &window.To}, Hashes: unknown,
	})
	if err != nil {
		return nil, err
	}
	for pattern, sample := range samples {
		known[pattern] = PatternHashes(sample.Sample)
		knownPatterns.set(projectID, pattern, known[pattern])
	}
	return known, nil
}

type patternKey struct {
	project uuid.UUID
	hash    string
}

type patternMemory struct {
	mu       sync.Mutex
	hashes   map[patternKey][]string
	failures map[uuid.UUID]time.Time
}

var knownPatterns = patternMemory{hashes: map[patternKey][]string{}, failures: map[uuid.UUID]time.Time{}}

func (m *patternMemory) get(projectID uuid.UUID, hash string) ([]string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hashes, ok := m.hashes[patternKey{projectID, hash}]
	return hashes, ok
}

func (m *patternMemory) set(projectID uuid.UUID, hash string, hashes []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.hashes) >= maxKnownPatterns {
		clear(m.hashes)
	}
	m.hashes[patternKey{projectID, hash}] = hashes
}

func (m *patternMemory) failed(projectID uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures[projectID] = time.Now().UTC()
}

func (m *patternMemory) mayLookUp(projectID uuid.UUID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	failedAt, failed := m.failures[projectID]
	if failed && time.Since(failedAt) >= patternHistoryRetry {
		delete(m.failures, projectID)
		return true
	}
	return !failed
}
