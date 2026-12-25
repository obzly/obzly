package rum_receiving

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/ingest"
	"obzly/internal/ingest/ingesttest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// published records a batcher's messages; err answers each of them.
type published struct {
	mu       sync.Mutex
	attempts int
	events   []int
	err      error
}

func (p *published) publish(_ uuid.UUID, ids []rowID, _ [][]byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts++
	if p.err == nil {
		p.events = append(p.events, len(ids))
	}
	return p.err
}

func (p *published) messages() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.events...)
}

func Test_Batcher_ManySmallRequests_BecomeOneMessagePerProjectWithinASecond(t *testing.T) {
	sink := &published{}
	b := newBatcher(sink.publish, heldMaxBytes, discard())
	b.start()
	defer b.Stop()
	one, two := uuid.New(), uuid.New()
	for range 100 {
		mustAdd(t, b, one, 1)
		mustAdd(t, b, two, 2)
	}
	assert.Empty(t, sink.messages(), "nothing goes out request by request")
	require.Eventually(t, func() bool { return len(sink.messages()) == 2 }, 2*batchMaxAge, 10*time.Millisecond)
	assert.ElementsMatch(t, []int{100, 200}, sink.messages())
	require.Eventually(t, func() bool { return b.heldBytes() == 0 }, time.Second, time.Millisecond)
}

func Test_Batcher_AFullBatch_GoesOutAtOnce(t *testing.T) {
	sink := &published{}
	b := newBatcher(sink.publish, heldMaxBytes, discard())
	b.start()
	defer b.Stop()
	project := uuid.New()
	for b.openBatches() == 0 || len(sink.messages()) == 0 && b.heldBytes() < 2*batchMaxBytes {
		mustAdd(t, b, project, 50)
	}
	require.Eventually(t, func() bool { return len(sink.messages()) > 0 }, batchMaxAge/2, time.Millisecond)
}

func Test_Batcher_WhenTheQueueIsStuck_HoldsNoMoreThanItMay(t *testing.T) {
	release := make(chan struct{})
	const limit = 1 << 20
	b := newBatcher(func(uuid.UUID, []rowID, [][]byte) error { <-release; return nil }, limit, discard())
	b.start()
	taken := 0
	for range 10_000 {
		ok, _, err := b.add(uuid.New(), testRows(50))
		require.NoError(t, err)
		if !ok {
			break
		}
		taken++
	}
	assert.Positive(t, taken)
	assert.Less(t, taken, 10_000)
	assert.LessOrEqual(t, b.heldBytes(), limit)
	close(release)
	b.Stop()
	assert.Zero(t, b.heldBytes())
}

func Test_Batcher_Stop_QueuesWhatIsHeldAndTakesNoMore(t *testing.T) {
	sink := &published{}
	b := newBatcher(sink.publish, heldMaxBytes, discard())
	b.start()
	mustAdd(t, b, uuid.New(), 3)
	b.Stop()
	b.Stop()
	assert.Equal(t, []int{3}, sink.messages())
	ok, _, err := b.add(uuid.New(), testRows(1))
	require.NoError(t, err)
	assert.False(t, ok)
}

func Test_Batcher_Failures_RetriesABlipButNotAFullQueue(t *testing.T) {
	for failure, attempts := range map[error]int{
		broker.ErrIngestFull: 1, broker.ErrIngestUnavailable: publishAttempts, errors.New("other"): publishAttempts,
	} {
		sink := &published{err: failure}
		b := newBatcher(sink.publish, heldMaxBytes, discard())
		b.start()
		mustAdd(t, b, uuid.New(), 3)
		b.Stop()
		assert.Equal(t, attempts, sink.attempts, failure)
		assert.Zero(t, b.heldBytes(), "lost events don't hold memory")
	}
}

func Test_Pressure_AsksOnceASecondAndTakesNoAnswerForFull(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var asked atomic.Int64
	fill, failure := 0.49, error(nil)
	p := &pressure{now: func() time.Time { return now }, fill: func(context.Context) (float64, error) {
		asked.Add(1)
		return fill, failure
	}}
	for range 1000 {
		assert.False(t, p.isHigh())
	}
	assert.EqualValues(t, 1, asked.Load())

	fill = 0.5
	assert.False(t, p.isHigh(), "still the last answer")
	now = now.Add(pressureEvery)
	assert.True(t, p.isHigh())
	fill, failure = 0, errors.New("no answer")
	now = now.Add(pressureEvery)
	assert.True(t, p.isHigh())
	failure = nil
	now = now.Add(pressureEvery)
	assert.False(t, p.isHigh())
}

func Test_Receive_HalfFullLogsQueue_RefusesVisitorsWhileLogsStillGoThrough(t *testing.T) {
	const size = 4 << 20
	client := ingesttest.StartBroker(t, size)
	f := newFixture(t, nil)
	now := time.Now().UTC()
	f.service.pressure = &pressure{fill: logsQueueFill, now: func() time.Time { return now }}
	f.service.batcher = newBatcher(publishRows, heldMaxBytes, discard())
	f.service.batcher.start()

	require.Equal(t, http.StatusNoContent, f.post(validEvent).Code)
	f.service.batcher.Stop()
	assert.EqualValues(t, 1, ingesttest.StreamMessages(t, client, broker.SignalLogs))

	project := uuid.New()
	for {
		fill, err := logsQueueFill(context.Background())
		require.NoError(t, err)
		if fill >= pressureLimit {
			break
		}
		require.NoError(t, publishLogs(client, project))
	}
	now = now.Add(pressureEvery)
	response := f.post(validEvent)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.Equal(t, "5", response.Header().Get("Retry-After"))
	assert.NoError(t, publishLogs(client, project), "logs have the other half")
}

func Test_PublishRows_WithoutAnIngestBuffer_WritesTheRumStream(t *testing.T) {
	require.Nil(t, broker.Default())
	project := uuid.New()
	rows := testRows(2)
	for _, row := range rows {
		row.ProjectID = project
	}
	ids, encoded := encode(t, rows)
	require.NoError(t, publishRows(project, ids, encoded))

	require.NoError(t, logs_core.GetRUMRepository().ForceFlush())
	stats, err := logs_core.GetRUMRepository().GetProjectLogStats(project)
	require.NoError(t, err)
	assert.EqualValues(t, 2, stats.TotalLogs)
	require.NoError(t, logs_core.GetLogCoreRepository().ForceFlush())
	stats, err = logs_core.GetLogCoreRepository().GetProjectLogStats(project)
	require.NoError(t, err)
	assert.Zero(t, stats.TotalLogs, "not among the logs")
}

func publishLogs(client *broker.Client, project uuid.UUID) error {
	row := testRows(1)[0]
	row.ProjectID = project
	filler := make([]byte, 100<<10)
	for i := range filler {
		filler[i] = byte('a' + uuid.New()[0]%26)
	}
	row.Message = string(filler)
	encoded, err := ingest.EncodeItems([]*logs_core.LogItem{row})
	if err != nil {
		return err
	}
	return ingest.PublishEncoded(client, broker.SignalLogs, project, []rowID{rowID(row.ID)}, encoded)
}

func encode(t *testing.T, rows []*logs_core.LogItem) ([]rowID, [][]byte) {
	t.Helper()
	encoded, err := ingest.EncodeItems(rows)
	require.NoError(t, err)
	ids := make([]rowID, len(rows))
	for i, row := range rows {
		ids[i] = rowID(row.ID)
	}
	return ids, encoded
}

func mustAdd(t *testing.T, b *batcher, project uuid.UUID, events int) {
	t.Helper()
	ok, _, err := b.add(project, testRows(events))
	require.NoError(t, err)
	require.True(t, ok)
}

func testRows(count int) []*logs_core.LogItem {
	rows := make([]*logs_core.LogItem, count)
	for i := range rows {
		rows[i] = &logs_core.LogItem{
			ID: uuid.New(), Timestamp: time.Now().UTC(), Level: logs_core.LogLevelInfo, Message: "rum.view",
			Fields: map[string]any{"scope_name": logs_core.RUMScope, "page": "/products/{id}"},
		}
	}
	return rows
}

func (b *batcher) heldBytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held
}

func (b *batcher) openBatches() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.open)
}
