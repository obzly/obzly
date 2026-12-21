package logs_receiving

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"
	"obzly/internal/ingest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Row ids come from the request as sent: encoding it item by item must give
// the ids encoding it whole gave before 1.3.5, or a batch resent across the
// upgrade would be stored twice.
func Test_EncodeRequest_TimestampedBatch_SameRowIDsAsTheWholeRequest(t *testing.T) {
	projectID := uuid.New()
	items := benchRequestItems(3)
	whole, err := json.Marshal(items)
	require.NoError(t, err)
	want := ingest.NewRowIDs(projectID, whole)

	_, got := encodeRequest(projectID, items)

	for range items {
		assert.Equal(t, want.Next(), got.Next())
	}
}

func Test_EncodeRequest_FieldSentAsNull_DroppedAndNotSized(t *testing.T) {
	items := []LogItemRequestDTO{
		{Message: "m", Fields: map[string]any{"region": "eu", "user_id": nil}},
		{Message: "m", Fields: map[string]any{"region": "eu"}},
	}

	sizes, _ := encodeRequest(uuid.New(), items)

	assert.Equal(t, map[string]any{"region": "eu"}, items[0].Fields)
	assert.Equal(t, sizes[1], sizes[0])
}

func Test_FormatMessage_Compact_KeepsJSONAsSentWithItsFieldsAndLevel(t *testing.T) {
	message := `{"level":"warn","user":{"id":7},"msg":"slow"}`

	formatted, fields, level := formatMessage("  "+message+"\n", true, false, false)

	assert.Equal(t, message, formatted)
	assert.Equal(t, "7", fields["user_id"])
	assert.Equal(t, "warn", level)
}

func Test_ProcessLogItems_WithCompactJSONMessages_StoredAsSent(t *testing.T) {
	restore := compactJSONMessages
	compactJSONMessages = func() bool { return true }
	defer func() { compactJSONMessages = restore }()
	message := `{"user":{"id":7},"msg":"signed in"}`

	stored := processOne(t, &projects_models.Project{}, LogItemRequestDTO{Message: message})

	assert.Equal(t, message, stored.Message)
}

// The setting changes how a JSON message is stored, never its pattern hash
// (the worker's pattern_hash column, sampling rules, Live Tail filters).
func Test_ProcessLogItems_CompactOrIndented_SamePatternHash(t *testing.T) {
	restore := compactJSONMessages
	defer func() { compactJSONMessages = restore }()
	project := &projects_models.Project{ParseJSONMessages: true}
	for _, message := range []string{
		`{"level":"warn","user":{"id":7},"msg":"slow query took 812ms"}`,
		`{"level": "warn", "user": {"id": 7}, "msg": "slow query took 812ms"}`,
		"{\n    \"msg\": \"slow query took 812ms\",\n    \"user\": {\"id\": 7}\n}",
		"plain text 42",
	} {
		compactJSONMessages = func() bool { return false }
		indented := processOne(t, project, LogItemRequestDTO{Message: message})
		compactJSONMessages = func() bool { return true }
		asSent := processOne(t, project, LogItemRequestDTO{Message: message})

		assert.Equal(t, message, asSent.Message)
		assert.False(t, indented.JSONAsSent, message)
		assert.Equal(t, indented.PatternHash(), asSent.PatternHash(), message)
		assert.Equal(t, indented.PatternHashes(), asSent.PatternHashes(), message)
	}
}

// Live Tail sends the JSON the broker got rather than encoding it again.
func Test_WithoutAIEvents_KeepsTheJSONOfTheItemsItKeeps(t *testing.T) {
	items := []*logs_core.LogItem{
		{Message: "kept"},
		{Message: "tool call", Fields: map[string]any{"scope_name": "com.anthropic.claude_code"}},
		{Message: "kept too"},
	}
	encoded := [][]byte{[]byte("a"), []byte("b"), []byte("c")}

	kept, keptEncoded := withoutAIEvents(items, encoded)

	require.Len(t, kept, len(keptEncoded))
	for i, item := range kept {
		assert.Equal(t, encoded[indexOf(items, item)], keptEncoded[i])
	}
	_, none := withoutAIEvents(items, nil)
	assert.Nil(t, none)
}

// Benchmark_ReceivePath_10k is a REST batch of 10,000 logs (a third of them
// JSON messages) from arrival to the bytes published, Live Tail included.
// Before 1.3.5 (encoded three times, normalized twice): about 140 ms,
// 121.5 MB and 1.71M allocations per batch on an M5 Pro.
func Benchmark_ReceivePath_10k(b *testing.B) {
	for _, compact := range []bool{false, true} {
		b.Run(fmt.Sprintf("compact=%t", compact), func(b *testing.B) {
			restore := compactJSONMessages
			compactJSONMessages = func() bool { return compact }
			defer func() { compactJSONMessages = restore }()
			service := &LogReceivingService{}
			project := &projects_models.Project{ParseJSONMessages: true}
			projectID := uuid.New()
			var stored int
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				request := &SubmitLogsRequestDTO{Logs: benchRequestItems(10_000)}
				b.StartTimer()
				sizes, ids := encodeRequest(projectID, request.Logs)
				valid, _, _, _ := service.processLogItems(request.Logs, sizes, project, projectID, "", ids)
				encoded, err := ingest.EncodeItems(valid)
				if err != nil {
					b.Fatal(err)
				}
				_, _ = withoutAIEvents(valid, encoded)
				stored = 0
				for _, item := range valid {
					stored += len(item.Message)
				}
			}
			b.ReportMetric(float64(stored), "msgbytes")
		})
	}
}

func benchRequestItems(n int) []LogItemRequestDTO {
	items := make([]LogItemRequestDTO, n)
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for i := range items {
		fields := map[string]any{
			"k8s_pod_name": fmt.Sprintf("checkout-%d", i%50), "k8s_namespace_name": "shop",
			"service_name": "checkout", "host_name": "node-7", "scope_name": "app",
			"http_status": float64(200 + i%5), "user_id": fmt.Sprintf("u%06d", i), "region": "eu-west-1",
		}
		message := fmt.Sprintf("GET /api/orders/%d took %dms", i, i%300)
		if i%3 == 0 {
			message = fmt.Sprintf(`{"level":"info","msg":"order placed","order":{"id":%d,"items":[1,2,3],`+
				`"total":%d.5},"user":"u%06d","trace":"abc%d"}`, i, i, i, i)
		}
		items[i] = LogItemRequestDTO{
			Level: "info", Message: message, Timestamp: at.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano),
			Fields: fields, TraceID: "0af7651916cd43dd8448eb211c80319c",
		}
	}
	return items
}

func indexOf(items []*logs_core.LogItem, item *logs_core.LogItem) int {
	for i, candidate := range items {
		if candidate == item {
			return i
		}
	}
	return -1
}
