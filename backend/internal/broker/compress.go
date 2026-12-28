package broker

import (
	"bytes"
	"context"
	"log/slog"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/telemetry"

	"github.com/klauspost/compress/zstd"
	"github.com/valkey-io/valkey-go"
)

// Batches are zstd-compressed before they are published. Each one crosses the
// network about five times (to a broker, to its two replicas, to a worker, to
// every api replica that is queried), and as JSON that was most of a busy
// Site's cross-zone traffic. Between brokers NATS already compressed entries
// over 8 KB (S2), so those copies shrink less than the ones to and from clients.
//
// Only this package knows: everything past it gets the JSON back, and sizes
// used for buffers, budgets and shard loads are the JSON's.
const (
	// minCompressBytes: smaller payloads gain nothing worth the CPU.
	minCompressBytes = 512
	// compressSettle: how long every worker must have been able to read
	// compressed batches before this replica writes them. Workers before
	// v1.3.9 drop a compressed batch as undecodable, and api replicas before it
	// can't show its rows, so an upgrade must be over (and not about to be
	// undone) first.
	compressSettle = 10 * time.Minute
	readersKeyBase = "obzly:ingest:zstd-readers:"
)

// zstdMagic starts every zstd frame; a JSON payload never starts with it.
var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// compressGate is set while compressed batches may be published
// (SetCompressionGate).
var compressGate atomic.Pointer[CompressionGate]

var zstdEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(min(runtime.GOMAXPROCS(0), 8)),
		zstd.WithWindowSize(MaxIngestPayload),
		zstd.WithLowerEncoderMem(true))
})

var zstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(min(runtime.GOMAXPROCS(0), 8)),
		zstd.WithDecoderMaxMemory(maxServerPayload))
})

// CompressionGate reports whether everything that may read a batch can read a
// compressed one. Every worker, of any version, registers itself per signal
// before it takes a shard (ShardRunner.fairShare); those that read compressed
// batches also register as readers. Api replicas, which read batches for
// queries, only show in what every replica reports about itself since v1.3.1.
type CompressionGate struct {
	valkey valkey.Client
	// replicas: every running replica, api ones included, reads them.
	replicas func(ctx context.Context) (bool, error)
	log      *slog.Logger
	scopes   []string
	tick     time.Duration
	settle   time.Duration

	// since: from when on every worker could read them; zero while one can't.
	// checkedAt: the last check that got an answer. Only Run's goroutine uses them.
	since     time.Time
	checkedAt time.Time
	open      atomic.Bool
}

// NewCompressionGate watches the Site's workers through client and its other
// replicas through replicas; closed until Run has seen them all able for
// compressSettle.
func NewCompressionGate(
	client valkey.Client,
	replicas func(ctx context.Context) (bool, error),
	log *slog.Logger,
) *CompressionGate {
	return &CompressionGate{
		valkey: client, replicas: replicas, log: log, scopes: []string{SignalLogs, SignalSpans, SignalMetrics},
		tick: defaultShardTick, settle: compressSettle,
	}
}

// SetCompressionGate makes PublishIngest compress batches while gate is open
// (nil: never).
func SetCompressionGate(gate *CompressionGate) {
	compressGate.Store(gate)
}

// Run checks the workers every tick until ctx ends.
func (g *CompressionGate) Run(ctx context.Context) {
	ticker := time.NewTicker(g.tick)
	defer ticker.Stop()
	for {
		g.check(ctx, time.Now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (g *CompressionGate) check(ctx context.Context, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, g.tick)
	defer cancel()
	able, err := g.everyWorkerReads(ctx, now)
	if err == nil && able {
		able, err = g.replicas(ctx)
	}
	switch {
	case err != nil && now.Sub(g.checkedAt) < leaseTicks*g.tick:
		return // a blip: as the last check found it
	case err != nil:
		able = false
	default:
		g.checkedAt = now
	}
	switch {
	case !able:
		g.since = time.Time{}
	case g.since.IsZero():
		g.since = now
	}
	open := able && now.Sub(g.since) >= g.settle
	if g.open.Swap(open) != open {
		g.log.Info("Ingest batch compression changed", "compressing", open)
	}
	value := 0.0
	if open {
		value = 1
	}
	telemetry.IngestCompressionActive.Set(value)
}

// everyWorkerReads: each signal has live workers and all of them are readers.
// Workers register as readers first and are read last here, so one that is
// just registering never looks unable.
func (g *CompressionGate) everyWorkerReads(ctx context.Context, now time.Time) (bool, error) {
	cutoff := strconv.FormatInt(now.Add(-leaseTicks*g.tick).UnixMilli(), 10)
	for _, scope := range g.scopes {
		live := make([][]string, 2)
		for i, key := range []string{membersKeyBase + scope, readersKeyBase + scope} {
			command := g.valkey.B().Zrangebyscore().Key(key).Min(cutoff).Max("+inf").Build()
			ids, err := g.valkey.Do(ctx, command).AsStrSlice()
			if err != nil {
				return false, err
			}
			live[i] = ids
		}
		readers := make(map[string]bool, len(live[1]))
		for _, id := range live[1] {
			readers[id] = true
		}
		if len(live[0]) == 0 {
			return false, nil
		}
		for _, id := range live[0] {
			if !readers[id] {
				return false, nil
			}
		}
	}
	return true, nil
}

// packPayload compresses payload if the gate is open and it helps. A payload
// over the server's limit stays as it is and is refused, as without
// compression: readers accept no more than that.
func packPayload(signal string, payload []byte) []byte {
	packed := payload
	if gate := compressGate.Load(); gate != nil && gate.open.Load() &&
		len(payload) >= minCompressBytes && len(payload) <= maxServerPayload {
		if small := compress(payload); len(small) < len(payload)*9/10 {
			packed = small
		}
	}
	telemetry.IngestPublishedBytes.WithLabelValues(signal, "json").Add(float64(len(payload)))
	telemetry.IngestPublishedBytes.WithLabelValues(signal, "sent").Add(float64(len(packed)))
	return packed
}

// compress is payload as a zstd frame, or payload itself without an encoder.
func compress(payload []byte) []byte {
	encoder, err := zstdEncoder()
	if err != nil {
		return payload
	}
	return encoder.EncodeAll(payload, make([]byte, 0, len(payload)/4))
}

// unpackPayload is the payload as it was given to PublishIngest.
func unpackPayload(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, zstdMagic) {
		return data, nil
	}
	decoder, err := zstdDecoder()
	if err != nil {
		return nil, err
	}
	return decoder.DecodeAll(data, nil)
}
