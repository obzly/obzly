package segments_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/storage/segments/storetest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openStore(t *testing.T, bucketURL string) *segments.ObjectStore {
	t.Helper()
	store, err := segments.NewObjectStore(context.Background(), bucketURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func Test_NewObjectStore_UnsupportedScheme_NamesTheSupportedOnes(t *testing.T) {
	for _, bucketURL := range []string{"gcs://segments", "azure://segments", "https://example.com/segments", "segments"} {
		_, err := segments.NewObjectStore(context.Background(), bucketURL)

		require.ErrorContains(t, err, fmt.Sprintf("%q", bucketURL))
		require.ErrorContains(t, err, "must start with s3://, gs://, azblob:// or file://")
	}
}

// The driver itself opens without credentials and fails on every request.
func Test_NewObjectStore_GCSWithoutCredentials_Fails(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing.json"))

	_, err := segments.NewObjectStore(context.Background(), "gs://segments")

	require.ErrorContains(t, err, "no Google Cloud credentials")
}

func Test_ObjectStore_OnEveryProvider_StoresReadsListsAndDeletes(t *testing.T) {
	storetest.Each(t, func(t *testing.T, bucketURL string) {
		ctx := context.Background()
		store := openStore(t, bucketURL)
		record := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "logs", MaxTime: time.Now()}
		key := segments.ObjectKeyFor(record)
		start := time.Now()
		require.NoError(t, store.Upload(ctx, key, writeLocalFile(t, "0123456789abcdef")))
		require.NoError(t, store.Upload(ctx, "spans/other.parquet", writeLocalFile(t, "x")))

		size, found, err := store.Size(ctx, key)
		require.NoError(t, err)
		require.True(t, found)
		require.EqualValues(t, 16, size)
		part, err := store.ReadRange(ctx, key, 4, 6)
		require.NoError(t, err)
		require.Equal(t, "456789", string(part))
		whole, err := store.ReadRange(ctx, key, 0, -1)
		require.NoError(t, err)
		require.Equal(t, "0123456789abcdef", string(whole))
		var listed []segments.ObjectInfo
		require.NoError(t, store.List(ctx, "logs/", func(object segments.ObjectInfo) error {
			listed = append(listed, object)
			return nil
		}))
		require.Len(t, listed, 1, "only the prefix's objects")
		assert.Equal(t, key, listed[0].Key)
		assert.EqualValues(t, 16, listed[0].Size)
		assert.WithinDuration(t, start, listed[0].ModTime, time.Minute)

		// A second upload of a key (a retry) replaces it.
		require.NoError(t, store.Upload(ctx, key, writeLocalFile(t, "again")))
		whole, err = store.ReadRange(ctx, key, 0, -1)
		require.NoError(t, err)
		require.Equal(t, "again", string(whole))

		require.NoError(t, store.Delete(ctx, key))
		require.NoError(t, store.Delete(ctx, key), "deleting a missing object is fine")
		requireObject(t, store, key, false)
		_, err = store.ReadRange(ctx, key, 0, -1)
		require.True(t, segments.IsNotFound(err), "%v", err)
		require.True(t, segments.IsNotFound(store.Download(ctx, key, filepath.Join(t.TempDir(), "x.parquet"))))
		assertDeleteBatch(t, store)
	})
}

// More than one upload chunk (16 MB on GCS, 8 MB on Azure), and large enough
// to come back in parallel ranges.
func Test_ObjectStore_OnEveryProvider_LargeObjectRoundTrips(t *testing.T) {
	storetest.Each(t, func(t *testing.T, bucketURL string) {
		ctx := context.Background()
		store := openStore(t, bucketURL)
		const size = 70<<20 + 123
		local := filepath.Join(t.TempDir(), "large.parquet")
		file, err := os.Create(local)
		require.NoError(t, err)
		_, err = io.CopyN(file, rand.Reader, size)
		require.NoError(t, err)
		require.NoError(t, file.Close())
		require.NoError(t, store.Upload(ctx, "logs/large.parquet", local))

		downloaded := filepath.Join(t.TempDir(), "downloaded.parquet")
		require.NoError(t, store.DownloadSized(ctx, "logs/large.parquet", downloaded, size))

		require.Equal(t, fileHash(t, local), fileHash(t, downloaded))
		require.NoError(t, store.Delete(ctx, "logs/large.parquet"), "the emulators keep objects in memory")
	})
}

func Test_List_OnEveryProvider_ReadsPastOnePage(t *testing.T) {
	storetest.Each(t, func(t *testing.T, bucketURL string) {
		ctx := context.Background()
		store := openStore(t, bucketURL)
		local := writeLocalFile(t, "x")
		var want []string
		for i := range 1005 {
			want = append(want, fmt.Sprintf("query-results/%04d.parquet", i))
		}
		uploads := make(chan string)
		errs := make(chan error)
		for range 16 {
			go func() {
				var failed error
				for key := range uploads {
					if err := store.Upload(ctx, key, local); err != nil {
						failed = err
					}
				}
				errs <- failed
			}()
		}
		for _, key := range want {
			uploads <- key
		}
		close(uploads)
		for range 16 {
			require.NoError(t, <-errs)
		}

		var got []string
		require.NoError(t, store.List(ctx, "query-results/", func(object segments.ObjectInfo) error {
			got = append(got, object.Key)
			return nil
		}))

		sort.Strings(got)
		require.Equal(t, want, got)
		require.NoError(t, store.DeleteBatch(ctx, want))
		require.NoError(t, store.List(ctx, "query-results/", func(object segments.ObjectInfo) error {
			return fmt.Errorf("%s is still there", object.Key)
		}))
	})
}

// The gs:// driver calls a 403 "not found". Taken at its word, reconcile
// --apply would retire every segment and deletes would leave their objects.
func Test_ObjectStore_AccessDenied_IsNotAMissingObject(t *testing.T) {
	providers := map[string]func(t *testing.T) string{
		"gcs": func(t *testing.T) string {
			storetest.UseGCSEndpoint(t, denyingServer(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":403,"message":"no storage.objects.get access"}}`)
			}))
			return "gs://segments"
		},
		"azure": func(t *testing.T) string {
			endpoint := denyingServer(t, func(w http.ResponseWriter) {
				w.Header().Set("x-ms-error-code", "AuthorizationPermissionMismatch")
				w.WriteHeader(http.StatusForbidden)
			})
			return storetest.AzureURL(t, endpoint, "segments")
		},
	}
	for name, bucketURL := range providers {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := openStore(t, bucketURL(t))

			_, _, err := store.Size(ctx, "logs/a.parquet")
			require.ErrorContains(t, err, "403")
			_, err = store.Exists(ctx, "logs/a.parquet")
			require.ErrorContains(t, err, "403")
			require.ErrorContains(t, store.Delete(ctx, "logs/a.parquet"), "403")
			require.ErrorContains(t, store.DeleteBatch(ctx, []string{"logs/a.parquet"}), "403")
			_, err = store.ReadRange(ctx, "logs/a.parquet", 0, -1)
			require.ErrorContains(t, err, "403")
			require.False(t, segments.IsNotFound(err))
			err = store.Download(ctx, "logs/a.parquet", filepath.Join(t.TempDir(), "a.parquet"))
			require.ErrorContains(t, err, "403")
			require.False(t, segments.IsNotFound(err))
		})
	}
}

func Test_Reconcile_GCSDeniesAccess_RetiresNothing(t *testing.T) {
	project := uuid.New()
	record := writeSegment(t, t.TempDir(), project, time.Now().UTC().Add(-48*time.Hour).Truncate(time.Hour))
	require.NoError(t, storage.GetDb().Create(record).Error)
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM stream_segments WHERE project_id = ?", project) })
	require.NoError(t, os.Remove(record.Path))
	storetest.UseGCSEndpoint(t, denyingServer(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
	}))

	_, err := segments.Reconcile(context.Background(), openStore(t, "gs://segments"), segments.ReconcileOptions{
		Apply: true, Streams: []string{"logs"}, Projects: []uuid.UUID{project}, DataDir: t.TempDir(),
	})

	require.ErrorContains(t, err, "403")
	require.True(t, rowExists(t, record.ID), "a segment that can't be read isn't lost")
}

func Test_ObjectStore_MissingBucket_IsNotAMissingObject(t *testing.T) {
	providers := map[string]func(t *testing.T) string{
		"gcs": func(t *testing.T) string {
			storetest.UseGCSEndpoint(t, denyingServer(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":404,"message":"The specified bucket does not exist."}}`)
			}))
			return "gs://no-such-bucket"
		},
		"azure": func(t *testing.T) string {
			_ = storetest.Azure(t) // skips without Azurite
			return storetest.AzureURL(t, os.Getenv("OBZLY_TEST_AZURE_ENDPOINT"), "no-such-container")
		},
	}
	for name, bucketURL := range providers {
		t.Run(name, func(t *testing.T) {
			store := openStore(t, bucketURL(t))

			_, _, err := store.Size(context.Background(), "logs/a.parquet")
			require.ErrorContains(t, err, "404")
			require.ErrorContains(t, store.Delete(context.Background(), "logs/a.parquet"), "404")
		})
	}
}

// A HEAD's 404 has no body, so on S3 a missing bucket looks like a missing
// object. Reconcile checks the rows before it lists, so the failing list came
// after the damage: --apply had already retired the stream's live segments.
func Test_Reconcile_S3BucketMissing_StopsAndRetiresNothing(t *testing.T) {
	project := uuid.New()
	record := writeSegment(t, t.TempDir(), project, time.Now().UTC().Add(-48*time.Hour).Truncate(time.Hour))
	require.NoError(t, storage.GetDb().Create(record).Error)
	t.Cleanup(func() {
		storage.GetDb().Exec("DELETE FROM stream_segments WHERE project_id = ?", project)
		storage.GetDb().Exec("DELETE FROM lost_segments WHERE project_id = ?", project)
	})
	require.NoError(t, os.Remove(record.Path))

	_, err := segments.Reconcile(context.Background(), openStore(t, missingS3Bucket(t)), segments.ReconcileOptions{
		Apply: true, Streams: []string{"logs"}, Projects: []uuid.UUID{project}, DataDir: t.TempDir(),
	})

	require.ErrorContains(t, err, "NoSuchBucket")
	require.True(t, rowExists(t, record.ID), "a segment in a bucket that isn't there isn't lost")
	require.ErrorContains(t, err, "nothing was changed")
}

// Taken as already deleted, the queued deletions would be cleared and their
// objects stay in the right bucket for good.
func Test_ObjectStore_S3BucketMissing_DeletesAndReadsFail(t *testing.T) {
	ctx := context.Background()
	store := openStore(t, missingS3Bucket(t))

	require.ErrorContains(t, store.DeleteBatch(ctx, []string{"logs/a.parquet"}), "NoSuchBucket")
	require.ErrorContains(t, store.Delete(ctx, "logs/a.parquet"), "NoSuchBucket")
	_, err := store.ReadRange(ctx, "logs/a.parquet", 0, -1)
	require.ErrorContains(t, err, "NoSuchBucket")
	require.False(t, segments.IsNotFound(err))
}

// missingS3Bucket is the URL of a bucket its server doesn't have.
func missingS3Bucket(t *testing.T) (bucketURL string) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	// net/http sends a HEAD's status without the body, as S3 does.
	endpoint := denyingServer(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code>`+
			`<Message>The specified bucket does not exist</Message></Error>`)
	})
	return s3URL("http://"+endpoint, "no-such-bucket")
}

func s3URL(endpoint, bucket string) string {
	return "s3://" + bucket + "?endpoint=" + url.QueryEscape(endpoint) +
		"&region=us-east-1&use_path_style=true&disable_https=true&hostname_immutable=true"
}

// By default the GCS client gives up on a delete after one 503.
func Test_Delete_OnGCS_RetriesAnUnavailableServer(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	storetest.UseGCSEndpoint(t, strings.TrimPrefix(server.URL, "http://"))

	require.NoError(t, openStore(t, "gs://segments").Delete(context.Background(), "logs/a.parquet"))

	require.EqualValues(t, 2, calls.Load())
}

// Five attempts, the limit for other requests, are over within 1.5 s here.
func Test_Upload_OnGCS_RetriesLongerThanOtherRequests(t *testing.T) {
	const failures = 5
	var calls atomic.Int32
	storetest.UseGCSEndpoint(t, denyingServer(t, func(w http.ResponseWriter) {
		if calls.Add(1) <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"a.parquet","bucket":"segments"}`)
	}))
	store := openStore(t, "gs://segments")

	require.NoError(t, store.Upload(context.Background(), "logs/a.parquet", writeLocalFile(t, "rows")))

	require.EqualValues(t, failures+1, calls.Load())
}

// The GCS client's default is a 16 MB buffer for every upload, and an ingest
// pod uploads many small segments at once.
func Test_Upload_OnGCS_SmallFile_DoesNotAllocateAWholeChunk(t *testing.T) {
	storetest.UseGCSEndpoint(t, denyingServer(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"a.parquet","bucket":"segments"}`)
	}))
	store := openStore(t, "gs://segments")
	local := writeLocalFile(t, strings.Repeat("x", 100<<10))
	require.NoError(t, store.Upload(context.Background(), "logs/warm-up.parquet", local))
	const uploads = 10
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	for range uploads {
		require.NoError(t, store.Upload(context.Background(), "logs/a.parquet", local))
	}

	runtime.ReadMemStats(&after)
	require.Less(t, (after.TotalAlloc-before.TotalAlloc)/uploads, uint64(8<<20))
}

// denyingServer answers every request with respond; its host:port.
func denyingServer(t *testing.T, respond func(http.ResponseWriter)) (endpoint string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		respond(w)
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func fileHash(t *testing.T, path string) string {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	require.NoError(t, err)
	return fmt.Sprintf("%x", hash.Sum(nil))
}
