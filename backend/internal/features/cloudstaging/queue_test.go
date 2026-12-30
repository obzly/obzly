package cloudstaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"obzly/internal/storage"
	"obzly/internal/synthetics/report"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func Test_Cut_NeverSplitsACharacter(t *testing.T) {
	assert.Equal(t, "short", Cut("short", 10))
	for limit := range 12 {
		cut := Cut("aéé漢字é", limit)
		assert.True(t, utf8.ValidString(cut), "limit %d gives %q", limit, cut)
		assert.LessOrEqual(t, len(cut), limit)
	}
}

func Test_WithoutNUL_DropsOnlyTheEscape(t *testing.T) {
	assert.Equal(t, `{"a":"xy"}`, string(withoutNUL([]byte(`{"a":"x\u0000y"}`))))
	// An escaped backslash followed by the text u0000 is not a NUL.
	assert.Equal(t, `{"a":"\\u0000"}`, string(withoutNUL([]byte(`{"a":"\\u0000"}`))))
}

func Test_Queue_WhenApplyingIsSlow_AnswersApplying_AndFinishesWithoutTheRequest(t *testing.T) {
	projectID, connectionID := newProject(t), uuid.New()
	release := make(chan struct{})
	queue := newTestQueue(func(_ *gorm.DB, batch Batch) error {
		<-release
		return nil
	})
	queue.answerWithin = 20 * time.Millisecond
	first, last := testChunk(connectionID, 1, 2), testChunk(connectionID, 2, 2)
	last.BatchID = first.BatchID
	result, err := queue.Receive(context.Background(), projectID, first)
	require.NoError(t, err)
	require.Equal(t, Result{}, result)

	ctx, cancel := context.WithCancel(context.Background())
	result, err = queue.Receive(ctx, projectID, last)
	require.NoError(t, err)
	assert.Equal(t, Result{Applying: true}, result)
	cancel()
	close(release)

	// The probe sends its last chunk again until the batch is stored.
	require.Eventually(t, func() bool {
		result, err := queue.Receive(context.Background(), projectID, last)
		return err == nil && result == Result{Applied: true}
	}, 10*time.Second, 20*time.Millisecond)
	assert.Zero(t, stagedChunks(t, projectID), "a chunk sent again leaves nothing behind")
}

func Test_Queue_AppliesOldestFirst_AndABatchThatCantBeStoredDoesntHoldBackTheNext(t *testing.T) {
	projectID, connectionID := newProject(t), uuid.New()
	var mu sync.Mutex
	var order []string
	queue := newTestQueue(func(_ *gorm.DB, batch Batch) error {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, batch.ID)
		if strings.HasPrefix(batch.ID, "bad-") {
			panic("not a batch")
		}
		return nil
	})
	bad, waiting := testChunk(connectionID, 1, 1), testChunk(connectionID, 1, 1)
	bad.BatchID = "bad-" + uuid.NewString()
	stageDirectly(t, projectID, bad, 3*time.Minute)
	stageDirectly(t, projectID, waiting, 2*time.Minute)
	newest := testChunk(connectionID, 1, 1)

	result, err := queue.Receive(context.Background(), projectID, newest)

	require.NoError(t, err)
	assert.True(t, result.Applied)
	assert.Equal(t, []string{bad.BatchID, waiting.BatchID, newest.BatchID}, order)
	assert.Zero(t, stagedChunks(t, projectID))
}

func Test_Queue_WhenWhatFollowsABatchPanics_TheBatchStaysStored(t *testing.T) {
	projectID := newProject(t)
	queue := newTestQueue(nil)
	followed := false
	queue.Apply = func(*gorm.DB, Batch) (func(context.Context), error) {
		return func(context.Context) {
			followed = true
			panic("no values")
		}, nil
	}

	result, err := queue.Receive(context.Background(), projectID, testChunk(uuid.New(), 1, 1))

	require.NoError(t, err)
	assert.True(t, result.Applied)
	assert.True(t, followed)
	assert.Zero(t, stagedChunks(t, projectID))
}

func Test_Queue_WhenStoringFailsForNow_KeepsTheBatchForTheNextTry(t *testing.T) {
	projectID, chunk := newProject(t), testChunk(uuid.New(), 1, 1)
	fail := true
	queue := newTestQueue(func(*gorm.DB, Batch) error {
		if fail {
			return errors.New("the database went away")
		}
		return nil
	})

	_, err := queue.Receive(context.Background(), projectID, chunk)
	require.Error(t, err)
	assert.EqualValues(t, 1, stagedChunks(t, projectID))

	fail = false
	result, err := queue.Receive(context.Background(), projectID, chunk)
	require.NoError(t, err)
	assert.True(t, result.Applied)
}

func Test_Queue_Sweep_AppliesWhatALostPodLeft_AndDropsBatchesThatNeverComplete(t *testing.T) {
	projectID, connectionID := newProject(t), uuid.New()
	var applied []string
	queue := newTestQueue(func(_ *gorm.DB, batch Batch) error {
		if batch.ProjectID == projectID {
			applied = append(applied, batch.ID)
		}
		return nil
	})
	left, fresh, stale := testChunk(connectionID, 1, 1), testChunk(connectionID, 1, 2), testChunk(connectionID, 1, 2)
	stageDirectly(t, projectID, left, 2*time.Minute)
	stageDirectly(t, projectID, fresh, 10*time.Minute)
	stageDirectly(t, projectID, stale, 2*time.Hour)

	require.NoError(t, queue.Sweep(context.Background(), time.Now().UTC()))

	assert.Equal(t, []string{left.BatchID}, applied)
	assert.EqualValues(t, 1, stagedChunks(t, projectID), "only the batch still being sent stays")
}

func Test_Queue_AConnectionWithManyBatches_LetsAnotherProjectInBetween(t *testing.T) {
	busyProject, busy, other := newProject(t), uuid.New(), newProject(t)
	started, release := make(chan struct{}, 10), make(chan struct{})
	var mu sync.Mutex
	var order []uuid.UUID
	queue := newTestQueue(func(_ *gorm.DB, batch Batch) error {
		mu.Lock()
		order = append(order, batch.ProjectID)
		mu.Unlock()
		started <- struct{}{}
		<-release
		return nil
	})
	queue.answerWithin = time.Millisecond
	stageDirectly(t, busyProject, testChunk(busy, 1, 1), 3*time.Minute)
	stageDirectly(t, busyProject, testChunk(busy, 1, 1), 2*time.Minute)
	_, err := queue.Receive(context.Background(), busyProject, testChunk(busy, 1, 1))
	require.NoError(t, err)
	<-started

	_, err = queue.Receive(context.Background(), other, testChunk(uuid.New(), 1, 1))
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond) // so that it waits for its turn
	close(release)

	require.Eventually(t, func() bool { return stagedChunks(t, busyProject)+stagedChunks(t, other) == 0 },
		10*time.Second, 20*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []uuid.UUID{busyProject, other, busyProject, busyProject}, order)
}

func Test_Queue_CapsTheUncompressedSize(t *testing.T) {
	projectID, connectionID := newProject(t), uuid.New()
	queue := newTestQueue(func(*gorm.DB, Batch) error { return nil })
	queue.MaxBytes = 1 << 20
	// 600 KB of repeated text: a few KB once Postgres has compressed it.
	first, second := testChunk(connectionID, 1, 3), testChunk(connectionID, 1, 1)
	for _, chunk := range []*Chunk{&first, &second} {
		chunk.Payload = fmt.Appendf(nil, `{"connectionId":%q,"text":%q}`, connectionID, strings.Repeat("a", 600<<10))
	}

	_, err := queue.Receive(context.Background(), projectID, first)
	require.NoError(t, err)
	_, err = queue.Receive(context.Background(), projectID, second)
	require.ErrorIs(t, err, ErrStagingFull)
	_, err = queue.Receive(context.Background(), projectID, first)
	require.NoError(t, err, "a chunk that is already here needs no room")

	// Many tiny findings take more memory than their JSON.
	tiny := testChunk(connectionID, 1, 1)
	tiny.Items = 5000
	_, err = queue.Receive(context.Background(), projectID, tiny)
	require.ErrorIs(t, err, ErrTooLarge)
}

func Test_Queue_ABatchThatIsTooLargeOnItsOwn_IsRefusedForGood_AndLeavesRoomForOthers(t *testing.T) {
	projectID, connectionID := newProject(t), uuid.New()
	queue := newTestQueue(func(*gorm.DB, Batch) error { return nil })
	queue.MaxBytes = 1 << 20
	first, second := testChunk(connectionID, 1, 3), testChunk(connectionID, 2, 3)
	second.BatchID = first.BatchID
	other := testChunk(uuid.New(), 1, 1)
	for _, chunk := range []*Chunk{&first, &second, &other} {
		chunk.Payload = fmt.Appendf(nil, `{"connectionId":%q,"text":%q}`, connectionID, strings.Repeat("a", 600<<10))
	}

	_, err := queue.Receive(context.Background(), projectID, first)
	require.NoError(t, err)
	_, err = queue.Receive(context.Background(), projectID, second)
	require.ErrorIs(t, err, ErrTooLarge)
	assert.ErrorContains(t, err, "up to 1 MiB")
	assert.Zero(t, stagedChunks(t, projectID))
	result, err := queue.Receive(context.Background(), projectID, other)
	require.NoError(t, err)
	assert.True(t, result.Applied, "another connection's batch doesn't wait for it to become stale")

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	Refuse(ctx, 0, fmt.Errorf("%w (up to 1 MiB)", ErrTooLarge))
	reason, never := report.TooLarge(&report.StatusError{Status: recorder.Code, Body: recorder.Body.String()})
	assert.True(t, never)
	assert.Contains(t, reason, "larger than this Site stores")
	_, never = report.TooLarge(&report.StatusError{Status: http.StatusRequestEntityTooLarge, Body: "<html>nginx"})
	assert.False(t, never, "a proxy's limit is on one request, not on the batch")
}

func newTestQueue(apply func(*gorm.DB, Batch) error) *Queue {
	return NewQueue(&Queue{
		Table: CostTable, MaxBytes: CostMaxBytes, Log: slog.Default(),
		Locks: func(_, connectionID uuid.UUID) []string { return []string{"test:" + connectionID.String()} },
		Apply: func(tx *gorm.DB, batch Batch) (func(context.Context), error) { return nil, apply(tx, batch) },
	})
}

func testChunk(connectionID uuid.UUID, seq, total int) Chunk {
	return Chunk{BatchID: uuid.NewString(), Seq: seq, Total: total, ConnectionID: connectionID,
		Payload: fmt.Appendf(nil, `{"connectionId":%q}`, connectionID)}
}

// stageDirectly leaves a chunk as v1.3.10 does, without the size and connection columns.
func stageDirectly(t *testing.T, projectID uuid.UUID, chunk Chunk, age time.Duration) {
	t.Helper()
	require.NoError(t, storage.GetDb().Exec(`INSERT INTO cloud_cost_batches (batch_id, seq, project_id, total, payload,
		received_at) VALUES (?, ?, ?, ?, ?, ?)`, chunk.BatchID, chunk.Seq, projectID, chunk.Total,
		string(chunk.Payload), time.Now().UTC().Add(-age)).Error)
}

func stagedChunks(t *testing.T, projectID uuid.UUID) int64 {
	t.Helper()
	var count int64
	require.NoError(t, storage.GetDb().Raw(`SELECT count(*) FROM cloud_cost_batches WHERE project_id = ?`, projectID).
		Scan(&count).Error)
	return count
}

func newProject(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	require.NoError(t, storage.GetDb().Exec(`INSERT INTO projects (id, name) VALUES (?, ?)`, id,
		"Cloud staging "+id.String()[:8]).Error)
	t.Cleanup(func() { storage.GetDb().Exec(`DELETE FROM projects WHERE id = ?`, id) })
	return id
}
