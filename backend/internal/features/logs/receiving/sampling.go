package logs_receiving

import (
	"slices"
	"strings"

	"obzly/internal/features/ingestion"
	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"
	obzly_sampling "obzly/internal/util/sampling"
)

// droppedPerRateLimited: this many dropped lines take one line of the
// project's rate limit. They aren't stored, but reading them still costs CPU,
// which the limit protects too.
const droppedPerRateLimited = 10

// statusNames end the names of the fields a request's HTTP status arrives in,
// in lower case: status, http_response_status_code, res_statusCode,
// upstream_status, DownstreamStatus.
var statusNames = []string{"status", "status_code", "statuscode", "response_code", "responsecode"}

// exceptionFields are OpenTelemetry's for an exception recorded on a log.
var exceptionFields = []string{"exception_type", "exception_message", "exception_stacktrace"}

// failureWords in a message keep its line. "failed" and "error" are not here:
// they are in plenty of harmless text ("0 failed").
var failureWords = []string{"panic", "fatal", "traceback", "exception"}

// emptyValues after a failure word used as a key say nothing went wrong
// ("exception": null).
var emptyValues = []string{"null", "nil", "none", "false", "0"}

// sampleLogs applies the project's log sampling rules: the first rule matching
// a log's source, level and pattern sets the rate, decided by trace id when present
// (so a trace's logs go together, as with trace sampling), else by log id. A
// line that tells of a failure is kept whatever the rule, and so are AI usage
// events: they are counted for cost, not searched as logs. counts is what each
// rule did (nil when none matched).
func sampleLogs(
	logs []*logs_core.LogItem, rules projects_models.LogSampleRules,
) (kept []*logs_core.LogItem, counts []ingestion.SampledCount) {
	if len(rules) == 0 {
		return logs, nil
	}
	kept = make([]*logs_core.LogItem, 0, len(logs))
	for _, log := range logs {
		service, _ := log.Fields["service_name"].(string)
		index, olderPattern := rules.Match(projects_models.SampledLog{
			Service: service, Level: string(log.Level),
			IsSource: func(source string) bool {
				pod, _ := log.Fields["k8s_pod_name"].(string)
				return logs_core.IsSourceWithoutService(source, pod)
			},
			PatternHashes: log.PatternHashes,
		})
		if index < 0 || logs_core.StreamOf(log) != logs_core.StreamLogs {
			kept = append(kept, log)
			continue
		}
		if counts == nil {
			counts = make([]ingestion.SampledCount, len(rules))
		}
		counts[index].Matched++
		counts[index].OlderPattern = counts[index].OlderPattern || olderPattern
		key := log.TraceID
		if key == "" {
			key = log.ID.String()
		}
		rate := rules[index].Rate
		if rate >= 1 || obzly_sampling.Keep(key, rate) || tellsOfFailure(log) {
			kept = append(kept, log)
		} else {
			counts[index].Removed++
		}
	}
	return kept, counts
}

// rateLimitCost is what a batch takes from the project's rate limit.
func rateLimitCost(kept, dropped int) int {
	return max(kept+dropped/droppedPerRateLimited, min(dropped, 1))
}

// tellsOfFailure: the log is a request answered with 500 or more, or its text
// names a crash. Lines without a level, or with a wrong one, are stored as
// info, so a rule for info lines matched them.
func tellsOfFailure(log *logs_core.LogItem) bool {
	for field, value := range log.Fields {
		if text, ok := value.(string); ok && isServerError(text) && isStatusField(field) {
			return true
		}
	}
	for _, field := range exceptionFields {
		if value, _ := log.Fields[field].(string); value != "" {
			return true
		}
	}
	return namesFailure(log.Message) || (mayNameServerError(log.Message) && log.HasServerErrorStatus())
}

func isStatusField(field string) bool {
	field = strings.ToLower(field)
	return slices.ContainsFunc(statusNames, func(name string) bool { return strings.HasSuffix(field, name) })
}

// isServerError: value starts with a status of 500 or more ("502",
// "503 Service Unavailable").
func isServerError(value string) bool {
	return len(value) >= 3 && value[0] >= '5' && isDigit(value[0]) && isDigit(value[1]) && isDigit(value[2]) &&
		(len(value) == 3 || value[3] == ' ')
}

// mayNameServerError spares the pattern rules for a text without a number
// from 500 to 599.
func mayNameServerError(text string) bool {
	for i := 0; ; {
		next := strings.IndexByte(text[i:], '5')
		if next < 0 {
			return false
		}
		at := i + next
		i = at + 1
		if at+2 < len(text) && isDigit(text[at+1]) && isDigit(text[at+2]) &&
			(at == 0 || !isWordByte(text[at-1])) && (at+3 == len(text) || !isWordByte(text[at+3])) {
			return true
		}
	}
}

// namesFailure: text has one of failureWords in any case, also inside a word
// (NullPointerException), and not as a key without a value.
func namesFailure(text string) bool {
	for i := 0; i < len(text); i++ {
		for _, word := range failureWords {
			if text[i]|0x20 == word[0] && i+len(word) <= len(text) && strings.EqualFold(text[i:i+len(word)], word) &&
				!isEmptyKey(text[i+len(word):]) {
				return true
			}
		}
	}
	return false
}

// isEmptyKey: after is what follows a word that is a key (or its start) with
// an empty value: `": null`, `s=0`, `_text: ""`.
func isEmptyKey(after string) bool {
	i := 0
	for i < len(after) && isWordByte(after[i]) {
		i++
	}
	after = strings.TrimLeft(after[i:], `"'`)
	after = strings.TrimLeft(after, " ")
	if after == "" || (after[0] != ':' && after[0] != '=') {
		return false
	}
	value := strings.TrimLeft(after[1:], " ")
	if strings.HasPrefix(value, `""`) || strings.HasPrefix(value, `''`) {
		return true
	}
	value = strings.TrimLeft(value, `"'`)
	for _, empty := range emptyValues {
		if len(value) >= len(empty) && strings.EqualFold(value[:len(empty)], empty) &&
			(len(value) == len(empty) || !isWordByte(value[len(empty)])) {
			return true
		}
	}
	return false
}

func isWordByte(b byte) bool {
	return isDigit(b) || b == '_' || (b|0x20 >= 'a' && b|0x20 <= 'z')
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
