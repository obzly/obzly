package logs_queryjobs

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"
	users_services "obzly/internal/features/users/services"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every write and page read opened a DuckDB handle whose spill directory
// was never removed: one leaked directory per MCP call.
func Test_Jobs_RemoveTheirDuckDBSpillDirectories(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 30)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 30, WaitSeconds: 20, Limit: 10,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)
	site.awaitUpload(t, job.ID)
	site.replicas[0].service.results.dropHot(job.ID)

	site.get(t, owner, projectID, job.ID, "offset=10&limit=10")
	var other JobDTO
	test_utils.MakeGetRequestAndUnmarshal(t, site.replicas[1].router, jobsPath(projectID)+"/"+job.ID+"?limit=5",
		"Bearer "+owner.Token, http.StatusOK, &other)
	require.NotNil(t, other.Page)
	test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
		"Bearer "+owner.Token, ResultSQLRequestDTO{SQL: "SELECT count(*) FROM result"}, http.StatusOK)

	for _, replica := range site.replicas {
		entries, err := os.ReadDir(filepath.Join(replica.service.results.dir, "spill"))
		if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		assert.Empty(t, entries, "spill directories left behind")
	}
}

// The answer that waited for a job reads its first page from memory, not
// back from the files it was just saved to.
func Test_FirstPage_OfAJobThatJustFinished_IsServedFromMemory(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 20)
	job := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSearch, MaxRows: 20, WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, job.Status, job.Error)
	site.awaitUpload(t, job.ID)
	require.NoError(t, os.Remove(site.replicas[0].service.results.localPath(projectID, job.ID)))
	require.NoError(t, site.store.Delete(context.Background(), objectKey(projectID, job.ID)))

	page := site.get(t, owner, projectID, job.ID, "limit=15").Page

	require.NotNil(t, page)
	assert.Len(t, page.Rows, 15)
	require.NotNil(t, page.NextOffset)
	assert.Equal(t, 15, *page.NextOffset)
}

// A page from memory must be the page the Parquet file gives, type by type.
func Test_HotPage_IsThePageReadFromTheStoredResult(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 5)
	service := site.replicas[0].service

	for name, request := range map[string]StartJobRequestDTO{
		"search": {Kind: KindSearch, MaxRows: 5, WaitSeconds: 20,
			Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}},
		"sql": {Kind: KindSQL, WaitSeconds: 20, SQL: &logs_core.ExecuteSQLQueryRequestDTO{
			SQL: "SELECT 1::TINYINT AS t, 300::SMALLINT AS s, 70000 AS i, 9007199254740993::BIGINT AS b, " +
				"18446744073709551615::UBIGINT AS ub, 1.1::FLOAT AS f, 0.1::DOUBLE AS d, 1e21::DOUBLE AS big, " +
				"1.50::DECIMAL(10,2) AS dec2, -0.05::DECIMAL(4,2) AS dec_neg, 'h\u00e9llo \"q\"' AS v, true AS flag, " +
				"'6f1c6d0c-0d0c-4c4a-9d8e-123456789abc'::UUID AS u, " +
				"TIMESTAMP '2026-12-21 10:00:00.123456' AS ts, TIMESTAMPTZ '2026-12-21 10:00:00.5+02' AS tstz, " +
				"'2026-12-21 10:00:00.123456789'::TIMESTAMP_NS AS tsns, " +
				"'2026-12-21 10:00:00.123'::TIMESTAMP_MS AS tsms, '2026-12-21 10:00:01'::TIMESTAMP_S AS tss, " +
				"[1, 2, 9007199254740993] AS list, {'a': 1.5, 'b': [true, NULL]} AS rec, INTERVAL 3 DAY AS iv, " +
				"NULL::VARCHAR AS nothing, '{\"x\": 12345678901234567890, \"y\": [0.5]}'::JSON AS js, " +
				"range AS n, repeat('x', 100000) AS wide, level, count(*) OVER () AS total " +
				"FROM range(4), (SELECT level FROM logs LIMIT 1)",
			TimeRange: lastHour(),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			done := site.start(t, owner, projectID, request)
			require.Equal(t, StatusDone, done.Status, done.Error)
			job, err := service.store.load(context.Background(), done.ID)
			require.NoError(t, err)

			hot, ok := service.results.hotPage(job, 1, 3)
			require.True(t, ok, "served from memory")
			service.results.dropHot(job.ID)
			stored, err := service.results.page(context.Background(), job, 1, 3)
			require.NoError(t, err)

			hotJSON, err := json.Marshal(hot)
			require.NoError(t, err)
			storedJSON, err := json.Marshal(stored)
			require.NoError(t, err)
			assert.JSONEq(t, string(storedJSON), string(hotJSON))
		})
	}
}

// DATE and TIME have no exact in-memory form: those pages come from Parquet.
func Test_HotPage_WithADateColumn_ReadsTheStoredResult(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	service := site.replicas[0].service
	done := site.start(t, owner, projectID, StartJobRequestDTO{
		Kind: KindSQL, WaitSeconds: 20, Limit: 5,
		SQL: &logs_core.ExecuteSQLQueryRequestDTO{SQL: "SELECT DATE '2026-12-21' AS day", TimeRange: lastHour()},
	})
	require.Equal(t, StatusDone, done.Status, done.Error)
	job, err := service.store.load(context.Background(), done.ID)
	require.NoError(t, err)

	_, ok := service.results.hotPage(job, 0, 5)

	assert.False(t, ok)
	require.NotNil(t, done.Page)
	assert.Len(t, done.Page.Rows, 1)
}

// A replica that didn't run the job waits for its upload, which now runs
// after the job is done.
func Test_Get_OnAnotherReplicaDuringTheUpload_WaitsForIt(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	job := site.doneJobWithoutUpload(t, owner.UserID, projectID, 7)

	go func() {
		time.Sleep(300 * time.Millisecond)
		runner := site.replicas[0].service
		assert.NoError(t, runner.results.upload(context.Background(), runner.results.localPath(projectID, job.ID),
			objectKey(projectID, job.ID)))
		assert.NoError(t, runner.store.setUploadState(context.Background(), job.ID, uploadDone, time.Hour))
	}()

	var other JobDTO
	test_utils.MakeGetRequestAndUnmarshal(t, site.replicas[1].router, jobsPath(projectID)+"/"+job.ID+"?limit=50",
		"Bearer "+owner.Token, http.StatusOK, &other)
	require.NotNil(t, other.Page)
	assert.Len(t, other.Page.Rows, 7)
}

func Test_Get_OnAnotherReplica_WhenTheUploadFailedOrIsLate_SaysSo(t *testing.T) {
	previous := uploadWait
	uploadWait = 200 * time.Millisecond
	defer func() { uploadWait = previous }()
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)
	late := site.doneJobWithoutUpload(t, owner.UserID, projectID, 2)
	failed := site.doneJobWithoutUpload(t, owner.UserID, projectID, 2)
	require.NoError(t, site.replicas[0].service.store.setUploadState(context.Background(), failed.ID,
		uploadFailed, time.Hour))

	test_utils.MakeGetRequest(t, site.replicas[1].router, jobsPath(projectID)+"/"+late.ID+"?limit=5",
		"Bearer "+owner.Token, http.StatusServiceUnavailable)
	test_utils.MakeGetRequest(t, site.replicas[1].router, jobsPath(projectID)+"/"+failed.ID+"?limit=5",
		"Bearer "+owner.Token, http.StatusGone)
	// The replica that ran them still serves both.
	assert.Len(t, site.get(t, owner, projectID, late.ID, "limit=5").Page.Rows, 2)
}

// A wait for a job running on this replica ended at the next 500 ms poll of
// Valkey; it now ends when the job does.
func Test_Answer_ForAJobRunningHere_ReturnsWhenItEnds(t *testing.T) {
	site := newSite(t)
	service := site.replicas[0].service
	owner, projectID := site.seededProject(t, 1)
	now := time.Now().UTC()
	job := &Job{
		ID: "local-" + uuid.NewString(), Kind: KindSearch, ProjectID: projectID, UserID: owner.UserID,
		Status: StatusRunning, HeartbeatAt: now, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	require.NoError(t, service.store.save(context.Background(), job))
	finished := make(chan struct{})
	service.mu.Lock()
	service.finished[job.ID] = finished
	service.mu.Unlock()
	go func() {
		time.Sleep(50 * time.Millisecond)
		done := *job
		done.Status = StatusDone
		assert.NoError(t, service.store.save(context.Background(), &done))
		close(finished)
	}()
	user := site.user(t, owner.UserID)

	started := time.Now()
	answer, err := service.answer(context.Background(), job.ID, user, 20, 0, 0)

	require.NoError(t, err)
	assert.Equal(t, StatusDone, answer.Status)
	assert.Less(t, time.Since(started), 400*time.Millisecond)
}

// doneJobWithoutUpload saves rows done on replica 0 whose upload hasn't
// happened, as a job's while uploadLater runs.
func (s *site) doneJobWithoutUpload(t *testing.T, userID, projectID uuid.UUID, rows int) *Job {
	t.Helper()
	runner := s.replicas[0].service
	id := "upload-" + uuid.NewString()
	writer, err := runner.results.newWriter(projectID, id, []string{"n"}, []string{"BIGINT"}, 0)
	require.NoError(t, err)
	for i := range rows {
		require.NoError(t, writer.add([]any{i}))
	}
	require.NoError(t, runner.results.finish(context.Background(), writer, projectID, id))
	now := time.Now().UTC()
	job := &Job{
		ID: id, Kind: KindSQL, ProjectID: projectID, UserID: userID, Status: StatusDone, Rows: rows,
		Columns: []string{"n"}, ColumnTypes: []string{"BIGINT"}, HeartbeatAt: now, CreatedAt: now,
		FinishedAt: &now, ExpiresAt: now.Add(time.Hour), ResultKey: objectKey(projectID, id), AsyncUpload: true,
	}
	require.NoError(t, runner.store.save(context.Background(), job))
	return job
}

// awaitUpload waits for replica 0's background upload of the job's result.
func (s *site) awaitUpload(t *testing.T, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		state, err := s.replicas[0].service.store.uploadState(context.Background(), id)
		return err == nil && state == uploadDone
	}, 10*time.Second, 20*time.Millisecond)
}

func (s *site) user(t *testing.T, id uuid.UUID) *users_models.User {
	t.Helper()
	user, err := users_services.GetUserService().GetUserByID(id)
	require.NoError(t, err)
	return user
}
