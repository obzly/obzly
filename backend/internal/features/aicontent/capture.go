package aicontent

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/ingest"

	"github.com/google/uuid"
)

const (
	// maxContentFieldBytes caps each kept field (prompt, response, tool
	// payload) of one call.
	maxContentFieldBytes = 32 << 10
	contentMessage       = "gen_ai.content"
	truncatedNote        = " …[truncated]"

	FieldInput         = "content_input"
	FieldOutput        = "content_output"
	FieldSystem        = "content_system"
	FieldTools         = "content_tools"
	FieldToolArguments = "content_tool_arguments"
	FieldToolResult    = "content_tool_result"
)

// ContentFields are the fields a content item can hold, in display order.
var ContentFields = []string{FieldSystem, FieldInput, FieldOutput, FieldToolArguments, FieldToolResult, FieldTools}

// contentAttributes: span and event attributes (stored names) that hold
// prompts, responses or tool payloads. OpenLLMetry (traceloop), OpenInference
// and older GenAI conventions included.
var contentAttributes = map[string]string{
	"gen_ai_input_messages":      FieldInput,
	"gen_ai_system_instructions": FieldSystem,
	"gen_ai_output_messages":     FieldOutput,
	"gen_ai_tool_definitions":    FieldTools,
	"gen_ai_tool_call_arguments": FieldToolArguments,
	"gen_ai_tool_call_result":    FieldToolResult,
	"gen_ai_prompt":              FieldInput,
	"gen_ai_completion":          FieldOutput,
	"traceloop_entity_input":     FieldInput,
	"traceloop_entity_output":    FieldOutput,
	"input_value":                FieldInput,
	"output_value":               FieldOutput,
}

// ambiguousContentAttributes are content only on GenAI spans and events;
// other instrumentation uses the same names for its own values.
var ambiguousContentAttributes = map[string]bool{"input_value": true, "output_value": true}

// contentAttributePatterns: indexed message attributes (gen_ai.prompt.0.content).
var contentAttributePatterns = []struct {
	pattern *regexp.Regexp
	field   string
}{
	{regexp.MustCompile(`^gen_ai_prompt_\d+_`), FieldInput},
	{regexp.MustCompile(`^gen_ai_completion_\d+_`), FieldOutput},
	{regexp.MustCompile(`^llm_input_messages_\d+_`), FieldInput},
	{regexp.MustCompile(`^llm_output_messages_\d+_`), FieldOutput},
}

// messageEvents are GenAI events (span events or log records) that are a
// message: the whole event is content. Other GenAI events only lose their
// content attributes (gen_ai.client.inference.operation.details).
var messageEvents = map[string]string{
	"gen_ai.content.prompt":     FieldInput,
	"gen_ai.content.completion": FieldOutput,
	"gen_ai.system.message":     FieldSystem,
	"gen_ai.user.message":       FieldInput,
	"gen_ai.assistant.message":  FieldInput,
	"gen_ai.tool.message":       FieldInput,
	"gen_ai.choice":             FieldOutput,
}

// agentEventContent: fields of coding agents' events (Codex CLI, Gemini
// CLI) that hold prompts, responses or tool payloads.
var agentEventContent = map[string]map[string]string{
	"gemini_cli.user_prompt":  {"prompt": FieldInput},
	"gemini_cli.api_request":  {"request_text": FieldInput},
	"gemini_cli.api_response": {"response_text": FieldOutput},
	"gemini_cli.tool_call":    {"function_args": FieldToolArguments},
	"codex.user_prompt":       {"prompt": FieldInput},
	"codex.tool_result":       {"arguments": FieldToolArguments, "output": FieldToolResult},
	"codex.agent_response":    {"response": FieldOutput},
}

var contentNamespace = uuid.MustParse("6f2b8a0e-4c1d-4e57-9a3b-2d7c5e9f1a40")

// ExtractFromSpans takes prompts, responses and tool payloads out of the
// project's GenAI spans, in place: they're never stored on a span. When the
// project keeps content, a sampled call's content comes back as a
// StreamAIContent item (redacted unless the project turned that off).
func ExtractFromSpans(projectID uuid.UUID, spans []*spans_core.Span) []*logs_core.LogItem {
	var settings *Settings
	var items []*logs_core.LogItem
	for _, span := range spans {
		// Spans without GenAI markers still lose the unambiguous content
		// keys; "input.value" and friends are only content on a GenAI span.
		genAI := isGenAISpan(span.Attributes)
		taken := takeContent(span.Attributes, genAI)
		kept := span.Events[:0]
		for _, event := range span.Events {
			if field, ok := messageEvents[event.Name]; ok {
				taken.addAll(field, event.Attributes)
				continue
			}
			taken.merge(takeContent(event.Attributes, genAI && strings.HasPrefix(event.Name, "gen_ai.")))
			kept = append(kept, event)
		}
		span.Events = kept
		if taken.empty() {
			continue
		}
		if settings == nil {
			cached := Cached(projectID)
			settings = &cached
		}
		if !keeps(settings, span.TraceID) {
			continue
		}
		fields := map[string]any{
			"source":                "span",
			"service_name":          span.ServiceName,
			"gen_ai_operation_name": stringOf(span.Attributes["gen_ai_operation_name"]),
			"gen_ai_request_model":  stringOf(span.Attributes["gen_ai_request_model"]),
			"gen_ai_agent_name":     stringOf(span.Attributes["gen_ai_agent_name"]),
		}
		items = append(items, contentItem(projectID, settings, span.TraceID, span.SpanID, span.StartTime.UnixNano(),
			fields, taken, span.StartTime))
	}
	return items
}

// PrepareLogs applies the project's content settings to incoming logs: a
// sender can't claim the content stream; GenAI message events and coding
// agents' prompt fields are taken out (and kept as content items when the
// project keeps content); Codex and Gemini CLI events get their event name
// as message, as Claude Code's have.
func PrepareLogs(projectID uuid.UUID, items []*logs_core.LogItem) []*logs_core.LogItem {
	var settings *Settings
	load := func() *Settings {
		if settings == nil {
			cached := Cached(projectID)
			settings = &cached
		}
		return settings
	}
	out := make([]*logs_core.LogItem, 0, len(items))
	var content []*logs_core.LogItem
	for _, item := range items {
		if scope, _ := item.Fields["scope_name"].(string); scope == logs_core.AIContentScope {
			delete(item.Fields, "scope_name")
		}
		event := logs_core.EventName(item)
		var taken *takenContent
		dropEvent := false
		switch {
		case messageEvents[event] != "":
			taken = &takenContent{}
			taken.add(messageEvents[event], "", item.Message)
			taken.merge(takeContent(item.Fields, true))
			dropEvent = true
		case strings.HasPrefix(event, "gen_ai."):
			taken = takeContent(item.Fields, true)
		case agentEventContent[event] != nil:
			taken = takeAgentContent(event, item.Fields)
			taken.merge(takeContent(item.Fields, false))
		default:
			taken = takeContent(item.Fields, false)
		}
		if logs_core.IsAIEventName(event) && item.Message != event {
			if body := strings.TrimSpace(item.Message); body != "" && item.Fields != nil {
				item.Fields["body"] = body
			}
			item.Message = event
		}
		if !dropEvent {
			out = append(out, item)
		}
		if taken == nil || taken.empty() || !keeps(load(), sampleKey(item)) {
			continue
		}
		fields := map[string]any{"source": "event", "event_name": event}
		for _, key := range []string{"service_name", "session_id", "conversation_id", "prompt_id", "gen_ai_request_model", "model"} {
			if value, ok := item.Fields[key]; ok {
				fields[key] = value
			}
		}
		content = append(content, contentItem(projectID, settings, item.TraceID, item.SpanID, item.Timestamp.UnixNano(),
			fields, taken, item.Timestamp))
	}
	return append(out, content...)
}

// Queue stores content items: through the broker when there is one, else
// straight into StreamAIContent.
func Queue(projectID uuid.UUID, items []*logs_core.LogItem) error {
	if len(items) == 0 {
		return nil
	}
	if client := broker.Default(); client != nil {
		return ingest.Publish(client, broker.SignalLogs, projectID, items)
	}
	return logs_core.GetAIContentRepository().StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items})
}

// takenContent is one call's content by field, in the order taken.
type takenContent struct {
	fields map[string][]string
}

func (t *takenContent) add(field, key string, value any) {
	text := stringOf(value)
	if strings.TrimSpace(text) == "" {
		return
	}
	if t.fields == nil {
		t.fields = map[string][]string{}
	}
	if key != "" {
		text = key + ": " + text
	}
	t.fields[field] = append(t.fields[field], text)
}

func (t *takenContent) addAll(field string, attributes map[string]any) {
	for _, key := range sortedKeys(attributes) {
		t.add(field, key, attributes[key])
	}
}

func (t *takenContent) merge(other *takenContent) {
	for field, values := range other.fields {
		for _, value := range values {
			t.add(field, "", value)
		}
	}
}

func (t *takenContent) empty() bool {
	return len(t.fields) == 0
}

// takeContent removes content attributes from attributes and returns them.
// Without genAI only the unambiguous ones go (not "input.value").
func takeContent(attributes map[string]any, genAI bool) *takenContent {
	taken := &takenContent{}
	// Runs on every span and log at ingest: skip the sort when nothing matches.
	if !hasContentKey(attributes, genAI) {
		return taken
	}
	for _, key := range sortedKeys(attributes) {
		if !isContentKey(key, genAI) {
			continue
		}
		field, indexed := contentField(key)
		label := ""
		if indexed {
			label = key
		}
		taken.add(field, label, attributes[key])
		delete(attributes, key)
	}
	return taken
}

func takeAgentContent(event string, fields map[string]any) *takenContent {
	taken := &takenContent{}
	for key, field := range agentEventContent[event] {
		value, ok := fields[key]
		if !ok {
			continue
		}
		delete(fields, key)
		// Codex sends the literal "[REDACTED]" unless its own prompt logging is on.
		if text := stringOf(value); text != "[REDACTED]" {
			taken.add(field, "", text)
		}
	}
	return taken
}

func hasContentKey(attributes map[string]any, genAI bool) bool {
	for key := range attributes {
		if isContentKey(key, genAI) {
			return true
		}
	}
	return false
}

func isContentKey(key string, genAI bool) bool {
	if !genAI && ambiguousContentAttributes[key] {
		return false
	}
	field, _ := contentField(key)
	return field != ""
}

func contentField(key string) (string, bool) {
	if field, ok := contentAttributes[key]; ok {
		return field, false
	}
	if !strings.HasPrefix(key, "gen_ai_") && !strings.HasPrefix(key, "llm_") {
		return "", false
	}
	for _, p := range contentAttributePatterns {
		if p.pattern.MatchString(key) {
			return p.field, true
		}
	}
	return "", false
}

// isGenAISpan: OTel GenAI, OpenLLMetry or OpenInference instrumentation;
// "input.value" on other spans isn't touched.
func isGenAISpan(attributes map[string]any) bool {
	for _, key := range []string{
		"gen_ai_operation_name", "gen_ai_system", "gen_ai_provider_name", "traceloop_span_kind",
		"openinference_span_kind", "llm_request_type",
	} {
		if _, ok := attributes[key]; ok {
			return true
		}
	}
	return false
}

// keeps: the project keeps content and this trace (or session) is in its
// sample; a whole trace is in or out.
func keeps(settings *Settings, key string) bool {
	if !settings.CaptureContent {
		return false
	}
	if settings.ContentSamplePercent >= 100 {
		return true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32()%100) < settings.ContentSamplePercent
}

func sampleKey(item *logs_core.LogItem) string {
	if item.TraceID != "" {
		return item.TraceID
	}
	for _, key := range []string{"session_id", "conversation_id", "prompt_id"} {
		if value := stringOf(item.Fields[key]); value != "" {
			return value
		}
	}
	return item.ID.String()
}

func contentItem(
	projectID uuid.UUID, settings *Settings, traceID, spanID string, nanos int64,
	fields map[string]any, taken *takenContent, at time.Time,
) *logs_core.LogItem {
	fields["scope_name"] = logs_core.AIContentScope
	fields["redacted"] = settings.RedactContent
	for field, values := range taken.fields {
		text := strings.Join(values, "\n")
		if settings.RedactContent {
			text = Redact(text)
		}
		fields[field] = truncate(text)
	}
	seed := fmt.Sprintf("%s/%s/%s/%d/%v", projectID, traceID, spanID, nanos, fields["event_name"])
	return &logs_core.LogItem{
		ID: uuid.NewSHA1(contentNamespace, []byte(seed)), ProjectID: projectID, Timestamp: at.UTC(),
		Level: logs_core.LogLevelInfo, Message: contentMessage, Fields: fields, TraceID: traceID, SpanID: spanID,
	}
}

func truncate(text string) string {
	if len(text) <= maxContentFieldBytes {
		return text
	}
	cut := maxContentFieldBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + truncatedNote
}

func stringOf(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(encoded)
	}
}

func sortedKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
