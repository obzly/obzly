package mcp_server

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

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

// Other 429s (rate limits, a full job queue) are answered at once.
func Test_Call_OtherTooManyRequests_IsNotRetried(t *testing.T) {
	var calls atomic.Int32
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"you already have the most queries queued or running at once"}`))
	})
	exec := &apiExecutor{engine: engine}

	err := exec.siteCall(context.Background(), &users_models.User{ID: uuid.New()}, "", http.MethodPost,
		"/logs/query/jobs/"+uuid.NewString(), nil, nil, nil)

	assert.EqualError(t, err, "you already have the most queries queued or running at once")
	assert.EqualValues(t, 1, calls.Load())
}
