package report

import (
	"context"

	"github.com/google/uuid"

	"obzly/internal/synthetics/spec"
)

// PosturePath is where a Site receives posture batches, next to the cost batches.
const PosturePath = "/v1/cloud/posture"

// MaxPostureFindingsPerChunk keeps each request well inside the Site's body limit.
const MaxPostureFindingsPerChunk = 5000

// SendPosture sends one refresh to the destination's Site in chunks; the Site applies it once
// every chunk has arrived. The runs and accounts go with the first chunk.
func (s *Sender) SendPosture(ctx context.Context, destination spec.Destination, batch spec.PostureBatch) error {
	batch.BatchID = uuid.NewString()
	batch = batch.ForWire()
	findings, recheck := batch.Findings, spec.PostureRecheck{}
	if batch.Recheck != nil {
		recheck = *batch.Recheck
	}
	total := len(findings) + len(recheck.Findings)
	chunks := max(1, (total+MaxPostureFindingsPerChunk-1)/MaxPostureFindingsPerChunk)
	return s.sendBatch(ctx, destination, PosturePath, chunks, func(seq int) any {
		chunk := batch
		chunk.Seq, chunk.Total = seq, chunks
		from, to := (seq-1)*MaxPostureFindingsPerChunk, min(total, seq*MaxPostureFindingsPerChunk)
		chunk.Findings = findings[min(from, len(findings)):min(to, len(findings))]
		if batch.Recheck != nil {
			chunk.Recheck = &spec.PostureRecheck{Runs: recheck.Runs,
				Findings: recheck.Findings[max(from-len(findings), 0):max(to-len(findings), 0)]}
		}
		if seq > 1 {
			chunk.Runs, chunk.Accounts = nil, nil
			if chunk.Recheck != nil {
				chunk.Recheck.Runs = nil
			}
		}
		return chunk
	})
}
