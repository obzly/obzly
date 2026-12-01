package logs_receiving

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_PrettyFormatIfMessageJSON_WithDeeplyNestedJSON_KeepsMessageAsSent(t *testing.T) {
	service := &LogReceivingService{}
	// 20 KB that json.MarshalIndent turns into about 200 MB.
	message := strings.Repeat("[", 10_000) + strings.Repeat("]", 10_000)

	formatted := service.prettyFormatIfMessageJSON(message)

	require.Equal(t, message, formatted)
}

func Test_PrettyFormatIfMessageJSON_WithWideShallowJSON_StaysBounded(t *testing.T) {
	service := &LogReceivingService{}
	// Within the depth limit, but each element would gain a line of indentation.
	message := strings.Repeat("[", 30) + strings.Repeat("1,", 5_000) + "1" + strings.Repeat("]", 30)

	formatted := service.prettyFormatIfMessageJSON(message)

	require.LessOrEqual(t, len(formatted), len(message)*maxPrettyJSONGrowth+prettyJSONSlack)
}

func Test_PrettyFormatIfMessageJSON_WithOrdinaryJSON_IndentsIt(t *testing.T) {
	service := &LogReceivingService{}

	formatted := service.prettyFormatIfMessageJSON(`{"user":{"id":7,"roles":["admin","dev"]},"msg":"signed in"}`)

	require.Equal(t, "{\n  \"msg\": \"signed in\",\n  \"user\": {\n    \"id\": 7,\n    \"roles\": [\n      \"admin\",\n      \"dev\"\n    ]\n  }\n}", formatted)
}
