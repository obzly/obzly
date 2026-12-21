package broker

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"obzly/internal/cache"

	"github.com/stretchr/testify/require"
)

// A shard consumer created before 1.3.5 without a MaxAckPending gets the
// cap on the next start; replicas stay the stream's unless set.
func Test_EnsureConsumer_ExistingUnlimitedConsumer_GetsTheMaxAckPending(t *testing.T) {
	client := startTestClient(t, 64<<20)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	before, err := NewShardRunner(client, cache.GetCache(), SignalLogs, time.Minute, newRecordingHandler(), logger)
	require.NoError(t, err)
	_, err = before.ensureConsumer(context.Background(), 3)
	require.NoError(t, err)
	capped, err := NewShardRunner(client, cache.GetCache(), SignalLogs, time.Minute, newRecordingHandler(), logger,
		WithConsumerLimits(5000, 0))
	require.NoError(t, err)

	consumer, err := capped.ensureConsumer(context.Background(), 3)

	require.NoError(t, err)
	info, err := consumer.Info(context.Background())
	require.NoError(t, err)
	require.Equal(t, 5000, info.Config.MaxAckPending)
	require.Zero(t, info.Config.Replicas, "the stream's, as before")
	require.Equal(t, -1, before.consumerConfig(3).MaxAckPending, "no option: no cap, as before")
}
