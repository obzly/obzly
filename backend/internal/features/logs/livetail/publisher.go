// Package logs_livetail is the Logs page's push-based Live Tail: accepted logs
// are published per project, and each open tail matches them against the
// viewer's filter with logs_core.Matches (the in-memory twin of the search
// SQL). Transport is core NATS with the broker (only while a tail is open),
// else Valkey Pub/Sub; see bus.go.
package logs_livetail

import (
	"context"
	"log/slog"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

const (
	// maxInFlightPublishes bounds the goroutines publishing to tails at
	// once: with a slow transport each accepted batch started one more.
	// Past it a batch is not shown live (live_tail_dropped_batches_total).
	maxInFlightPublishes = 64
	// publishTimeout bounds one batch's publish.
	publishTimeout = 5 * time.Second
)

type Publisher struct {
	client valkey.Client
	logger *slog.Logger
	slots  chan struct{}
	// busFor picks the transport per call (currentBus); tests swap it.
	busFor func() bus
}

func NewPublisher(client valkey.Client, logger *slog.Logger) *Publisher {
	p := &Publisher{client: client, logger: logger, slots: make(chan struct{}, maxInFlightPublishes)}
	p.busFor = func() bus { return currentBus(p.client, p.logger) }
	return p
}

// PublishAsync sends validLogs to the project's open tails in the background,
// so a slow transport never delays ingest; a dropped publish only means no
// tail saw those logs live. encoded is each item's JSON (or nil), sent as is.
func (p *Publisher) PublishAsync(projectID uuid.UUID, validLogs []*logs_core.LogItem, encoded [][]byte) {
	if len(validLogs) == 0 {
		return
	}
	transport := p.busFor()
	if !transport.wanted(projectID) {
		return
	}
	select {
	case p.slots <- struct{}{}:
	default:
		telemetry.LiveTailDroppedBatches.Inc()
		return
	}
	go func() {
		defer func() { <-p.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
		defer cancel()
		if err := transport.publish(ctx, projectID, validLogs, encoded); err != nil {
			p.logger.Warn("live tail: publish failed", slog.String("error", err.Error()))
		}
	}()
}
