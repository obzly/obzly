package broker

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// testCluster is three brokers with one durable consumer per shard, as workers
// create them. Its client connects to the first two brokers.
type testCluster struct {
	configs   []ServerConfig
	servers   []*server.Server
	urls      []string
	client    *Client
	consumers []jetstream.Consumer
}

type consumerView struct {
	delivered, ackFloor uint64
	pending             int
}

// The rolling-restart bug: while a broker is down, batches it knew as pending
// are acked and newer ones delivered. Back up, it must know the newer ones as
// pending, or it deletes them once it leads (see
// clearReplicatedConsumerStates).
func Test_BrokerRestart_BatchesAckedMeanwhile_StillKnowsTheUnackedOnes(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-node JetStream cluster")
	}
	// The second round is long enough for the leader to snapshot its consumers
	// (64 KB of Raft log) before the first round is acked: that snapshot, sent to
	// the returning broker, has the lower ack floor.
	const shards, firstRound, secondRound = 2, 60, 5000
	cluster := startTestCluster(t, shards)
	first := cluster.publishAndHold(t, "first", firstRound)
	require.Eventually(t, func() bool {
		return allPending(consumerViews(t, cluster.servers[2]), shards, firstRound)
	}, 30*time.Second, 50*time.Millisecond, "broker-2 has the first batches as pending")
	cluster.servers[2].Shutdown()
	cluster.servers[2].WaitForShutdown()
	settleConsumerStates(t, cluster.configs[2].StoreDir, shards, firstRound)

	cluster.publishAndHold(t, "second", secondRound)
	ackEvery(t, first)

	cluster.servers[2] = startTestServer(t, cluster.configs[2])
	require.Eventually(t, func() bool {
		return allPending(consumerViews(t, cluster.servers[2]), shards, secondRound)
	}, 30*time.Second, 100*time.Millisecond, "broker-2 knows the second batches as pending")

	// And with it one of the two left, whichever leads, none is deleted.
	for _, srv := range cluster.servers[:2] {
		srv.Shutdown()
		srv.WaitForShutdown()
	}
	startTestServer(t, cluster.configs[1])
	last, err := Connect(strings.Join(cluster.urls[1:], ","), testToken, "after", nil)
	require.NoError(t, err)
	t.Cleanup(last.Close)
	require.Eventually(t, func() bool {
		return storedBatches(last) == shards*secondRound
	}, time.Minute, 250*time.Millisecond, "every unacked batch is still in the stream")
}

// Every broker restarted at once (a cluster upgrade, a power cut): with no
// other broker to ask, the consumers come back from the Raft logs on disk.
func Test_BrokerRestart_AllBrokersAtOnce_ConsumersKeepTheirState(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-node JetStream cluster")
	}
	const shards, firstRound, secondRound = 2, 60, 5000
	cluster := startTestCluster(t, shards)
	first := cluster.publishAndHold(t, "first", firstRound)
	second := cluster.publishAndHold(t, "second", secondRound)
	ackEvery(t, first)
	require.Eventually(t, func() bool {
		return storedBatches(cluster.client) == shards*secondRound
	}, 30*time.Second, 50*time.Millisecond)

	for _, srv := range cluster.servers {
		srv.Shutdown()
	}
	for i, srv := range cluster.servers {
		srv.WaitForShutdown()
		cluster.servers[i] = startTestServer(t, cluster.configs[i])
	}
	for _, srv := range cluster.servers {
		require.Eventually(t, func() bool {
			return allPending(consumerViews(t, srv), shards, secondRound)
		}, time.Minute, 100*time.Millisecond, "%s knows what was delivered and acked", srv.Name())
	}
	require.Eventually(t, func() bool {
		return storedBatches(cluster.client) == shards*secondRound
	}, 30*time.Second, 100*time.Millisecond, "every unacked batch is still in the stream")
	ackEvery(t, second)
	require.Eventually(t, func() bool {
		return storedBatches(cluster.client) == 0
	}, 30*time.Second, 100*time.Millisecond, "acks from before the restart still count")
}

func Test_ClearReplicatedConsumerStates_KeepsAStateWithNoOtherCopy(t *testing.T) {
	dir := t.TempDir()
	put := func(content string, path ...string) string {
		file := filepath.Join(append([]string{dir, "jetstream"}, path...)...)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		return file
	}
	consumer := func(stream, streamMeta string) string {
		put(streamMeta, "$G", "streams", stream, "meta.inf")
		put("{}", "$G", "streams", stream, "obs", "logs-shard-00", "meta.inf")
		return put("state", "$G", "streams", stream, "obs", "logs-shard-00", "o.dat")
	}
	raftGroup := func(stream string) {
		put(`{"metadata":{"type":"consumer","account":"$G","stream":"`+stream+`","consumer":"logs-shard-00"}}`,
			"$SYS", "_js_", "C-R3F-"+stream, "meta.inf")
	}
	replicated := consumer("INGEST_LOGS", `{"num_replicas":3}`)
	raftGroup("INGEST_LOGS")
	put(`{"metadata":{"type":"stream","account":"$G","stream":"INGEST_LOGS"}}`, "$SYS", "_js_", "S-R3F-a", "meta.inf")
	growing := consumer("GROWING", `{"num_replicas":3}`)
	shrunk := consumer("SHRUNK", `{"num_replicas":1}`)
	raftGroup("SHRUNK")
	raftGroup("DELETED")
	unreadable := consumer("UNREADABLE", `{`)
	raftGroup("UNREADABLE")

	cleared, err := clearReplicatedConsumerStates(dir)
	require.ErrorContains(t, err, "UNREADABLE")
	require.Equal(t, 1, cleared)
	require.NoFileExists(t, replicated)
	require.FileExists(t, filepath.Join(filepath.Dir(replicated), "meta.inf"))
	require.FileExists(t, growing, "no Raft group yet")
	require.FileExists(t, shrunk)
	require.FileExists(t, unreadable)

	cleared, err = clearReplicatedConsumerStates(t.TempDir())
	require.NoError(t, err, "a new broker has no store yet")
	require.Zero(t, cleared)
}

func startTestCluster(t *testing.T, shards int) *testCluster {
	t.Helper()
	ports := freePorts(t, 6)
	cluster := &testCluster{}
	var routes []string
	for i := range 3 {
		cluster.urls = append(cluster.urls, fmt.Sprintf("nats://127.0.0.1:%d", ports[i]))
		routes = append(routes, fmt.Sprintf("nats-route://127.0.0.1:%d", ports[3+i]))
	}
	for i := range 3 {
		cluster.configs = append(cluster.configs, ServerConfig{
			Name: fmt.Sprintf("broker-%d", i), StoreDir: t.TempDir(), Token: testToken,
			ClientPort: ports[i], ClusterPort: ports[3+i], MonitorPort: -1,
			ClusterName: "obzly-restart", Routes: routes,
		})
		cluster.servers = append(cluster.servers, startTestServer(t, cluster.configs[i]))
	}
	client, err := Connect(strings.Join(cluster.urls[:2], ","), testToken, "test", nil)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	cluster.client = client
	require.Eventually(t, func() bool {
		attempt, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		return client.EnsureIngestStreams(attempt, StreamSettings{Replicas: 3, MaxBytes: 64 << 20}) == nil
	}, 30*time.Second, 250*time.Millisecond)
	for shard := range shards {
		require.Eventually(t, func() bool {
			attempt, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			consumer, err := client.JetStream.CreateOrUpdateConsumer(attempt, "INGEST_LOGS", jetstream.ConsumerConfig{
				Durable: ConsumerName(SignalLogs, shard), FilterSubject: fmt.Sprintf("ingest.logs.%d.>", shard),
				AckPolicy: jetstream.AckExplicitPolicy, AckWait: 10 * time.Minute, MaxAckPending: -1,
			})
			if err == nil {
				cluster.consumers = append(cluster.consumers, consumer)
			}
			return err == nil
		}, 30*time.Second, 250*time.Millisecond)
	}
	return cluster
}

// publishAndHold publishes count batches to every shard and pulls them all,
// acking none.
func (c *testCluster) publishAndHold(t *testing.T, round string, count int) []Ack {
	t.Helper()
	for shard := range c.consumers {
		require.Eventually(t, func() bool {
			futures := make([]jetstream.PubAckFuture, count)
			for n := range count {
				id := fmt.Sprintf("%s-%d-%d", round, shard, n)
				future, err := c.client.JetStream.PublishAsync(
					fmt.Sprintf("ingest.logs.%d.project", shard), []byte(id), jetstream.WithMsgID(id))
				if err != nil {
					return false
				}
				futures[n] = future
			}
			timeout := time.After(5 * time.Second)
			for _, future := range futures {
				select {
				case <-future.Ok():
				case <-future.Err():
					return false
				case <-timeout:
					return false
				}
			}
			return true
		}, 30*time.Second, 50*time.Millisecond)
	}
	var acks []Ack
	for _, consumer := range c.consumers {
		held := 0
		require.Eventually(t, func() bool {
			batch, err := consumer.Fetch(count-held, jetstream.FetchMaxWait(time.Second))
			if err != nil {
				return false
			}
			for msg := range batch.Messages() {
				acks = append(acks, NewAck(c.client.Conn, msg.Reply(), 0))
				held++
			}
			return held == count
		}, 30*time.Second, 50*time.Millisecond)
	}
	return acks
}

func ackEvery(t *testing.T, acks []Ack) {
	t.Helper()
	require.Eventually(t, func() bool {
		acks = AckAll(acks)
		return len(acks) == 0
	}, 30*time.Second, 50*time.Millisecond)
}

// storedBatches is how many batches the logs stream holds, -1 when it can't be asked.
func storedBatches(client *Client) int {
	attempt, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	stream, err := client.JetStream.Stream(attempt, "INGEST_LOGS")
	if err != nil {
		return -1
	}
	return int(stream.CachedInfo().State.Msgs) //nolint:gosec // a few thousand
}

// settleConsumerStates writes what the starting broker makes of its consumers
// when the stream catches up first, a race inside nats-server: everything
// delivered, nothing pending, the ack floor at the last delivery.
func settleConsumerStates(t *testing.T, storeDir string, shards, delivered int) {
	t.Helper()
	states, err := filepath.Glob(filepath.Join(storeDir, "jetstream", "*", "streams", "INGEST_LOGS", "obs", "*", "o.dat"))
	require.NoError(t, err)
	require.Len(t, states, shards)
	for _, path := range states {
		// Shard n's batches are the n-th run of the stream's first round.
		var shard int
		_, err := fmt.Sscanf(filepath.Base(filepath.Dir(path)), "logs-shard-%d", &shard)
		require.NoError(t, err)
		last := uint64((shard + 1) * delivered)
		// nats-server's consumer state, version 2: ack floor and delivered (the
		// consumer's and the stream's sequence each), pending and redelivered counts.
		state := []byte{22, 2}
		for _, value := range []uint64{uint64(delivered), last, uint64(delivered), last, 0, 0} {
			state = binary.AppendUvarint(state, value)
		}
		require.NoError(t, os.WriteFile(path, state, 0o600))
	}
}

func consumerViews(t *testing.T, srv *server.Server) map[string]consumerView {
	t.Helper()
	info, err := srv.Jsz(&server.JSzOptions{Accounts: true, Streams: true, Consumer: true})
	require.NoError(t, err)
	views := map[string]consumerView{}
	for _, account := range info.AccountDetails {
		for _, stream := range account.Streams {
			for _, consumer := range stream.Consumer {
				views[consumer.Name] = consumerView{
					delivered: consumer.Delivered.Consumer, ackFloor: consumer.AckFloor.Consumer,
					pending: consumer.NumAckPending,
				}
			}
		}
	}
	return views
}

func allPending(views map[string]consumerView, consumers, pending int) bool {
	if len(views) != consumers {
		return false
	}
	for _, view := range views {
		if view.pending != pending || view.delivered-view.ackFloor != uint64(pending) {
			return false
		}
	}
	return true
}
