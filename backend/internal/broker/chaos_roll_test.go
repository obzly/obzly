package broker

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// rollWorker pulls every shard and holds what it got unacked, as a worker
// does until its L0 file is uploaded.
type rollWorker struct {
	client *Client
	stop   context.CancelFunc
	done   sync.WaitGroup
	mu     sync.Mutex
	held   map[string]Ack
}

// Test_Chaos_RollingRestart_KeepsUnackedBatches is a Helm upgrade: brokers
// restart one by one, the next as soon as the last is back, while one worker
// hands over to another that holds its batches unacked. Every acked publish no
// worker acked must still be in the stream.
//
//	OBZLY_CHAOS_ROLLS=4 go test ./internal/broker -run Test_Chaos_Rolling -v -timeout 30m
//
// OBZLY_CHAOS_ROLL=kill kills the brokers instead of stopping them;
// OBZLY_CHAOS_ROLL=all then also kills all three at once. OBZLY_CHAOS_ZONE=1
// also moves every client to another broker every few seconds (FollowZone).
func Test_Chaos_RollingRestart_KeepsUnackedBatches(t *testing.T) {
	rolls, _ := strconv.Atoi(os.Getenv("OBZLY_CHAOS_ROLLS"))
	if rolls == 0 {
		t.Skip("set OBZLY_CHAOS_ROLLS=<clusters> to run the rolling restart drill")
	}
	for i := range rolls {
		t.Run(fmt.Sprintf("cluster-%d", i), func(t *testing.T) {
			t.Parallel()
			rollBrokers(t)
		})
	}
}

func rollBrokers(t *testing.T) {
	t.Helper()
	logDir := t.TempDir()
	if value := os.Getenv("OBZLY_CHAOS_LOGS"); value != "" {
		logDir = value + "/" + strings.ReplaceAll(t.Name(), "/", "_")
		require.NoError(t, os.MkdirAll(logDir, 0o750))
	}
	brokers, urls := startChaosBrokers(t, logDir)
	ctx := context.Background()
	moves := &atomic.Int64{}
	connect := func(name string) *Client {
		if os.Getenv("OBZLY_CHAOS_ZONE") != "" {
			return connectMoving(t, brokers, moves)
		}
		client, err := Connect(strings.Join(urls, ","), testToken, name, nil)
		require.NoError(t, err)
		t.Cleanup(client.Close)
		return client
	}
	client := connect("publisher")
	require.Eventually(t, func() bool {
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return client.EnsureIngestStreams(attempt, StreamSettings{Replicas: 3, MaxBytes: 1 << 30}) == nil
	}, time.Minute, 250*time.Millisecond)
	stream, err := client.JetStream.Stream(ctx, "INGEST_LOGS")
	require.NoError(t, err)
	waitSettled(t, stream)

	const shards = 6
	first := startRollWorker(t, connect("worker-a"), shards)

	var mu sync.Mutex
	published := map[string]time.Time{}
	failures := 0
	publishCtx, stopPublishing := context.WithCancel(ctx)
	t.Cleanup(stopPublishing)
	var publishers sync.WaitGroup
	padding := strings.Repeat("x", 4<<10)
	for shard := range shards {
		publishers.Add(1)
		go func() {
			defer publishers.Done()
			project := uuid.New()
			for n := 0; publishCtx.Err() == nil; n++ {
				id := fmt.Sprintf("%02d-%08d", shard, n)
				attempt, cancel := context.WithTimeout(publishCtx, 4*time.Second)
				_ = client.requests.enter(ctx)
				_, err := client.JetStream.Publish(attempt,
					fmt.Sprintf("ingest.logs.%d.%s", shard, project), []byte(id+padding), jetstream.WithMsgID(id))
				client.requests.leave()
				cancel()
				mu.Lock()
				if err == nil {
					published[id] = time.Now()
				} else {
					failures++
				}
				mu.Unlock()
				time.Sleep(30 * time.Millisecond)
			}
		}()
	}

	acked := map[string]bool{}
	flush := func(worker *rollWorker) {
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			ids, acks := worker.take()
			if len(acks) == 0 {
				return
			}
			unconfirmed := map[uint64]bool{}
			for _, ack := range AckAll(acks) {
				unconfirmed[ack.Seq()] = true
			}
			for i, ack := range acks {
				// Counted as acked either way: an unconfirmed one may have landed.
				acked[ids[i]] = true
				if unconfirmed[ack.Seq()] {
					worker.hold(ids[i], ack)
				}
			}
		}
	}
	var events []chaosEvent
	record := func(what string) { events = append(events, chaosEvent{time.Now(), what}) }

	time.Sleep(10 * time.Second)
	flush(first)
	time.Sleep(3 * time.Second)

	mode, stopSignal := os.Getenv("OBZLY_CHAOS_ROLL"), syscall.SIGTERM
	if mode != "" {
		stopSignal = syscall.SIGKILL
	}
	stopBroker := func(i int) {
		record(stopSignal.String() + " " + brokers[i].cfg.Name)
		require.NoError(t, brokers[i].cmd.Process.Signal(stopSignal))
	}
	restartBroker := func(i int) {
		_ = brokers[i].cmd.Wait()
		record("exited " + brokers[i].cfg.Name)
		brokers[i].dead = true
		time.Sleep(time.Second)
		restartChaosBroker(t, &brokers[i], logDir)
		record("restarted " + brokers[i].cfg.Name)
	}

	stopBroker(2)
	time.Sleep(4 * time.Second)
	second := startRollWorker(t, connect("worker-b"), shards)
	time.Sleep(2 * time.Second)
	first.halt()
	flush(first)
	record("worker-a handed over")
	restartBroker(2)
	time.Sleep(2 * time.Second)
	stopBroker(1)
	restartBroker(1)
	time.Sleep(2 * time.Second)
	stopBroker(0)
	restartBroker(0)
	if mode == "all" {
		time.Sleep(2 * time.Second)
		for i := range brokers {
			stopBroker(i)
		}
		for i := range brokers {
			restartBroker(i)
		}
	}
	waitSettled(t, stream)
	time.Sleep(20 * time.Second)
	stopPublishing()
	publishers.Wait()
	waitSettled(t, stream)

	stored := readStoredIDs(t, stream)
	missing, missingHeld := []string{}, 0
	for id := range published {
		if stored[id] == 0 && !acked[id] {
			missing = append(missing, id)
			if second.holds(id) {
				missingHeld++
			}
		}
	}
	info, err := stream.Info(ctx)
	require.NoError(t, err)
	t.Logf("%d acked publishes, %d failed, %d acked by worker-a, %d in stream (%d deleted inside), %d moves; %d MISSING, worker-b holds %d of them",
		len(published), failures, len(acked), len(stored), info.State.NumDeleted, moves.Load(), len(missing), missingHeld)
	for _, event := range events {
		t.Logf("  %s %s", event.at.Format("15:04:05.000"), event.what)
	}
	for i, id := range missing {
		if i == 10 {
			break
		}
		t.Logf("  missing %s published %s", id, published[id].Format("15:04:05.000"))
	}
	require.Empty(t, missing, "unacked batches left the stream")
}

// connectMoving is a client whose Service prefers another broker every few
// seconds, restarting ones included, and that follows it each time.
func connectMoving(t *testing.T, brokers []chaosBroker, moves *atomic.Int64) *Client {
	t.Helper()
	service := startBrokerService(t)
	var turn atomic.Int64
	addresses := make([]string, len(brokers))
	for i := range brokers {
		addresses[i] = fmt.Sprintf("127.0.0.1:%d", brokers[i].cfg.ClientPort)
	}
	service.route(func() string { return addresses[turn.Load()%int64(len(addresses))] })
	client := connectFollowing(t, service)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			turn.Add(1)
			if moved, _ := client.reconnectQuietly(ctx, nil); moved {
				moves.Add(1)
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	return client
}

func startRollWorker(t *testing.T, client *Client, shards int) *rollWorker {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	worker := &rollWorker{client: client, stop: cancel, held: map[string]Ack{}}
	t.Cleanup(cancel)
	for shard := range shards {
		worker.done.Add(1)
		go func() {
			defer worker.done.Done()
			var consumer jetstream.Consumer
			for ctx.Err() == nil {
				if consumer == nil {
					attempt, stop := context.WithTimeout(ctx, 5*time.Second)
					created, err := client.JetStream.CreateOrUpdateConsumer(attempt, "INGEST_LOGS", jetstream.ConsumerConfig{
						Durable:       ConsumerName(SignalLogs, shard),
						FilterSubject: fmt.Sprintf("ingest.logs.%d.>", shard),
						AckPolicy:     jetstream.AckExplicitPolicy,
						AckWait:       15 * time.Minute,
						MaxAckPending: -1,
						MaxDeliver:    -1,
					})
					stop()
					if err != nil {
						time.Sleep(500 * time.Millisecond)
						continue
					}
					consumer = created
				}
				if client.fetches.enter(ctx) != nil {
					return
				}
				batch, err := consumer.Fetch(64, jetstream.FetchMaxWait(time.Second))
				if err != nil {
					client.fetches.leave()
					consumer = nil
					continue
				}
				for msg := range batch.Messages() {
					seq := uint64(0)
					if meta, err := msg.Metadata(); err == nil {
						seq = meta.Sequence.Stream
					}
					worker.hold(string(msg.Data()[:11]), NewAck(client, msg.Reply(), seq))
				}
				client.fetches.leave()
			}
		}()
	}
	return worker
}

func (w *rollWorker) halt() {
	w.stop()
	w.done.Wait()
}

func (w *rollWorker) hold(id string, ack Ack) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.held[id] = ack
}

func (w *rollWorker) holds(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.held[id]
	return ok
}

func (w *rollWorker) take() (ids []string, acks []Ack) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, ack := range w.held {
		ids, acks = append(ids, id), append(acks, ack)
	}
	w.held = map[string]Ack{}
	return ids, acks
}
