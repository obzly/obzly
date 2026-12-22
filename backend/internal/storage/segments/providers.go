package segments

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"cloud.google.com/go/storage"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
	"gocloud.dev/gcp"
	"google.golang.org/api/googleapi"
)

const (
	schemeS3    = "s3"
	schemeGCS   = "gs"
	schemeAzure = "azblob"
	// supportedSchemes is what OBJECT_STORAGE_URL may start with (mem:// is
	// for tests).
	supportedSchemes = "s3://, gs://, azblob:// or file://"
	// gcsMaxAttempts: how often one GCS request is tried, up to 15 s in all.
	gcsMaxAttempts = 5
	// gcsUploadMaxAttempts is more than fit in any upload's own timeout.
	gcsUploadMaxAttempts = 100
	// gcsUploadChunk is the GCS client's own chunk size.
	gcsUploadChunk = 16 << 20
	// azureBlobNotFound is Azure's code for a missing blob, as opposed to a
	// missing container or account.
	azureBlobNotFound = "BlobNotFound"
	// S3's codes for a missing bucket and a missing object.
	s3NoSuchBucket = "NoSuchBucket"
	s3NoSuchKey    = "NoSuchKey"
)

// urlQuery is the query string of a URL in an error message.
var urlQuery = regexp.MustCompile(`(https?://[^\s"?]+)\?[^\s"]*`)

// queryHiddenError is err with its URLs' query strings left out of the message.
type queryHiddenError struct{ err error }

// NewObjectStore opens OBJECT_STORAGE_URL's bucket. Nothing is requested from
// it yet, so a wrong bucket name or missing permission shows on first use.
func NewObjectStore(ctx context.Context, bucketURL string) (*ObjectStore, error) {
	parsed, err := url.Parse(bucketURL)
	if err != nil {
		return nil, fmt.Errorf("invalid object storage URL: %w", err)
	}
	if !blob.DefaultURLMux().ValidBucketScheme(parsed.Scheme) {
		return nil, fmt.Errorf("unsupported object storage URL %q: it must start with %s", bucketURL, supportedSchemes)
	}
	if parsed.Scheme == schemeGCS {
		if err := checkGoogleCredentials(ctx, parsed.Query()); err != nil {
			return nil, fmt.Errorf("failed to open object storage bucket %q: %w", bucketURL, err)
		}
	}
	bucket, err := blob.OpenBucket(ctx, bucketURL)
	if err != nil {
		if parsed.Scheme == schemeAzure {
			err = fmt.Errorf("%w (AZURE_STORAGE_ACCOUNT or ?storage_account= names the storage account)", err)
		}
		return nil, fmt.Errorf("failed to open object storage bucket %q: %w", bucketURL, err)
	}
	store := &ObjectStore{bucket: bucket}
	switch parsed.Scheme {
	case schemeS3:
		var client *s3.Client
		if bucket.As(&client) {
			store.s3Client, store.s3Bucket = client, parsed.Host
			store.s3Prefix = parsed.Query().Get("prefix")
		}
	case schemeGCS:
		// By default the client doesn't retry an upload or a delete, as neither
		// is idempotent in general. Obzly's are: a key's contents never change
		// and a repeated delete is fine.
		var client *storage.Client
		store.isGCS = true
		if bucket.As(&client) {
			client.SetRetry(storage.WithPolicy(storage.RetryAlways), storage.WithMaxAttempts(gcsMaxAttempts))
		}
	}
	return store, nil
}

// gcsWriterOptions are for uploading an object of size bytes.
func gcsWriterOptions(size int64) *blob.WriterOptions {
	return &blob.WriterOptions{
		// The driver allocates a whole chunk for every object, so this fits a
		// small one (one byte over, as a full chunk means that more may follow).
		BufferSize: int(min(size+1, gcsUploadChunk)),
		// Retry until the upload's timeout or the stall watchdog ends it: three
		// failed uploads of a merge leave its segments unmerged for good. An
		// upload's retries start 100 ms apart, so gcsMaxAttempts (which counts
		// for uploads since storage v1.71.1) would be over within 1.5 s, and a
		// chunk of a large one is given up after 32 s by default.
		BeforeWrite: func(as func(any) bool) error {
			var object **storage.ObjectHandle // before the writer, made from it
			if as(&object) {
				*object = (*object).Retryer(storage.WithMaxAttempts(gcsUploadMaxAttempts))
			}
			var writer *storage.Writer
			if as(&writer) {
				writer.ChunkRetryDeadline = transferStallTimeout
			}
			return nil
		},
	}
}

// checkGoogleCredentials fails without Application Default Credentials. The
// gs:// driver only prints a warning and keeps empty ones for the process's
// life, so a pod that started before its metadata server answered would never
// reach the bucket; failing here restarts it instead.
func checkGoogleCredentials(ctx context.Context, query url.Values) error {
	if query.Get("anonymous") == "true" || query.Get("access_id") == "-" || os.Getenv("STORAGE_EMULATOR_HOST") != "" {
		return nil
	}
	if _, err := gcp.DefaultCredentials(ctx); err != nil {
		return fmt.Errorf("no Google Cloud credentials (Workload Identity or GOOGLE_APPLICATION_CREDENTIALS): %w", err)
	}
	return nil
}

// IsNotFound reports whether err says that the object doesn't exist. The
// drivers' own NotFound is wider: gs:// uses it for 403 Forbidden, azblob:// for
// a missing container or a failed DNS lookup, and s3:// for a missing bucket.
// Reading those as "gone" would have reconcile retire live segments and deletes
// drop objects still there. Two gaps, where the answer has no detail: a gs://
// read, and S3 metadata (a HEAD's 404 has no body), of a missing bucket. Check
// the bucket (CheckBucket) before acting on S3 metadata.
func IsNotFound(err error) bool {
	if gcerrors.Code(err) != gcerrors.NotFound {
		return false
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		return googleErr.Code == http.StatusNotFound && !strings.Contains(googleErr.Error(), "bucket does not exist")
	}
	var azureErr *azcore.ResponseError
	if errors.As(err, &azureErr) {
		return azureErr.ErrorCode == azureBlobNotFound
	}
	var s3Err smithy.APIError
	if errors.As(err, &s3Err) && s3Err.ErrorCode() == s3NoSuchBucket {
		return false
	}
	var dnsErr *net.DNSError
	return !errors.As(err, &dnsErr)
}

// deleteRefused tells a store that won't delete an object (a legal hold, a
// retention lock, a lease) from one that is missing, down or out of reach.
func deleteRefused(err error) bool {
	var status int
	var googleErr *googleapi.Error
	var azureErr *azcore.ResponseError
	var s3Err *smithyhttp.ResponseError
	switch {
	case errors.As(err, &googleErr):
		status = googleErr.Code
	case errors.As(err, &azureErr):
		status = azureErr.StatusCode
	case errors.As(err, &s3Err):
		status = s3Err.HTTPStatusCode()
	}
	return status == http.StatusForbidden || status == http.StatusConflict || status == http.StatusPreconditionFailed
}

func (e *queryHiddenError) Error() string {
	return urlQuery.ReplaceAllString(e.err.Error(), "$1")
}

func (e *queryHiddenError) Unwrap() error { return e.err }

// hideQuery keeps secrets out of logs: a failed connection's error names the
// whole request URL, which on Azure ends in the SAS token's signature.
func hideQuery(err error) error {
	if err == nil {
		return nil
	}
	return &queryHiddenError{err}
}
