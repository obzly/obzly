package logs_receiving

import (
	"fmt"
	logs_core "obzly/internal/features/logs/core"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_FormatMessage_WithLongNumericID_KeepsEveryDigit(t *testing.T) {
	message := `{"transactionId":1234567890123456789,"amount":10.50}`

	formatted, fields, _ := formatMessage(message, true, false, true)

	assert.Contains(t, formatted, "1234567890123456789")
	assert.Contains(t, formatted, "10.50")
	assert.Equal(t, "1234567890123456789", fields["transactionId"])
	assert.Equal(t, "10.50", fields["amount"])
}

func Test_FormatMessage_WithScalarJSON_KeepsMessageAsSent(t *testing.T) {
	for _, message := range []string{"1e3", "1.0", `"quoted"`, "true"} {
		formatted, fields, _ := formatMessage(message, true, true, true)

		assert.Equal(t, message, formatted)
		assert.Empty(t, fields)
	}
}

func Test_JSONMessageFields_FlattensNestedObjectsToThreeLevels(t *testing.T) {
	value, ok := logs_core.DecodeJSONMessage(`{
		"routing": {"rule": "EU-cards", "candidates": [{"mid": "MID-1", "weight": 70}, {"mid": "MID-2", "weight": 30}],
			"selected": {"mid": "MID-1", "why": {"code": "weight"}}},
		"skipped": null, "retry": false
	}`)
	require.True(t, ok)

	fields := jsonMessageFields(value)

	assert.Equal(t, "EU-cards", fields["routing_rule"])
	assert.Equal(t, `[{"mid":"MID-1","weight":70},{"mid":"MID-2","weight":30}]`, fields["routing_candidates"])
	assert.Equal(t, "MID-1", fields["routing_selected_mid"])
	assert.Equal(t, `{"code":"weight"}`, fields["routing_selected_why"], "the fourth level stays JSON")
	assert.Equal(t, "false", fields["retry"])
	assert.NotContains(t, fields, "skipped")
}

func Test_JSONMessageFields_CapsKeysAndValueSize(t *testing.T) {
	var pairs []string
	for i := range 100 {
		pairs = append(pairs, fmt.Sprintf(`"k%03d":"v"`, i))
	}
	pairs = append(pairs, fmt.Sprintf(`"a_long":"%s"`, strings.Repeat("x", 5000)))
	value, ok := logs_core.DecodeJSONMessage("{" + strings.Join(pairs, ",") + "}")
	require.True(t, ok)

	fields := jsonMessageFields(value)

	assert.Len(t, fields, maxParsedFields)
	assert.Len(t, fields["a_long"], maxParsedValueBytes)
}

func Test_KVMessageFields_TakesPairsButNotURLQueries(t *testing.T) {
	fields := kvMessageFields(
		`GET https://shop.example.com/pay?order=7&step=2 done purchaseId=abc123 [rule="EU cards"] (mid=MID-9) ` +
			`note='two words' level=info`,
	)

	assert.Equal(t, "abc123", fields["purchaseId"])
	assert.Equal(t, "EU cards", fields["rule"])
	assert.Equal(t, "MID-9", fields["mid"])
	assert.Equal(t, "two words", fields["note"])
	assert.NotContains(t, fields, "order")
	assert.NotContains(t, fields, "step")
	assert.NotContains(t, fields, "level", "the level column already has it")
}

func Test_KVMessageFields_FirstValueWinsAndNamesAreNormalized(t *testing.T) {
	fields := kvMessageFields("http.status=200 http.status=500 request-id=r1")

	assert.Equal(t, "200", fields["http_status"])
	assert.Equal(t, "r1", fields["request_id"])
}

func Test_FormatMessage_JSONMessage_IsNotReadForKVPairs(t *testing.T) {
	_, fields, _ := formatMessage(`{"note":"a=b"}`, false, true, true)

	assert.Empty(t, fields)
}

func Test_JSONMessageLevel_FindsTheLevelKeyTheLoggerUses(t *testing.T) {
	cases := map[string]string{
		`{"level":"DEBUG","message":"Completed 401 UNAUTHORIZED"}`: "DEBUG",
		`{"Level":"Warning","MessageTemplate":"slow"}`:             "Warning",
		`{"severity":"ERROR"}`:                                     "ERROR",
		`{"levelname":"INFO","name":"worker"}`:                     "INFO",
		`{"log.level":"warn"}`:                                     "warn",
		`{"log":{"level":"error","logger":"app"}}`:                 "error",
		`{"level":20,"msg":"pino"}`:                                "debug",
		`{"level":35}`:                                             "",
		`{"level":"","severity":"WARN"}`:                           "WARN",
		`{"message":"no level"}`:                                   "",
		`[{"level":"DEBUG"}]`:                                      "",
	}
	for message, expected := range cases {
		value, ok := logs_core.DecodeJSONMessage(message)
		require.True(t, ok, message)
		assert.Equal(t, expected, jsonMessageLevel(value), message)
	}
}

func Test_FormatMessage_JSONLevel_OnlyWhenTheProjectParsesJSON(t *testing.T) {
	message := `{"level":"DEBUG","message":"done"}`

	_, _, level := formatMessage(message, true, false, true)
	assert.Equal(t, "DEBUG", level)

	_, _, level = formatMessage(message, false, true, true)
	assert.Empty(t, level)
}
