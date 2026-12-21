package segments_test

import (
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_IngestSeqs_CreateListAndClear_RoundTripThroughTheCatalog(t *testing.T) {
	repo := &segments.SegmentRepository{}
	stream := uniqueStream()
	projectID := uuid.New()
	base := time.Now().UTC()
	record := segments.FromSegment(sampleSegment(projectID, stream, base, base.Add(time.Minute)))
	record.IngestSeqs = segments.IngestSeqs{7, 1 << 40}
	plain := segments.FromSegment(sampleSegment(projectID, stream, base, base.Add(time.Minute)))
	require.NoError(t, repo.Create(record))
	require.NoError(t, repo.Create(plain))
	t.Cleanup(func() { deleteStream(t, repo, projectID, stream) })

	require.Equal(t, map[uuid.UUID]segments.IngestSeqs{record.ID: {7, 1 << 40}, plain.ID: nil},
		ingestSeqsByID(t, repo, projectID, stream))

	before := time.Now().UTC()
	require.NoError(t, repo.ClearIngestSeqs([]*segments.SegmentRecord{record}))

	require.Equal(t, map[uuid.UUID]segments.IngestSeqs{record.ID: nil, plain.ID: nil},
		ingestSeqsByID(t, repo, projectID, stream))
	records, err := repo.ListByProject(projectID, stream)
	require.NoError(t, err)
	for _, listed := range records {
		if listed.ID == plain.ID {
			require.Nil(t, listed.AckedAt, "never held any")
			continue
		}
		require.NotNil(t, listed.AckedAt)
		require.False(t, listed.AckedAt.Before(before.Truncate(time.Microsecond)), "when they were acked")
	}
}

// A merged file has no IngestSeqs, so a flush whose batches may not be acked
// is left out of compaction: the query-time tail would serve them again
// beside the merged file. After IngestAckGrace it merges anyway.
func Test_PlanCompaction_FlushAwaitingAck_WaitsUntilAckedOrTheGrace(t *testing.T) {
	young := flushes(segments.L0MaxFiles, 1<<20, 20*time.Minute)
	young[len(young)-1].IngestSeqs = segments.IngestSeqs{42}
	require.Empty(t, segments.PlanCompaction(young, planNow).Merges, "one short of L0MaxFiles")

	young[len(young)-1].IngestSeqs = nil
	require.Len(t, segments.PlanCompaction(young, planNow).Merges, 1, "acked")

	old := flushes(segments.L0MaxFiles, 1<<20, segments.IngestAckGrace+time.Hour)
	old[len(old)-1].IngestSeqs = segments.IngestSeqs{42}
	require.Len(t, segments.PlanCompaction(old, planNow).Merges, 1, "past the grace")
}

func ingestSeqsByID(
	t *testing.T,
	repo *segments.SegmentRepository,
	projectID uuid.UUID,
	stream string,
) map[uuid.UUID]segments.IngestSeqs {
	t.Helper()
	records, err := repo.ListByProject(projectID, stream)
	require.NoError(t, err)
	seqs := map[uuid.UUID]segments.IngestSeqs{}
	for _, record := range records {
		seqs[record.ID] = record.IngestSeqs
	}
	return seqs
}
