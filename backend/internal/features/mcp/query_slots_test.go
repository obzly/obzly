package mcp_server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An agent's parallel tool calls share the user's 3 log query slots with
// the browser: on the MCP path a call waits a few seconds for one.
func Test_Call_WhenTheUsersQuerySlotsAreTaken_WaitsForOne(t *testing.T) {
	var calls atomic.Int32
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"maximum concurrent queries exceeded (3/3)",` +
				`"code":"TOO_MANY_CONCURRENT_QUERIES"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	exec := &apiExecutor{engine: engine}
	var out map[string]any

	err := exec.siteCall(context.Background(), &users_models.User{ID: uuid.New()}, "", http.MethodPost,
		"/logs/query/context/"+uuid.NewString(), nil, map[string]any{"a": 1}, &out)

	require.NoError(t, err)
	assert.Equal(t, true, out["ok"])
	assert.EqualValues(t, 3, calls.Load())
}

func Test_Call_QuerySlotsStayTaken_FailsWithARetryHintAfterTheWait(t *testing.T) {
	previous := querySlotWait
	querySlotWait = 600 * time.Millisecond
	t.Cleanup(func() { querySlotWait = previous })
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"maximum concurrent queries exceeded (3/3)",` +
			`"code":"TOO_MANY_CONCURRENT_QUERIES"}`))
	})
	exec := &apiExecutor{engine: engine}
	started := time.Now()

	err := exec.siteCall(context.Background(), &users_models.User{ID: uuid.New()}, "", http.MethodPost,
		"/logs/query/context/"+uuid.NewString(), nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "retry in a few seconds")
	assert.GreaterOrEqual(t, time.Since(started), 250*time.Millisecond)
	assert.Less(t, time.Since(started), 2*time.Second)
}

// A user's sixth query waits for one of the five to end, and a start refused by
// a restarting server is repeated to reach another one.
func Test_StartJob_RefusedForAPassingReason_IsRepeatedUntilAccepted(t *testing.T) {
	for _, code := range []string{logs_core.ErrorTooManyQueryJobs, logs_core.ErrorServerRestarting} {
		t.Run(code, func(t *testing.T) {
			var starts atomic.Int32
			tools := &toolSet{exec: &apiExecutor{controlPlane: true, engine: refusingEngine(&starts, 2, code)}}

			job, err := tools.startJob(context.Background(), testUser(), "eu", uuid.NewString(),
				logs_queryjobs.StartJobRequestDTO{Kind: logs_queryjobs.KindSearch})

			require.NoError(t, err)
			assert.Equal(t, "job-1", job.ID)
			assert.EqualValues(t, 3, starts.Load())
		})
	}
}

func Test_StartJob_RefusedForGood_FailsWithTheReasonAfterTheWait(t *testing.T) {
	previousSlot, previousRestart := querySlotWait, restartWait
	querySlotWait, restartWait = 600*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() { querySlotWait, restartWait = previousSlot, previousRestart })
	for _, code := range []string{logs_core.ErrorTooManyQueryJobs, logs_core.ErrorServerRestarting} {
		t.Run(code, func(t *testing.T) {
			var starts atomic.Int32
			tools := &toolSet{exec: &apiExecutor{controlPlane: true, engine: refusingEngine(&starts, 1000, code)}}
			started := time.Now()

			_, err := tools.startJob(context.Background(), testUser(), "eu", uuid.NewString(),
				logs_queryjobs.StartJobRequestDTO{Kind: logs_queryjobs.KindSearch})

			require.EqualError(t, err, "refused: "+code)
			assert.EqualValues(t, 2, starts.Load())
			assert.Less(t, time.Since(started), 2*time.Second)
		})
	}
}

// Waiting doesn't help with full kept results, and on a single install the
// restarting server would only be asked again. Older Sites send no code.
func Test_StartJob_RefusedForAReasonThatStays_IsAnsweredAtOnce(t *testing.T) {
	for name, refused := range map[string]struct {
		code         string
		controlPlane bool
	}{
		"kept results full":            {logs_core.ErrorQueryResultQuota, true},
		"restarting, single install":   {logs_core.ErrorServerRestarting, false},
		"an older Site without a code": {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			var starts atomic.Int32
			tools := &toolSet{exec: &apiExecutor{controlPlane: refused.controlPlane,
				engine: refusingEngine(&starts, 1000, refused.code)}}

			_, err := tools.startJob(context.Background(), testUser(), "eu", uuid.NewString(),
				logs_queryjobs.StartJobRequestDTO{Kind: logs_queryjobs.KindSearch})

			require.EqualError(t, err, "refused: "+refused.code)
			assert.EqualValues(t, 1, starts.Load())
		})
	}
}

func Test_StartJob_CancelledWhileWaitingForAPlace_StopsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var starts atomic.Int32
	refusing := refusingEngine(&starts, 1000, logs_core.ErrorTooManyQueryJobs)
	var cancelled time.Time
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refusing.ServeHTTP(w, r)
		if starts.Load() == 3 { // the next pause is a second
			time.AfterFunc(100*time.Millisecond, func() { cancelled = time.Now(); cancel() })
		}
	})
	tools := &toolSet{exec: &apiExecutor{engine: engine}}

	_, err := tools.startJob(ctx, testUser(), "", uuid.NewString(),
		logs_queryjobs.StartJobRequestDTO{Kind: logs_queryjobs.KindSearch})

	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(cancelled), 600*time.Millisecond)
	assert.EqualValues(t, 3, starts.Load())
}

// refusingEngine refuses the first starts of a query job with code, then accepts.
func refusingEngine(starts *atomic.Int32, refusals int32, code string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if starts.Add(1) > refusals {
			_ = json.NewEncoder(w).Encode(logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "done"})
			return
		}
		status := http.StatusTooManyRequests
		if code == logs_core.ErrorServerRestarting {
			status = http.StatusServiceUnavailable
		}
		w.WriteHeader(status)
		body := map[string]string{"error": "refused: " + code}
		if code != "" {
			body["code"] = code
		}
		_ = json.NewEncoder(w).Encode(body)
	})
}
