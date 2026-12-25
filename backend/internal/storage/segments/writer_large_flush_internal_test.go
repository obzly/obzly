package segments

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Full buffers take turns in the shared writer database; small ones, as the
// query tail writes, never wait for them.
func Test_FlushProject_WhileALargeFlushRuns_OnlyAnotherLargeOneWaits(t *testing.T) {
	schema := Schema{Stream: "test_large_flush", Columns: []ColumnDef{{Name: "v", Type: "BIGINT"}}}
	writer, err := NewWriter(t.TempDir(), schema, WithMaxBytes(1<<40))
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	small, large := uuid.New(), uuid.New()
	for project, bytes := range map[uuid.UUID]int64{small: largeFlushBytes, large: largeFlushBytes + 1} {
		_, err := writer.Append(project, []any{int64(1)}, bytes, time.Now().UTC())
		require.NoError(t, err)
	}
	flush := func(project uuid.UUID) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := writer.FlushProject(project)
			done <- err
		}()
		return done
	}

	largeFlushes <- struct{}{}
	waiting := flush(large)
	select {
	case err := <-flush(small):
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a small flush waited")
	}
	select {
	case <-waiting:
		t.Fatal("two large flushes ran at once")
	case <-time.After(200 * time.Millisecond):
	}
	<-largeFlushes
	select {
	case err := <-waiting:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the large flush never ran")
	}
}
