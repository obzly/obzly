package segments

import (
	"testing"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
)

// The client's default gives up on a chunk of a large upload after 32 s.
func Test_GCSWriterOptions_RetriesAChunkUntilTheUploadStalls(t *testing.T) {
	writer := &storage.Writer{}

	require.NoError(t, gcsWriterOptions(1<<30).BeforeWrite(func(target any) bool {
		if p, ok := target.(**storage.Writer); ok {
			*p = writer
			return true
		}
		return false
	}))

	require.Equal(t, transferStallTimeout, writer.ChunkRetryDeadline)
}
