package mcp_server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_SearchLogs_StillRunning_ReturnsAShortQueryIDWithShortCursors(t *testing.T) {
	var polls []*http.Request
	engine := jsonEngine(t, func(r *http.Request) any {
		if r.Method == http.MethodPost {
			return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "running", ExpiresAt: inAnHour()}
		}
		polls = append(polls, r)
		offset := r.URL.Query().Get("offset")
		return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "done", Rows: 3, Page: &logs_queryjobs.PageDTO{
			Columns: []string{"timestamp", "level", "message", "id"},
			Rows:    [][]any{{"2026-12-01T10:00:00Z", "error", "row at " + offset, "id-" + offset}},
			Offset:  len(polls) - 1,
		}}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	user := &users_models.User{ID: uuid.New()}
	args := searchLogsArgs{projectArgs: projectArgs{Project: uuid.NewString()}, Query: "level:error", MaxRows: 3}

	out, err := tools.searchLogs(context.Background(), user, args)

	require.NoError(t, err)
	queryID := out.(map[string]any)["queryId"].(string)
	assert.Regexp(t, `^q_[A-Za-z0-9]{12}$`, queryID)
	out, err = tools.getQueryResult(context.Background(), user,
		getQueryResultArgs{queryIDArgs: queryIDArgs{QueryID: queryID}, Limit: 1})
	require.NoError(t, err)
	cursor := out.(map[string]any)["nextCursor"].(string)
	assert.Equal(t, queryID+".1", cursor)

	args.Cursor = cursor
	out, err = tools.searchLogs(context.Background(), user, args)
	require.NoError(t, err)
	assert.Equal(t, "1", polls[len(polls)-1].URL.Query().Get("offset"))
	assert.Equal(t, "row at 1", out.(map[string]any)["logs"].([]map[string]any)[0]["message"])

	args.Query = "level:warn"
	_, err = tools.searchLogs(context.Background(), user, args)
	assert.ErrorIs(t, err, errCursorMismatch, "a cursor of another search")
	_, err = tools.getQueryResult(context.Background(), user, getQueryResultArgs{
		queryIDArgs: queryIDArgs{QueryID: queryID}, Cursor: "q_AAAAAAAAAAAA.1"})
	assert.ErrorIs(t, err, errCursorMismatch, "a cursor of another query")
}

func Test_QueryID_OfAnotherUser_IsUnknown(t *testing.T) {
	called := false
	engine := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	owner := uuid.New()
	queryID, _ := issueQueryID(context.Background(), owner,
		queryHandle{Project: uuid.NewString(), Job: "job-" + uuid.NewString()[:8], Kind: "search"}, inAnHour())

	_, err := tools.getQueryResult(context.Background(), &users_models.User{ID: uuid.New()},
		getQueryResultArgs{queryIDArgs: queryIDArgs{QueryID: queryID}})

	assert.ErrorIs(t, err, errQueryIDExpired)
	assert.False(t, called)
}

// A start the Site answered with a job it already had (de-duplicated) gets
// that job's queryId and first window back, not a second id.
func Test_SearchLogs_StartedTwice_ReattachesToTheSameQueryID(t *testing.T) {
	var starts []logs_queryjobs.StartJobRequestDTO
	jobID := "job-" + uuid.NewString()[:8]
	engine := jsonEngine(t, func(r *http.Request) any {
		var request logs_queryjobs.StartJobRequestDTO
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		starts = append(starts, request)
		return logs_queryjobs.JobDTO{ID: jobID, Kind: "search", Status: "running", ExpiresAt: inAnHour(),
			Reused: len(starts) > 1}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	user := &users_models.User{ID: uuid.New()}
	args := searchLogsArgs{projectArgs: projectArgs{Project: uuid.NewString()}, Query: "timeout"}

	first, err := tools.searchLogs(context.Background(), user, args)
	require.NoError(t, err)
	second, err := tools.searchLogs(context.Background(), user, args)
	require.NoError(t, err)

	assert.Equal(t, first.(map[string]any)["queryId"], second.(map[string]any)["queryId"])
	require.Len(t, starts, 2)
	assert.NotEmpty(t, starts[0].DedupKey)
	assert.Equal(t, starts[0].DedupKey, starts[1].DedupKey)
	assert.Equal(t, reuseRelativeSeconds, starts[0].ReuseSeconds, "since 1h ends now")
}

func Test_DedupFor_WindowEndingInThePast_ReusesAFinishedQuery(t *testing.T) {
	_, relative := dedupFor("search_logs", searchLogsArgs{Query: "a"}, windowArgs{Since: "6h"})
	_, open := dedupFor("search_logs", searchLogsArgs{Query: "a"}, windowArgs{From: "2026-11-01"})
	_, fixed := dedupFor("search_logs", searchLogsArgs{Query: "a"},
		windowArgs{From: "2026-11-01", To: "2026-11-02"})
	a, _ := dedupFor("search_logs", searchLogsArgs{Query: "a"}, windowArgs{})
	b, _ := dedupFor("search_logs", searchLogsArgs{Query: "b"}, windowArgs{})

	assert.Equal(t, reuseRelativeSeconds, relative)
	assert.Equal(t, reuseRelativeSeconds, open)
	assert.Equal(t, reuseAbsoluteSeconds, fixed)
	assert.NotEqual(t, a, b)
}

func Test_LogPatterns_StillRunning_FinishesThroughGetQueryResult(t *testing.T) {
	var started logs_queryjobs.StartJobRequestDTO
	engine := jsonEngine(t, func(r *http.Request) any {
		if r.Method == http.MethodPost {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&started))
			return logs_queryjobs.JobDTO{ID: "job-p", Kind: started.Kind, Status: "running", Phase: "running",
				RetryAfterSeconds: 5, ExpiresAt: inAnHour()}
		}
		return logs_queryjobs.JobDTO{ID: "job-p", Kind: "patterns", Status: "done",
			Result: json.RawMessage(`{"patterns":[{"hash":"abc","pattern":"user <*> logged in","count":42}]}`)}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	user := &users_models.User{ID: uuid.New()}

	out, err := tools.logPatterns(context.Background(), user,
		patternsArgs{projectArgs: projectArgs{Project: uuid.NewString()}, Query: "level:error", Limit: 5})

	require.NoError(t, err)
	running := out.(map[string]any)
	assert.Equal(t, "running", running["status"])
	assert.Equal(t, logs_queryjobs.KindPatterns, started.Kind)
	assert.Contains(t, string(started.Request), `"limit":5`)
	queryID := running["queryId"].(string)
	out, err = tools.getQueryResult(context.Background(), user,
		getQueryResultArgs{queryIDArgs: queryIDArgs{QueryID: queryID}})
	require.NoError(t, err)
	done := out.(map[string]any)
	assert.Contains(t, done, "window")
	encoded, _ := json.Marshal(done["result"])
	assert.Contains(t, string(encoded), `"count":42`)
}

func Test_LogPatterns_OnASiteWithoutJobs_CallsItsRoute(t *testing.T) {
	var paths []string
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/jobs/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"patterns":[{"hash":"abc","count":7}]}`))
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	projectID := uuid.NewString()

	out, err := tools.logPatterns(context.Background(), &users_models.User{ID: uuid.New()},
		patternsArgs{projectArgs: projectArgs{Project: projectID}})

	require.NoError(t, err)
	assert.Equal(t, []string{"/api/v1/logs/query/jobs/" + projectID, "/api/v1/logs/query/patterns/" + projectID},
		paths)
	encoded, _ := json.Marshal(out)
	assert.Contains(t, string(encoded), `"count":7`)
}

func Test_QueryMetrics_DoneWithinTheWait_RendersSeriesAsBefore(t *testing.T) {
	engine := jsonEngine(t, func(r *http.Request) any {
		return logs_queryjobs.JobDTO{ID: "job-m", Kind: "promql", Status: "done", Result: json.RawMessage(
			`{"resultType":"matrix","stepSeconds":60,"series":[{"labels":{"pod":"a"},` +
				`"points":[{"timestamp":"2026-09-24T06:00:00Z","value":2}]}],"truncated":true}`)}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}

	out, err := tools.queryMetrics(context.Background(), &users_models.User{ID: uuid.New()},
		promQLArgs{projectArgs: projectArgs{Project: uuid.NewString()}, PromQL: "up", MaxSeries: 3})

	require.NoError(t, err)
	result := out.(map[string]any)
	assert.Equal(t, true, result["moreSeries"])
	assert.Contains(t, result["note"], "More than 3 series")
	encoded, _ := json.Marshal(result["series"])
	assert.JSONEq(t, `[{"labels":{"pod":"a"},"points":[[1790229600,2]]}]`, string(encoded))
}

// With a progressToken the 20 s wait is split into short polls, each
// followed by a progress notification.
func Test_StartJob_WithProgress_PollsInStepsAndReportsEach(t *testing.T) {
	var waits []string
	var mu sync.Mutex
	engine := jsonEngine(t, func(r *http.Request) any {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			var request logs_queryjobs.StartJobRequestDTO
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			waits = append(waits, "start "+jsonNumber(request.WaitSeconds))
			return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "running", Rows: 10}
		}
		waits = append(waits, "poll "+r.URL.Query().Get("waitSeconds"))
		status := "running"
		if len(waits) == 3 {
			status = "done"
		}
		return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: status, Rows: 20 * len(waits)}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}
	var messages []string
	ctx := context.WithValue(context.Background(), progressKey{}, progressReporter(func(_ float64, message string) {
		messages = append(messages, message)
	}))

	job, err := tools.startJob(ctx, &users_models.User{ID: uuid.New()}, "", uuid.NewString(),
		logs_queryjobs.StartJobRequestDTO{Kind: "search"})

	require.NoError(t, err)
	assert.Equal(t, "done", job.Status)
	assert.Equal(t, []string{"start 4", "poll 4", "poll 4"}, waits)
	assert.Equal(t, []string{"running, 10 rows found", "running, 40 rows found"}, messages)
}

func inAnHour() time.Time {
	return time.Now().UTC().Add(time.Hour)
}

func jsonNumber(n int) string {
	encoded, _ := json.Marshal(n)
	return string(encoded)
}
