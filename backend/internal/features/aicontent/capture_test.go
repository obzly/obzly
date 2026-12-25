package aicontent

import (
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ExtractFromSpans_CaptureOff_StripsContentAndKeepsNothing(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: false})
	span := chatSpan()

	items := ExtractFromSpans(projectID, []*spans_core.Span{span})

	assert.Empty(t, items)
	assert.NotContains(t, span.Attributes, "gen_ai_input_messages")
	assert.NotContains(t, span.Attributes, "gen_ai_prompt_0_content")
	assert.NotContains(t, span.Attributes, "gen_ai_output_messages")
	assert.Equal(t, "chat", span.Attributes["gen_ai_operation_name"], "metadata stays")
	assert.Equal(t, "support", span.Attributes["gen_ai_prompt_name"], "a prompt template's name isn't content")
	require.Len(t, span.Events, 1, "the message event is removed, others stay")
	assert.Equal(t, "exception", span.Events[0].Name)
}

func Test_ExtractFromSpans_CaptureOn_KeepsRedactedContentAsAContentItem(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: true, ContentSamplePercent: 100, RedactContent: true})
	span := chatSpan()

	items := ExtractFromSpans(projectID, []*spans_core.Span{span})

	require.Len(t, items, 1)
	item := items[0]
	assert.Equal(t, logs_core.StreamAIContent, logs_core.StreamOf(item))
	assert.Equal(t, span.TraceID, item.TraceID)
	assert.Contains(t, item.Fields[FieldInput], "Where is my order? Mail [EMAIL]")
	assert.Contains(t, item.Fields[FieldInput], "gen_ai_prompt_0_content: legacy prompt")
	assert.Contains(t, item.Fields[FieldOutput], "It ships today")
	assert.Contains(t, item.Fields[FieldOutput], "choice text", "the gen_ai.choice event")
	assert.Equal(t, "claude-sonnet-4-5", item.Fields["gen_ai_request_model"])
	assert.Equal(t, true, item.Fields["redacted"])
	assert.NotContains(t, item.Fields[FieldInput], "a.rivera@example.com")
}

func Test_ExtractFromSpans_Sample_KeepsWholeTracesOnly(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: true, ContentSamplePercent: 30})
	kept := 0
	for range 400 {
		traceID := strings.ReplaceAll(uuid.NewString(), "-", "")
		first, second := chatSpan(), chatSpan()
		first.TraceID, second.TraceID = traceID, traceID
		items := ExtractFromSpans(projectID, []*spans_core.Span{first, second})
		assert.Contains(t, []int{0, 2}, len(items), "both calls of a trace or neither")
		kept += len(items) / 2
	}
	assert.InDelta(t, 120, kept, 50)
}

func Test_ExtractFromSpans_PlainSpanWithInputValue_IsUntouched(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: false})
	span := &spans_core.Span{Attributes: map[string]any{"http_route": "/pay", "input_value": "kept"}}

	ExtractFromSpans(projectID, []*spans_core.Span{span})

	assert.Equal(t, "kept", span.Attributes["input_value"])
}

func Test_ExtractFromSpans_UnmarkedSpanWithContentKeys_StripsThemAndKeepsMetadata(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: false})
	span := unmarkedContentSpan()

	items := ExtractFromSpans(projectID, []*spans_core.Span{span})

	assert.Empty(t, items)
	assert.NotContains(t, span.Attributes, "gen_ai_input_messages")
	assert.NotContains(t, span.Attributes, "llm_output_messages_0_message_content")
	assert.NotContains(t, span.Attributes, "traceloop_entity_input")
	assert.Equal(t, "kept", span.Attributes["input_value"], "ambiguous without a GenAI marker")
	assert.Equal(t, "claude-sonnet-4-5", span.Attributes["gen_ai_request_model"])
	assert.Equal(t, "120", span.Attributes["gen_ai_usage_input_tokens"])
	assert.Equal(t, "support", span.Attributes["gen_ai_prompt_name"])
	require.Len(t, span.Events, 1)
	assert.NotContains(t, span.Events[0].Attributes, "gen_ai_completion")
	assert.Equal(t, "log", span.Events[0].Attributes["event"])
}

func Test_ExtractFromSpans_UnmarkedSpanWithCaptureOn_KeepsTheContentAsAnItem(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: true, ContentSamplePercent: 100})
	span := unmarkedContentSpan()

	items := ExtractFromSpans(projectID, []*spans_core.Span{span})

	require.Len(t, items, 1)
	assert.Equal(t, logs_core.StreamAIContent, logs_core.StreamOf(items[0]))
	assert.Contains(t, items[0].Fields[FieldInput], "unmarked prompt")
	assert.Contains(t, items[0].Fields[FieldOutput], "unmarked answer")
	assert.Contains(t, items[0].Fields[FieldOutput], "event answer")
	assert.NotContains(t, span.Attributes, "gen_ai_input_messages")
}

func Test_PrepareLogs_PlainLogWithContentKeys_StripsThemWhateverTheEvent(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: false})
	plain := &logs_core.LogItem{Message: "called the model", Fields: map[string]any{
		"gen_ai_prompt": "secret plan", "llm_input_messages_0_message_content": "hi",
		"gen_ai_request_model": "claude-sonnet-4-5", "input_value": "kept",
	}}
	agent := &logs_core.LogItem{Message: "codex.tool_result", Fields: map[string]any{
		"event_name": "codex.tool_result", "gen_ai_completion": "tool output",
	}}

	out := PrepareLogs(projectID, []*logs_core.LogItem{plain, agent})

	require.Len(t, out, 2)
	assert.NotContains(t, out[0].Fields, "gen_ai_prompt")
	assert.NotContains(t, out[0].Fields, "llm_input_messages_0_message_content")
	assert.Equal(t, "claude-sonnet-4-5", out[0].Fields["gen_ai_request_model"])
	assert.Equal(t, "kept", out[0].Fields["input_value"])
	assert.NotContains(t, out[1].Fields, "gen_ai_completion")
}

func Test_PrepareLogs_PlainLogWithContentKeysAndCaptureOn_KeepsAContentItem(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: true, ContentSamplePercent: 100})
	plain := &logs_core.LogItem{Message: "called the model", Timestamp: time.Now().UTC(),
		Fields: map[string]any{"gen_ai_prompt": "secret plan", "service_name": "support-bot"}}

	out := PrepareLogs(projectID, []*logs_core.LogItem{plain})

	require.Len(t, out, 2)
	assert.Equal(t, logs_core.StreamLogs, logs_core.StreamOf(out[0]))
	assert.NotContains(t, out[0].Fields, "gen_ai_prompt")
	assert.Equal(t, logs_core.StreamAIContent, logs_core.StreamOf(out[1]))
	assert.Equal(t, "secret plan", out[1].Fields[FieldInput])
	assert.Equal(t, "support-bot", out[1].Fields["service_name"])
}

func Test_PrepareLogs_SenderClaimingTheContentScope_StaysInLogs(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: true, ContentSamplePercent: 100})
	spoofed := &logs_core.LogItem{Message: "hello", Fields: map[string]any{"scope_name": logs_core.AIContentScope}}

	out := PrepareLogs(projectID, []*logs_core.LogItem{spoofed})

	require.Len(t, out, 1)
	assert.Equal(t, logs_core.StreamLogs, logs_core.StreamOf(out[0]))
}

// Visitor events come only from the RUM receiver, with its limits and masking.
func Test_PrepareLogs_SenderClaimingTheRUMScope_StaysInLogs(t *testing.T) {
	for _, settings := range []Settings{{CaptureContent: false}, {CaptureContent: true, ContentSamplePercent: 100}} {
		projectID := withSettings(t, settings)
		spoofed := &logs_core.LogItem{Message: "view", Fields: map[string]any{
			"scope_name": logs_core.RUMScope, "event_name": "rum.view"}}

		out := PrepareLogs(projectID, []*logs_core.LogItem{spoofed})

		require.Len(t, out, 1)
		assert.Equal(t, logs_core.StreamLogs, logs_core.StreamOf(out[0]))
	}
}

func Test_PrepareLogs_GeminiPromptWithCaptureOff_DropsThePromptAndNamesTheEvent(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: false})
	event := &logs_core.LogItem{
		Message: "User prompt. Length: 12.", Timestamp: time.Now().UTC(),
		Fields: map[string]any{"event_name": "gemini_cli.user_prompt", "prompt": "secret plan", "prompt_length": "11"},
	}
	message := &logs_core.LogItem{Message: "hi there", Fields: map[string]any{"event_name": "gen_ai.user.message"}}

	out := PrepareLogs(projectID, []*logs_core.LogItem{event, message})

	require.Len(t, out, 1, "a GenAI message event is all content")
	assert.Equal(t, "gemini_cli.user_prompt", out[0].Message)
	assert.Equal(t, "User prompt. Length: 12.", out[0].Fields["body"])
	assert.NotContains(t, out[0].Fields, "prompt")
	assert.Equal(t, "11", out[0].Fields["prompt_length"])
	assert.Equal(t, logs_core.StreamAILogs, logs_core.StreamOf(out[0]))
}

func Test_PrepareLogs_CodexPromptWithCaptureOn_KeepsItApartFromTheEvent(t *testing.T) {
	projectID := withSettings(t, Settings{CaptureContent: true, ContentSamplePercent: 100})
	event := &logs_core.LogItem{
		Message: "codex.user_prompt", Timestamp: time.Now().UTC(),
		Fields: map[string]any{"event_name": "codex.user_prompt", "prompt": "fix the build", "conversation_id": "c1"},
	}
	redacted := &logs_core.LogItem{
		Message: "codex.user_prompt", Timestamp: time.Now().UTC(),
		Fields: map[string]any{"event_name": "codex.user_prompt", "prompt": "[REDACTED]"},
	}

	out := PrepareLogs(projectID, []*logs_core.LogItem{event, redacted})

	require.Len(t, out, 3, "both events and one content item")
	assert.NotContains(t, out[0].Fields, "prompt")
	content := out[2]
	assert.Equal(t, logs_core.StreamAIContent, logs_core.StreamOf(content))
	assert.Equal(t, "fix the build", content.Fields[FieldInput])
	assert.Equal(t, "c1", content.Fields["conversation_id"])
}

func Test_Truncate_LongContent_CutsAtARuneBoundary(t *testing.T) {
	text := strings.Repeat("é", maxContentFieldBytes)

	cut := truncate(text)

	assert.True(t, strings.HasSuffix(cut, truncatedNote))
	assert.LessOrEqual(t, len(cut), maxContentFieldBytes+len(truncatedNote))
	assert.True(t, strings.HasPrefix(cut, "éé"))
}

func chatSpan() *spans_core.Span {
	return &spans_core.Span{
		TraceID: strings.ReplaceAll(uuid.NewString(), "-", ""), SpanID: "00f067aa0ba902b7",
		ServiceName: "support-bot", StartTime: time.Now().UTC(),
		Attributes: map[string]any{
			"gen_ai_operation_name":   "chat",
			"gen_ai_request_model":    "claude-sonnet-4-5",
			"gen_ai_prompt_name":      "support",
			"gen_ai_input_messages":   []any{map[string]any{"role": "user", "content": "Where is my order? Mail a.rivera@example.com"}},
			"gen_ai_output_messages":  `[{"role":"assistant","content":"It ships today"}]`,
			"gen_ai_prompt_0_content": "legacy prompt",
		},
		Events: []spans_core.SpanEvent{
			{Name: "gen_ai.choice", Attributes: map[string]any{"message": "choice text"}},
			{Name: "exception", Attributes: map[string]any{"exception_type": "Timeout"}},
		},
	}
}

// unmarkedContentSpan carries content keys but none of isGenAISpan's markers.
func unmarkedContentSpan() *spans_core.Span {
	return &spans_core.Span{
		TraceID: strings.ReplaceAll(uuid.NewString(), "-", ""), SpanID: "00f067aa0ba902b8",
		ServiceName: "support-bot", StartTime: time.Now().UTC(),
		Attributes: map[string]any{
			"gen_ai_request_model":                  "claude-sonnet-4-5",
			"gen_ai_usage_input_tokens":             "120",
			"gen_ai_prompt_name":                    "support",
			"gen_ai_input_messages":                 "unmarked prompt",
			"llm_output_messages_0_message_content": "unmarked answer",
			"traceloop_entity_input":                "workflow input",
			"input_value":                           "kept",
		},
		Events: []spans_core.SpanEvent{
			{Name: "log", Attributes: map[string]any{"event": "log", "gen_ai_completion": "event answer"}},
		},
	}
}

// withSettings caches settings for a new project id, as Cached would after reading them.
func withSettings(t *testing.T, settings Settings) uuid.UUID {
	t.Helper()
	projectID := uuid.New()
	settings.ProjectID = projectID
	settingsCacheMu.Lock()
	settingsCache[projectID] = cachedSettings{settings: settings, read: time.Now().UTC().Add(time.Hour)}
	settingsCacheMu.Unlock()
	t.Cleanup(func() { ForgetCached(projectID) })
	return projectID
}
