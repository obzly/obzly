package webanalytics

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"obzly/internal/storage/segments"
	"obzly/internal/util/sketch"

	"github.com/valkey-io/valkey-go"
)

const (
	// liveOpenSlice: the hour in progress is read in slices this long, so
	// all but its newest few are closed and come from the slice cache.
	liveOpenSlice = 5 * time.Minute
	// liveSliceTTL: closed slices are only read until their hour is built
	// (maxLiveClosedHours at most).
	liveSliceTTL = (maxLiveClosedHours + 1) * time.Hour
	// maxCachedSliceBytes: a bigger slice (a project with very many
	// distinct pages or addresses) isn't worth Valkey memory.
	maxCachedSliceBytes = 8 << 20
	// sliceKeyPrefix carries a version: raise it when a scan's meaning or
	// cachedRollup changes, so pods of two releases don't share slices.
	sliceKeyPrefix    = "webanalytics:slice:v3:"
	sliceStoreTimeout = 2 * time.Second
)

// sliceCache keeps the scan result of closed live slices in Valkey, so the
// 30-second refreshes on every API replica read only the slices still
// receiving rows. A nil cache or Valkey trouble only means more reading.
type sliceCache struct {
	store func() valkey.Client
}

// cachedRollup is a rollup as stored (not yet finished: see rollup.finish).
type cachedRollup struct {
	Totals []cachedTotals `json:"t"`
	Keys   []cachedKey    `json:"k"`
	Rows   int64          `json:"r"`
}

type cachedTotals struct {
	Bucket       time.Time `json:"b"`
	Src          string    `json:"s"`
	Host         string    `json:"h"`
	Counts       [9]int64  `json:"c"`
	With         []int64   `json:"w"`
	Hist         []int64   `json:"hi"`
	Visitors     []byte    `json:"v,omitempty"`
	Format       string    `json:"f,omitempty"`
	FormatWeight int64     `json:"fw,omitempty"`
	Service      string    `json:"sv,omitempty"`
	HostName     string    `json:"hn,omitempty"`
	Cluster      string    `json:"cl,omitempty"`
	Namespace    string    `json:"ns,omitempty"`
	PageViews    int64     `json:"pv,omitempty"`
}

type cachedKey struct {
	Src         string    `json:"s"`
	Host        string    `json:"h"`
	Dim         int       `json:"d"`
	Key         string    `json:"k"`
	Counts      [4]int64  `json:"c"`
	LastSeen    time.Time `json:"l"`
	Extra       string    `json:"e,omitempty"`
	HasVisitors bool      `json:"hv,omitempty"`
	Visitors    []byte    `json:"v,omitempty"`
}

func newSliceCache(store func() valkey.Client) *sliceCache {
	return &sliceCache{store: store}
}

// liveWindows cuts a live read: the open hour in liveOpenSlice slices, the
// closed hours before it in closedSlice ones, newest first. Both are on fixed
// boundaries, so a later read asks for the same closed slices.
func liveWindows(from, to time.Time, closedSlice time.Duration) []timeWindow {
	open := to.Truncate(time.Hour)
	if open.Before(from) {
		open = from
	}
	var windows []timeWindow
	if open.Before(to) {
		windows = sliceWindows(open, to, liveOpenSlice)
	}
	if from.Before(open) {
		windows = append(windows, sliceWindows(from, open, closedSlice)...)
	}
	return windows
}

// get is window's stored result for request, nil when there is none.
func (c *sliceCache) get(request scanRequest, window timeWindow) *rollup {
	if c == nil || c.store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sliceStoreTimeout)
	defer cancel()
	client := c.store()
	data, err := client.Do(ctx, client.B().Get().Key(sliceKey(request, window)).Build()).AsBytes()
	if err != nil {
		return nil
	}
	result, err := decodeRollup(data)
	if err != nil {
		return nil
	}
	return result
}

// cached tells which windows have a stored result for request.
func (c *sliceCache) cached(request scanRequest, windows []timeWindow) []bool {
	result := make([]bool, len(windows))
	if c == nil || c.store == nil || len(windows) == 0 {
		return result
	}
	ctx, cancel := context.WithTimeout(context.Background(), sliceStoreTimeout)
	defer cancel()
	client := c.store()
	commands := make(valkey.Commands, len(windows))
	for i, window := range windows {
		commands[i] = client.B().Exists().Key(sliceKey(request, window)).Build()
	}
	for i, response := range client.DoMulti(ctx, commands...) {
		count, err := response.AsInt64()
		result[i] = err == nil && count > 0
	}
	return result
}

// reuse cuts a closed hour's window into liveOpenSlice ones when most of
// those are stored: it was the open hour a moment ago, or the builder read
// it ahead (warmLiveHour).
func (c *sliceCache) reuse(request scanRequest, windows []timeWindow) []timeWindow {
	if c == nil || c.store == nil {
		return windows
	}
	var result []timeWindow
	for _, window := range windows {
		parts := sliceWindows(window.from, window.to, liveOpenSlice)
		if len(parts) > 1 {
			stored := 0
			for _, ok := range c.cached(request, append([]timeWindow{window}, parts...)) {
				if ok {
					stored++
				}
			}
			if stored > len(parts)/2 {
				result = append(result, parts...)
				continue
			}
		}
		result = append(result, window)
	}
	return result
}

// put stores window's result; call it before the result is merged into
// another (merge shares its maps).
func (c *sliceCache) put(request scanRequest, window timeWindow, result *rollup) {
	if c == nil || c.store == nil || result.partial {
		return
	}
	data, err := encodeRollup(result)
	if err != nil || len(data) > maxCachedSliceBytes {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sliceStoreTimeout)
	defer cancel()
	client := c.store()
	ttl := segments.CacheTTL(window.to, time.Now().UTC(), liveSliceTTL)
	_ = client.Do(ctx, client.B().Set().Key(sliceKey(request, window)).Value(valkey.BinaryString(data)).
		ExSeconds(int64(ttl/time.Second)).Build()).Error()
}

// sliceKey is everything a slice's result depends on: the project, the
// window, the bucket, where top lists start within it, and the settings.
func sliceKey(request scanRequest, window timeWindow) string {
	keysFrom := request.keysFrom
	if keysFrom.Before(window.from) {
		keysFrom = window.from
	}
	if keysFrom.After(window.to) {
		keysFrom = window.to
	}
	options := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%t|%v", request.options.ipMode, request.options.salt,
		request.options.excludeBots, request.options.staticExtensions))
	return fmt.Sprintf("%s%s:%d:%d:%d:%d:%s", sliceKeyPrefix, request.projectID, window.from.UnixNano(),
		window.to.UnixNano(), int64(request.bucket), keysFrom.UnixNano(), hex.EncodeToString(options[:8]))
}

func encodeRollup(result *rollup) ([]byte, error) {
	stored := cachedRollup{Rows: result.rowsRead}
	for key, agg := range result.totals {
		row := cachedTotals{
			Bucket: key.bucket, Src: key.src, Host: key.host,
			Counts: [9]int64{agg.requests, agg.bytes, agg.s2, agg.s3, agg.s4, agg.s5, agg.sOther, agg.notFound,
				agg.bots},
			With: agg.with[:], Hist: agg.hist, Format: agg.formatText(), FormatWeight: agg.formatWeight,
			Service: agg.service, HostName: agg.hostName, Cluster: agg.cluster, Namespace: agg.namespace,
			PageViews: agg.pageViews,
		}
		if agg.visitors != nil {
			row.Visitors = agg.visitors.Encode()
		}
		stored.Totals = append(stored.Totals, row)
	}
	for sh, set := range result.keys {
		for dim, list := range set {
			for key, agg := range list {
				row := cachedKey{
					Src: sh.src, Host: sh.host, Dim: dim, Key: key,
					Counts:   [4]int64{agg.hits, agg.bytes, agg.e5, agg.referred},
					LastSeen: agg.lastSeen, Extra: agg.extra, HasVisitors: agg.visitors != nil,
				}
				if agg.visitors != nil {
					row.Visitors = agg.visitors.Encode()
				}
				stored.Keys = append(stored.Keys, row)
			}
		}
	}
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if err := json.NewEncoder(writer).Encode(stored); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func decodeRollup(data []byte) (*rollup, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var stored cachedRollup
	if err := json.NewDecoder(io.LimitReader(reader, 16*maxCachedSliceBytes)).Decode(&stored); err != nil {
		return nil, err
	}
	result := newRollup()
	result.rowsRead = stored.Rows
	for _, row := range stored.Totals {
		agg := newTotals()
		agg.requests, agg.bytes, agg.s2, agg.s3, agg.s4 = row.Counts[0], row.Counts[1], row.Counts[2], row.Counts[3],
			row.Counts[4]
		agg.s5, agg.sOther, agg.notFound, agg.bots = row.Counts[5], row.Counts[6], row.Counts[7], row.Counts[8]
		copy(agg.with[:], row.With)
		copy(agg.hist, row.Hist)
		visitors, err := sketch.ParseHLL(row.Visitors, totalPrecision)
		if err != nil {
			return nil, err
		}
		agg.visitors = visitors
		agg.format, agg.formatWeight = row.Format, row.FormatWeight
		agg.service, agg.hostName, agg.cluster, agg.namespace = row.Service, row.HostName, row.Cluster, row.Namespace
		agg.pageViews = row.PageViews
		result.totals[bucketKey{row.Bucket.UTC(), row.Src, row.Host}] = agg
	}
	for _, row := range stored.Keys {
		agg := &keyAgg{hits: row.Counts[0], bytes: row.Counts[1], e5: row.Counts[2], referred: row.Counts[3],
			lastSeen: row.LastSeen.UTC(), extra: row.Extra}
		if row.HasVisitors {
			visitors, err := sketch.ParseHLL(row.Visitors, keyPrecision)
			if err != nil {
				return nil, err
			}
			agg.visitors = visitors
		}
		sh := srcHost{row.Src, row.Host}
		set := result.keys[sh]
		if set == nil {
			set = keySet{}
			result.keys[sh] = set
		}
		if set[row.Dim] == nil {
			set[row.Dim] = map[string]*keyAgg{}
		}
		set[row.Dim][row.Key] = agg
	}
	return result, nil
}
