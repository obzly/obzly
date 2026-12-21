package segments

import (
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"time"

	"obzly/internal/storage"
)

// A worker's L0 segment becomes readable (on its disk, or uploaded) before
// JetStream confirms the acks of the batches it holds, and until then the
// query-time tail still has those batches. IngestSeqs, the batches' stream
// sequences, lets a query take each batch from one of the two: the tail
// leaves out a batch a readable segment has. The worker clears them once
// the acks are confirmed and sets AckedAt, from when the segment counts as
// readable: a tail refreshed before then may still hold the batches, so the
// query refreshes it first.

// IngestAckGrace: an L0 segment still holding IngestSeqs this long after its
// flush is compacted anyway. Acks are confirmed within seconds, or given up
// (redelivered) after the consumers' ack wait of 5 minutes; a clear that
// failed must not keep its segment out of compaction for good.
const IngestAckGrace = 15 * time.Minute

// IngestSeqs are the JetStream stream sequences of the batches whose rows a
// segment holds, stored as BIGINT[]; empty for a segment not written from
// JetStream batches or whose batches are acked.
type IngestSeqs []uint64

// GormDataType tells GORM the column type.
func (IngestSeqs) GormDataType() string {
	return "bigint[]"
}

// Value writes the array literal, or NULL when empty.
func (s IngestSeqs) Value() (driver.Value, error) {
	if len(s) == 0 {
		return nil, nil
	}
	parts := make([]string, len(s))
	for i, seq := range s {
		parts[i] = strconv.FormatUint(seq, 10)
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

// Scan reads a BIGINT[] in Postgres' text form.
func (s *IngestSeqs) Scan(value any) error {
	var text string
	switch v := value.(type) {
	case nil:
		*s = nil
		return nil
	case []byte:
		text = string(v)
	case string:
		text = v
	default:
		return fmt.Errorf("unsupported ingest_seqs type %T", value)
	}
	text = strings.TrimSuffix(strings.TrimPrefix(text, "{"), "}")
	if text == "" {
		*s = nil
		return nil
	}
	parts := strings.Split(text, ",")
	seqs := make(IngestSeqs, len(parts))
	for i, part := range parts {
		seq, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid ingest_seqs element %q: %w", part, err)
		}
		seqs[i] = seq
	}
	*s = seqs
	return nil
}

// AwaitingAck: record's batches may not be acked yet, so compaction leaves
// it alone (a merged file has no IngestSeqs, and the tail would serve its
// batches again).
func AwaitingAck(record *SegmentRecord, now time.Time) bool {
	return len(record.IngestSeqs) > 0 && now.Sub(record.CreatedAt) < IngestAckGrace
}

// ClearIngestSeqs records that the batches of records are acked.
func (r *SegmentRepository) ClearIngestSeqs(records []*SegmentRecord) error {
	if len(records) == 0 {
		return nil
	}
	return byRecords(storage.GetDb().Model(&SegmentRecord{}), records).
		Where("ingest_seqs IS NOT NULL").
		UpdateColumns(map[string]any{"ingest_seqs": nil, "acked_at": time.Now().UTC()}).Error
}
