package broker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"obzly/internal/util/tlsutil"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// duplicateWindow is how long JetStream remembers a publish's Nats-Msg-Id,
// so a client retrying after a lost ack does not store the batch twice. It
// covers a collector's retry backoff (up to 5 min by default); later
// copies carry the same row ids, which compaction keeps once.
const duplicateWindow = 10 * time.Minute

// insufficientResourcesErrCode: JetStream refused a stream because the
// brokers' storage limit can't hold its MaxBytes.
const insufficientResourcesErrCode jetstream.ErrorCode = 10047

// Signal tokens of the ingest subjects.
const (
	SignalLogs    = "logs"
	SignalSpans   = "spans"
	SignalMetrics = "metrics"
)

// IngestStream is one signal's durable buffer.
type IngestStream struct {
	// Name of the JetStream stream.
	Name string
	// Signal is the subject token after "ingest.".
	Signal string
}

// IngestStreams: one stream per signal, subjects
// ingest.<signal>.<shard>.<project>, so each can be sized and back-pressured
// on its own.
var IngestStreams = []IngestStream{
	{Name: "INGEST_LOGS", Signal: SignalLogs},
	{Name: "INGEST_SPANS", Signal: SignalSpans},
	{Name: "INGEST_METRICS", Signal: SignalMetrics},
}

// StreamSettings size the ingest streams.
type StreamSettings struct {
	// Replicas: 3 on the broker cluster, 1 in-process.
	Replicas int
	// MaxBytes per stream: the worker lag budget. A full stream rejects new
	// publishes (DiscardNew), which the receivers turn into 429s.
	MaxBytes int64
}

// keptStream is an existing stream left at its current size.
type keptStream struct {
	name     string
	maxBytes int64
	err      error
}

// Client is a connection to the broker and its JetStream API.
type Client struct {
	Conn      *nats.Conn
	JetStream jetstream.JetStream

	// service is the address FollowZone asks for brokers, "" when it is off.
	service string
	// requests (publishes, reads of pending batches) and fetches (the shard
	// loops) pass these, so a move to another broker cuts none off.
	requests, fetches gate

	stuck *stuckIDs
}

// defaultClient is this process's broker connection, set at startup when
// JetStream is in use. Atomic: at shutdown it goes while requests still run.
var defaultClient atomic.Pointer[Client]

// SetDefault installs the process's broker connection (cmd/main.go).
func SetDefault(client *Client) {
	defaultClient.Store(client)
}

// Default returns the process's broker connection, or nil when JetStream
// is not in use.
func Default() *Client {
	return defaultClient.Load()
}

// Connect dials a broker at url with the shared token, over TLS when
// tlsConfig is set (ClientTLS).
func Connect(url, token, name string, tlsConfig *tls.Config, opts ...ConnectOption) (*Client, error) {
	var settings connectSettings
	for _, opt := range opts {
		opt(&settings)
	}
	options := []nats.Option{
		nats.Token(token),
		nats.Name(name),
		nats.MaxReconnects(-1),
		nats.RetryOnFailedConnect(true),
	}
	if tlsConfig != nil {
		options = append(options, nats.Secure(tlsConfig))
	}
	service := ""
	if settings.followZone {
		service = serviceAddress(url)
	}
	if service != "" {
		order := &serviceFirst{service: service, pause: nats.DefaultReconnectWait}
		options = append(options, nats.ReconnectToServer(order.next),
			nats.ConnectHandler(order.connected), nats.ReconnectHandler(order.connected))
	}
	conn, err := nats.Connect(url, options...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS at %s: %w", url, err)
	}
	client, err := newClient(conn)
	if err != nil {
		return nil, err
	}
	client.service = service
	return client, nil
}

// ClientTLS is how replicas dial the brokers: nil (plaintext) when every
// file is empty, else TLS trusting caFile (the system roots when empty) and
// presenting certFile/keyFile when set. The certificate is re-read when
// renewed.
func ClientTLS(caFile, certFile, keyFile string) (*tls.Config, error) {
	if caFile == "" && certFile == "" {
		return nil, nil
	}
	config, err := tlsutil.ClientConfig(caFile, "")
	if err != nil {
		return nil, err
	}
	if certFile != "" {
		cert, err := tlsutil.NewReloadingCertificate(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		config.GetClientCertificate = cert.GetClientCertificate
	}
	return config, nil
}

// ConnectInProcess connects to a server started with InProcess, without a
// network socket.
func ConnectInProcess(srv *server.Server, name string) (*Client, error) {
	conn, err := nats.Connect("", nats.InProcessServer(srv), nats.Name(name))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the in-process NATS server: %w", err)
	}
	return newClient(conn)
}

// Close drains pending publishes and closes the connection.
func (c *Client) Close() {
	if err := c.Conn.Drain(); err != nil {
		c.Conn.Close()
	}
}

// EnsureIngestStreams creates or updates every ingest stream. Idempotent,
// so every replica can run it at startup.
func (c *Client) EnsureIngestStreams(ctx context.Context, settings StreamSettings) error {
	_, err := c.ensureIngestStreams(ctx, settings)
	return err
}

func newClient(conn *nats.Conn) (*Client, error) {
	js, err := jetstream.New(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to open JetStream: %w", err)
	}
	return &Client{Conn: conn, JetStream: js, stuck: newStuckIDs()}, nil
}

// ensureIngestStreams returns the streams it kept as they were: an existing
// stream whose update the brokers refused for storage (even an unchanged
// one) keeps working as it is, rather than every api pod waiting for it.
func (c *Client) ensureIngestStreams(ctx context.Context, settings StreamSettings) ([]keptStream, error) {
	var kept []keptStream
	for _, stream := range IngestStreams {
		_, err := c.JetStream.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
			Name:     stream.Name,
			Subjects: []string{"ingest." + stream.Signal + ".>"},
			// A message leaves the stream only when a worker acks it, after
			// its rows are in a catalogued segment.
			Retention:  jetstream.WorkQueuePolicy,
			Storage:    jetstream.FileStorage,
			Replicas:   settings.Replicas,
			MaxBytes:   settings.MaxBytes,
			Discard:    jetstream.DiscardNew,
			Duplicates: duplicateWindow,
			// Queries read a project's pending batches (PendingIngest).
			AllowDirect: true,
		})
		if err != nil && isInsufficientStorage(err) {
			if existing, infoErr := c.JetStream.Stream(ctx, stream.Name); infoErr == nil {
				kept = append(kept, keptStream{stream.Name, existing.CachedInfo().Config.MaxBytes, err})
				continue
			}
		}
		if err != nil {
			return kept, fmt.Errorf("failed to create or update stream %s: %w", stream.Name, err)
		}
	}
	return kept, nil
}

func isInsufficientStorage(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == insufficientResourcesErrCode
}
