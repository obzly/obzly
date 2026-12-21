package logs_queryjobs

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"obzly/internal/cache"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/util/querylimit"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_DocumentJob_KeepsTheInsightsAnswerForEveryReplica(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 20)
	request, err := json.Marshal(logs_core.PatternsRequestDTO{TimeRange: lastHour(), Limit: 5})
	require.NoError(t, err)

	job := site.start(t, owner, projectID, StartJobRequestDTO{Kind: KindPatterns, Request: request, WaitSeconds: 20})

	require.Equal(t, StatusDone, job.Status, job.Error)
	var patterns logs_core.PatternsResponseDTO
	require.NoError(t, json.Unmarshal(job.Result, &patterns))
	require.NotEmpty(t, patterns.Patterns)
	var other JobDTO
	test_utils.MakeGetRequestAndUnmarshal(t, site.replicas[1].router, jobsPath(projectID)+"/"+job.ID,
		"Bearer "+owner.Token, http.StatusOK, &other)
	assert.JSONEq(t, string(job.Result), string(other.Result))
	test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+job.ID+"/sql",
		"Bearer "+owner.Token, ResultSQLRequestDTO{SQL: "SELECT 1"}, http.StatusBadRequest)
}

// A job's insight call takes none of the user's 3 log query slots: the job
// was admitted by its own per-user limit.
func Test_DocumentJob_WhenTheUsersQuerySlotsAreTaken_StillRuns(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 5)
	key := querylimit.UserKey("logs", owner.UserID)
	client := cache.GetCache()
	held := float64(time.Now().UTC().Add(time.Hour).UnixMilli())
	require.NoError(t, client.Do(context.Background(), client.B().Zadd().Key(key).ScoreMember().
		ScoreMember(held, "a").ScoreMember(held, "b").ScoreMember(held, "c").Build()).Error())
	t.Cleanup(func() { client.Do(context.Background(), client.B().Del().Key(key).Build()) })
	request, err := json.Marshal(logs_core.VolumeRequestDTO{Days: 1})
	require.NoError(t, err)

	job := site.start(t, owner, projectID, StartJobRequestDTO{Kind: KindVolume, Request: request, WaitSeconds: 20})

	require.Equal(t, StatusDone, job.Status, job.Error)
	assert.NotEmpty(t, job.Result)
}

func Test_StartJob_UnknownKindOrBadRequest_IsBadRequest(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 1)

	for _, request := range []StartJobRequestDTO{
		{Kind: "drop_tables", Request: json.RawMessage(`{}`)},
		{Kind: KindPatterns},
		{Kind: KindPatterns, Request: json.RawMessage(`{"limit":"many"}`)},
	} {
		test_utils.MakePostRequest(t, site.replicas[0].router, jobsPath(projectID), "Bearer "+owner.Token,
			request, http.StatusBadRequest)
	}
}

func Test_Start_SameRequestWhileQueued_ReturnsTheSameJobOnAnyReplica(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	fillSlots(t, site.replicas[0].service)
	request := StartJobRequestDTO{
		Kind: KindSearch, DedupKey: "search_logs:level=error:1h", Search: &logs_core.LogQueryRequestDTO{
			TimeRange: lastHour(),
		},
	}

	first := site.start(t, owner, projectID, request)
	var again JobDTO
	test_utils.MakePostRequestAndUnmarshal(t, site.replicas[1].router, jobsPath(projectID), "Bearer "+owner.Token,
		request, http.StatusOK, &again)
	request.DedupKey = "search_logs:level=warn:1h"
	other := site.start(t, owner, projectID, request)

	assert.Equal(t, StatusQueued, first.Status)
	assert.False(t, first.Reused)
	assert.Equal(t, first.ID, again.ID)
	assert.True(t, again.Reused)
	assert.NotEqual(t, first.ID, other.ID)
}

func Test_Start_SameRequestAfterItFinished_IsReusedOnlyWithinReuseSeconds(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 3)
	request := StartJobRequestDTO{
		Kind: KindSearch, DedupKey: "fixed-window", WaitSeconds: 20,
		Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	}
	first := site.start(t, owner, projectID, request)
	require.Equal(t, StatusDone, first.Status, first.Error)

	fresh := site.start(t, owner, projectID, request)
	request.ReuseSeconds = 600
	kept := site.start(t, owner, projectID, request)

	assert.NotEqual(t, first.ID, fresh.ID, "reuseSeconds 0 never reuses a finished job")
	assert.Equal(t, fresh.ID, kept.ID)
	assert.True(t, kept.Reused)
}

func Test_Start_SameRequestAfterACancel_StartsAgain(t *testing.T) {
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	fillSlots(t, site.replicas[0].service)
	request := StartJobRequestDTO{
		Kind: KindSearch, DedupKey: "cancelled", Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()},
	}
	first := site.start(t, owner, projectID, request)
	test_utils.MakeDeleteRequest(t, site.replicas[0].router, jobsPath(projectID)+"/"+first.ID,
		"Bearer "+owner.Token, http.StatusOK)

	again := site.start(t, owner, projectID, request)

	assert.NotEqual(t, first.ID, again.ID)
	assert.False(t, again.Reused)
}

// A start whose caller left during the first wait never handed out the job's
// id: unless someone reads it, it is stopped instead of running to its limit.
func Test_Job_NobodyReadAfterItsStart_IsStoppedAsAnOrphan(t *testing.T) {
	previousBeat, previousFloor := heartbeatEvery, minOrphanAfter
	heartbeatEvery, minOrphanAfter = 50*time.Millisecond, 0
	t.Cleanup(func() { heartbeatEvery, minOrphanAfter = previousBeat, previousFloor })
	site := newSite(t)
	owner, projectID := site.seededProject(t, 2)
	service := site.replicas[0].service
	service.limits.orphanAfter = 300 * time.Millisecond
	fillSlots(t, service)
	newRequest := func(key string) StartJobRequestDTO {
		return StartJobRequestDTO{Kind: KindSearch, DedupKey: key,
			Search: &logs_core.LogQueryRequestDTO{TimeRange: lastHour()}}
	}
	read := site.start(t, owner, projectID, newRequest("read"))
	orphan := site.start(t, owner, projectID, newRequest("orphan"))
	// As if the start's caller had gone before the answer was written.
	client := cache.GetCache()
	require.NoError(t, client.Do(context.Background(),
		client.B().Del().Key(jobKeyPrefix+orphan.ID+seenKeySuffix).Build()).Error())

	// Read from the store: a poll would count as reading it.
	require.Eventually(t, func() bool {
		job, err := service.store.load(context.Background(), orphan.ID)
		return err == nil && job.Status == StatusFailed
	}, 5*time.Second, 100*time.Millisecond)
	stopped := site.get(t, owner, projectID, orphan.ID, "")
	assert.Contains(t, stopped.Error, "nobody read this query")
	assert.Equal(t, StatusQueued, site.get(t, owner, projectID, read.ID, "").Status)
}
