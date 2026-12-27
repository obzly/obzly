package query

import (
	"context"
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Arguments keep their type across the wire: a time must bind as a
// timestamp, not a string.
func Test_Fragment_RoundTripsThroughTheWire(t *testing.T) {
	at := time.Date(2026, 10, 2, 8, 30, 0, 123456789, time.UTC)
	fragment := Fragment{
		ID: "f1", QueryID: "q1", Stream: "logs", SQL: "SELECT 1",
		Segments: []*segments.SegmentRecord{{ID: uuid.New(), ObjectKey: "k", Stats: &segments.SegmentStats{}}},
		Args:     []any{"text", int64(7), 3, 1.5, true, at, nil},
	}

	data, err := encodeFragment(fragment, nil)
	require.NoError(t, err)
	decoded, shipped, err := decodeFragment(data)
	require.NoError(t, err)
	require.Empty(t, shipped)

	require.Equal(t, []any{"text", int64(7), int64(3), 1.5, true, at, nil}, decoded.Args)
	require.Equal(t, fragment.Segments[0].ID, decoded.Segments[0].ID)
	require.Equal(t, "q1", decoded.QueryID)
	require.Nil(t, decoded.Segments[0].Stats, "stats stay behind")
}

// Trace ids and which filters a segment has reach the executor, which
// skips segments by them; the value lists stay behind.
func Test_Fragment_TraceIDsAndFilterFlags_RoundTripThroughTheWire(t *testing.T) {
	fragment := Fragment{
		ID: "f1", Stream: "spans", SQL: "SELECT 1", TraceIDs: []string{"4bf92f3577b34da6a3ce929d0e0e4736"},
		Segments: []*segments.SegmentRecord{
			{ID: uuid.New(), Stats: &segments.SegmentStats{Services: []string{"gateway"}, TraceBloom: new(true)}},
			{ID: uuid.New(), Stats: &segments.SegmentStats{TokenBloom: true, TraceBloom: new(false)}},
			{ID: uuid.New(), Stats: &segments.SegmentStats{Services: []string{"gateway"}}},
		},
	}

	data, err := encodeFragment(fragment, nil)
	require.NoError(t, err)
	decoded, _, err := decodeFragment(data)
	require.NoError(t, err)

	require.Equal(t, fragment.TraceIDs, decoded.TraceIDs)
	require.Equal(t, &segments.SegmentStats{TraceBloom: new(true)}, decoded.Segments[0].Stats)
	require.Equal(t, &segments.SegmentStats{TokenBloom: true}, decoded.Segments[1].Stats)
	require.Nil(t, decoded.Segments[2].Stats)
}

func Test_EncodeFragment_WithLocalFiles_IsRejected(t *testing.T) {
	_, err := encodeFragment(Fragment{ID: "f1", LocalFiles: []segments.ResolvedFile{{Path: "/tail"}}}, nil)

	require.ErrorContains(t, err, "cannot run remotely")
}

func Test_Fragment_Timeout_RoundTripsThroughTheWire(t *testing.T) {
	data, err := encodeFragment(Fragment{ID: "f1", Stream: "logs", SQL: "SELECT 1", Timeout: 9 * time.Minute}, nil)
	require.NoError(t, err)
	decoded, _, err := decodeFragment(data)
	require.NoError(t, err)
	require.Equal(t, 9*time.Minute, decoded.Timeout)

	data, err = encodeFragment(Fragment{ID: "f2", Stream: "logs", SQL: "SELECT 1"}, nil)
	require.NoError(t, err)
	require.NotContains(t, string(data), "timeoutMs", "a fragment without its own timeout looks as before")
}

func Test_ExecutorTimeout_UsesTheFragmentsWithinTheMaximum(t *testing.T) {
	require.Equal(t, fragmentTimeout, executorTimeout(Fragment{}))
	require.Equal(t, 9*time.Minute, executorTimeout(Fragment{Timeout: 9 * time.Minute}))
	require.Equal(t, maxFragmentTimeout, executorTimeout(Fragment{Timeout: 5 * time.Hour}))
}

// A query job's search or SQL table runs until the job's deadline; failing
// every fragment at 170 s failed wide job queries at about 3 minutes.
func Test_FragmentTimeoutFor_OnlyAQueryJobRunsPastTheDefault(t *testing.T) {
	long, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	short, cancelShort := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelShort()
	tooLong, cancelTooLong := context.WithTimeout(context.Background(), 5*time.Hour)
	defer cancelTooLong()

	require.Equal(t, fragmentTimeout, fragmentTimeoutFor(long), "only a job's context opts in")
	require.Equal(t, fragmentTimeout, fragmentTimeoutFor(WithFragmentsUntilDeadline(context.Background())))
	require.InDelta(t, float64(10*time.Minute), float64(fragmentTimeoutFor(WithFragmentsUntilDeadline(long))),
		float64(time.Second))
	require.Equal(t, fragmentTimeout, fragmentTimeoutFor(WithFragmentsUntilDeadline(short)))
	require.Equal(t, maxFragmentTimeout, fragmentTimeoutFor(WithFragmentsUntilDeadline(tooLong)))
}
