// Package system_selfmetrics refreshes the cluster-wide telemetry gauges -
// the Valkey logs queue depth and catalog backlog - that no request path
// updates on its own. Every sampling replica reports the same values, so
// dashboards and alerts aggregate them with max(), not sum().
package system_selfmetrics

import (
	"context"
	"log/slog"
	"time"

	"obzly/internal/broker"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	"obzly/internal/util/recovery"

	"github.com/nats-io/nats.go/jetstream"
)

// SampleInterval is short enough for a 5-minute alert window and cheap: one
// LLEN, and one query over the pending-upload index for every stream.
const SampleInterval = 15 * time.Second

// countsInterval: how often the segment and small-segment counts, a scan
// of every partition of the streams' catalog, are refreshed. Every 15 s for
// each of 9 streams they were most of the catalog's reads on an idle
// cluster; they move with compaction passes, every 5 minutes.
const countsInterval = 5 * time.Minute

// jetStreamSampleTimeout bounds one stream info request.
const jetStreamSampleTimeout = 5 * time.Second

// smallSegmentThresholdBytes matches the compactors' own threshold.
const smallSegmentThresholdBytes = segments.DefaultMaxBytes / 4

var catalogStreams = []string{
	"logs",
	"ai_logs",
	"rum",
	"spans",
	"metrics",
	"metrics_series",
	"metrics_5m",
	"metrics_1h",
	segments.MetricPartialsStream,
	segments.MetricPartials1mStream,
}

// Options selects what this replica samples.
type Options struct {
	// Catalog: replicas running background workers (worker, all), which
	// keeps the catalog queries to a few replicas.
	Catalog bool
	// ObjectStorageEnabled: without object storage every segment is
	// "pending upload" forever, so the upload gauges stay 0.
	ObjectStorageEnabled bool
	// JetStream: sample the ingest streams (replicas running background
	// workers, when the JetStream buffer is in use).
	JetStream bool
}

type sampler struct {
	log     *slog.Logger
	opts    Options
	repo    *segments.SegmentRepository
	streams []string
	now     func() time.Time
	// countedAt: when the counts were last refreshed (zero: never).
	countedAt time.Time
}

// Start samples once immediately, then every SampleInterval until ctx ends.
func Start(ctx context.Context, log *slog.Logger, opts Options) {
	if !opts.Catalog && !opts.JetStream {
		return
	}
	s := newSampler(log, opts, catalogStreams)
	go func() {
		ticker := time.NewTicker(SampleInterval)
		defer ticker.Stop()
		for {
			s.sampleOnce()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func newSampler(log *slog.Logger, opts Options, streams []string) *sampler {
	return &sampler{log: log, opts: opts, repo: &segments.SegmentRepository{}, streams: streams, now: time.Now}
}

func (s *sampler) sampleOnce() {
	defer recovery.Log(s.log, "self-metrics")
	if s.opts.Catalog {
		if err := s.sampleCatalog(); err != nil {
			s.log.Warn("self-metrics: failed to sample segment catalog", "error", err)
		}
	}

	if client := broker.Default(); s.opts.JetStream && client != nil {
		for _, stream := range broker.IngestStreams {
			if err := sampleJetStream(client, stream.Name); err != nil {
				s.log.Warn("self-metrics: failed to sample ingest stream", "stream", stream.Name, "error", err)
			}
		}
	}
}

func sampleJetStream(client *broker.Client, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), jetStreamSampleTimeout)
	defer cancel()
	stream, err := client.JetStream.Stream(ctx, name)
	if err != nil {
		return err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return err
	}

	telemetry.JetStreamStreamBytes.WithLabelValues(name).Set(float64(info.State.Bytes))
	telemetry.JetStreamStreamMaxBytes.WithLabelValues(name).Set(float64(info.Config.MaxBytes))
	telemetry.JetStreamStreamMessages.WithLabelValues(name).Set(float64(info.State.Msgs))
	telemetry.JetStreamOldestBatchAge.WithLabelValues(name).Set(oldestBatchAge(info.State, time.Now().UTC()).Seconds())
	lagging := 0
	if info.Cluster != nil {
		for _, replica := range info.Cluster.Replicas {
			if replica.Offline || !replica.Current {
				lagging++
			}
		}
	}
	telemetry.JetStreamReplicasLagging.WithLabelValues(name).Set(float64(lagging))
	return nil
}

func oldestBatchAge(state jetstream.StreamState, now time.Time) time.Duration {
	if state.Msgs == 0 || state.FirstTime.IsZero() {
		return 0
	}
	return max(0, now.Sub(state.FirstTime))
}

func (s *sampler) sampleCatalog() error {
	if now := s.now(); s.countedAt.IsZero() || now.Sub(s.countedAt) >= countsInterval {
		counts, err := s.repo.SegmentCounts(s.streams, smallSegmentThresholdBytes)
		if err != nil {
			return err
		}
		s.countedAt = now
		for _, stream := range s.streams {
			telemetry.CatalogSegments.WithLabelValues(stream).Set(float64(counts[stream].Total))
			telemetry.CatalogSmallSegments.WithLabelValues(stream).Set(float64(counts[stream].SmallSegments))
		}
	}

	pending := map[string]segments.StreamBacklog{}
	if s.opts.ObjectStorageEnabled {
		var err error
		if pending, err = s.repo.PendingUploads(s.streams); err != nil {
			return err
		}
	}
	for _, stream := range s.streams {
		var oldestAge float64
		if oldest := pending[stream].OldestPendingUploadAt; oldest != nil {
			oldestAge = s.now().Sub(*oldest).Seconds()
		}
		telemetry.CatalogPendingUpload.WithLabelValues(stream).Set(float64(pending[stream].PendingUpload))
		telemetry.CatalogOldestPendingUploadAge.WithLabelValues(stream).Set(oldestAge)
	}
	return nil
}
