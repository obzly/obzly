package logs_core

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func Test_SplitStreams_ByScopeAndEventName_RoutesAIEventsAndContent(t *testing.T) {
	projectID := uuid.New()
	infra := &LogItem{Message: "GET /health", Fields: map[string]any{"scope_name": "io.opentelemetry.http"}}
	claude := &LogItem{
		Message: "claude_code.api_request",
		Fields:  map[string]any{"scope_name": "com.anthropic.claude_code.events"},
	}
	codex := &LogItem{Message: "codex.sse_event", Fields: map[string]any{"event_name": "codex.sse_event"}}
	gemini := &LogItem{Fields: map[string]any{"event_name": "gemini_cli.api_response"}}
	evaluation := &LogItem{Fields: map[string]any{"event_name": "gen_ai.evaluation.result"}}
	content := &LogItem{Message: "gen_ai.content", Fields: map[string]any{"scope_name": AIContentScope}}
	visitor := &LogItem{Message: "view", Fields: map[string]any{"scope_name": RUMScope, "event_name": "rum.view"}}
	lookalike := &LogItem{Fields: map[string]any{"event_name": "codexample.login"}}
	plain := &LogItem{Message: "no fields"}

	split := SplitStreams(map[uuid.UUID][]*LogItem{
		projectID: {infra, claude, codex, gemini, evaluation, content, visitor, lookalike, plain},
	})

	assert.Equal(t, []*LogItem{infra, lookalike, plain}, split[StreamLogs][projectID])
	assert.Equal(t, []*LogItem{claude, codex, gemini, evaluation}, split[StreamAILogs][projectID])
	assert.Equal(t, []*LogItem{content}, split[StreamAIContent][projectID])
	assert.Equal(t, []*LogItem{visitor}, split[StreamRUM][projectID])
}

func Test_SplitStreams_OnlyLogs_HasNoOtherStreams(t *testing.T) {
	split := SplitStreams(map[uuid.UUID][]*LogItem{uuid.New(): {{Message: "a"}}})

	assert.Len(t, split, 1)
	assert.Contains(t, split, StreamLogs)
}
