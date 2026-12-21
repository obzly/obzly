package logs_receiving

import (
	"math"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ProcessLogItems_WithUnknownLevel_KeptAsInfoWithTheOriginal(t *testing.T) {
	stored := processOne(t, &projects_models.Project{}, LogItemRequestDTO{Level: "gold", Message: "tier=GOLD"})

	assert.Equal(t, logs_core.LogLevelInfo, stored.Level)
	assert.Equal(t, "gold", stored.Fields[FieldOriginalLevel])
}

func Test_ProcessLogItems_WithoutLevel_KeptAsInfo(t *testing.T) {
	stored := processOne(t, &projects_models.Project{}, LogItemRequestDTO{Message: "no level"})

	assert.Equal(t, logs_core.LogLevelInfo, stored.Level)
	assert.NotContains(t, stored.Fields, FieldOriginalLevel)
}

func Test_ProcessLogItems_WithFieldsWithoutAValue_StoredWithoutThem(t *testing.T) {
	stored := processOne(t, &projects_models.Project{}, LogItemRequestDTO{
		Message: "m",
		Fields:  map[string]any{"user_id": nil, "region": "", "attempts": float64(0), "cached": false},
	})

	assert.Equal(t, map[string]any{"region": "", "attempts": "0", "cached": "false"}, stored.Fields)
}

// Empty messages are still refused: ingesting them crashed before.
func Test_ProcessLogItems_WithEmptyMessage_OnlyThatItemRefused(t *testing.T) {
	service := &LogReceivingService{}
	projectID := uuid.New()
	request := &SubmitLogsRequestDTO{Logs: []LogItemRequestDTO{
		{Level: logs_core.LogLevelInfo, Message: " \n\t"},
		{Level: "gold", Message: "kept"},
	}}

	sizes, ids := encodeRequest(projectID, request.Logs)
	stored, errors, _, _ := service.processLogItems(
		request.Logs, sizes, &projects_models.Project{}, projectID, "", ids,
	)

	require.Len(t, stored, 1)
	assert.Equal(t, "kept", stored[0].Message)
	require.Len(t, errors, 1)
	assert.Equal(t, LogSubmissionError{Index: 0, Message: logs_core.ErrorMessageEmpty}, errors[0])
}

func Test_ProcessLogItems_OverTheSizeLimit_MessageCutToFitAndKept(t *testing.T) {
	project := &projects_models.Project{IsRateLimitingEnabled: true, MaxLogSizeKB: 4}
	message := strings.Repeat("é", 4*1024) // 8 KB, two bytes a character

	stored := processOne(t, project, LogItemRequestDTO{Level: logs_core.LogLevelInfo, Message: message})

	assert.LessOrEqual(t, len(stored.Message), 4*1024)
	assert.Greater(t, len(stored.Message), 3*1024)
	assert.True(t, strings.HasPrefix(message, stored.Message), "cut on a character boundary")
	assert.Equal(t, "8192", stored.Fields[FieldTruncatedBytes])
}

func Test_ProcessLogItems_WithFutureOrUnstorableTimestamp_StoredAtArrival(t *testing.T) {
	for _, timestamp := range []string{
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		"1000-01-01T00:00:00Z",
	} {
		before := time.Now().UTC()
		stored := processOne(t, &projects_models.Project{}, LogItemRequestDTO{
			Level: logs_core.LogLevelInfo, Message: "clock skew", Timestamp: timestamp,
		})

		assert.False(t, stored.Timestamp.Before(before), timestamp)
		assert.False(t, stored.Timestamp.After(time.Now().UTC()), timestamp)
		assert.Equal(t, timestamp, stored.Fields[FieldOriginalTimestamp])
	}
}

func Test_ProcessLogItems_WithNaNAttribute_Kept(t *testing.T) {
	stored := processOne(t, &projects_models.Project{}, LogItemRequestDTO{
		Level: logs_core.LogLevelInfo, Message: "ratio", Fields: map[string]any{"ratio": math.NaN()},
	})

	assert.Equal(t, "ratio", stored.Message)
}

func Test_ProcessLogItems_JSONMessage_FieldsOnlyWhenTheProjectParsesJSON(t *testing.T) {
	item := LogItemRequestDTO{
		Level:   logs_core.LogLevelInfo,
		Message: `{"message":"route chosen","purchaseId":"5f2b9c0e8a1d4e7f9b3c2a10","selectedMid":"MID-204"}`,
	}

	plain := processOne(t, &projects_models.Project{}, item)
	assert.NotContains(t, plain.Fields, "purchaseId")

	parsed := processOne(t, &projects_models.Project{ParseJSONMessages: true}, item)
	assert.Equal(t, "5f2b9c0e8a1d4e7f9b3c2a10", parsed.Fields["purchaseId"])
	assert.Equal(t, "MID-204", parsed.Fields["selectedMid"])
	assert.NotContains(t, parsed.Fields, "message", "the message column already has it")
	assert.Contains(t, parsed.Message, "5f2b9c0e8a1d4e7f9b3c2a10", "the message is kept whole")
}

func Test_ProcessLogItems_KVMessage_FieldsOnlyWhenTheProjectParsesKV(t *testing.T) {
	item := LogItemRequestDTO{
		Level:   logs_core.LogLevelInfo,
		Message: "Routing done purchaseId=5f2b9c0e8a1d4e7f9b3c2a10, rule=EU-cards mid=MID-204",
	}

	plain := processOne(t, &projects_models.Project{}, item)
	assert.NotContains(t, plain.Fields, "purchaseId")

	parsed := processOne(t, &projects_models.Project{ParseKVMessages: true}, item)
	assert.Equal(t, "5f2b9c0e8a1d4e7f9b3c2a10", parsed.Fields["purchaseId"])
	assert.Equal(t, "EU-cards", parsed.Fields["rule"])
	assert.Equal(t, "MID-204", parsed.Fields["mid"])
}

func Test_ProcessLogItems_ParsedKeys_NeverReplaceTheLogsAttributes(t *testing.T) {
	stored := processOne(t, &projects_models.Project{ParseJSONMessages: true}, LogItemRequestDTO{
		Level:   logs_core.LogLevelInfo,
		Message: `{"service_name":"from-message","purchaseId":"abc"}`,
		Fields:  map[string]any{"service.name": "checkout"},
	})

	assert.Equal(t, "checkout", stored.Fields["service_name"])
	assert.Equal(t, "abc", stored.Fields["purchaseId"])
}

func Test_ProcessLogItems_WithoutLevel_TakesTheJSONMessagesLevelWhenParsingJSON(t *testing.T) {
	item := LogItemRequestDTO{
		Message: `{"applicationName":"checkout","level":"DEBUG","message":"Completed 401 UNAUTHORIZED"}`,
	}

	parsed := processOne(t, &projects_models.Project{ParseJSONMessages: true}, item)
	assert.Equal(t, logs_core.LogLevelDebug, parsed.Level)
	assert.NotContains(t, parsed.Fields, "level", "the level column has it")

	plain := processOne(t, &projects_models.Project{}, item)
	assert.Equal(t, logs_core.LogLevelInfo, plain.Level)
}

func Test_ProcessLogItems_WithSentLevel_KeepsItOverTheJSONMessagesLevel(t *testing.T) {
	stored := processOne(t, &projects_models.Project{ParseJSONMessages: true}, LogItemRequestDTO{
		Level:   logs_core.LogLevelWarn,
		Message: `{"level":"DEBUG","message":"done"}`,
	})

	assert.Equal(t, logs_core.LogLevelWarn, stored.Level)
}

func Test_ProcessLogItems_WithoutLevel_UnknownJSONLevelKeptAsInfo(t *testing.T) {
	stored := processOne(t, &projects_models.Project{ParseJSONMessages: true}, LogItemRequestDTO{
		Message: `{"level":"gold","message":"tier"}`,
	})

	assert.Equal(t, logs_core.LogLevelInfo, stored.Level)
	assert.NotContains(t, stored.Fields, FieldOriginalLevel, "the sender sent no level")
}

func processOne(t *testing.T, project *projects_models.Project, item LogItemRequestDTO) *logs_core.LogItem {
	t.Helper()
	service := &LogReceivingService{}
	projectID := uuid.New()
	request := &SubmitLogsRequestDTO{Logs: []LogItemRequestDTO{item}}

	sizes, ids := encodeRequest(projectID, request.Logs)
	stored, errors, _, _ := service.processLogItems(request.Logs, sizes, project, projectID, "", ids)

	require.Empty(t, errors)
	require.Len(t, stored, 1, "the item is kept")
	return stored[0]
}

// The refused items go to the ingestion status as sent, with normalized field names, so their
// source can be identified.
func Test_RefusedLogs_RefusedItemsAsSent_FieldsNormalized(t *testing.T) {
	at := time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)
	items := []LogItemRequestDTO{
		{Message: "kept"},
		{Message: "  ", Level: "info", Timestamp: at, Fields: map[string]any{"k8s.pod.name": "web-1"}},
	}

	refused := refusedLogs(items, []LogSubmissionError{
		{Index: 1, Message: logs_core.ErrorMessageEmpty}, {Index: 9, Message: logs_core.ErrorMessageEmpty},
	})

	require.Len(t, refused[logs_core.ErrorMessageEmpty], 1)
	item := refused[logs_core.ErrorMessageEmpty][0]
	assert.Equal(t, "  ", item.Message)
	assert.Equal(t, "2026-12-04T05:00:00Z", item.Timestamp)
	assert.Equal(t, "web-1", item.Fields["k8s_pod_name"])
}
