package segments

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
)

// Token bloom filters: a filter of each log segment's ID-like tokens, kept
// next to its file (<path>.bloom, <object key>.bloom), so a search for an ID
// skips segments that can't contain it without downloading them.
//
// An ID-like token is a maximal run of 12+ letters and digits holding a
// digit, or a UUID-shaped run of letters, digits and dashes. Such a term
// matches only as a whole token, so skipping a segment without it is exact.

// TokenBloomColumns: the column whose tokens each stream's filters hold.
var TokenBloomColumns = map[string]string{"logs": "message", "ai_logs": "message"}

// BloomSuffix is appended to a segment's path and object key.
const BloomSuffix = ".bloom"

// Trace id filters: the same filter over a segment's distinct trace ids,
// kept beside it as <path>.traces / <object key>.traces, so a lookup by
// trace id (trace_id = / IN) skips segments that can't hold the trace. A
// trace id matches only by equality, and the filter holds the column's
// values as stored, so skipping is exact.

// TraceBloomColumns: the trace id column of each stream keeping trace filters.
var TraceBloomColumns = map[string]string{"logs": "trace_id", "ai_logs": "trace_id", "spans": "trace_id"}

// TraceBloomSuffix is appended to a segment's path and object key.
const TraceBloomSuffix = ".traces"

// maxTraceBloomIDs: a segment with more distinct trace ids gets no filter
// (it would be over ~5 MB at 1%) and is read as before.
var maxTraceBloomIDs int64 = 4_000_000

// ErrTooManyTraceIDs: the segment has over maxTraceBloomIDs trace ids, so it
// gets no trace filter.
var ErrTooManyTraceIDs = errors.New("too many trace ids for a trace filter")

const (
	bloomMagic   = "OBZTB1"
	bloomHashes  = 7
	bloomFPR     = 0.01
	bloomMinBits = 8 * 1024
	bloomHeader  = len(bloomMagic) + 1 + 8 // magic, hash count, bit count

	// Lists a file's ID-like tokens (with repeats), matching IsIDToken, in
	// one read and one regex pass: each maximal run of letters, digits and
	// dashes long enough to hold one is a UUID token when it is exactly one,
	// and its dash-separated parts are the alphanumeric runs. It read the
	// file twice with two extracting regexes and two matching ones, and
	// BuildTokenBloom ran it twice.
	tokenRunsSQL = `SELECT unnest(list_concat(
			CASE WHEN regexp_full_match(run, '` + uuidCore + `') THEN [run] ELSE []::VARCHAR[] END,
			list_filter(string_split(run, '-'), part -> length(part) >= 12 AND regexp_matches(part, '[0-9]'))
		)) AS token
		FROM (SELECT unnest(regexp_extract_all(%[1]s, '[A-Za-z0-9-]{12,}')) AS run FROM read_parquet(?))`
	// distinctTokensSQL: each token once, with their number on every row
	// (the filter is sized before the first is added). Past the handle's
	// memory limit the DISTINCT and the window spill.
	distinctTokensSQL = `SELECT token, count(*) OVER () FROM (SELECT DISTINCT token FROM (%s))`
	// traceIDsSQL lists a file's trace ids (with repeats); "" is no trace.
	traceIDsSQL = `SELECT %[1]s AS token FROM read_parquet(?) WHERE %[1]s <> ''`
	// bloomCountMargin covers approx_count_distinct's error (about 2%), so
	// the filter keeps its false positive rate.
	bloomCountMargin = 1.05
	uuidCore         = `[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}`
)

var (
	alnumTokenPattern = regexp.MustCompile(`^[A-Za-z0-9]{12,}$`)
	uuidTokenPattern  = regexp.MustCompile(`^` + uuidCore + `$`)
	digitPattern      = regexp.MustCompile(`[0-9]`)
)

// IsIDToken reports whether term is one ID-like token, matched as a whole
// token and looked up in the filters.
func IsIDToken(term string) bool {
	return uuidTokenPattern.MatchString(term) ||
		(alnumTokenPattern.MatchString(term) && digitPattern.MatchString(term))
}

// IsUUIDToken reports whether term is a UUID token (its boundaries exclude
// dashes, unlike an alphanumeric token's).
func IsUUIDToken(term string) bool {
	return uuidTokenPattern.MatchString(term)
}

// BloomPath is the local filter path of a segment file.
func BloomPath(segmentPath string) string {
	return segmentPath + BloomSuffix
}

// TraceBloomPath is the local trace filter path of a segment file.
func TraceBloomPath(segmentPath string) string {
	return segmentPath + TraceBloomSuffix
}

// TokenBlooms builds filters on the process's shared token filter database
// (bloomHandle): bounded memory, a spill directory for the DISTINCT over a
// large file.
type TokenBlooms struct {
	spillRoot string
}

const (
	// tokenBloomMemoryLimit is shared by the logs and AI logs builders.
	tokenBloomMemoryLimit = "384MB"
	tokenBloomThreads     = 2
)

var bloomHandle = &sharedHandle{kind: "token_bloom", limit: tokenBloomMemoryLimit, threads: tokenBloomThreads,
	idleAfter: idleHandleClose}

// NewTokenBlooms checks the shared database opens; it spills under
// spillRoot when a build opens it, and closes when idle.
func NewTokenBlooms(spillRoot string) (*TokenBlooms, error) {
	if _, err := bloomHandle.acquire(spillRoot); err != nil {
		return nil, fmt.Errorf("failed to open token filter duckdb: %w", err)
	}
	if err := bloomHandle.release(); err != nil {
		return nil, err
	}
	return &TokenBlooms{spillRoot: spillRoot}, nil
}

// Build writes the filter of stream's file at path beside it (reusing one
// already there); false when the stream keeps no filters.
func (t *TokenBlooms) Build(ctx context.Context, stream, path string) (bool, error) {
	if _, ok := TokenBloomColumns[stream]; !ok {
		return false, nil
	}
	if fileExists(BloomPath(path)) {
		return true, nil
	}
	db, err := bloomHandle.acquire(t.spillRoot)
	if err != nil {
		return false, fmt.Errorf("failed to open token filter duckdb: %w", err)
	}
	defer func() { _ = bloomHandle.release() }()
	return BuildTokenBloom(ctx, db, stream, path)
}

// BuildTraces writes the trace filter of stream's file at path beside it
// (reusing one already there); false when the stream keeps none,
// ErrTooManyTraceIDs when the file has too many trace ids for one.
func (t *TokenBlooms) BuildTraces(ctx context.Context, stream, path string) (bool, error) {
	if _, ok := TraceBloomColumns[stream]; !ok {
		return false, nil
	}
	if fileExists(TraceBloomPath(path)) {
		return true, nil
	}
	db, err := bloomHandle.acquire(t.spillRoot)
	if err != nil {
		return false, fmt.Errorf("failed to open token filter duckdb: %w", err)
	}
	defer func() { _ = bloomHandle.release() }()
	return BuildTraceBloom(ctx, db, stream, path)
}

// Close is a no-op: the shared database closes when idle.
func (t *TokenBlooms) Close() error {
	return nil
}

// BuildTokenBloom writes the filter of stream's file at path to
// BloomPath(path), using db. False when the stream keeps no filters. The
// file is read once and its distinct tokens streamed into the filter; if
// that fails (out of memory and spill), the tokens are counted
// approximately and streamed again with repeats, in fixed memory.
func BuildTokenBloom(ctx context.Context, db *sql.DB, stream, path string) (bool, error) {
	column, ok := TokenBloomColumns[stream]
	if !ok {
		return false, nil
	}
	bloom, err := buildBloom(ctx, db, fmt.Sprintf(tokenRunsSQL, column), path, 0)
	if err != nil {
		return false, err
	}
	if err := writeBloom(bloom, BloomPath(path), "token filter"); err != nil {
		return false, err
	}
	return true, nil
}

// BuildTraceBloom writes the filter of the distinct trace ids of stream's
// file at path to TraceBloomPath(path), as BuildTokenBloom does. False when
// the stream keeps none; ErrTooManyTraceIDs over maxTraceBloomIDs. A file
// without the column (older logs) gets an empty filter: no trace matches.
func BuildTraceBloom(ctx context.Context, db *sql.DB, stream, path string) (bool, error) {
	column, ok := TraceBloomColumns[stream]
	if !ok {
		return false, nil
	}
	var columns int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM parquet_schema(?) WHERE name = ?", path, column).
		Scan(&columns); err != nil {
		return false, fmt.Errorf("failed to read the schema of %s: %w", path, err)
	}
	bloom := newBloom(0)
	if columns > 0 {
		var err error
		if bloom, err = buildBloom(ctx, db, fmt.Sprintf(traceIDsSQL, column), path, maxTraceBloomIDs); err != nil {
			return false, err
		}
	}
	if err := writeBloom(bloom, TraceBloomPath(path), "trace filter"); err != nil {
		return false, err
	}
	return true, nil
}

// buildBloom is the filter of tokens' (SQL listing a token column of the
// file at path) distinct values; ErrTooManyTraceIDs past maxTokens (0: no
// cap).
func buildBloom(ctx context.Context, db *sql.DB, tokens, path string, maxTokens int64) (*bloom, error) {
	bloom, err := distinctTokenBloom(ctx, db, tokens, path, maxTokens)
	if err == nil || errors.Is(err, ErrTooManyTraceIDs) || ctx.Err() != nil {
		return bloom, err
	}
	return approxTokenBloom(ctx, db, tokens, path, maxTokens)
}

// writeBloom writes bloom to target through a temp file.
func writeBloom(bloom *bloom, target, kind string) error {
	temp := target + ".tmp"
	if err := os.WriteFile(temp, bloom.encode(), 0o644); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("failed to write %s: %w", kind, err)
	}
	if err := os.Rename(temp, target); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("failed to place %s: %w", kind, err)
	}
	return nil
}

func distinctTokenBloom(ctx context.Context, db *sql.DB, tokens, path string, maxTokens int64) (*bloom, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(distinctTokensSQL, tokens), path)
	if err != nil {
		return nil, fmt.Errorf("failed to list tokens of %s: %w", path, err)
	}
	defer func() { _ = rows.Close() }()
	var filter *bloom
	for rows.Next() {
		var token string
		var count int64
		if err := rows.Scan(&token, &count); err != nil {
			return nil, err
		}
		if filter == nil {
			if maxTokens > 0 && count > maxTokens {
				return nil, ErrTooManyTraceIDs
			}
			filter = newBloom(count)
		}
		filter.add(token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list tokens of %s: %w", path, err)
	}
	if filter == nil {
		filter = newBloom(0)
	}
	return filter, nil
}

func approxTokenBloom(ctx context.Context, db *sql.DB, tokens, path string, maxTokens int64) (*bloom, error) {
	var count int64
	if err := db.QueryRowContext(ctx, "SELECT approx_count_distinct(token) FROM ("+tokens+")", path).
		Scan(&count); err != nil {
		return nil, fmt.Errorf("failed to count tokens of %s: %w", path, err)
	}
	sized := int64(math.Ceil(float64(count) * bloomCountMargin))
	if maxTokens > 0 && sized > maxTokens {
		return nil, ErrTooManyTraceIDs
	}
	filter := newBloom(sized)
	rows, err := db.QueryContext(ctx, tokens, path)
	if err != nil {
		return nil, fmt.Errorf("failed to list tokens of %s: %w", path, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			return nil, err
		}
		filter.add(token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list tokens of %s: %w", path, err)
	}
	return filter, nil
}

// SkipByTokens drops the records whose filter says one of tokens is absent.
// A record without a filter, or whose filter can't be read, is kept: it is
// scanned as before. Filters are read from beside a local file, else from
// cacheDir, else downloaded from store into cacheDir.
func SkipByTokens(
	ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord, tokens []string,
) []*SegmentRecord {
	if len(tokens) == 0 {
		return records
	}
	return skipByFilter(ctx, store, cacheDir, records, BloomSuffix, (*SegmentStats).HasTokenBloom,
		func(file *os.File) bool { return mayContain(file, tokens, true) })
}

// SkipByTraceIDs drops the records whose trace filter says none of traceIDs
// is there (a lookup of one trace, or of several: trace_id IN). Records
// without one are kept, as SkipByTokens does.
func SkipByTraceIDs(
	ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord, traceIDs []string,
) []*SegmentRecord {
	if len(traceIDs) == 0 {
		return records
	}
	return skipByFilter(ctx, store, cacheDir, records, TraceBloomSuffix, (*SegmentStats).HasTraceBloom,
		func(file *os.File) bool { return mayContain(file, traceIDs, false) })
}

func skipByFilter(
	ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord, suffix string,
	has func(*SegmentStats) bool, keep func(*os.File) bool,
) []*SegmentRecord {
	kept := make([]*SegmentRecord, len(records))
	var wg sync.WaitGroup
	slots := make(chan struct{}, bloomFetchConcurrency)
	for i, record := range records {
		if !has(record.Stats) {
			kept[i] = record
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			path, err := localFilter(ctx, store, cacheDir, record, suffix)
			if err != nil {
				kept[i] = record
				return
			}
			file, err := os.Open(path)
			if err != nil {
				kept[i] = record
				return
			}
			defer func() { _ = file.Close() }()
			if keep(file) {
				kept[i] = record
			}
		})
	}
	wg.Wait()
	result := make([]*SegmentRecord, 0, len(records))
	for _, record := range kept {
		if record != nil {
			result = append(result, record)
		}
	}
	return result
}

// FetchTokenBloom puts record's filter into cacheDir (pre-fetch, warm-up).
func FetchTokenBloom(ctx context.Context, store *ObjectStore, cacheDir string, record *SegmentRecord) {
	if record.Stats.HasTokenBloom() {
		_, _ = localFilter(ctx, store, cacheDir, record, BloomSuffix)
	}
}

// FetchTraceBloom puts record's trace filter into cacheDir.
func FetchTraceBloom(ctx context.Context, store *ObjectStore, cacheDir string, record *SegmentRecord) {
	if record.Stats.HasTraceBloom() {
		_, _ = localFilter(ctx, store, cacheDir, record, TraceBloomSuffix)
	}
}

// bloomFetchConcurrency: filters a query checks (and downloads) at once.
const bloomFetchConcurrency = 16

// mayContain: the filter may hold every token (all) or any of them; true
// when it can't be read.
func mayContain(file *os.File, tokens []string, all bool) bool {
	for _, token := range tokens {
		present, err := bloomContains(file, token)
		if err != nil {
			return true
		}
		if present != all {
			return present
		}
	}
	return all
}

// localFilter is the path of record's filter with suffix: beside its local
// file, else in cacheDir, else downloaded there.
func localFilter(
	ctx context.Context, store *ObjectStore, cacheDir string, record *SegmentRecord, suffix string,
) (string, error) {
	if path := record.Path + suffix; fileExists(path) {
		return path, nil
	}
	cached := filepath.Join(cacheDir, record.Stream, record.ProjectID.String(), record.ID.String()+suffix)
	if fileExists(cached) {
		return cached, nil
	}
	if store == nil || record.ObjectKey == "" {
		return "", errors.New("segment filter not available")
	}
	if err := store.Download(ctx, record.ObjectKey+suffix, cached); err != nil {
		return "", fmt.Errorf("failed to download segment filter: %w", err)
	}
	noteCacheWrite(cacheDir, cached, time.Now())
	// A search over many segments fetches GBs of filters. An evicted one only
	// means its segment is read.
	if scratch.Load() != nil {
		if done, err := makeRoom(cacheDir, 0); err == nil {
			done()
		}
	}
	return cached, nil
}

// bloom is a plain bit array with bloomHashes double-hashed positions.
type bloom struct {
	bits   []byte
	nbits  uint64
	hashes uint8
}

func newBloom(tokens int64) *bloom {
	nbits := uint64(math.Ceil(-float64(max(tokens, 1)) * math.Log(bloomFPR) / (math.Ln2 * math.Ln2)))
	nbits = max(nbits, bloomMinBits)
	nbits = (nbits + 7) / 8 * 8
	return &bloom{bits: make([]byte, nbits/8), nbits: nbits, hashes: bloomHashes}
}

func (b *bloom) add(token string) {
	h1, h2 := bloomHashPair(token)
	for i := range uint64(b.hashes) {
		bit := (h1 + i*h2) % b.nbits
		b.bits[bit/8] |= 1 << (bit % 8)
	}
}

func (b *bloom) encode() []byte {
	out := make([]byte, bloomHeader, bloomHeader+len(b.bits))
	copy(out, bloomMagic)
	out[len(bloomMagic)] = b.hashes
	binary.LittleEndian.PutUint64(out[len(bloomMagic)+1:], b.nbits)
	return append(out, b.bits...)
}

// bloomContains checks token against an encoded filter, reading only its
// header and the bytes holding the token's bits.
func bloomContains(file *os.File, token string) (bool, error) {
	header := make([]byte, bloomHeader)
	if _, err := file.ReadAt(header, 0); err != nil {
		return false, err
	}
	if string(header[:len(bloomMagic)]) != bloomMagic {
		return false, errors.New("not a token filter")
	}
	hashes := uint64(header[len(bloomMagic)])
	nbits := binary.LittleEndian.Uint64(header[len(bloomMagic)+1:])
	if nbits == 0 {
		return false, errors.New("empty token filter")
	}
	h1, h2 := bloomHashPair(token)
	one := make([]byte, 1)
	for i := range hashes {
		bit := (h1 + i*h2) % nbits
		if _, err := file.ReadAt(one, int64(bloomHeader)+int64(bit/8)); err != nil {
			return false, err
		}
		if one[0]&(1<<(bit%8)) == 0 {
			return false, nil
		}
	}
	return true, nil
}

func bloomHashPair(token string) (uint64, uint64) {
	h := xxhash.Sum64String(token)
	return h & 0xffffffff, (h >> 32) | 1
}
