package segments

import (
	"context"
	"net"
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
