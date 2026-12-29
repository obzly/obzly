package broker

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/cache"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"
)

// Compressed and plain batches of one project, as after an upgrade: the brokers
// hold the small form, the worker and the tail both get the JSON of each.
func Test_PublishIngest_Compressing_WorkerAndTailGetTheJSONOfOldAndNewBatches(t *testing.T) {
	client := startTestClient(t, 64<<20)
	ctx := context.Background()
	project := uuid.New()
	payloads := [][]byte{jsonRows(1, 400), jsonRows(2, 400), []byte(`[{"message":"tiny"}]`)}
	require.NoError(t, client.PublishIngest(ctx, SignalLogs, project, payloads[:1]))
	openGate(t)
	require.NoError(t, client.PublishIngest(ctx, SignalLogs, project, payloads[1:]))

	stream, err := streamFor(SignalLogs)
	require.NoError(t, err)
	stored, _, err := client.directGetBatch(ctx, stream, ProjectSubjects(SignalLogs, project), 1, 0, 10, readMaxBytes)
	require.NoError(t, err)
	require.Len(t, stored, 3)
	require.Equal(t, payloads[0], stored[0].Data)
	require.True(t, bytes.HasPrefix(stored[1].Data, zstdMagic))
	require.Less(t, len(stored[1].Data), len(payloads[1])/3)
	require.Equal(t, payloads[2], stored[2].Data, "too small to gain from it")

	pending, err := client.PendingIngest(ctx, SignalLogs, project, 64<<20)
	require.NoError(t, err)
	require.Len(t, pending, 3)
	for i := range payloads {
		require.Equal(t, payloads[i], pending[i].Data)
	}

	handler := &payloadHandler{got: make(chan []byte, 3)}
	runner := newCompressRunner(t, client, handler, uuid.NewString())
	total := 0
	for i := range payloads {
		select {
		case got := <-handler.got:
			require.Equal(t, payloads[i], got)
			total += len(got)
		case <-time.After(20 * time.Second):
			t.Fatal("the worker didn't get every batch")
		}
	}
	require.Eventually(t, func() bool {
		runner.projectMu.Lock()
		defer runner.projectMu.Unlock()
		return runner.projectBytes[project] == int64(total)
	}, 5*time.Second, 20*time.Millisecond, "loads count the JSON, which is what a batch costs a worker")
}

// The byte limit of a read is of JSON: it bounds what the reader holds.
func Test_PendingIngest_CompressedBatches_LimitCountsTheJSON(t *testing.T) {
	client := startTestClient(t, 64<<20)
	ctx := context.Background()
	openGate(t)
	project := uuid.New()
	payload := jsonRows(3, 1000)
	for range 40 {
		require.NoError(t, client.PublishIngest(ctx, SignalLogs, project, [][]byte{payload}))
	}

	pending, err := client.PendingIngest(ctx, SignalLogs, project, 10*len(payload)+1)
	require.ErrorIs(t, err, ErrPendingTooLarge)
	require.Len(t, pending, 10)

	pending, err = client.PendingIngest(ctx, SignalLogs, project, 100*len(payload))
	require.NoError(t, err)
	require.Len(t, pending, 40)
}

// A fetch is as much work as before compression: held batches are only kept
// alive between fetches, so a fetch of 48 compressed 1 MB batches could outlast
// AckWait and have them written twice.
func Test_ShardRunner_CompressedBacklog_FetchesAreSizedByTheJSON(t *testing.T) {
	client := startTestClient(t, 256<<20)
	openGate(t)
	payload := jsonRows(5, 3500)
	require.Greater(t, len(payload), 900<<10)
	const batches = 80
	for range batches {
		require.NoError(t, client.PublishIngest(context.Background(), SignalLogs, uuid.Nil, [][]byte{payload}))
	}

	handler := &fetchMeter{pause: testTick / 4}
	newCompressRunner(t, client, handler, uuid.NewString())
	require.Eventually(t, func() bool { return handler.handled.Load() == batches }, 60*time.Second, 20*time.Millisecond)
	require.LessOrEqual(t, handler.most.Load()*int64(len(payload)), int64(2*readMaxBytes))
}

func Test_UnpackPayload_DamagedOrOversizedFrame_ReturnsAnError(t *testing.T) {
	packed := compress(jsonRows(4, 400))
	require.True(t, bytes.HasPrefix(packed, zstdMagic))
	_, err := unpackPayload(packed[:len(packed)/2])
	require.Error(t, err)

	_, err = unpackPayload(compress(make([]byte, maxServerPayload+1)))
	require.Error(t, err, "a small frame can't unpack to more than a payload may be")
	largest, err := unpackPayload(compress(make([]byte, maxServerPayload)))
	require.NoError(t, err)
	require.Len(t, largest, maxServerPayload)
}

func Test_PackPayload_OnlyWhenOpenAndSmaller(t *testing.T) {
	payload := jsonRows(5, 400)
	require.Equal(t, payload, packPayload(SignalLogs, payload), "no gate")
	gate := openGate(t)
	require.Less(t, len(packPayload(SignalLogs, payload)), len(payload))
	noise := make([]byte, 4096)
	for i := range noise {
		noise[i] = byte(rand.IntN(256))
	}
	require.Equal(t, noise, packPayload(SignalLogs, noise), "gains nothing")
	require.Len(t, packPayload(SignalLogs, make([]byte, maxServerPayload+1)), maxServerPayload+1,
		"refused by the server, as before")
	gate.open.Store(false)
	require.Equal(t, payload, packPayload(SignalLogs, payload))
}

// A worker from before v1.3.9 drops compressed batches: none is written until
// every worker has been able to read them for the settle time, and no more as
// soon as one that can't shows up (a rollback).
func Test_CompressionGate_OpensOnlyOnceEveryWorkerReadsAndClosesForAnOldOne(t *testing.T) {
	ctx := context.Background()
	site := newGateSite()
	scopes := site.scopes
	heartbeat := func(at time.Time, scope string, worker string, reads bool) {
		site.heartbeat(t, at, scope, worker, reads)
	}
	apiReads := true
	gate := site.gate(func(context.Context) (bool, error) { return apiReads, nil })
	now := time.Now().UTC()
	check := func(at time.Time) bool {
		gate.check(ctx, at)
		return gate.open.Load()
	}

	require.False(t, check(now), "no workers")
	now = now.Add(time.Second)
	heartbeat(now, scopes[0], "new-1", true)
	require.False(t, check(now), "none for the second signal")
	heartbeat(now, scopes[1], "new-1", true)
	heartbeat(now, scopes[1], "old-1", false)
	require.False(t, check(now))
	require.True(t, gate.since.IsZero(), "the old worker holds it back")

	// The old worker is gone once its lease is over; then the settle time runs.
	now = now.Add(leaseTicks*gate.tick + time.Second)
	started := now
	for ; now.Before(started.Add(compressSettle)); now = now.Add(20 * time.Second) {
		heartbeat(now, scopes[0], "new-1", true)
		heartbeat(now, scopes[1], "new-1", true)
		require.False(t, check(now), "after %s", now.Sub(started))
	}
	heartbeat(now, scopes[0], "new-1", true)
	heartbeat(now, scopes[1], "new-1", true)
	require.True(t, check(now))

	apiReads = false
	require.False(t, check(now), "an old api replica can't show compressed rows")
	require.True(t, gate.since.IsZero(), "the settle time starts again")
	apiReads = true
	gate.since = now.Add(-compressSettle)
	require.True(t, check(now))

	heartbeat(now, scopes[0], "old-2", false)
	require.False(t, check(now))
	require.True(t, gate.since.IsZero(), "the settle time starts again")
}

// Valkey not answering says nothing about the workers: the last answer holds
// for as long as a worker's lease would, then batches go out plain.
func Test_CompressionGate_ValkeyUnreachable_ClosesAfterALease(t *testing.T) {
	gate := newGateSite().gate(everyReplicaReads)
	now := time.Now().UTC()
	gate.checkedAt, gate.since = now, now.Add(-time.Hour)
	gate.open.Store(true)
	gone, cancel := context.WithCancel(context.Background())
	cancel()

	gate.check(gone, now.Add(gate.tick))
	require.True(t, gate.open.Load())
	gate.check(gone, now.Add(leaseTicks*gate.tick))
	require.False(t, gate.open.Load())
}

// The autoscaler's new pods used to publish plain JSON for ten minutes each, on
// a Site that had settled long ago.
func Test_CompressionGate_NewReplicaOfASettledSite_CompressesAtOnce(t *testing.T) {
	ctx := context.Background()
	site := newGateSite()
	now := time.Now().UTC()
	site.heartbeatAll(t, now, "worker", true)

	first := site.gate(everyReplicaReads)
	first.check(ctx, now)
	require.False(t, first.open.Load(), "nobody can say how long, as next to v1.3.9 replicas")
	first.since = now.Add(-time.Hour)
	first.check(ctx, now)
	require.True(t, first.open.Load())

	second := site.gate(everyReplicaReads)
	second.check(ctx, now)
	require.True(t, second.open.Load())
	require.WithinDuration(t, first.since, second.since, 5*time.Second)

	ttl, err := site.valkey.Do(ctx, site.valkey.B().Pttl().Key(site.settledKey).Build()).AsInt64()
	require.NoError(t, err)
	require.Positive(t, ttl)
	require.LessOrEqual(t, ttl, (leaseTicks * second.tick).Milliseconds(),
		"with INGEST_COMPRESSION=off or older versions everywhere nobody watches, so the time must run out")
	site.forget(t, site.settledKey)
	third := site.gate(everyReplicaReads)
	third.check(ctx, now)
	require.False(t, third.open.Load())
}

// A rollout that starts again, or a rollback: one replica seeing a reader that
// can't is enough for every later replica to wait, also when one that hasn't
// seen it yet reports the old time in between.
func Test_CompressionGate_UnableReaderSeenByOneReplica_NewReplicasWaitAgain(t *testing.T) {
	ctx := context.Background()
	for name, unable := range map[string]func(*testing.T, *gateSite, time.Time) *CompressionGate{
		"worker": func(t *testing.T, site *gateSite, now time.Time) *CompressionGate {
			site.heartbeat(t, now, site.scopes[1], "old", false)
			return site.gate(everyReplicaReads)
		},
		"api replica": func(_ *testing.T, site *gateSite, _ time.Time) *CompressionGate {
			return site.gate(noReplicaReads)
		},
	} {
		t.Run(name, func(t *testing.T) {
			site := newGateSite()
			now := time.Now().UTC()
			site.heartbeatAll(t, now, "worker", true)
			settled := site.gate(everyReplicaReads)
			settled.since = now.Add(-time.Hour)
			settled.check(ctx, now)
			require.True(t, settled.open.Load())

			witness := unable(t, site, now)
			witness.check(ctx, now)
			require.False(t, witness.open.Load())
			settled.shareSettled(ctx, now)

			for _, scope := range site.scopes {
				site.forget(t, membersKeyBase+scope)
			}
			site.heartbeatAll(t, now, "worker", true)
			later := site.gate(everyReplicaReads)
			later.check(ctx, now)
			require.False(t, later.open.Load())
			require.WithinDuration(t, now, later.since, 5*time.Second)
		})
	}
}

// A replaced Valkey is empty until the workers register again: replicas that
// compress go on, and pass on for how long they have watched. A new one waits
// until they did.
func Test_CompressionGate_ValkeyReplaced_StaysOpenAndSharesTheTimeAgain(t *testing.T) {
	ctx := context.Background()
	site := newGateSite()
	now := time.Now().UTC()
	settled := site.gate(everyReplicaReads)
	settled.since = now.Add(-time.Hour)
	site.heartbeatAll(t, now, "worker", true)
	settled.check(ctx, now)
	require.True(t, settled.open.Load())

	site.forget(t, site.settledKey)
	for _, scope := range site.scopes {
		site.forget(t, membersKeyBase+scope)
		site.forget(t, readersKeyBase+scope)
	}
	settled.check(ctx, now.Add(settled.tick))
	require.True(t, settled.open.Load(), "no workers yet says nothing about them")
	started := site.gate(everyReplicaReads)
	started.check(ctx, now)
	require.False(t, started.open.Load())

	site.heartbeatAll(t, now, "worker", true)
	started.check(ctx, now)
	require.False(t, started.open.Load())
	settled.check(ctx, now)
	require.True(t, settled.open.Load())
	started.check(ctx, now)
	require.True(t, started.open.Load(), "its short time didn't replace the long one")

	for _, scope := range site.scopes {
		site.forget(t, membersKeyBase+scope)
	}
	settled.check(ctx, now.Add(leaseTicks*settled.tick))
	require.False(t, settled.open.Load(), "none for a lease")
}

// No workers for one signal must not hide a reader that is known not to be able.
func Test_CompressionGate_ValkeyReplacedDuringARollback_ClosesAtOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	open := func(gate *CompressionGate) *CompressionGate {
		gate.checkedAt, gate.since = now, now.Add(-time.Hour)
		gate.open.Store(true)
		return gate
	}
	site := newGateSite()
	site.heartbeat(t, now, site.scopes[1], "old", false)
	gate := open(site.gate(everyReplicaReads))
	gate.check(ctx, now)
	require.False(t, gate.open.Load(), "an old worker of the second signal")

	gate = open(newGateSite().gate(noReplicaReads))
	gate.check(ctx, now)
	require.False(t, gate.open.Load(), "an old api replica")
}

// Replicas compare ages by Valkey's clock, never each other's times.
func Test_CompressionGate_ReplicasWithDifferentClocks_ShareTheAge(t *testing.T) {
	ctx := context.Background()
	for _, apart := range []time.Duration{-time.Hour, time.Hour} {
		site := newGateSite()
		slow, fast := site.gate(everyReplicaReads), site.gate(everyReplicaReads)
		now := time.Now().UTC()
		slow.since = now.Add(-3 * time.Minute)
		slow.shareSettled(ctx, now)
		fast.since = now.Add(apart)
		fast.shareSettled(ctx, now.Add(apart))
		require.WithinDuration(t, now.Add(apart-3*time.Minute), fast.since, 5*time.Second)
	}
}

// Replicas checking at once while an old worker comes: all close, and none
// brings the old time back.
func Test_CompressionGate_ManyReplicasWhileAnOldWorkerJoins_AllClose(t *testing.T) {
	ctx := context.Background()
	site := newGateSite()
	now := time.Now().UTC()
	site.heartbeatAll(t, now, "worker", true)
	gates := make([]*CompressionGate, 8)
	for i := range gates {
		gates[i] = site.gate(everyReplicaReads)
		gates[i].since = now.Add(-time.Hour)
	}
	var running sync.WaitGroup
	for _, gate := range gates {
		running.Go(func() {
			for range 20 {
				gate.check(ctx, now)
			}
		})
	}
	site.heartbeat(t, now, site.scopes[0], "old", false)
	running.Wait()
	for _, gate := range gates {
		gate.check(ctx, now)
		require.False(t, gate.open.Load())
	}
	later := site.gate(everyReplicaReads)
	later.since = now
	later.shareSettled(ctx, now)
	require.WithinDuration(t, now, later.since, 10*time.Second)
}

// A real shard runner registers as a reader, or no gate would ever open.
func Test_ShardRunner_RegistersAsAReaderOfCompressedBatches(t *testing.T) {
	client := startTestClient(t, 64<<20)
	scope := uuid.NewString()
	newCompressRunner(t, client, &payloadHandler{got: make(chan []byte, 1)}, scope)
	gate := NewCompressionGate(cache.GetCache(), everyReplicaReads, discardLog())
	gate.scopes = []string{scope}

	require.Eventually(t, func() bool {
		able, err := gate.everyWorkerReads(context.Background(), time.Now().UTC())
		return err == nil && able
	}, 10*time.Second, 20*time.Millisecond)
}

func everyReplicaReads(context.Context) (bool, error) { return true, nil }

func noReplicaReads(context.Context) (bool, error) { return false, nil }

// gateSite is a Site's keys in the shared test Valkey, under names of its own.
type gateSite struct {
	valkey     valkey.Client
	scopes     []string
	settledKey string
}

func newGateSite() *gateSite {
	return &gateSite{cache.GetCache(), []string{uuid.NewString(), uuid.NewString()}, settledKey + ":" + uuid.NewString()}
}

func (s *gateSite) gate(replicas func(context.Context) (bool, error)) *CompressionGate {
	gate := NewCompressionGate(s.valkey, replicas, discardLog())
	gate.scopes, gate.settledKey = s.scopes, s.settledKey
	return gate
}

func (s *gateSite) heartbeatAll(t *testing.T, at time.Time, worker string, reads bool) {
	t.Helper()
	for _, scope := range s.scopes {
		s.heartbeat(t, at, scope, worker, reads)
	}
}

func (s *gateSite) heartbeat(t *testing.T, at time.Time, scope, worker string, reads bool) {
	t.Helper()
	keys := []string{membersKeyBase + scope}
	if reads {
		keys = []string{readersKeyBase + scope, membersKeyBase + scope}
	}
	for _, key := range keys {
		require.NoError(t, s.valkey.Do(context.Background(), s.valkey.B().Zadd().Key(key).ScoreMember().
			ScoreMember(float64(at.UnixMilli()), worker).Build()).Error())
		require.NoError(t, s.valkey.Do(context.Background(), s.valkey.B().Expire().Key(key).Seconds(120).Build()).Error())
	}
}

func (s *gateSite) forget(t *testing.T, key string) {
	t.Helper()
	require.NoError(t, s.valkey.Do(context.Background(), s.valkey.B().Del().Key(key).Build()).Error())
}

func BenchmarkPackPayload(b *testing.B) {
	for _, rows := range []int{20, 400, 3000} {
		payload := jsonRows(6, rows)
		packed := compress(payload)
		b.Run("compress/"+strconv.Itoa(len(payload)>>10)+"KB", func(b *testing.B) {
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				compress(payload)
			}
			b.ReportMetric(float64(len(payload))/float64(len(packed)), "ratio")
		})
		b.Run("unpack/"+strconv.Itoa(len(payload)>>10)+"KB", func(b *testing.B) {
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				_, _ = unpackPayload(packed)
			}
		})
	}
}

// payloadHandler passes on each batch it is given and acks it.
type payloadHandler struct {
	got chan []byte
}

func (h *payloadHandler) Handle(_ int, _ uuid.UUID, data []byte, ack Ack) error {
	h.got <- data
	return ack.Ack()
}

func (h *payloadHandler) Tick(context.Context, int)    {}
func (h *payloadHandler) Release(context.Context, int) {}

// fetchMeter records the most batches it was given between two ticks of their
// shard, which come between fetches; pause makes every fetch outlast a tick.
type fetchMeter struct {
	pause         time.Duration
	handled, most atomic.Int64
	since, shard  atomic.Int64
}

func (h *fetchMeter) Handle(shard int, _ uuid.UUID, _ []byte, ack Ack) error {
	h.shard.Store(int64(shard))
	time.Sleep(h.pause)
	h.most.Store(max(h.most.Load(), h.since.Add(1)))
	h.handled.Add(1)
	return ack.Ack()
}

func (h *fetchMeter) Tick(_ context.Context, shard int) {
	if h.shard.Load() == int64(shard) {
		h.since.Store(0)
	}
}

func (h *fetchMeter) Release(context.Context, int) {}

func newCompressRunner(t *testing.T, client *Client, handler ShardHandler, scope string) *ShardRunner {
	t.Helper()
	runner, err := NewShardRunner(client, cache.GetCache(), SignalLogs, time.Minute, handler, discardLog(),
		WithLeaseScope(scope), WithTick(testTick))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return runner
}

// openGate compresses this test's publishes.
func openGate(t *testing.T) *CompressionGate {
	t.Helper()
	gate := &CompressionGate{}
	gate.open.Store(true)
	SetCompressionGate(gate)
	t.Cleanup(func() { SetCompressionGate(nil) })
	return gate
}

// jsonRows is a batch of access-log-like rows with ids and addresses that
// differ, so it compresses about as real logs do.
func jsonRows(seed uint64, rows int) []byte {
	random := rand.New(rand.NewPCG(seed, seed))
	encoded := make([][]byte, rows)
	for i := range encoded {
		encoded[i] = fmt.Appendf(nil, `{"id":"%s","timestamp":"2026-11-02T10:%02d:%02d.%09dZ","level":"info",`+
			`"message":"GET /api/orders/%d 200 in %d ms","fields":{"client_ip":"203.0.113.%d","service_name":"checkout",`+
			`"k8s_pod_name":"checkout-7c9f8d-%d","trace_id":"%016x%016x"}}`,
			uuid.New(), i/60%60, i%60, random.IntN(1e9), random.IntN(1e6), random.IntN(900), random.IntN(255),
			random.IntN(6), random.Uint64(), random.Uint64())
	}
	return append(append([]byte{'['}, bytes.Join(encoded, []byte(","))...), ']')
}
