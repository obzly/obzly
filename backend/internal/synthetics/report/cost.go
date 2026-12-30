package report

import (
	"context"

	"github.com/google/uuid"

	"obzly/internal/synthetics/spec"
)

// CostPath is where a Site receives cost batches, next to the OTLP endpoints.
const CostPath = "/v1/cloud/cost"

// MaxCostRowsPerChunk keeps each request well inside the Site's body limit.
const MaxCostRowsPerChunk = 20000

// SendCost sends one batch to the destination's Site in chunks; the Site applies the batch once
// every chunk has arrived. A batch with no rows is still sent: it clears the days it covers.
func (s *Sender) SendCost(ctx context.Context, destination spec.Destination, batch spec.CostBatch) error {
	batch.BatchID = uuid.NewString()
	chunks := max(1, (len(batch.Rows)+MaxCostRowsPerChunk-1)/MaxCostRowsPerChunk)
	rows, forecast := batch.Rows, batch.Forecast
	return s.sendBatch(ctx, destination, CostPath, chunks, func(seq int) any {
		chunk := batch
		chunk.Seq, chunk.Total = seq, chunks
		chunk.Rows = rows[(seq-1)*MaxCostRowsPerChunk : min(len(rows), seq*MaxCostRowsPerChunk)]
		chunk.Forecast = nil
		if seq == chunks {
			chunk.Forecast = forecast
		}
		return chunk
	})
}
