package logs_queryjobs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/cache"
	logs_core "obzly/internal/features/logs/core"
	logs_querying "obzly/internal/features/logs/querying"
	logs_testsupport "obzly/internal/features/logs/testsupport"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_dto "obzly/internal/features/users/dto"
	users_enums "obzly/internal/features/users/enums"
	users_middleware "obzly/internal/features/users/middleware"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
	"obzly/internal/util/logger"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "gocloud.dev/blob/memblob"
)

// replica is one api replica's job service and router; replicas of a test
// share Valkey and the object store, as a Site's do.
type replica struct {
	service *QueryJobService
	router  *gin.Engine
}

func TestMain(m *testing.M) {
	logs_testsupport.SetupRepository()
	// Shortened once, before any job runs: jobs outlive their test and still
	// read these. A shorter beat could land on a job's end and undo it.
	heartbeatEvery, minOrphanAfter = time.Second, 0
	os.Exit(m.Run())
}

func Test_SearchJob_PagesEveryKeptLogOnce_NewestFirst(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 250)

	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 250, WaitSeconds: 20, Limit: 100,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)
	assert.Equal(t, 250, job.Rows)
	require.NotNil(t, job.Page)

	seen := map[string]bool{}
	var previous time.Time
	for page := job.Page; ; {
		for _, row := range page.Rows {
			id := row[indexOf(page.Columns, "id")].(string)
			assert.False(t, seen[id], "row %s returned twice", id)
			seen[id] = true
			stamp, err := time.Parse(time.RFC3339Nano, row[indexOf(page.Columns, "timestamp")].(string))
			require.NoError(t, err)
			if !previous.IsZero() {
				assert.False(t, stamp.After(previous), "newest first")
			}
			previous = stamp
		}
		if page.NextOffset == nil {
			break
		}
		page = site.get(t, owner, projectID, job.ID, fmt.Sprintf("offset=%d&limit=100", *page.NextOffset)).Page
	}
	assert.Len(t, seen, 250)
}

func Test_SearchJob_OverMaxRows_ContinuesFromItsCursorWithoutOverlap(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 30)

	first := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 20, WaitSeconds: 20, Limit: 100,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, first.Status, first.Error)
	assert.True(t, first.Truncated)
	require.NotEmpty(t, first.ContinueCursor)

	rest := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 100, WaitSeconds: 20, Limit: 100,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour(), Cursor: first.ContinueCursor},
	})
	require.Equal(t, StatusDone, rest.Status, rest.Error)
	assert.False(t, rest.Truncated)

	ids := map[string]bool{}
	for _, page := range []*PageDTO{first.Page, rest.Page} {
		for _, row := range page.Rows {
			id := row[indexOf(page.Columns, "id")].(string)
			assert.False(t, ids[id], "row %s in both", id)
			ids[id] = true
		}
	}
	assert.Len(t, ids, 30)
}

// Newest logs that couldn't be read in time are no reason to stop paging: the
// job keeps every page and says that some may be missing.
func Test_SearchJob_WhenPendingLogsCouldNotBeRead_KeepsEveryPageAndSaysSo(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, searchPageRows+50)
	repository := logs_core.GetLogCoreRepository()
	logs_core.SetRepository(missingPending{repository})
	t.Cleanup(func() { logs_core.SetRepository(repository) })

	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: searchPageRows + 100, WaitSeconds: 20, Limit: 100,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})

	require.Equal(t, StatusDone, job.Status, job.Error)
	assert.Equal(t, searchPageRows+50, job.Rows)
	assert.True(t, job.Partial)
	assert.False(t, job.Truncated)
}

func Test_SQLJob_ThenSQLOverItsResult_AnswersFromTheKeptRows(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 40)

	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSQL, WaitSeconds: 20, Limit: 10,
		SQL: &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT level, count(*) AS n, max(timestamp) AS newest, [1, 2] AS list, " +
				"{'a': 1} AS record, 1.5::DECIMAL(4,1) AS amount FROM logs GROUP BY level ORDER BY level",
			TimeRange: lastHour(),
		},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)
	require.NotNil(t, job.Page)
	assert.Equal(t, []string{"level", "n", "newest", "list", "record", "amount"}, job.Page.Columns)
	require.Len(t, job.Page.Rows, 2)
	assert.Equal(t, "error", job.Page.Rows[0][0])

	var answer logs_core.SQLQueryResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, site.replicas[0].router,
		jobsPath(projectID)+"/"+job.ID+"/sql", "Bearer "+owner.Token,
		ResultSQLRequestDTO{SQL: "SELECT sum(n) AS total, count(*) AS levels FROM result"}, http.StatusOK, &answer)
	require.Len(t, answer.Rows, 1)
	assert.EqualValues(t, 40, answer.Rows[0][0])
	assert.EqualValues(t, 2, answer.Rows[0][1])
}

func Test_SQLOverResult_FileFunctionsAndSettings_AreRefused(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 5)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 5, WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	for _, statement := range []string{
		"SELECT * FROM read_parquet('/etc/passwd')",
		"SELECT * FROM read_csv('/etc/hosts')",
		"SELECT current_setting('memory_limit')",
		"SELECT * FROM pg_settings",
		"SELECT * FROM information_schema.tables",
		"COPY result TO '/tmp/out.csv'",
		"SELECT 1; SELECT 2",
	} {
		test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
			"Bearer "+owner.Token, ResultSQLRequestDTO{SQL: statement}, http.StatusBadRequest)
	}
}

func Test_Job_OnAnotherReplica_IsServedFromObjectStorage(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 12)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 12, WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	var other JobDTO
	test_utils.MakeGetRequestAndUnmarshal(t, site.replicas[1].router,
		jobsPath(projectID)+"/"+job.ID+"?limit=50", "Bearer "+owner.Token, http.StatusOK, &other)
	require.NotNil(t, other.Page)
	assert.Len(t, other.Page.Rows, 12)
}

func Test_Job_OfAnotherUser_IsNotFound(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 3)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, WaitSeconds: 20, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	admin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)

	test_utils.MakeGetRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID,
		"Bearer "+admin.Token, http.StatusNotFound)
	test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
		"Bearer "+admin.Token, ResultSQLRequestDTO{SQL: "SELECT count(*) FROM result"}, http.StatusNotFound)
	test_utils.MakeDeleteRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID,
		"Bearer "+admin.Token, http.StatusNotFound)
}

func Test_Job_IDThatIsNotAJob_IsNotFound(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, WaitSeconds: 20, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.NoError(t, site.replicas[0].service.store.requestCancel(context.Background(), job.ID, time.Minute))

	test_utils.MakeGetRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+":cancel",
		"Bearer "+owner.Token, http.StatusNotFound)
}

func Test_Job_InAnotherProject_IsForbiddenToAnOutsider(t *testing.T) {
	site := newSite(t)
	_, projectID := site.seededProject(t, 1)
	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)

	test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID), "Bearer "+outsider.Token,
		StartJobRequestDTO{Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		http.StatusForbidden)
}

func Test_CancelDoneJob_DeletesItsRows(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 4)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, WaitSeconds: 20, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	test_utils.MakeDeleteRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID,
		"Bearer "+owner.Token, http.StatusOK)

	after := site.get(t, owner, projectID, job.ID, "limit=10")
	assert.Equal(t, StatusCancelled, after.Status)
	assert.Nil(t, after.Page)
	exists, err := site.store.Exists(context.Background(), objectKey(projectID, job.ID))
	require.NoError(t, err)
	assert.False(t, exists)
}

func Test_RunningJobWithoutHeartbeat_IsReportedFailed(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	now := time.Now().UTC()
	stale := &Job{
		ID: "stale-" + uuid.NewString(), Kind: KindSearch, ProjectID: projectID, UserID: owner.UserID,
		Status: StatusRunning, HeartbeatAt: now.Add(-time.Minute), CreatedAt: now.Add(-2 * time.Minute),
		ExpiresAt: now.Add(time.Hour),
	}
	require.NoError(t, site.replicas[0].service.store.save(context.Background(), stale))

	job := site.get(t, owner, projectID, stale.ID, "")

	assert.Equal(t, StatusFailed, job.Status)
	assert.Contains(t, job.Error, "run it again")
}

// Queued jobs count too: a start past the user's limit is refused, not
// parked as another waiting goroutine.
func Test_JobOverTheUsersLimit_QueuedJobsCount_IsRefused(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	service := site.replicas[0].service
	fillSlots(t, service)

	for range service.limits.perUser {
		job := site.start(t, owner, projectID, StartJobRequestDTO{
			Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
		})
		assert.Equal(t, StatusQueued, job.Status)
	}

	response := test_utils.MakePostRequest(t, site.replicas[1].router, jobsPath(projectID), "Bearer "+owner.Token,
		StartJobRequestDTO{Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		http.StatusTooManyRequests)
	assert.Contains(t, string(response.Body), "queued or running")
	assert.Contains(t, string(response.Body), `"code":"`+logs_core.ErrorTooManyQueryJobs+`"`)
}

func Test_Start_WhileTheServerRestarts_IsRefusedWithItsCode(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	site.replicas[0].service.StopAccepting()

	response := test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID), "Bearer "+owner.Token,
		StartJobRequestDTO{Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		http.StatusServiceUnavailable)

	assert.Contains(t, string(response.Body), `"code":"`+logs_core.ErrorServerRestarting+`"`)
}

func Test_Admit_ParallelStarts_NeverPassTheLimit(t *testing.T) {
	store := &jobStore{cache.GetCache()}
	userID := uuid.New()
	limit := 5
	var admitted atomic.Int64
	var first atomic.Value
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("job-%d", i)
			ok, err := store.admit(context.Background(), userID, id, limit)
			assert.NoError(t, err)
			if ok {
				admitted.Add(1)
				first.CompareAndSwap(nil, id)
			}
		}()
	}
	wg.Wait()

	assert.EqualValues(t, limit, admitted.Load())
	// Any admitted one: which goroutines win is up to the scheduler.
	store.markStopped(context.Background(), userID, first.Load().(string))
	ok, err := store.admit(context.Background(), userID, "job-next", limit)
	require.NoError(t, err)
	assert.True(t, ok, "a stopped job frees its place")
}

func Test_SearchJob_OverItsByteBudget_KeepsWhatFitsAsTruncated(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 250)
	site.replicas[0].service.limits.resultBytes = 4_000

	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 250, WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})

	require.Equal(t, StatusDone, job.Status, job.Error)
	assert.True(t, job.Truncated)
	assert.Positive(t, job.Rows)
	assert.Less(t, job.Rows, 250)
	assert.Empty(t, job.ContinueCursor, "stopped mid-page: no cursor continues it")
	assert.NotNil(t, job.SearchedThrough)
}

func Test_SQLJob_WideValues_StopAtTheJobsByteBudget(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	site.replicas[0].service.limits.resultBytes = 1 << 20

	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSQL, WaitSeconds: 20,
		SQL: &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT repeat('x', 100000) AS wide FROM range(1000)", TimeRange: lastHour(),
		},
	})

	require.Equal(t, StatusDone, job.Status, job.Error)
	assert.True(t, job.Truncated)
	assert.LessOrEqual(t, job.Rows, 10)
}

func Test_Start_WhenTheUsersKeptResultsAreFull_IsRefused(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 3)
	site.replicas[0].service.limits.userBytes = 1
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, WaitSeconds: 20, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	refused := test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID), "Bearer "+owner.Token,
		StartJobRequestDTO{Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		http.StatusTooManyRequests)
	assert.Contains(t, string(refused.Body), `"code":"`+logs_core.ErrorQueryResultQuota+`"`)

	test_utils.MakeDeleteRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID,
		"Bearer "+owner.Token, http.StatusOK)
	stored, err := site.replicas[0].service.store.storedBytes(context.Background(), owner.UserID)
	require.NoError(t, err)
	assert.Zero(t, stored, "a cancelled result no longer counts")
}

func Test_Start_WhenTheReplicasResultDiskIsFull_IsRefused(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	service := site.replicas[0].service
	service.limits.totalBytes = 1_000
	require.NoError(t, os.WriteFile(filepath.Join(service.results.dir, "leftover"), make([]byte, 2_000), 0o600))

	test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID), "Bearer "+owner.Token,
		StartJobRequestDTO{Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		http.StatusServiceUnavailable)
}

// A job that used all its time still saves its rows; the heartbeat goes on
// through the save, so a poll doesn't report the job stale meanwhile.
func Test_Heartbeat_AfterTheRunsContextEnded_KeepsBeating(t *testing.T) {
	site := newSite(t)
	service := site.replicas[0].service
	now := time.Now().UTC()
	job := &Job{
		ID: "beat-" + uuid.NewString(), Kind: KindSearch, ProjectID: uuid.New(), UserID: uuid.New(),
		Status: StatusRunning, Phase: PhaseSaving, HeartbeatAt: now.Add(-time.Minute), CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}
	require.NoError(t, service.store.save(context.Background(), job))
	runCtx, stopRun := context.WithCancel(context.Background())
	stopRun()

	stop := service.heartbeat(stopRun, job, &runState{})
	defer stop()

	require.Error(t, runCtx.Err())
	require.Eventually(t, func() bool {
		saved, err := service.store.load(context.Background(), job.ID)
		return err == nil && time.Since(saved.HeartbeatAt) < time.Second
	}, 10*time.Second, 20*time.Millisecond)
}

func Test_Shutdown_StopsRunningJobsAsInterrupted(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	service := site.replicas[0].service
	fillSlots(t, service)

	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, WaitSeconds: 0, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	service.Shutdown(ctx)

	after := site.get(t, owner, projectID, job.ID, "")
	assert.Equal(t, StatusFailed, after.Status)
	assert.Contains(t, after.Error, "restart")
	test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID), "Bearer "+owner.Token,
		StartJobRequestDTO{Kind: KindSearch, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		http.StatusServiceUnavailable)
}

func Test_ExpireResults_DeletesOldObjectsAndLocalCopies(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, WaitSeconds: 20, Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)
	site.awaitUpload(t, job.ID)
	service := site.replicas[0].service
	service.results.ttl = -time.Minute

	require.NoError(t, service.ExpireResults(context.Background(), true))

	exists, err := site.store.Exists(context.Background(), objectKey(projectID, job.ID))
	require.NoError(t, err)
	assert.False(t, exists)
	_, err = os.Stat(service.results.localPath(projectID, job.ID))
	assert.True(t, os.IsNotExist(err))
}

// A mistake over the kept rows reads as in SQL mode: the kind, the column and
// a hint, never the (here 3,000-character) value.
func Test_SQLOverResult_ValueThatDoesNotConvert_IsNotQuoted(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSQL, WaitSeconds: 20,
		SQL: &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT repeat('secret', 500) AS note FROM logs", TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	for statement, want := range map[string][]string{
		"SELECT CAST(note AS INTEGER) FROM result": {
			"invalid query: Conversion Error: Could not convert a value of column note to INT32", "TRY_CAST"},
		"SELECT nte FROM result":      {"invalid query: Binder Error", `"note"`},
		"SELECT note end FROM result": {"invalid query: Parser Error", "line 1, column 13"},
	} {
		var answer struct {
			Error string `json:"error"`
		}
		test_utils.MakePostRequestAndUnmarshal(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
			"Bearer "+owner.Token, ResultSQLRequestDTO{SQL: statement}, http.StatusBadRequest, &answer)
		for _, part := range want {
			assert.Contains(t, answer.Error, part)
		}
		assert.NotContains(t, answer.Error, "secret")
		assert.NotContains(t, answer.Error, "fields")
		assert.Less(t, len(answer.Error), 500)
	}
}

// The driver's own errors were answered 500 "Query job failed".
func Test_SQLOverResult_WhatTheDriverCannotDo_IsABadRequest(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSQL, WaitSeconds: 20,
		SQL: &logs_core.ExecuteSQLQueryRequestDTO{SQL: "SELECT level, count(*) * 100.0 / 0 AS rate FROM logs GROUP BY 1",
			TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	answer := test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
		"Bearer "+owner.Token, ResultSQLRequestDTO{SQL: "SELECT rate, 'nan'::DOUBLE FROM result LIMIT 1"}, http.StatusOK)
	assert.Contains(t, string(answer.Body), "[null,null]", "JSON has no NaN or infinity")

	for statement, want := range map[string]string{
		"SELECT level FROM result WHERE level = ?": "parameters (?) aren't supported",
		"SELECT 1::UHUGEINT FROM result":           "type UHUGEINT, which can't be returned: cast it to VARCHAR",
	} {
		refused := test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
			"Bearer "+owner.Token, ResultSQLRequestDTO{SQL: statement}, http.StatusBadRequest)
		assert.Contains(t, string(refused.Body), want)
	}
}

func Test_SQLOverResult_ComparingTimestampWithNow_Works(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 2, WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)

	answer := test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
		"Bearer "+owner.Token,
		ResultSQLRequestDTO{SQL: "SELECT count(*) FROM result WHERE timestamp > now() - INTERVAL 1 HOUR"}, http.StatusOK)

	assert.Contains(t, string(answer.Body), "[2]")
}

func Test_SQLOverResult_StatementThatTakesTooLong_IsATimeoutNotAnInvalidQuery(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 2, WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)
	service := site.replicas[0].service
	stored, err := service.store.load(t.Context(), job.ID)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	_, _, err = service.results.query(ctx, stored,
		"SELECT sum(a.range * b.range % 7) FROM range(10000000) a, range(1000000) b, result")

	require.Error(t, err)
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	(&QueryJobController{service}).fail(ginCtx, err)
	assert.Equal(t, http.StatusRequestTimeout, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "took too long")
	assert.NotContains(t, recorder.Body.String(), "invalid query")
}

func Test_SQLJob_UnknownColumn_FailsAsABadRequest(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSQL, WaitSeconds: 20,
		SQL: &logs_core.ExecuteSQLQueryRequestDTO{SQL: "SELECT service_name FROM logs", TimeRange: lastHour()},
	})

	assert.Equal(t, StatusFailed, job.Status)
	assert.Equal(t, http.StatusBadRequest, job.ErrorStatus)
	assert.Contains(t, job.Error, "json_extract_string(fields, '$.name')")
}

func Test_Describe_ScanBudgetRefusal_GivesItsAdviceOnce(t *testing.T) {
	message, status := describe(&query.ScanBudgetError{Planned: 2 << 30, Budget: 1 << 30}, false, false)
	require.Equal(t, http.StatusUnprocessableEntity, status)
	assert.Equal(t, 1, strings.Count(message, "narrow the time range"))

	message, _ = describe(&query.ScanBudgetError{Planned: 2, Budget: 1, Advice: "narrow the time range"}, false, false)
	assert.NotContains(t, message, "filters")
}

// site is two replicas sharing Valkey and an in-memory object store.
type site struct {
	replicas []*replica
	store    *segments.ObjectStore
}

// The lab's wide search and SQL failed at 170 s and 120 s with "ran past its
// 600 s limit": only the job's own deadline may say so.
func Test_Describe_TimeoutBeforeTheJobsDeadline_DoesNotBlameTheJobLimit(t *testing.T) {
	stepTimeout := fmt.Errorf("fragment failed: %w", context.DeadlineExceeded)

	message, status := describe(stepTimeout, false, false)
	require.Equal(t, http.StatusRequestTimeout, status)
	require.NotContains(t, message, " s limit")

	message, status = describe(stepTimeout, false, true)
	require.Equal(t, http.StatusRequestTimeout, status)
	require.Contains(t, message, "ran past its 600 s limit")

	message, status = describe(context.Canceled, true, false)
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Contains(t, message, "server restart")
}

// missingPending answers every search as if the newest rows were unreadable.
type missingPending struct{ logs_core.LogRepository }

func (r missingPending) ExecuteQueryForProjectContext(
	ctx context.Context, projectID uuid.UUID, request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	response, err := r.LogRepository.ExecuteQueryForProjectContext(ctx, projectID, request)
	if response != nil {
		response.Partial = true
	}
	return response, err
}

func newSite(t *testing.T) *site {
	t.Helper()
	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	s := &site{store: store}
	for range 2 {
		jobs := &jobStore{cache.GetCache()}
		service := &QueryJobService{
			store:        jobs,
			results:      &resultStore{dir: t.TempDir(), store: store, ttl: 30 * time.Minute, uploads: jobs},
			queryService: logs_querying.GetLogQueryService(),
			logger:       logger.GetLogger(),
			running:      map[string]context.CancelFunc{},
			finished:     map[string]chan struct{}{},
			slots:        make(chan struct{}, 4),
			replica:      "test-" + uuid.NewString()[:6],
			limits:       defaultLimits(),
			kinds:        defaultKinds(),
		}
		s.replicas = append(s.replicas, &replica{service: service, router: newRouter(service)})
	}
	return s
}

func newRouter(service *QueryJobService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1")
	protected.Use(users_middleware.AuthMiddleware(users_services.GetUserService()))
	projects_controllers.GetProjectController().RegisterRoutes(protected)
	(&QueryJobController{service}).RegisterRoutes(protected)
	return router
}

func (s *site) seededProject(t *testing.T, count int) (*users_dto.SignInResponseDTO, uuid.UUID) {
	t.Helper()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("Jobs "+uuid.NewString()[:8], owner, s.replicas[0].router)
	now := time.Now().UTC()
	items := make([]*logs_core.LogItem, count)
	for i := range items {
		level := logs_core.LogLevelInfo
		if i%2 == 0 {
			level = logs_core.LogLevelError
		}
		items[i] = &logs_core.LogItem{
			ID: uuid.New(), ProjectID: project.ID, Timestamp: now.Add(-time.Duration(i) * time.Second),
			Level: level, Message: fmt.Sprintf("job test line %d", i),
			Fields: map[string]any{"service_name": "checkout"},
		}
	}
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{project.ID: items}))
	require.NoError(t, repository.ForceFlush())
	return owner, project.ID
}

func (s *site) start(
	t *testing.T, user *users_dto.SignInResponseDTO, projectID uuid.UUID, request StartJobRequestDTO,
) *JobDTO {
	t.Helper()
	var job JobDTO
	test_utils.MakePostRequestAndUnmarshal(t, s.replicas[0].router, jobsPath(projectID), "Bearer "+user.Token,
		request, http.StatusOK, &job)
	return &job
}

func (s *site) get(t *testing.T, user *users_dto.SignInResponseDTO, projectID uuid.UUID, id, query string) *JobDTO {
	t.Helper()
	var job JobDTO
	path := jobsPath(projectID) + "/" + id
	if query != "" {
		path += "?" + query
	}
	test_utils.MakeGetRequestAndUnmarshal(t, s.replicas[0].router, path, "Bearer "+user.Token, http.StatusOK, &job)
	return &job
}

// fillSlots takes every slot of the replica, so its jobs wait queued.
func fillSlots(t *testing.T, service *QueryJobService) {
	t.Helper()
	for len(service.slots) < cap(service.slots) {
		service.slots <- struct{}{}
	}
	t.Cleanup(func() {
		for len(service.slots) > 0 {
			<-service.slots
		}
	})
}

func jobsPath(projectID uuid.UUID) string {
	return "/api/v1/logs/query/jobs/" + projectID.String()
}

func lastHour() *logs_core.TimeRangeDTO {
	from := time.Now().UTC().Add(-time.Hour)
	to := time.Now().UTC().Add(time.Minute)
	return &logs_core.TimeRangeDTO{From: &from, To: &to}
}

func indexOf(columns []string, name string) int {
	for i, column := range columns {
		if strings.EqualFold(column, name) {
			return i
		}
	}
	return -1
}
