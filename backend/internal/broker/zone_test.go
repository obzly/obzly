package broker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/telemetry"
	tlsutil_testing "obzly/internal/util/tlsutil/testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// brokerService stands in for the brokers' Kubernetes Service: each new
// connection goes to the broker pick chooses.
type brokerService struct {
	listener net.Listener
	pick     atomic.Pointer[func() string]
}

// The whole point: a client pushed to another broker by a restart goes back to
// the one its Service prefers, and publishing, reading and consuming through
// the move fails nothing and delivers nothing twice.
func Test_FollowZone_AfterABrokerRestart_MovesBackWithoutCuttingCallsOff(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-node JetStream cluster")
	}
	const shards = 2
	cluster := startTestCluster(t, shards)
	service := startBrokerService(t)
	service.prefer(cluster.address(0))
	client := connectFollowing(t, service)
	require.Equal(t, "broker-0", client.Conn.ConnectedServerName())

	service.prefer(cluster.address(1))
	cluster.servers[0].Shutdown()
	cluster.servers[0].WaitForShutdown()
	require.Eventually(t, func() bool {
		return client.Conn.ConnectedServerName() == "broker-1"
	}, 10*time.Second, 20*time.Millisecond, "the Service comes first when reconnecting")
	cluster.servers[0] = startTestServer(t, cluster.configs[0])
	require.Eventually(t, func() bool { return knownBrokers(client.Conn) >= 3 }, 20*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		return storedBatches(client) == 0
	}, 20*time.Second, 50*time.Millisecond)

	load := startZoneLoad(t, client, shards)
	service.prefer(cluster.address(0))
	follower := newTestFollower(client, nil)
	require.Equal(t, zoneStayed, follower.check(context.Background()))
	require.Equal(t, zoneStayed, follower.check(context.Background()))
	require.Equal(t, "broker-1", client.Conn.ConnectedServerName(), "one broker restarting is not a reason to move")
	require.Equal(t, zoneMoved, follower.check(context.Background()))
	require.Equal(t, "broker-0", client.Conn.ConnectedServerName())
	time.Sleep(500 * time.Millisecond)
	published := load.halt()

	require.Empty(t, load.failures, "no publish or read was cut off")
	require.Greater(t, len(published), 100)
	for id := range published {
		require.Equal(t, 1, load.deliveries[id], "batch %s", id)
	}
}

// Kubernetes before 1.31, a network plugin that ignores the preference, or no
// broker in this zone.
func Test_FollowZone_ServiceSpreadsEvenly_Stays(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-node JetStream cluster")
	}
	cluster := startTestCluster(t, 1)
	service := startBrokerService(t)
	service.prefer(cluster.address(0))
	client := connectFollowing(t, service)
	require.Eventually(t, func() bool { return knownBrokers(client.Conn) >= 3 }, 20*time.Second, 50*time.Millisecond)
	var turn atomic.Int64
	service.route(func() string { return cluster.address(int(turn.Add(1) % 3)) })

	follower := newTestFollower(client, nil)
	for range 20 {
		require.Equal(t, zoneStayed, follower.check(context.Background()))
	}
	require.Equal(t, "broker-0", client.Conn.ConnectedServerName())
	require.Zero(t, client.Conn.Stats().Reconnects)
}

func Test_FollowZone_QueriesRunning_WaitsForThem(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-node JetStream cluster")
	}
	cluster := startTestCluster(t, 1)
	service := startBrokerService(t)
	service.prefer(cluster.address(0))
	client := connectFollowing(t, service)
	require.Eventually(t, func() bool { return knownBrokers(client.Conn) >= 3 }, 20*time.Second, 50*time.Millisecond)
	service.prefer(cluster.address(1))

	var asked atomic.Int64
	follower := newTestFollower(client, func() bool { return asked.Add(1) <= 3 })
	follower.missed = zoneChecks - 1
	follower.current = client.Conn.ConnectedServerId()
	follower.found = map[string]bool{}
	require.Equal(t, zoneMoved, follower.check(context.Background()))
	require.Greater(t, asked.Load(), int64(3))

	// Never quiet: it stays, and calls still pass.
	follower = newTestFollower(client, func() bool { return true })
	require.Equal(t, zoneStayed, follower.move(context.Background(), map[string]bool{}))
	require.NoError(t, client.PublishIngest(context.Background(), SignalLogs, uuid.New(), [][]byte{[]byte("[]")}))
}

// Given up after two tries, which hold the other calls back, and counted.
func Test_FollowZone_CallsNeverEnd_GivesUpAndCountsIt(t *testing.T) {
	client := startTestClient(t, 1<<20)
	require.NoError(t, client.requests.enter(context.Background()))
	defer client.requests.leave()
	busy := testutil.ToFloat64(telemetry.BrokerZoneMoves.WithLabelValues(resultBusy))

	require.Equal(t, zoneStayed, newTestFollower(client, nil).move(context.Background(), map[string]bool{}))
	require.InDelta(t, busy+1, testutil.ToFloat64(telemetry.BrokerZoneMoves.WithLabelValues(resultBusy)), 0)
	require.Zero(t, client.Conn.Stats().Reconnects)
	require.NoError(t, client.fetches.enter(context.Background()), "calls pass again")
	client.fetches.leave()
}

func Test_AckAll_DuringAMove_WaitsAndIsConfirmed(t *testing.T) {
	client := startTestClient(t, 1<<20)
	project := uuid.New()
	require.NoError(t, client.PublishIngest(context.Background(), SignalLogs, project, [][]byte{[]byte("[]")}))
	consumer, err := client.JetStream.CreateOrUpdateConsumer(context.Background(), "INGEST_LOGS",
		jetstream.ConsumerConfig{Durable: "acks", AckPolicy: jetstream.AckExplicitPolicy})
	require.NoError(t, err)
	msg, err := consumer.Next()
	require.NoError(t, err)

	require.True(t, client.requests.shut(time.Second))
	unconfirmed := make(chan []Ack, 1)
	go func() { unconfirmed <- AckAll([]Ack{NewAck(client, msg.Reply(), 0)}) }()
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, storedBatches(client), "not sent on a connection about to go")
	client.requests.open()
	require.Empty(t, <-unconfirmed)
	require.Zero(t, storedBatches(client))
}

func Test_ProbeBroker_TLSBroker_StillSaysWhoItIs(t *testing.T) {
	dir := t.TempDir()
	ca := tlsutil_testing.WriteCA(t, dir, "ca")
	certFile, keyFile := ca.WriteSignedCert(t, dir, "broker", "127.0.0.1", "localhost")
	port := freePorts(t, 1)[0]
	srv := startTestServer(t, ServerConfig{
		Name: "broker-0", StoreDir: t.TempDir(), Token: testToken, ClientPort: port, MonitorPort: -1,
		TLS: ServerTLS{CertFile: certFile, KeyFile: keyFile, CAFile: ca.CertFile},
	})
	logs := &lockedBuffer{}
	srv.SetLoggerV2(&slogAdapter{log: slog.New(slog.NewTextHandler(logs, nil))}, true, false, false)
	for range 5 {
		id, err := probeBroker(context.Background(), fmt.Sprintf("127.0.0.1:%d", port))
		require.NoError(t, err)
		require.Equal(t, srv.ID(), id)
	}
	time.Sleep(300 * time.Millisecond)
	require.NotContains(t, logs.String(), "level=ERROR", "every check would leave one on the broker")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n"))
			_ = conn.Close()
		}
	}()
	_, err = probeBroker(context.Background(), listener.Addr().String())
	require.ErrorContains(t, err, "no NATS server")
}

func Test_ServiceFirst_TriesTheServiceThenEveryBrokerThenPauses(t *testing.T) {
	servers := make([]nats.Server, 0, 3)
	for _, host := range []string{"10.0.0.1:4222", "obzly-broker:4222", "10.0.0.2:4222"} {
		servers = append(servers, nats.Server{URL: &url.URL{Scheme: "nats", Host: host}})
	}
	order := &serviceFirst{service: "obzly-broker:4222", pause: time.Second}
	for round := range 2 {
		seen := map[string]bool{}
		for i := range servers {
			server, pause := order.next(servers, nats.ServerInfo{})
			require.NotNil(t, server)
			if i == 0 {
				require.Equal(t, "obzly-broker:4222", server.URL.Host)
			}
			if round > 0 && i == 0 {
				require.GreaterOrEqual(t, pause, time.Second, "every server failed once")
			} else {
				require.Zero(t, pause)
			}
			seen[server.URL.Host] = true
		}
		require.Len(t, seen, 3)
	}
	order.connected(nil)
	server, pause := order.next(servers, nats.ServerInfo{})
	require.Equal(t, "obzly-broker:4222", server.URL.Host)
	require.Zero(t, pause, "a new outage starts over")
}

func Test_ServiceAddress_OnlyASingleURL(t *testing.T) {
	require.Equal(t, "obzly-broker.obzly.svc:4222", serviceAddress("nats://obzly-broker.obzly.svc:4222"))
	require.Equal(t, "obzly-broker:4222", serviceAddress("tls://obzly-broker"))
	require.Empty(t, serviceAddress("nats://a:4222,nats://b:4222"))
	require.Empty(t, serviceAddress("not a url"))
}

func Test_ProbesPerCheck_AnEvenSpreadAlmostNeverMissesTheCurrentBroker(t *testing.T) {
	require.Equal(t, 14, probesPerCheck(3))
	require.Less(t, probesPerCheck(maxZoneBrokers), 60)
}

func Test_Gate_ShutWaitsForCallsUnderWayAndHoldsNewOnes(t *testing.T) {
	var g gate
	require.NoError(t, g.enter(context.Background()))
	require.False(t, g.shut(10*time.Millisecond), "one is under way")
	require.NoError(t, g.enter(context.Background()), "open again")
	g.leave()

	go func() {
		time.Sleep(20 * time.Millisecond)
		g.leave()
	}()
	require.True(t, g.shut(5*time.Second))
	short, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	require.ErrorIs(t, g.enter(short), context.DeadlineExceeded)
	ended, end := context.WithCancel(context.Background())
	end()
	var opened gate
	require.ErrorIs(t, opened.enter(ended), context.Canceled, "a stopped shard loop ends")

	entered := make(chan error, 1)
	go func() { entered <- g.enter(context.Background()) }()
	g.open()
	require.NoError(t, <-entered)
	g.leave()
	require.True(t, g.shut(0))
	g.open()
}

func (c *testCluster) address(i int) string {
	return fmt.Sprintf("127.0.0.1:%d", c.configs[i].ClientPort)
}

func startBrokerService(t *testing.T) *brokerService {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	service := &brokerService{listener: listener}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go service.forward(conn)
		}
	}()
	return service
}

func (s *brokerService) route(pick func() string) { s.pick.Store(&pick) }

func (s *brokerService) prefer(address string) { s.route(func() string { return address }) }

func (s *brokerService) forward(client net.Conn) {
	defer func() { _ = client.Close() }()
	broker, err := net.Dial("tcp", (*s.pick.Load())())
	if err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(broker, client)
		_ = broker.Close()
	}()
	_, _ = io.Copy(client, broker)
}

func connectFollowing(t *testing.T, service *brokerService) *Client {
	t.Helper()
	client, err := Connect("nats://"+service.listener.Addr().String(), testToken, "following", nil,
		WithZoneFollowing(true))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

func newTestFollower(client *Client, busy func() bool) *zoneFollower {
	return &zoneFollower{
		client: client, log: slog.New(slog.NewTextHandler(io.Discard, nil)), busy: busy, probe: probeBroker,
		retryWait: 20 * time.Millisecond,
	}
}

// zoneLoad publishes, reads pending batches and consumes them without a pause,
// the way receivers, searches and shard loops do.
type zoneLoad struct {
	stop context.CancelFunc
	done sync.WaitGroup

	mu         sync.Mutex
	published  map[string]bool
	deliveries map[string]int
	failures   []string
}

func startZoneLoad(t *testing.T, client *Client, shards int) *zoneLoad {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	load := &zoneLoad{stop: cancel, published: map[string]bool{}, deliveries: map[string]int{}}
	t.Cleanup(cancel)
	fail := func(err error) {
		load.mu.Lock()
		defer load.mu.Unlock()
		load.failures = append(load.failures, err.Error())
	}
	// Projects of the shards the cluster has consumers for.
	var projects []uuid.UUID
	for len(projects) < shards {
		if project := uuid.New(); ShardFor(project) == len(projects) {
			projects = append(projects, project)
		}
	}
	for worker := range 4 {
		load.done.Go(func() {
			for n := 0; ctx.Err() == nil; n++ {
				id := fmt.Sprintf("%d-%d", worker, n)
				err := client.PublishIngest(context.Background(), SignalLogs, projects[n%shards], [][]byte{[]byte(id)})
				if err != nil {
					fail(err)
					continue
				}
				load.mu.Lock()
				load.published[id] = true
				load.mu.Unlock()
			}
		})
	}
	load.done.Go(func() {
		for ctx.Err() == nil {
			read, stop := context.WithTimeout(context.Background(), 5*time.Second)
			if _, err := client.PendingIngest(read, SignalLogs, projects[0], 64<<20); err != nil {
				fail(err)
			}
			stop()
		}
	})
	for shard := range shards {
		consumer, err := client.JetStream.Consumer(context.Background(), "INGEST_LOGS", ConsumerName(SignalLogs, shard))
		require.NoError(t, err)
		load.done.Go(func() { load.consume(ctx, client, consumer) })
	}
	return load
}

// consume goes on after ctx ends until nothing is left.
func (l *zoneLoad) consume(ctx context.Context, client *Client, consumer jetstream.Consumer) {
	for quiet := 0; quiet < 3; {
		_ = client.fetches.enter(context.Background())
		batch, err := consumer.Fetch(64, jetstream.FetchMaxWait(500*time.Millisecond))
		var acks []Ack
		if err == nil {
			for msg := range batch.Messages() {
				l.mu.Lock()
				l.deliveries[string(bytes.Clone(msg.Data()))]++
				l.mu.Unlock()
				acks = append(acks, NewAck(client, msg.Reply(), 0))
			}
		}
		client.fetches.leave()
		if len(acks) == 0 && ctx.Err() != nil {
			quiet++
		}
		for len(acks) > 0 {
			acks = AckAll(acks)
		}
	}
}

func (l *zoneLoad) halt() map[string]bool {
	l.stop()
	l.done.Wait()
	return l.published
}
