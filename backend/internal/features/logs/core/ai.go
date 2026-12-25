package logs_core

import (
	"strings"

	"github.com/google/uuid"
)

const (
	StreamLogs = "logs"
	// StreamAILogs holds AI tool telemetry (Claude Code events) apart from
	// "logs", so Search, patterns and live tail only show infra/app logs.
	StreamAILogs = "ai_logs"
	// StreamLogsRollup holds per-minute log counts of compacted logs
	// segments, one rollup segment per source (logs_compactor).
	StreamLogsRollup = "logs_1m"
	// StreamLogsPodRollup and StreamLogsPatternRollup are derived from each
	// logs_1m rollup, with the same source: per-minute counts without the
	// pattern (whose cardinality makes logs_1m large), and per-hour counts
	// by level, service and pattern only.
	StreamLogsPodRollup     = "logs_1m_pods"
	StreamLogsPatternRollup = "logs_1h_patterns"

	// StreamAIContent holds LLM prompts and responses a project chose to
	// keep (aicontent), with their own short retention.
	StreamAIContent = "ai_content"
	// AIContentScope marks the items aicontent builds for StreamAIContent.
	AIContentScope = "obzly.ai_content"

	// StreamRUM holds visitors' browser events (features/rum), with their own
	// retention; RUMScope marks the items its receiver builds.
	StreamRUM = "rum"
	RUMScope  = "obzly.rum"

	// Claude Code's OTel instrumentation scope, flattened into fields at ingest.
	claudeCodeScope = "com.anthropic.claude_code"
)

// LogSchemaStreams are the streams stored with the logs schema.
var LogSchemaStreams = []string{StreamLogs, StreamAILogs, StreamAIContent, StreamRUM}

// aiEventPrefixes: event names routed to StreamAILogs.
var aiEventPrefixes = []string{"codex.", "gemini_cli.", "gen_ai.evaluation."}

// LogRollupStreams are the logs stream's rollup streams: built by its
// compactor, uploaded and deleted with it.
var LogRollupStreams = []string{StreamLogsRollup, StreamLogsPodRollup, StreamLogsPatternRollup}

// StreamOf is the logs-schema stream a log item belongs in.
func StreamOf(item *LogItem) string {
	scope, _ := item.Fields["scope_name"].(string)
	if scope == AIContentScope {
		return StreamAIContent
	}
	if scope == RUMScope {
		return StreamRUM
	}
	if IsAIEvent(item) {
		return StreamAILogs
	}
	return StreamLogs
}

// HasReservedScope: the item carries a scope only Obzly's own code may set,
// because it picks the item's stream.
func HasReservedScope(item *LogItem) bool {
	scope, _ := item.Fields["scope_name"].(string)
	return scope == AIContentScope || scope == RUMScope
}

// IsAIEvent reports whether a log item belongs in StreamAILogs: Claude
// Code's events by scope, Codex CLI, Gemini CLI and GenAI evaluation
// events by event name.
func IsAIEvent(item *LogItem) bool {
	scope, _ := item.Fields["scope_name"].(string)
	if strings.HasPrefix(scope, claudeCodeScope) {
		return true
	}
	return IsAIEventName(EventName(item))
}

// IsAIEventName: an event name of a coding agent or a GenAI evaluation.
func IsAIEventName(name string) bool {
	for _, prefix := range aiEventPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// EventName is the item's OTel event name (event.name, stored event_name).
func EventName(item *LogItem) string {
	name, _ := item.Fields["event_name"].(string)
	return name
}

// SplitStreams groups a batch by stream (StreamOf), keeping per-project
// grouping; streams without items are left out.
func SplitStreams(batch map[uuid.UUID][]*LogItem) map[string]map[uuid.UUID][]*LogItem {
	split := map[string]map[uuid.UUID][]*LogItem{}
	for projectID, items := range batch {
		for _, item := range items {
			stream := StreamOf(item)
			if split[stream] == nil {
				split[stream] = map[uuid.UUID][]*LogItem{}
			}
			split[stream][projectID] = append(split[stream][projectID], item)
		}
	}
	return split
}
