package report

import (
	"context"

	"github.com/google/uuid"

	"obzly/internal/synthetics/spec"
)

// AdvicePath is where a Site receives cost advice batches, next to the cost batches.
const AdvicePath = "/v1/cloud/advice"

// MaxAdviceRecommendationsPerChunk keeps each request well inside the Site's body limit.
const MaxAdviceRecommendationsPerChunk = 5000

// SendAdvice sends one advice refresh to the destination's Site in chunks; the Site applies it
// once every chunk has arrived. Everything but the recommendations goes with the first.
func (s *Sender) SendAdvice(ctx context.Context, destination spec.Destination, batch spec.AdviceBatch) error {
	batch.BatchID = uuid.NewString()
	recs := batch.Recommendations
	chunks := max(1, (len(recs)+MaxAdviceRecommendationsPerChunk-1)/MaxAdviceRecommendationsPerChunk)
	chunks = min(chunks, spec.MaxAdviceChunks)
	return s.sendBatch(ctx, destination, AdvicePath, chunks, func(seq int) any {
		chunk := batch
		chunk.Seq, chunk.Total = seq, chunks
		chunk.Recommendations = recs[min(len(recs), (seq-1)*MaxAdviceRecommendationsPerChunk):min(len(recs),
			seq*MaxAdviceRecommendationsPerChunk)]
		if seq > 1 {
			chunk.Sections, chunk.Commitments, chunk.Coverage, chunk.Options = nil, nil, nil, nil
			chunk.Read, chunk.Accounts, chunk.Retried = nil, nil, nil
		}
		return chunk
	})
}
