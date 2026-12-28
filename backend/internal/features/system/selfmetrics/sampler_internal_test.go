package system_selfmetrics

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func createPending(t *testing.T, stream string) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, (&segments.SegmentRepository{}).Create(&segments.SegmentRecord{
		ProjectID: uuid.New(), Stream: stream, Path: "/data/" + uuid.NewString() + ".parquet", RowCount: 1,
		SizeBytes: 1024, MinTime: now.Add(-time.Minute), MaxTime: now, SchemaVersion: segments.CurrentSchemaVersion,
	}))
}

// The pending-upload gauges follow every sample; the full segment counts,
// a scan of the whole catalog, only every countsInterval.
func Test_SampleCatalog_CountsSegmentsEveryFewMinutes_PendingUploadsEverySample(t *testing.T) {
	stream := "selfmetrics_" + uuid.NewString()[:8]
	clock := time.Now()
	s := newSampler(slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{Catalog: true, ObjectStorageEnabled: true}, []string{stream})
	s.now = func() time.Time { return clock }
	createPending(t, stream)

	require.NoError(t, s.sampleCatalog())
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.CatalogSegments.WithLabelValues(stream)))
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.CatalogPendingUpload.WithLabelValues(stream)))

	createPending(t, stream)
	clock = clock.Add(SampleInterval)
	require.NoError(t, s.sampleCatalog())
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.CatalogSegments.WithLabelValues(stream)), "not recounted yet")
	require.Equal(t, 2.0, testutil.ToFloat64(telemetry.CatalogPendingUpload.WithLabelValues(stream)))
	require.Equal(t, 1.0, testutil.ToFloat64(telemetry.CatalogSmallSegments.WithLabelValues(stream)))

	clock = clock.Add(countsInterval)
	require.NoError(t, s.sampleCatalog())
	require.Equal(t, 2.0, testutil.ToFloat64(telemetry.CatalogSegments.WithLabelValues(stream)))
	require.Equal(t, 2.0, testutil.ToFloat64(telemetry.CatalogSmallSegments.WithLabelValues(stream)))
}

func Test_OldestBatchAge_EmptyStream_IsZero(t *testing.T) {
	now := time.Now().UTC()
	require.Zero(t, oldestBatchAge(jetstream.StreamState{FirstTime: now.Add(-time.Hour)}, now))
	require.Equal(t, time.Hour, oldestBatchAge(jetstream.StreamState{Msgs: 1, FirstTime: now.Add(-time.Hour)}, now))
	require.Zero(t, oldestBatchAge(jetstream.StreamState{Msgs: 1, FirstTime: now.Add(time.Second)}, now), "clocks differ")
}
