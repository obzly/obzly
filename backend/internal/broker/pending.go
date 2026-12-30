package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

const (
	// pendingBatch is how many messages one direct-get request returns.
	pendingBatch = 256
	// firstReadShare: a read's first request asks for this fraction of its byte
	// limit, as compressed batches unpack to several times their stored size.
	// Later ones go by the size seen, so little is fetched and thrown away.
	firstReadShare = 8
	minReadBytes   = 256 << 10
)

// PendingMessage is one stored ingest batch no worker has acked yet: its
// rows are in no queryable segment.
type PendingMessage struct {
	Seq uint64
	// Subject names the lane shard the batch went to.
	Subject string
	Data    []byte
	// StoredAt is when the brokers stored it.
	StoredAt time.Time
}

type directGetRequest struct {
	Seq     uint64 `json:"seq"`
	NextFor string `json:"next_by_subj"`
	Batch   int    `json:"batch"`
	UpToSeq uint64 `json:"up_to_seq,omitempty"`
	// MaxBytes caps the batch by size as well (readMaxBytes).
	MaxBytes int `json:"max_bytes,omitempty"`
}

// ErrPendingTooLarge: the project has more pending bytes than the caller
// asked for; the result is the oldest maxBytes of them.
var ErrPendingTooLarge = errors.New("pending ingest exceeds the byte limit")

// PendingIngest returns a project's batches still in signal's stream, oldest
// first, up to maxBytes, via batched direct get (a consumer can't overlap the
// shard consumers on a work-queue stream).
func (c *Client) PendingIngest(
	ctx context.Context,
	signal string,
	projectID uuid.UUID,
	maxBytes int,
) ([]PendingMessage, error) {
	return c.PendingIngestRange(ctx, signal, projectID, 1, 0, maxBytes)
}

// FirstPending is, per subject, its oldest pending batch (without its Data); a
// subject with none pending is left out. A shard's batches are acked oldest
// first, so everything of a subject below its sequence is written.
func (c *Client) FirstPending(
	ctx context.Context,
	signal string,
	subjects []string,
) (map[string]PendingMessage, error) {
	stream, err := streamFor(signal)
	if err != nil {
		return nil, err
	}
	firsts := map[string]PendingMessage{}
	for _, subject := range subjects {
		batch, _, err := c.directGetBatch(ctx, stream, subject, 1, 0, 1, readMaxBytes)
		if err != nil {
			return nil, err
		}
		if len(batch) > 0 {
			batch[0].Data = nil
			firsts[subject] = batch[0]
		}
	}
	return firsts, nil
}

// OldestPending is when the project's oldest pending batch was stored; ok is
// false when it has none. A broker replica that lags answers with an older
// batch, never a newer one.
func (c *Client) OldestPending(
	ctx context.Context,
	signal string,
	projectID uuid.UUID,
) (at time.Time, ok bool, err error) {
	stream, err := streamFor(signal)
	if err != nil {
		return time.Time{}, false, err
	}
	subject := ProjectSubjects(signal, projectID)
	batch, _, err := c.directGetBatch(ctx, stream, subject, 1, 0, 1, readMaxBytes)
	if err != nil {
		return time.Time{}, false, err
	}
	if len(batch) == 0 {
		// The replica that answered may not have the batch yet.
		return c.oldestOnLeader(ctx, stream, subject)
	}
	if batch[0].StoredAt.IsZero() {
		return time.Time{}, false, fmt.Errorf("direct get on %s: no storage time", stream)
	}
	return batch[0].StoredAt, true, nil
}

// PendingIngestRange is PendingIngest for sequences fromSeq..upToSeq
// (0: no upper bound).
func (c *Client) PendingIngestRange(
	ctx context.Context,
	signal string,
	projectID uuid.UUID,
	fromSeq, upToSeq uint64,
	maxBytes int,
) ([]PendingMessage, error) {
	stream, err := streamFor(signal)
	if err != nil {
		return nil, err
	}

	subject := ProjectSubjects(signal, projectID)
	var messages []PendingMessage
	total, stored := 0, 0
	next := max(fromSeq, 1)
	for {
		readBytes := maxBytes / firstReadShare
		if total > 0 {
			readBytes = int(float64(maxBytes-total) * float64(stored) / float64(total))
		}
		batch, more, err := c.directGetBatch(ctx, stream, subject, next, upToSeq, pendingBatch,
			min(max(readBytes, minReadBytes), readMaxBytes))
		if err != nil {
			return nil, err
		}
		for _, msg := range batch {
			stored += len(msg.Data)
			// Unpacked one by one, so a read never holds more than maxBytes of
			// JSON. One that can't be unpacked goes on as it is, for the reader
			// to skip like any other undecodable batch.
			if data, err := unpackPayload(msg.Data); err == nil {
				msg.Data = data
			}
			if total+len(msg.Data) > maxBytes {
				return messages, ErrPendingTooLarge
			}
			total += len(msg.Data)
			messages = append(messages, msg)
			next = msg.Seq + 1
		}
		if !more || len(batch) == 0 {
			return messages, nil
		}
	}
}

// directGetBatch fetches up to pendingBatch messages on subject from seq on.
// The server stops after the one that reaches maxBytes. more reports whether
// it says further ones match.
func (c *Client) directGetBatch(
	ctx context.Context,
	stream, subject string,
	seq, upToSeq uint64,
	batchSize, maxBytes int,
) ([]PendingMessage, bool, error) {
	request, err := json.Marshal(directGetRequest{
		Seq: seq, NextFor: subject, Batch: batchSize, UpToSeq: upToSeq, MaxBytes: maxBytes,
	})
	if err != nil {
		return nil, false, err
	}
	if err := c.requests.enter(ctx); err != nil {
		return nil, false, fmt.Errorf("direct get on %s: %w", stream, err)
	}
	defer c.requests.leave()
	// Not NewRespInbox: the connection's own subscription for request replies
	// matches those too, and the broker then sends every batch twice.
	inbox := c.Conn.NewInbox()
	sub, err := c.Conn.SubscribeSync(inbox)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := c.Conn.PublishRequest("$JS.API.DIRECT.GET."+stream, inbox, request); err != nil {
		return nil, false, err
	}

	var batch []PendingMessage
	for {
		msg, err := sub.NextMsgWithContext(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("direct get on %s: %w", stream, err)
		}
		switch msg.Header.Get("Status") {
		case "":
		case "404", "408":
			return batch, false, nil
		case "204": // end of batch
			pending, _ := strconv.ParseUint(msg.Header.Get("Nats-Num-Pending"), 10, 64)
			return batch, pending > 0, nil
		default:
			return nil, false, fmt.Errorf("direct get on %s: status %s %s",
				stream, msg.Header.Get("Status"), msg.Header.Get("Description"))
		}
		msgSeq, err := strconv.ParseUint(msg.Header.Get(nats.JSSequence), 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("direct get on %s: bad sequence header: %w", stream, err)
		}
		// Zero when missing: OldestPending checks.
		storedAt, _ := time.Parse(time.RFC3339Nano, msg.Header.Get(nats.JSTimeStamp))
		batch = append(batch, PendingMessage{
			Seq: msgSeq, Subject: msg.Header.Get(nats.JSSubject), Data: msg.Data, StoredAt: storedAt,
		})
	}
}

// oldestOnLeader is OldestPending answered by the stream's leader. It sends the
// batch base64-encoded, so it is only asked when there should be none.
func (c *Client) oldestOnLeader(ctx context.Context, stream, subject string) (time.Time, bool, error) {
	request, err := json.Marshal(directGetRequest{Seq: 1, NextFor: subject})
	if err != nil {
		return time.Time{}, false, err
	}
	if err := c.requests.enter(ctx); err != nil {
		return time.Time{}, false, fmt.Errorf("message get on %s: %w", stream, err)
	}
	defer c.requests.leave()
	reply, err := c.Conn.RequestWithContext(ctx, "$JS.API.STREAM.MSG.GET."+stream, request)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("message get on %s: %w", stream, err)
	}
	var response struct {
		Message *struct {
			Time time.Time `json:"time"`
		} `json:"message"`
		Error *struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	}
	if err := json.Unmarshal(reply.Data, &response); err != nil {
		return time.Time{}, false, fmt.Errorf("message get on %s: %w", stream, err)
	}
	switch {
	case response.Error != nil && response.Error.Code == http.StatusNotFound:
		return time.Time{}, false, nil
	case response.Error != nil:
		return time.Time{}, false, fmt.Errorf("message get on %s: %s", stream, response.Error.Description)
	case response.Message == nil || response.Message.Time.IsZero():
		return time.Time{}, false, fmt.Errorf("message get on %s: no storage time", stream)
	}
	return response.Message.Time, true, nil
}

func streamFor(signal string) (string, error) {
	for _, s := range IngestStreams {
		if s.Signal == signal {
			return s.Name, nil
		}
	}
	return "", fmt.Errorf("no ingest stream for signal %q", signal)
}
