package logs_core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jsonLogs are JSON messages as loggers send them: compact (Go, pino,
// logback), with spaces after ":" and "," (Python's json.dumps), and
// indented by the sender in its own key order.
var jsonLogs = map[string]string{
	"compact": `{"level":"info","ts":"2026-11-20T05:03:27.123Z","msg":"request completed","method":"GET",` +
		`"path":"/api/v1/orders/ORD-00412233","status":200,"duration_ms":12.4,"user_id":4821331}`,
	"spaced": `{"level": "error", "logger": "billing.worker", "message": "payment failed for order 4417", ` +
		`"customer": {"name": "Contoso Ltd", "email": "ap@contoso.example.com"}, "retries": [1, 2, 4]}`,
	"indented by the sender": "{\n    \"service\": \"checkout\",\n    \"event\": \"CART_UPDATED\",\n" +
		"    \"items\": [\n        {\"sku\": \"SKU-7731\", \"qty\": 2}\n    ],\n    \"total\": 129.95\n}",
	"array":         `[{"id":1,"ok":true},{"id":2,"ok":false,"error":"timeout after 30s"}]`,
	"html and utf8": `{"msg":"<b>caf\u00e9</b> & más","path":"/a?b=1&c=2","emoji":"✓"}`,
	"long numbers":  `{"transactionId":1234567890123456789,"amount":10.50,"ratio":1e3,"neg":-0.0}`,
	"duplicate key": `{"a":1,"a":2,"b":null}`,
}

// Test_PatternHash_JSONKeptAsSent_SameAsIndented: a JSON message stored as
// sent (INGEST_COMPACT_JSON_MESSAGES) keeps the pattern hash it gets stored
// indented, as before 1.3.5, so patterns, sampling rules and pattern alerts
// don't split across the setting. Without re-indenting, every one differs.
func Test_PatternHash_JSONKeptAsSent_SameAsIndented(t *testing.T) {
	for name, sent := range jsonLogs {
		value, ok := DecodeJSONMessage(sent)
		require.True(t, ok, name)
		indented := IndentJSONMessage(sent, value)
		require.NotEqual(t, sent, indented, name)
		storedIndented := &LogItem{Message: indented}
		storedAsSent := &LogItem{Message: sent, JSONAsSent: true}

		assert.Equal(t, storedIndented.PatternHash(), storedAsSent.PatternHash(), name)
		assert.Equal(t, storedIndented.PatternHashes(), storedAsSent.PatternHashes(), name)
		assert.Equal(t, PatternHash(indented), PatternHash(sent), "read back from storage: %s", name)
		assert.Equal(t, MessagePattern(indented), MessagePattern(sent), name)
		assert.NotEqual(t,
			PatternHashOf(MessagePatternOf(indented, PatternVersion)),
			PatternHashOf(MessagePatternOf(sent, PatternVersion)),
			"the text as sent has a pattern of its own: %s", name)
	}
}

// Every stored indented message (and every one ingest kept as sent because
// indenting would grow it too much) must hash as it did before 1.3.5.
func Test_PatternText_StoredMessage_ComesBackUnchanged(t *testing.T) {
	stored := []string{
		"plain text",
		"{not json}",
		`{"open": "but cut`,
		`{"a":1} trailing`,
		"{}",
		"[]",
		"{\"invalid\":\"\xff\xfe\"}",
		strings.Repeat("[", 40) + strings.Repeat("]", 40),
		strings.Repeat("[", 30) + strings.Repeat("1,", 500) + "1" + strings.Repeat("]", 30),
	}
	for _, sent := range jsonLogs {
		value, _ := DecodeJSONMessage(sent)
		stored = append(stored, IndentJSONMessage(sent, value))
	}

	for _, message := range stored {
		formatted := message
		if value, ok := DecodeJSONMessage(message); ok {
			formatted = IndentJSONMessage(message, value)
		}
		assert.Equal(t, formatted, patternText(formatted), message)
		assert.Equal(t, PatternHashOf(MessagePatternOf(formatted, PatternVersion)), PatternHash(formatted), message)
	}
}

// The flag travels with the log to the worker and to Live Tail, where a
// pattern.hash filter then matches the log as a stored search does.
func Test_LogItem_JSONKeptAsSent_LiveTailMatchesItsPattern(t *testing.T) {
	sent := jsonLogs["compact"]
	value, _ := DecodeJSONMessage(sent)
	hash := PatternHash(IndentJSONMessage(sent, value))

	encoded, err := json.Marshal(&LogItem{Message: sent, JSONAsSent: true})
	require.NoError(t, err)
	var item LogItem
	require.NoError(t, json.Unmarshal(encoded, &item))
	query := &QueryNode{Type: QueryNodeTypeCondition, Condition: &ConditionNode{
		Field: PatternHashField, Operator: ConditionOperatorEquals, Value: hash,
	}}

	assert.True(t, Matches(query, &item))
	assert.Equal(t, hash, item.ToDTO().PatternHash)

	// A log from an API that indents (no flag) isn't decoded again.
	unflagged, err := json.Marshal(&LogItem{Message: "m"})
	require.NoError(t, err)
	assert.NotContains(t, string(unflagged), "jsonAsSent")
}

// BenchmarkLogItemPatternHash: the worker's pattern hash for a JSON log
// stored indented (default) and kept as sent (re-indented to hash it). On an
// M5 Pro: about 24 us and 29 us; the regexes dominate either way.
func BenchmarkLogItemPatternHash(b *testing.B) {
	sent := jsonLogs["compact"]
	value, _ := DecodeJSONMessage(sent)
	for name, item := range map[string]*LogItem{
		"indented": {Message: IndentJSONMessage(sent, value)},
		"as sent":  {Message: sent, JSONAsSent: true},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = item.PatternHash()
			}
		})
	}
}
