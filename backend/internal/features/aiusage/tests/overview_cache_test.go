package aiusage_tests

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"obzly/internal/features/aiusage"
	logs_core "obzly/internal/features/logs/core"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The same overview asked again within the cache's 30 s is answered from
// the first read; another range reads again.
func Test_GetOverview_AskedAgainForTheSameRange_IsAnsweredFromTheFirstRead(t *testing.T) {
	router, project, token := setupProjectWithEvents(t)
	now := time.Now().UTC()
	at := func(to time.Time) string {
		params := url.Values{}
		params.Set("from", now.Add(-time.Hour).Format(time.RFC3339))
		params.Set("to", to.Format(time.RFC3339))
		return fmt.Sprintf("/api/v1/ai-usage/overview/%s?%s", project.ID, params.Encode())
	}
	overview := func(path string) aiusage.OverviewResponseDTO {
		var response aiusage.OverviewResponseDTO
		test_utils.MakeGetRequestAndUnmarshal(t, router, path, "Bearer "+token, http.StatusOK, &response)
		return response
	}

	first := overview(at(now.Add(time.Minute)))
	require.Equal(t, int64(3), first.Summary.Requests)

	repository := logs_core.GetAIRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{project.ID: {{
		ID: uuid.New(), ProjectID: project.ID, Timestamp: now.Add(-time.Minute), Level: logs_core.LogLevelInfo,
		Message: "claude_code.api_request",
		Fields: map[string]any{
			"session_id": "session-c", "user_email": "c@example.com", "model": "claude-opus-5-5",
			"cost_usd_micros": "100000", "input_tokens": "10", "output_tokens": "1",
		},
	}}}))
	require.NoError(t, repository.ForceFlush())

	assert.Equal(t, int64(3), overview(at(now.Add(time.Minute))).Summary.Requests, "kept")
	assert.Equal(t, int64(4), overview(at(now.Add(2*time.Minute))).Summary.Requests, "another range")
}
