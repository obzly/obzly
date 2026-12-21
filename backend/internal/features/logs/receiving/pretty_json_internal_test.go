package logs_receiving

import (
	"strings"
	"testing"

	logs_core "obzly/internal/features/logs/core"

	"github.com/stretchr/testify/require"
)

func Test_FormatMessage_WithDeeplyNestedJSON_KeepsMessageAsSent(t *testing.T) {
	// 20 KB that json.MarshalIndent turns into about 200 MB.
	message := strings.Repeat("[", 10_000) + strings.Repeat("]", 10_000)

	formatted, _, _ := formatMessage(message, false, false, true)

	require.Equal(t, message, formatted)
}

func Test_FormatMessage_WithWideShallowJSON_StaysBounded(t *testing.T) {
	// Within the depth limit, but each element would gain a line of indentation.
	message := strings.Repeat("[", 30) + strings.Repeat("1,", 5_000) + "1" + strings.Repeat("]", 30)

	formatted, _, _ := formatMessage(message, false, false, true)

	require.LessOrEqual(t, len(formatted), len(message)*logs_core.MaxIndentedJSONGrowth+logs_core.IndentedJSONSlack)
}

func Test_FormatMessage_WithOrdinaryJSON_IndentsIt(t *testing.T) {
	formatted, _, _ := formatMessage(`{"user":{"id":7,"roles":["admin","dev"]},"msg":"signed in"}`, false, false, true)

	require.Equal(t, "{\n  \"msg\": \"signed in\",\n  \"user\": {\n    \"id\": 7,\n    \"roles\": [\n      \"admin\",\n      \"dev\"\n    ]\n  }\n}", formatted)
}
