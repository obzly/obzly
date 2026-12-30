package broker

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingStream answers log publishes as INGEST_LOGS would: "id is in
// process" while inProcess says so, else an ack. asked counts the publishes of
// each kind, steppedDown the requests for a new leader.
type refusingStream struct {
	client      *Client
	refusals    atomic.Int64
	steppedDown atomic.Int64
}

func newRefusingStream(t *testing.T, inProcess func(s *refusingStream, id string) bool) *refusingStream {
	t.Helper()
	srv := startTestServer(t, ServerConfig{Name: "refusing", StoreDir: t.TempDir(), InProcess: true})
	client, err := ConnectInProcess(srv, "test")
	require.NoError(t, err)
	t.Cleanup(client.Close)
	broker, err := ConnectInProcess(srv, "broker")
	require.NoError(t, err)
	t.Cleanup(broker.Close)
	s := &refusingStream{client: client}
	var stored atomic.Int64
	_, err = broker.Conn.Subscribe("ingest.logs.>", func(msg *nats.Msg) {
		answer := fmt.Sprintf(`{"stream":"INGEST_LOGS","seq":%d}`, stored.Load()+1)
		if inProcess(s, msg.Header.Get(jetstream.MsgIDHeader)) {
			s.refusals.Add(1)
			answer = `{"error":{"code":409,"err_code":10158,"description":"duplicate message id is in process"}}`
		} else {
			stored.Add(1)
		}
		_ = msg.Respond([]byte(answer))
	})
	require.NoError(t, err)
	_, err = broker.Conn.Subscribe("$JS.API.STREAM.LEADER.STEPDOWN.INGEST_LOGS", func(*nats.Msg) {
		s.steppedDown.Add(1)
	})
	require.NoError(t, err)
	require.NoError(t, broker.Conn.Flush())
	return s
}

func (s *refusingStream) publish(timeout time.Duration, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.client.PublishIngestWithIDs(ctx, SignalLogs, uuid.New(), [][]byte{[]byte(`[]`)}, []string{id})
}

// A sender that retried a slow publish got 503s while the broker finished it.
func Test_PublishIngest_IDStillInProcess_AsksAgainUntilStored(t *testing.T) {
	stream := newRefusingStream(t, func(s *refusingStream, _ string) bool { return s.refusals.Load() < 3 })

	require.NoError(t, stream.publish(4*time.Second, "slow"))

	assert.EqualValues(t, 3, stream.refusals.Load())
	assert.Zero(t, stream.steppedDown.Load(), "nothing shows it was lost")
}

func Test_PublishIngest_IDInProcessUntilTheDeadline_IsUnavailable(t *testing.T) {
	stream := newRefusingStream(t, func(*refusingStream, string) bool { return true })
	started := time.Now()

	err := stream.publish(700*time.Millisecond, "stuck")

	require.ErrorIs(t, err, ErrIngestUnavailable)
	assert.Less(t, time.Since(started), 2*time.Second)
	assert.Zero(t, stream.steppedDown.Load(), "nothing else was stored, so it may still be on its way")
}

// A leader change left ids in process for the whole ten-minute window: one Site
// refused nearly every log batch in that time.
func Test_PublishIngest_IDLostInALeaderChange_AsksForANewLeaderOnce(t *testing.T) {
	stream := newRefusingStream(t, func(s *refusingStream, id string) bool {
		return id != "other" && s.steppedDown.Load() == 0
	})
	require.Error(t, stream.publish(200*time.Millisecond, "lost-1"))
	require.Error(t, stream.publish(200*time.Millisecond, "lost-2"))
	require.Zero(t, stream.steppedDown.Load())
	require.NoError(t, stream.publish(time.Second, "other"))

	require.NoError(t, stream.publish(4*time.Second, "lost-1"))
	require.NoError(t, stream.publish(4*time.Second, "lost-2"))

	assert.EqualValues(t, 1, stream.steppedDown.Load())
}

func Test_ChangeStreamLeader_OnACluster_MovesTheLeaderAndKeepsTakingBatches(t *testing.T) {
	client := startTestCluster(t, 0).client
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	leader := func() string {
		stream, err := client.JetStream.Stream(ctx, "INGEST_LOGS")
		if err != nil {
			return ""
		}
		return stream.CachedInfo().Cluster.Leader
	}
	before := leader()
	require.NotEmpty(t, before)

	client.changeStreamLeader(ctx, SignalLogs)

	require.Eventually(t, func() bool { now := leader(); return now != "" && now != before },
		10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		return client.PublishIngest(ctx, SignalLogs, uuid.New(), [][]byte{[]byte(`[]`)}) == nil
	}, 10*time.Second, 50*time.Millisecond)
}

func Test_StuckIDs_LeaderChanges_AreAMinuteApart(t *testing.T) {
	stuck := newStuckIDs()

	assert.True(t, stuck.mayStepDown(SignalLogs))
	assert.False(t, stuck.mayStepDown(SignalLogs))
	assert.True(t, stuck.mayStepDown(SignalSpans), "each stream on its own")
	stuck.steppedDown[SignalLogs] = time.Now().Add(-stepDownEvery)
	assert.True(t, stuck.mayStepDown(SignalLogs))
}

// An ack for a batch stored long ago doesn't show the leader is past a newer one.
func Test_StuckIDs_AckOfAnEarlierCopy_DoesNotShowAnIDWasLost(t *testing.T) {
	stuck := newStuckIDs()
	stuck.refuse("waiting")

	stuck.settle(SignalLogs, "old", time.Now(), true)
	assert.False(t, stuck.overtaken(SignalLogs, "waiting"))
	stuck.settle(SignalLogs, "new", time.Now(), false)
	assert.True(t, stuck.overtaken(SignalLogs, "waiting"))
}

func Test_StuckIDs_IDsNeverSentAgain_AreForgottenAfterTheWindow(t *testing.T) {
	stuck := newStuckIDs()
	stuck.refuse("given-up")
	stuck.refused["given-up"] = time.Now().Add(-duplicateWindow - time.Second)

	stuck.refuse("soon-after")
	assert.Contains(t, stuck.refused, "given-up", "looked for once a minute")
	stuck.prunedAt = time.Now().Add(-pruneRefusedEvery)
	stuck.refuse("later")
	assert.NotContains(t, stuck.refused, "given-up")
	assert.Contains(t, stuck.refused, "soon-after")
}
