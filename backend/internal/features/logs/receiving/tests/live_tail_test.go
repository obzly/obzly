package logs_receiving_tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/features/aicontent"
	logs_core "obzly/internal/features/logs/core"
	logs_receiving "obzly/internal/features/logs/receiving"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"
)

func Test_SubmitLogs_WithAIContentCaptureOn_LiveTailGetsOnlySearchLogs(t *testing.T) {
	users_testing.CleanupPlans()
	router := CreateLogsTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	uniqueID := uuid.New().String()
	project := projects_testing.CreateTestProject("Tail AI "+uniqueID[:8], user, router)
	_, err := aicontent.Save(project.ID, aicontent.SettingsRequest{
		CaptureContent: true, ContentSamplePercent: 100, ContentRetentionDays: 7, RedactContent: true,
	}, user.UserID)
	require.NoError(t, err)
	t.Cleanup(func() { aicontent.ForgetCached(project.ID) })

	received := subscribeToTail(t, project.ID)

	request := &logs_receiving.SubmitLogsRequestDTO{Logs: []logs_receiving.LogItemRequestDTO{
		{Level: logs_core.LogLevelInfo, Message: "plain " + uniqueID},
		{Level: logs_core.LogLevelInfo, Message: "refund order 42", Fields: map[string]any{"event_name": "gen_ai.user.message"}},
		{Level: logs_core.LogLevelInfo, Message: "answer", Fields: map[string]any{"event_name": "gen_ai.choice"}},
		{Level: logs_core.LogLevelInfo, Message: "prompt", Fields: map[string]any{"event_name": "codex.user_prompt", "prompt": "fix it"}},
		{Level: logs_core.LogLevelInfo, Message: "unmarked " + uniqueID, Fields: map[string]any{"gen_ai_prompt": "secret plan"}},
	}}
	var response logs_receiving.SubmitLogsResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router,
		fmt.Sprintf("/api/v1/logs/receiving/%s", project.ID), "", request, http.StatusAccepted, &response)
	require.Equal(t, 5, response.Accepted)

	var items []*logs_core.LogItem
	require.Eventually(t, func() bool {
		items = received()
		return len(items) >= 2
	}, 5*time.Second, 50*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	items = received()

	require.Len(t, items, 2, "AI content items and coding-agent events stay off the tail")
	for _, item := range items {
		assert.Equal(t, logs_core.StreamLogs, logs_core.StreamOf(item))
		assert.NotContains(t, item.Fields, "gen_ai_prompt")
		assert.NotEqual(t, logs_core.AIContentScope, item.Fields["scope_name"])
	}
}

// subscribeToTail listens on the project's Valkey tail channel (no broker in tests).
func subscribeToTail(t *testing.T, projectID uuid.UUID) func() []*logs_core.LogItem {
	t.Helper()
	var mu sync.Mutex
	var items []*logs_core.LogItem
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	var once sync.Once
	subscribed := valkey.WithOnSubscriptionHook(ctx, func(valkey.PubSubSubscription) { once.Do(func() { close(ready) }) })
	go func() {
		cmd := cache.GetCache().B().Subscribe().Channel("obzly:logs:live:" + projectID.String()).Build()
		_ = cache.GetCache().Receive(subscribed, cmd, func(msg valkey.PubSubMessage) {
			var item logs_core.LogItem
			if json.Unmarshal([]byte(msg.Message), &item) == nil {
				mu.Lock()
				items = append(items, &item)
				mu.Unlock()
			}
		})
	}()
	t.Cleanup(cancel)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("tail subscription not ready")
	}
	return func() []*logs_core.LogItem {
		mu.Lock()
		defer mu.Unlock()
		return append([]*logs_core.LogItem(nil), items...)
	}
}
