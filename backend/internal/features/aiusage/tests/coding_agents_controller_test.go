package aiusage_tests

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"obzly/internal/features/aiusage"
	logs_core "obzly/internal/features/logs/core"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_GetCodingAgents_CodexAndGeminiEvents_SummarizedWithCost(t *testing.T) {
	router := createRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken(
		"Coding agents "+uuid.NewString()[:8],
		owner.Token,
		router,
	)
	test_utils.MakePostRequest(
		t,
		router,
		"/api/v1/projects/"+project.ID.String()+"/ai-model-prices",
		"Bearer "+owner.Token,
		aiusage.ModelPriceRequest{Model: "gemini-2.5-pro", InputPerMillion: 1, OutputPerMillion: 10},
		http.StatusOK,
	)

	base := time.Now().UTC().Add(-10 * time.Minute)
	event := func(offset int, name string, fields map[string]any) *logs_core.LogItem {
		fields["event_name"] = name
		return &logs_core.LogItem{
			ID: uuid.New(), ProjectID: project.ID, Timestamp: base.Add(time.Duration(offset) * time.Second),
			Level: logs_core.LogLevelInfo, Message: name, Fields: fields,
		}
	}
	codex := map[string]any{"conversation_id": "c1", "user_email": "a@example.com"}
	gemini := map[string]any{"session_id": "g1", "user_email": "b@example.com"}
	with := func(base, extra map[string]any) map[string]any {
		merged := map[string]any{}
		for k, v := range base {
			merged[k] = v
		}
		for k, v := range extra {
			merged[k] = v
		}
		return merged
	}
	items := []*logs_core.LogItem{
		event(0, "codex.user_prompt", with(codex, map[string]any{"prompt_length": "20"})),
		event(1, "codex.sse_event", with(codex, map[string]any{
			"event_kind": "response.completed", "model": "gpt-5-codex", "input_token_count": "1000",
			"output_token_count": "200", "cached_token_count": "400", "reasoning_token_count": "50",
		})),
		event(2, "codex.sse_event", with(codex, map[string]any{"event_kind": "response.output_text.delta"})),
		event(3, "codex.tool_result", with(codex, map[string]any{"tool_name": "shell", "success": "false"})),
		event(4, "codex.turn_cost", with(codex, map[string]any{"usage_estimated_usd": "0.25"})),
		event(5, "codex.api_request", with(codex, map[string]any{"http_response_status_code": "429"})),
		event(6, "gemini_cli.api_response", with(gemini, map[string]any{
			"model": "gemini-2.5-pro", "input_token_count": "100000", "output_token_count": "10000",
			"cached_content_token_count": "0", "thoughts_token_count": "1000", "duration_ms": "800",
		})),
		event(7, "gemini_cli.tool_call", with(gemini, map[string]any{"function_name": "read_file", "success": "true"})),
		event(8, "gemini_cli.api_error", with(gemini, map[string]any{"model": "gemini-2.5-pro"})),
		event(9, "gen_ai.evaluation.result", map[string]any{
			"gen_ai_evaluation_name": "relevance", "gen_ai_evaluation_score_value": "0.8",
			"gen_ai_evaluation_score_label": "pass",
		}),
		event(10, "gen_ai.evaluation.result", map[string]any{
			"gen_ai_evaluation_name": "relevance", "gen_ai_evaluation_score_value": "0.4",
			"gen_ai_evaluation_score_label": "fail",
		}),
	}
	repository := logs_core.GetAIRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{project.ID: items}))
	require.NoError(t, repository.ForceFlush())

	var response aiusage.CodingAgentsResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router,
		withRange(fmt.Sprintf("/api/v1/ai-usage/coding-agents/%s", project.ID), nil),
		"Bearer "+owner.Token, http.StatusOK, &response)

	require.Len(t, response.Agents, 2)
	agents := map[string]aiusage.CodingAgentRowDTO{}
	for _, agent := range response.Agents {
		agents[agent.Agent] = agent
	}
	codexRow := agents[aiusage.AgentCodex]
	assert.Equal(t, int64(1), codexRow.Requests, "only response.completed counts")
	assert.Equal(t, int64(1), codexRow.Errors)
	assert.Equal(t, int64(1000), codexRow.InputTokens)
	assert.Equal(t, int64(1), codexRow.ToolFailures)
	assert.Equal(t, int64(1), codexRow.Prompts)
	assert.Equal(t, "reported", codexRow.CostSource)
	require.NotNil(t, codexRow.CostUSD)
	assert.InDelta(t, 0.25, *codexRow.CostUSD, 1e-9)

	geminiRow := agents[aiusage.AgentGemini]
	assert.Equal(t, int64(1), geminiRow.Errors)
	assert.Equal(t, "prices", geminiRow.CostSource)
	require.NotNil(t, geminiRow.CostUSD)
	assert.InDelta(t, 0.21, *geminiRow.CostUSD, 1e-9, "100k in at $1/M + 10k out and 1k thoughts at $10/M")
	assert.Equal(t, int64(1), geminiRow.Sessions)

	users := map[string]aiusage.CodingAgentBreakdownDTO{}
	for _, user := range response.Users {
		users[user.Agent+"/"+user.Key] = user
	}
	codexUser := users[aiusage.AgentCodex+"/a@example.com"]
	assert.Equal(t, int64(1), codexUser.Failures, "failed API requests count per user")
	require.NotNil(t, codexUser.CostUSD)
	assert.InDelta(t, 0.25, *codexUser.CostUSD, 1e-9, "Codex's reported cost per user")
	geminiUser := users[aiusage.AgentGemini+"/b@example.com"]
	assert.Equal(t, int64(1), geminiUser.Failures)
	require.NotNil(t, geminiUser.CostUSD)
	assert.InDelta(t, *geminiRow.CostUSD, *geminiUser.CostUSD, 1e-9, "a user's cost adds up to the total")

	var evaluations aiusage.EvaluationsResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router,
		withRange(fmt.Sprintf("/api/v1/ai-usage/llm/evaluations/%s", project.ID), nil),
		"Bearer "+owner.Token, http.StatusOK, &evaluations)
	require.Len(t, evaluations.Evaluations, 1)
	relevance := evaluations.Evaluations[0]
	assert.Equal(t, "relevance", relevance.Name)
	assert.Equal(t, int64(2), relevance.Results)
	assert.InDelta(t, 0.6, relevance.Average, 1e-9)
	assert.InDelta(t, 0.4, relevance.Min, 1e-9)
	assert.Len(t, relevance.Labels, 2)
}
