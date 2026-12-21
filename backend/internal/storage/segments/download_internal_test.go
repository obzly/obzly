package segments

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "gocloud.dev/blob/s3blob"

	"github.com/stretchr/testify/require"
)

// slowS3 serves one object over the S3 API at bytesPerSecond per request,
// as one stream from object storage moves.
type slowS3 struct {
	object         []byte
	bytesPerSecond int
	ranged, whole  atomic.Int32
}

func (f *slowS3) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/segment.parquet") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", `"0"`)
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(f.object)))
		return
	}
	body := f.object
	if spec := r.Header.Get("Range"); spec != "" {
		f.ranged.Add(1)
		var first, last int
		_, err := fmt.Sscanf(spec, "bytes=%d-%d", &first, &last)
		if err != nil || last >= len(f.object) {
			last = len(f.object) - 1
		}
		body = f.object[first : last+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(f.object)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		f.whole.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	const chunk = 256 << 10
	pause := time.Duration(float64(time.Second) * chunk / float64(f.bytesPerSecond))
	for start := 0; start < len(body); start += chunk {
		if _, err := w.Write(body[start:min(start+chunk, len(body))]); err != nil {
			return
		}
		time.Sleep(pause)
	}
}

func newSlowS3Store(t *testing.T, fake *slowS3) *ObjectStore {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	store, err := NewObjectStore(context.Background(), "s3://lab-bucket?endpoint="+url.QueryEscape(server.URL)+
		"&region=us-east-1&use_path_style=true&disable_https=true&hostname_immutable=true")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// A large cold segment comes down in parallel ranges: one stream at 32 MB/s
// took 2 s for 64 MB, four take about a quarter of that.
func Test_DownloadSized_LargeObject_DownloadsRangesInParallel(t *testing.T) {
	object := make([]byte, 64<<20)
	_, err := rand.Read(object)
	require.NoError(t, err)
	fake := &slowS3{object: object, bytesPerSecond: 32 << 20}
	store := newSlowS3Store(t, fake)
	dir := t.TempDir()
	ctx := context.Background()

	started := time.Now()
	require.NoError(t, store.Download(ctx, "logs/p/segment.parquet", filepath.Join(dir, "whole.parquet")))
	whole := time.Since(started)
	started = time.Now()
	require.NoError(t, store.DownloadSized(ctx, "logs/p/segment.parquet", filepath.Join(dir, "ranged.parquet"),
		int64(len(object))))
	ranged := time.Since(started)

	t.Logf("64 MB at 32 MB/s per stream: one stream %s, %d ranges %s", whole, fake.ranged.Load(), ranged)
	require.Equal(t, int32(4), fake.ranged.Load())
	require.Less(t, ranged, whole/2)
	downloaded, err := os.ReadFile(filepath.Join(dir, "ranged.parquet"))
	require.NoError(t, err)
	require.True(t, bytes.Equal(object, downloaded))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "no temp file left")
}

// Below the threshold, or when the catalog's size is off, one stream as
// before; a missing object fails as Download does.
func Test_DownloadSized_SmallOrMissingObject_DownloadsWhole(t *testing.T) {
	defer func(previous int64) { rangedDownloadMin = previous }(rangedDownloadMin)
	rangedDownloadMin = 1 << 20
	fake := &slowS3{object: bytes.Repeat([]byte("x"), 512<<10), bytesPerSecond: 1 << 30}
	store := newSlowS3Store(t, fake)
	dir := t.TempDir()
	ctx := context.Background()

	require.NoError(t, store.DownloadSized(ctx, "logs/p/segment.parquet", filepath.Join(dir, "a.parquet"), 4<<20))
	require.Equal(t, int32(1), fake.whole.Load())
	require.Zero(t, fake.ranged.Load())

	err := store.DownloadSized(ctx, "logs/p/missing.parquet", filepath.Join(dir, "b.parquet"), 4<<20)
	require.True(t, IsNotFound(err), "%v", err)
}
