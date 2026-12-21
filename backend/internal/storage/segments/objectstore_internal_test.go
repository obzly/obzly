package segments

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
)

func Test_ReadOptions_OnAnS3Read_TurnOffTheChecksumSkippedLog(t *testing.T) {
	var perRead []func(*s3.Options)
	require.NoError(t, readOptions.BeforeRead(func(target any) bool {
		if p, ok := target.(**[]func(*s3.Options)); ok {
			*p = &perRead
			return true
		}
		return false
	}))
	require.Len(t, perRead, 1)
	options := s3.Options{}
	perRead[0](&options)
	assert.True(t, options.DisableLogOutputChecksumValidationSkipped)

	assert.NoError(t, readOptions.BeforeRead(func(any) bool { return false }), "other providers: nothing to set")
}

// unresolvedBucket is a bucket whose host doesn't resolve, which azblob://
// calls "not found".
type unresolvedBucket struct{ driver.Bucket }

func (unresolvedBucket) Attributes(context.Context, string) (*driver.Attributes, error) {
	return nil, &net.DNSError{Err: "no such host", Name: "example.blob.core.windows.net", IsNotFound: true}
}

func (unresolvedBucket) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.NotFound }

func (unresolvedBucket) Close() error { return nil }

func Test_Size_HostNotResolved_IsNotAMissingObject(t *testing.T) {
	store := &ObjectStore{bucket: blob.NewBucket(unresolvedBucket{})}
	t.Cleanup(func() { _ = store.Close() })

	_, _, err := store.Size(context.Background(), "logs/a.parquet")

	require.ErrorContains(t, err, "no such host")
	assert.False(t, IsNotFound(nil))
}

// unreachableBucket fails every request as net/http does when it can't
// connect: the error names the URL, with the SAS token azblob:// adds to it.
type unreachableBucket struct{ driver.Bucket }

type unreachableWriter struct{}

func errUnreachable() error {
	return &url.Error{Op: "Get", Err: errors.New("connection refused"),
		URL: "https://example.blob.core.windows.net/segments/logs%2Fa.parquet?sv=2024-01-01&sig=SIGNATURE"}
}

func (unreachableBucket) Attributes(context.Context, string) (*driver.Attributes, error) {
	return nil, errUnreachable()
}

func (unreachableBucket) NewRangeReader(
	context.Context, string, int64, int64, *driver.ReaderOptions,
) (driver.Reader, error) {
	return nil, errUnreachable()
}

func (unreachableBucket) NewTypedWriter(
	context.Context, string, string, *driver.WriterOptions,
) (driver.Writer, error) {
	return unreachableWriter{}, nil
}

func (unreachableBucket) ListPaged(context.Context, *driver.ListOptions) (*driver.ListPage, error) {
	return nil, errUnreachable()
}

func (unreachableBucket) Delete(context.Context, string, *driver.DeleteOptions) error {
	return errUnreachable()
}

func (unreachableBucket) As(any) bool { return false }

func (unreachableBucket) ErrorAs(error, any) bool { return false }

func (unreachableBucket) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.Unknown }

func (unreachableBucket) Close() error { return nil }

func (unreachableWriter) Write([]byte) (int, error) { return 0, errUnreachable() }

func (unreachableWriter) Close() error { return errUnreachable() }

func Test_ObjectStore_RequestFails_ErrorHidesTheURLsQuery(t *testing.T) {
	ctx := context.Background()
	store := &ObjectStore{bucket: blob.NewBucket(unreachableBucket{})}
	t.Cleanup(func() { _ = store.Close() })
	const key = "logs/a.parquet"
	local := filepath.Join(t.TempDir(), "a.parquet")
	require.NoError(t, os.WriteFile(local, []byte("rows"), 0o600))
	file, err := os.Create(filepath.Join(t.TempDir(), "partial.parquet"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })

	failures := map[string]error{
		"upload":      store.Upload(ctx, key, local),
		"download":    store.Download(ctx, key, local+".copy"),
		"copy range":  store.CopyRange(ctx, key, 0, 1, file),
		"list":        store.List(ctx, "logs/", func(ObjectInfo) error { return nil }),
		"delete":      store.Delete(ctx, key),
		"batchdelete": store.DeleteBatch(ctx, []string{key}),
	}
	_, failures["read range"] = store.ReadRange(ctx, key, 0, 1)
	_, _, failures["size"] = store.Size(ctx, key)
	_, failures["exists"] = store.Exists(ctx, key)

	for operation, err := range failures {
		require.ErrorContains(t, err, "connection refused", operation)
		assert.NotContains(t, err.Error(), "SIGNATURE", operation)
		assert.ErrorContains(t, err, "example.blob.core.windows.net", operation)
		var urlErr *url.Error
		assert.ErrorAs(t, err, &urlErr, "%s: callers can still inspect the cause", operation)
	}
}
