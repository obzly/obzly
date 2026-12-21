package segments

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"gocloud.dev/blob"
	"golang.org/x/sync/errgroup"

	// fileblob (file:// URLs) needs no cloud SDK, so it is always available.
	// Cloud drivers are blank-imported in cmd/main.go.
	_ "gocloud.dev/blob/fileblob"
)

const (
	opUpload   = "upload"
	opDownload = "download"
	opExists   = "exists"
	opDelete   = "delete"
	// opDeleteBatch is one S3 DeleteObjects request.
	opDeleteBatch = "delete_batch"
)

// S3 DeleteObjects takes at most 1,000 keys per request; other providers get
// this many parallel single deletes.
const (
	deleteBatchSize   = 1000
	deleteParallelism = 8
)

// TransferTimeout caps moving one object of size bytes: 30 s plus the time
// at minTransferBytesPerSecond. A flat 30 s needed 33 MB/s for a 1 GB cold
// segment; a hung transfer is caught sooner by the stall watchdog.
func TransferTimeout(size int64) time.Duration {
	return 30*time.Second + time.Duration(size/minTransferBytesPerSecond)*time.Second
}

const (
	minTransferBytesPerSecond = 1 << 20
	// transferStallTimeout: an upload or download that moves no bytes for
	// this long is cancelled, however long it is allowed in all.
	transferStallTimeout = 2 * time.Minute
)

// defaultUploadChunk is the GCS client's own chunk size.
const defaultUploadChunk = 16 << 20

var errTransferStalled = errors.New("object storage transfer stalled")

// readOptions keep the AWS SDK from logging "Skipped validation of multipart
// checksum" on every read of a multipart upload (its parts' checksums can't
// be checked whole); S3 still verifies the parts on upload.
var readOptions = &blob.ReaderOptions{BeforeRead: func(as func(any) bool) error {
	var options *[]func(*s3.Options)
	if as(&options) {
		*options = append(*options, func(o *s3.Options) { o.DisableLogOutputChecksumValidationSkipped = true })
	}
	return nil
}}

// ObjectStore wraps a gocloud.dev/blob.Bucket for the cold tier: segment
// uploads and on-demand downloads. The provider comes from NewObjectStore's
// URL ("s3://bucket", "gs://bucket", "azblob://container", "file:///path",
// "mem://").
type ObjectStore struct {
	bucket *blob.Bucket
	// s3Client and s3Bucket are set for s3:// buckets (AWS, MinIO), whose
	// deletes bypass gocloud blob - it has no batch delete (DeleteObjects).
	s3Client *s3.Client
	s3Bucket string
	// batchDeleteRefused: the S3-compatible store doesn't do DeleteObjects
	// (Incus buckets, GCS's S3 interop), so DeleteBatch deletes one by one.
	batchDeleteRefused atomic.Bool
	// sizeUploadBuffer: the driver allocates a whole upload chunk (16 MB on
	// GCS) for every object, however small, so Upload asks for less.
	sizeUploadBuffer bool
}

// progressReader calls progress on every read that returns bytes.
type progressReader struct {
	reader   io.Reader
	progress func()
}

func (o *ObjectStore) Close() error {
	return o.bucket.Close()
}

// Upload streams localPath to the bucket under key; segments can be 128MB.
func (o *ObjectStore) Upload(ctx context.Context, key, localPath string) (err error) {
	defer observeObjectStoreOp(opUpload, time.Now(), &err)

	file, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("failed to open local file %q: %w", localPath, err)
	}
	defer func() { _ = file.Close() }()

	ctx, progress, stop := watchTransfer(ctx, transferStallTimeout)
	defer stop()
	options := writerOptions(key)
	if o.sizeUploadBuffer {
		info, err := file.Stat()
		if err != nil {
			return fmt.Errorf("failed to read the size of %q: %w", localPath, err)
		}
		if options == nil {
			options = &blob.WriterOptions{}
		}
		options.BufferSize = uploadBufferSize(info.Size())
	}
	writer, err := o.bucket.NewWriter(ctx, key, options)
	if err != nil {
		return fmt.Errorf("failed to open object storage writer for %q: %w", key, hideQuery(err))
	}

	written, err := io.Copy(writer, &progressReader{reader: file, progress: progress})
	if err != nil {
		_ = writer.Close()
		return fmt.Errorf("failed to upload %q: %w", key, stalledOr(ctx, err))
	}

	if err := writer.Close(); err != nil {
		return fmt.Errorf("failed to finalize upload of %q: %w", key, stalledOr(ctx, err))
	}

	telemetry.ObjectStoreBytes.WithLabelValues(opUpload).Add(float64(written))
	return nil
}

// Download streams key to localPath via a temp file renamed into place, so
// nothing reads a partial copy (compaction once read a segment mid-download).
// The .parquet.tmp name is swept by CleanupStaleTempFiles after a crash.
func (o *ObjectStore) Download(ctx context.Context, key, localPath string) (err error) {
	defer observeObjectStoreOp(opDownload, time.Now(), &err)

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return fmt.Errorf("failed to create local directory for %q: %w", localPath, err)
	}

	ctx, progress, stop := watchTransfer(ctx, transferStallTimeout)
	defer stop()
	reader, err := o.bucket.NewReader(ctx, key, readOptions)
	if err != nil {
		return fmt.Errorf("failed to open object storage reader for %q: %w", key, hideQuery(err))
	}
	defer func() { _ = reader.Close() }()

	file, err := os.CreateTemp(filepath.Dir(localPath), filepath.Base(localPath)+".*.parquet.tmp")
	if err != nil {
		return fmt.Errorf("failed to create local file for %q: %w", localPath, err)
	}
	tempPath := file.Name()
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(tempPath)
		}
	}()

	read, err := io.Copy(file, &progressReader{reader: reader, progress: progress})
	if err != nil {
		return fmt.Errorf("failed to download %q: %w", key, stalledOr(ctx, err))
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to write %q: %w", localPath, err)
	}
	if err := os.Rename(tempPath, localPath); err != nil {
		return fmt.Errorf("failed to place downloaded %q: %w", localPath, err)
	}

	telemetry.ObjectStoreBytes.WithLabelValues(opDownload).Add(float64(read))
	return nil
}

// Objects of at least rangedDownloadMin bytes download as rangedDownloadPart
// byte ranges, rangedDownloadStreams at a time: one stream from S3 moves
// some tens of MB/s, so a 1 GB cold segment took most of a query's time.
const (
	rangedDownloadPart    = 16 << 20
	rangedDownloadStreams = 4
)

// rangedDownloadMin: a variable so tests can use small objects.
var rangedDownloadMin int64 = 64 << 20

// DownloadSized is Download for an object the catalog says is size bytes:
// a large one comes down in parallel byte ranges (its real size read
// first, so a wrong catalog size can't cut it short).
func (o *ObjectStore) DownloadSized(ctx context.Context, key, localPath string, size int64) error {
	if size < rangedDownloadMin {
		return o.Download(ctx, key, localPath)
	}
	actual, found, err := o.Size(ctx, key)
	if err != nil {
		return err
	}
	if !found || actual < rangedDownloadMin {
		return o.Download(ctx, key, localPath) // a missing key fails as Download's does
	}
	return o.downloadRanges(ctx, key, localPath, actual)
}

// downloadRanges writes key's size bytes to localPath, through a temp file
// as Download does.
func (o *ObjectStore) downloadRanges(ctx context.Context, key, localPath string, size int64) (err error) {
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return fmt.Errorf("failed to create local directory for %q: %w", localPath, err)
	}
	file, err := os.CreateTemp(filepath.Dir(localPath), filepath.Base(localPath)+".*.parquet.tmp")
	if err != nil {
		return fmt.Errorf("failed to create local file for %q: %w", localPath, err)
	}
	tempPath := file.Name()
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(tempPath)
		}
	}()
	if err := file.Truncate(size); err != nil {
		return fmt.Errorf("failed to size %q: %w", localPath, err)
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(rangedDownloadStreams)
	for offset := int64(0); offset < size; offset += rangedDownloadPart {
		length := min(rangedDownloadPart, size-offset)
		group.Go(func() error { return o.CopyRange(groupCtx, key, offset, length, file) })
	}
	if err := group.Wait(); err != nil {
		return fmt.Errorf("failed to download %q: %w", key, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to write %q: %w", localPath, err)
	}
	if err := os.Rename(tempPath, localPath); err != nil {
		return fmt.Errorf("failed to place downloaded %q: %w", localPath, err)
	}
	return nil
}

func (o *ObjectStore) Exists(ctx context.Context, key string) (bool, error) {
	_, found, err := o.Size(ctx, key)
	return found, err
}

// ObjectInfo is one listed object.
type ObjectInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// CopyRange writes length bytes of key from offset into file at the same
// offset, streaming: column chunks of a cold segment run to hundreds of MB,
// and reading each into memory (eight at a time, per query) OOM-killed an
// api replica.
func (o *ObjectStore) CopyRange(ctx context.Context, key string, offset, length int64, file io.WriterAt) (err error) {
	defer observeObjectStoreOp(opDownload, time.Now(), &err)
	ctx, progress, stop := watchTransfer(ctx, transferStallTimeout)
	defer stop()
	reader, err := o.bucket.NewRangeReader(ctx, key, offset, length, readOptions)
	if err != nil {
		return fmt.Errorf("failed to open a range of %q: %w", key, hideQuery(err))
	}
	defer func() { _ = reader.Close() }()
	written, err := io.Copy(io.NewOffsetWriter(file, offset), &progressReader{reader: reader, progress: progress})
	if err != nil {
		return fmt.Errorf("failed to read a range of %q: %w", key, stalledOr(ctx, err))
	}
	if written != length {
		return fmt.Errorf("read %d of %d bytes of a range of %q", written, length, key)
	}
	telemetry.ObjectStoreBytes.WithLabelValues(opDownload).Add(float64(written))
	return nil
}

// ReadRange is length bytes of key from offset - a column chunk of a
// partially downloaded segment (partial.go).
func (o *ObjectStore) ReadRange(ctx context.Context, key string, offset, length int64) (data []byte, err error) {
	defer observeObjectStoreOp(opDownload, time.Now(), &err)
	reader, err := o.bucket.NewRangeReader(ctx, key, offset, length, readOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to open a range of %q: %w", key, hideQuery(err))
	}
	defer func() { _ = reader.Close() }()
	data, err = io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read a range of %q: %w", key, hideQuery(err))
	}
	telemetry.ObjectStoreBytes.WithLabelValues(opDownload).Add(float64(len(data)))
	return data, nil
}

// Size is key's size; found is false when it doesn't exist.
func (o *ObjectStore) Size(ctx context.Context, key string) (size int64, found bool, err error) {
	start := time.Now()
	attrs, err := o.bucket.Attributes(ctx, key)
	if IsNotFound(err) {
		return 0, false, nil
	}
	observeObjectStoreOp(opExists, start, &err)
	if err != nil {
		return 0, false, fmt.Errorf("failed to read attributes of %q: %w", key, hideQuery(err))
	}
	return attrs.Size, true, nil
}

// CheckBucket fails unless the bucket exists and can be listed. blob's own
// IsAccessible drops the reason.
func (o *ObjectStore) CheckBucket(ctx context.Context) error {
	if _, _, err := o.bucket.ListPage(ctx, blob.FirstPageToken, 1, nil); err != nil {
		return fmt.Errorf("failed to list the bucket: %w", err)
	}
	return nil
}

// List calls fn for every object under prefix.
func (o *ObjectStore) List(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	iter := o.bucket.List(&blob.ListOptions{Prefix: prefix})
	for {
		object, err := iter.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to list %q: %w", prefix, hideQuery(err))
		}
		if object.IsDir {
			continue
		}
		if err := fn(ObjectInfo{Key: object.Key, Size: object.Size, ModTime: object.ModTime}); err != nil {
			return err
		}
	}
}

// Delete removes key. An already-missing key (a retried delete, an upload
// that never finished) is not an error.
func (o *ObjectStore) Delete(ctx context.Context, key string) error {
	start := time.Now()
	err := o.deleteObject(ctx, key)
	observeObjectStoreOp(opDelete, start, &err)
	if err != nil {
		return fmt.Errorf("failed to delete %q: %w", key, hideQuery(err))
	}
	return nil
}

func (o *ObjectStore) deleteObject(ctx context.Context, key string) error {
	if o.s3Client == nil {
		if err := o.bucket.Delete(ctx, key); !IsNotFound(err) {
			return err
		}
		return nil
	}
	// Not blob's Delete: its HEAD first makes a missing bucket look like a
	// missing object.
	_, err := o.s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(o.s3Bucket), Key: aws.String(key)})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == s3NoSuchKey {
		return nil
	}
	return err
}

// DeleteBatch removes keys; already-missing ones are not an error, as with
// Delete. One DeleteObjects request per 1,000 keys on S3, parallel single
// deletes elsewhere.
func (o *ObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if o.s3Client != nil && !o.batchDeleteRefused.Load() {
		for start := 0; start < len(keys); start += deleteBatchSize {
			err := o.deleteObjects(ctx, keys[start:min(start+deleteBatchSize, len(keys))])
			if err == nil {
				continue
			}
			if !batchDeleteUnsupported(err) {
				return err
			}
			if o.batchDeleteRefused.CompareAndSwap(false, true) {
				logger.GetLogger().
					Warn("object storage refuses batch deletes (DeleteObjects), deleting objects one at a time",
						"error", err)
			}
			return o.deleteEach(ctx, keys[start:])
		}
		return nil
	}
	return o.deleteEach(ctx, keys)
}

func (o *ObjectStore) deleteEach(ctx context.Context, keys []string) error {
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(deleteParallelism)
	for _, key := range keys {
		group.Go(func() error { return o.Delete(groupCtx, key) })
	}
	return group.Wait()
}

// ObjectKeyFor builds a new upload's key:
// <stream>/<project_id>/<yyyy>/<mm>/<dd>/<level>/<segment_id>.parquet, dated by
// the segment's newest row (UTC), so a lifecycle rule on a date prefix only
// matches data at least that old. Older uploads keep the key their catalog row
// records.
func ObjectKeyFor(record *SegmentRecord) string {
	day := record.MaxTime.UTC()
	return fmt.Sprintf("%s/%s/%04d/%02d/%02d/%d/%s.parquet",
		record.Stream, record.ProjectID, day.Year(), int(day.Month()), day.Day(), record.Level, record.ID)
}

// observeObjectStoreOp takes err by pointer so a deferred call sees the
// function's final return value.
func observeObjectStoreOp(op string, start time.Time, err *error) {
	result := telemetry.ResultOK
	if *err != nil {
		result = telemetry.ResultError
	}
	telemetry.ObjectStoreRequests.WithLabelValues(op, result).Inc()
	telemetry.ObjectStoreDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())
}

// batchDeleteUnsupported tells a store that has no DeleteObjects from a
// failed batch: Incus answers InvalidRequest ("Bucket lifecycle is managed by
// the Incus API"), others NotImplemented or 405/501.
func batchDeleteUnsupported(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotImplemented", "XNotImplemented", "InvalidRequest", "MethodNotAllowed":
			return true
		}
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		status := respErr.HTTPStatusCode()
		return status == http.StatusNotImplemented || status == http.StatusMethodNotAllowed
	}
	return false
}

func (o *ObjectStore) deleteObjects(ctx context.Context, keys []string) (err error) {
	defer observeObjectStoreOp(opDeleteBatch, time.Now(), &err)

	objects := make([]s3types.ObjectIdentifier, len(keys))
	for i, key := range keys {
		objects[i] = s3types.ObjectIdentifier{Key: aws.String(key)}
	}
	out, err := o.s3Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(o.s3Bucket),
		Delete: &s3types.Delete{Objects: objects, Quiet: aws.Bool(true)},
	})
	if err != nil {
		return fmt.Errorf("failed to delete %d objects: %w", len(keys), err)
	}
	var failures []error
	for _, failure := range out.Errors {
		if aws.ToString(failure.Code) == s3NoSuchKey {
			continue
		}
		failures = append(failures, fmt.Errorf("%s: %s", aws.ToString(failure.Key), aws.ToString(failure.Message)))
	}
	if len(failures) > 0 {
		return fmt.Errorf("failed to delete %d of %d objects: %w", len(failures), len(keys), errors.Join(failures...))
	}
	return nil
}

// ObjectTags are a segment object's tags for S3 lifecycle rules, read from its
// key. A bucket allows 1,000 rules, so per-project schedules filter on tags,
// not prefixes. None for a key in another layout. S3 only: GCS lifecycle rules
// can't filter on metadata, and writing Azure's index tags needs a wider role.
func ObjectTags(key string) map[string]string {
	parts := strings.Split(key, "/")
	if len(parts) != 7 || !strings.HasSuffix(parts[6], ".parquet") {
		return nil
	}
	return map[string]string{
		"obzly-stream":  parts[0],
		"obzly-project": parts[1],
		"obzly-level":   parts[5],
	}
}

// uploadBufferSize fits an object of size bytes in one upload chunk (one byte
// over, as a full chunk means that more may follow), up to defaultUploadChunk.
func uploadBufferSize(size int64) int {
	return int(min(size+1, defaultUploadChunk))
}

// writerOptions tags an S3 upload with ObjectTags; other stores ignore it.
func writerOptions(key string) *blob.WriterOptions {
	tags := ObjectTags(key)
	if len(tags) == 0 {
		return nil
	}
	values := url.Values{}
	for name, value := range tags {
		values.Set(name, value)
	}
	tagging := values.Encode()
	return &blob.WriterOptions{BeforeWrite: func(as func(any) bool) error {
		var input *transfermanager.UploadObjectInput
		if as(&input) {
			input.Tagging = aws.String(tagging)
		}
		return nil
	}}
}

// watchTransfer returns a context cancelled with errTransferStalled once
// progress hasn't been called for stall, the progress callback and a stop
// to call when the transfer ends.
func watchTransfer(ctx context.Context, stall time.Duration) (context.Context, func(), func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(min(stall/4, 5*time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if now.Sub(time.Unix(0, last.Load())) > stall {
					cancel(errTransferStalled)
					return
				}
			}
		}
	}()
	progress := func() { last.Store(time.Now().UnixNano()) }
	stop := func() {
		close(done)
		cancel(nil)
	}
	return ctx, progress, stop
}

// stalledOr names a stall as the cause of err, the driver's.
func stalledOr(ctx context.Context, err error) error {
	err = hideQuery(err)
	if errors.Is(context.Cause(ctx), errTransferStalled) {
		return fmt.Errorf("%w (no bytes moved for %s): %w", errTransferStalled, transferStallTimeout, err)
	}
	return err
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}
