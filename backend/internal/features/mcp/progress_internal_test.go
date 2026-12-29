package mcp_server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	logs_queryjobs "obzly/internal/features/logs/queryjobs"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowJob answers a query job that is done after doneAfter seconds of waiting,
// and adds up what it was asked to wait.
type slowJob struct {
	kind      string
	doneAfter int64
	waited    atomic.Int64
	polls     atomic.Int64
	// failPoll answers that poll with failStatus.
	failPoll   int64
	failStatus int
}

func (j *slowJob) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	wait, _ := strconv.Atoi(r.URL.Query().Get("waitSeconds"))
	if r.Method == http.MethodPost {
		var request logs_queryjobs.StartJobRequestDTO
		_ = json.NewDecoder(r.Body).Decode(&request)
		wait = request.WaitSeconds
	} else if j.polls.Add(1) == j.failPoll {
		w.WriteHeader(j.failStatus)
		_, _ = w.Write([]byte(`{"error":"site unreachable"}`))
		return
	}
	job := logs_queryjobs.JobDTO{ID: "job-1", Kind: j.kind, Status: "running", RetryAfterSeconds: 10, ExpiresAt: inAnHour()}
	if j.waited.Add(int64(wait)) >= j.doneAfter {
		job.Status, job.Rows = "done", 1
		job.Page = &logs_queryjobs.PageDTO{Columns: []string{"message"}, Rows: [][]any{{"slow line"}}}
		job.Result = json.RawMessage(`{"patterns":[{"pattern":"slow line"}]}`)
	}
	_ = json.NewEncoder(w).Encode(job)
}

func withReporter(ctx context.Context) context.Context {
	return context.WithValue(ctx, progressKey{}, progressReporter(func(float64, string) {}))
}

func Test_SlowQuery_WithProgress_IsWaitedForUpTo45Seconds(t *testing.T) {
	for name, test := range map[string]struct {
		progress     bool
		doneAfter    int64
		status       string
		waited, poll int64
	}{
		"done at 30 s, progress":    {true, 30, "done", 32, 7},
		"done at 30 s, no progress": {false, 30, "running", 20, 0},
		"never done, progress":      {true, 1000, "running", 45, 11},
	} {
		t.Run(name, func(t *testing.T) {
			job := &slowJob{kind: "search", doneAfter: test.doneAfter}
			tools := &toolSet{exec: &apiExecutor{engine: job}}
			ctx := context.Background()
			if test.progress {
				ctx = withReporter(ctx)
			}

			out, err := tools.searchLogs(ctx, testUser(), searchLogsArgs{projectArgs: aProject()})

			require.NoError(t, err)
			assert.Equal(t, test.status, out.(map[string]any)["status"])
			assert.Equal(t, test.waited, job.waited.Load())
			assert.Equal(t, test.poll, job.polls.Load())
		})
	}
}

func Test_GetQueryResult_WithProgress_WaitsUpTo45Seconds(t *testing.T) {
	job := &slowJob{kind: "patterns", doneAfter: 40}
	tools := &toolSet{exec: &apiExecutor{engine: job}}
	queryID := encodeQueryID(queryHandle{Project: uuid.NewString(), Job: "job-1", Kind: "patterns", Tool: "log_patterns"})
	args := getQueryResultArgs{queryIDArgs: queryIDArgs{QueryID: queryID}}

	out, err := tools.getQueryResult(withReporter(context.Background()), testUser(), args)
	require.NoError(t, err)
	assert.Contains(t, out.(map[string]any), "result")

	job.waited.Store(0)
	out, err = tools.getQueryResult(context.Background(), testUser(), args)
	require.NoError(t, err)
	assert.Equal(t, "running", out.(map[string]any)["status"])
	assert.EqualValues(t, 20, job.waited.Load())
}

// The time a start waited for a free query place counts, so the whole call
// stays under a client's 60 s.
func Test_AwaitJob_TimeAlreadySpent_CountsTowardsTheLimit(t *testing.T) {
	job := &slowJob{kind: "search", doneAfter: 1000}
	tools := &toolSet{exec: &apiExecutor{engine: job}}

	_, err := tools.awaitJob(withReporter(context.Background()), testUser(), "", uuid.NewString(),
		&logs_queryjobs.JobDTO{ID: "job-1", Status: "running"}, time.Now().Add(-43*time.Second), 4, 0, 0)

	require.NoError(t, err)
	assert.LessOrEqual(t, job.waited.Load(), int64(2))
}

func Test_SlowQuery_APollFailsOnTheSite_AnswersWithTheQueryID(t *testing.T) {
	for _, status := range []int{500, 502, 503, 504} {
		job := &slowJob{kind: "search", doneAfter: 1000, failPoll: 3, failStatus: status}
		tools := &toolSet{exec: &apiExecutor{engine: job}}
		user := testUser()

		out, err := tools.searchLogs(withReporter(context.Background()), user, searchLogsArgs{projectArgs: aProject()})

		require.NoError(t, err, status)
		running := out.(map[string]any)
		assert.Equal(t, "running", running["status"], status)
		assert.EqualValues(t, 3, job.polls.Load(), status)
		job.doneAfter = 0
		out, err = tools.getQueryResult(context.Background(), user,
			getQueryResultArgs{queryIDArgs: queryIDArgs{QueryID: running["queryId"].(string)}})
		require.NoError(t, err, status)
		assert.Equal(t, "done", out.(map[string]any)["status"], status)
	}
}

func Test_SlowQuery_TheJobIsGone_IsAnError(t *testing.T) {
	job := &slowJob{kind: "search", doneAfter: 1000, failPoll: 2, failStatus: http.StatusNotFound}
	tools := &toolSet{exec: &apiExecutor{engine: job}}

	_, err := tools.searchLogs(withReporter(context.Background()), testUser(), searchLogsArgs{projectArgs: aProject()})

	assert.Error(t, err)
}

func Test_SlowQuery_WithProgress_CancelledCall_StopsAtOnce(t *testing.T) {
	polling := make(chan struct{})
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			close(polling)
			<-r.Context().Done()
		}
		_ = json.NewEncoder(w).Encode(logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "running"})
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	ctx, cancel := context.WithCancel(withReporter(context.Background()))
	go func() {
		<-polling
		cancel()
	}()
	started := time.Now()

	_, err := tools.searchLogs(ctx, testUser(), searchLogsArgs{projectArgs: aProject()})

	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(started), 2*time.Second)
}
