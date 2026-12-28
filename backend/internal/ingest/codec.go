package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"obzly/internal/broker"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
)

// publishTimeout bounds waiting for the JetStream ack, inside a collector's
// default 5s export timeout.
const publishTimeout = 4 * time.Second

// RetryAfterSeconds is the Retry-After a receiver sends with ErrIngestFull
// or ErrIngestUnavailable.
const RetryAfterSeconds = 5

// Identified is an ingest row with an id (logs, spans, metric samples).
type Identified interface {
	RowID() uuid.UUID
}

// EncodePayloads JSON-encodes items into message payloads (JSON arrays of
// at most broker.MaxIngestPayload bytes).
func EncodePayloads[T any](items []T) ([][]byte, error) {
	encoded := make([][]byte, 0, len(items))
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("failed to encode ingest item: %w", err)
		}
		encoded = append(encoded, data)
	}
	return broker.SplitPayloads(encoded), nil
}

// DecodePayload decodes one message; a failure wraps ErrUndecodable.
func DecodePayload[T any](data []byte) ([]T, error) {
	var items []T
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUndecodable, err)
	}
	return items, nil
}

// Publish stores one project's items in signal's stream and returns once
// JetStream holds them. Errors wrap broker.ErrIngestFull or
// broker.ErrIngestUnavailable. A payload's message id is a hash of its
// rows' ids (encoded rows for items without one): receivers derive row ids
// from the request (RowIDs), so a resent batch is dropped by the stream
// even when a field such as the client IP differs.
func Publish[T any](client *broker.Client, signal string, projectID uuid.UUID, items []T) error {
	encoded, err := EncodeItems(items)
	if err != nil {
		return err
	}
	return PublishEncoded(client, signal, projectID, items, encoded)
}

// EncodeItems JSON-encodes each item, for PublishEncoded and anything else
// that sends the same items on (Live Tail).
func EncodeItems[T any](items []T) ([][]byte, error) {
	encoded := make([][]byte, 0, len(items))
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("failed to encode ingest item: %w", err)
		}
		encoded = append(encoded, data)
	}
	return encoded, nil
}

// KeepPublishable encodes items for PublishEncoded without the ones the broker
// can never take: larger than broker.MaxIngestItem, or without a JSON form. One
// of those fails its whole batch the same way each time, and a collector told
// to retry sends it again for good. refused is how many it left out.
func KeepPublishable[T any](items []T) (kept []T, encoded [][]byte, refused int) {
	kept = make([]T, 0, len(items))
	encoded = make([][]byte, 0, len(items))
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil || len(data) > broker.MaxIngestItem {
			refused++
			continue
		}
		kept = append(kept, item)
		encoded = append(encoded, data)
	}
	return kept, encoded, refused
}

// PublishEncoded is Publish with each item's JSON already encoded
// (EncodeItems; encoded[i] is items[i]'s).
func PublishEncoded[T any](
	client *broker.Client, signal string, projectID uuid.UUID, items []T, encoded [][]byte,
) error {
	if len(encoded) != len(items) {
		return fmt.Errorf("%d items with %d encodings", len(items), len(encoded))
	}
	if len(items) == 0 {
		return nil
	}
	payloads, msgIDs := payloadsWithIDs(items, encoded)

	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()
	err := client.PublishIngestWithIDs(ctx, signal, projectID, payloads, msgIDs)
	switch {
	case err == nil:
		telemetry.IngestPublishes.WithLabelValues(signal, telemetry.ResultOK).Inc()
	case errors.Is(err, broker.ErrIngestFull):
		telemetry.IngestPublishes.WithLabelValues(signal, telemetry.ResultFull).Inc()
	default:
		telemetry.IngestPublishes.WithLabelValues(signal, telemetry.ResultUnavailable).Inc()
	}
	return err
}

func payloadsWithIDs[T any](items []T, encoded [][]byte) (payloads [][]byte, msgIDs []string) {
	payloads, starts := broker.SplitPayloadRanges(encoded)
	msgIDs = make([]string, len(payloads))
	for p, start := range starts {
		end := len(items)
		if p+1 < len(starts) {
			end = starts[p+1]
		}
		h := sha256.New()
		for i := start; i < end; i++ {
			if row, ok := any(items[i]).(Identified); ok {
				id := row.RowID()
				h.Write(id[:])
			} else {
				h.Write(encoded[i])
			}
		}
		msgIDs[p] = hex.EncodeToString(h.Sum(nil))
	}
	return payloads, msgIDs
}
