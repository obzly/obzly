package logs_receiving

import (
	"fmt"
	"testing"

	"obzly/internal/features/ingestion"
	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Log head sampling: the first rule matching a log's service and level sets
// its rate, a trace's logs share one decision, unmatched logs are kept.
func Test_SampleLogs_AppliesTheFirstMatchingRule_PerTrace(t *testing.T) {
	rules := projects_models.LogSampleRules{
		{Service: "checkout", Level: "debug", Rate: 0},
		{Service: "", Level: "info", Rate: 0.25},
	}
	var logs []*logs_core.LogItem
	add := func(service, level, traceID string) *logs_core.LogItem {
		log := &logs_core.LogItem{
			ID: uuid.New(), Level: logs_core.LogLevel(level), TraceID: traceID,
			Fields: map[string]any{"service_name": service},
		}
		logs = append(logs, log)
		return log
	}
	debugCheckout := add("checkout", "DEBUG", "")
	warn := add("checkout", "warn", "")
	debugOther := add("search", "debug", "")
	for i := range 400 {
		traceID := fmt.Sprintf("%032x", i*7919)
		add("search", "info", traceID)
		add("checkout", "info", traceID)
	}
	for range 2000 {
		add("search", "info", "")
	}

	kept, _ := sampleLogs(logs, rules)
	in := map[*logs_core.LogItem]bool{}
	for _, log := range kept {
		in[log] = true
	}
	require.False(t, in[debugCheckout], "rate 0 drops; levels match case-insensitively")
	require.True(t, in[warn], "no rule matches warn")
	require.True(t, in[debugOther], "the debug rule is for checkout only")

	byTrace := map[string][]bool{}
	untraced, untracedKept := 0, 0
	for _, log := range logs {
		if log.TraceID != "" {
			byTrace[log.TraceID] = append(byTrace[log.TraceID], in[log])
		} else if log.Level == "info" {
			untraced++
			if in[log] {
				untracedKept++
			}
		}
	}
	tracesKept := 0
	for traceID, decisions := range byTrace {
		require.Equal(t, decisions[0], decisions[1], "trace %s: its logs go together", traceID)
		if decisions[0] {
			tracesKept++
		}
	}
	require.InDelta(t, 0.25*400, tracesKept, 30)
	require.InDelta(t, 0.25*float64(untraced), untracedKept, 0.05*float64(untraced))
}

func Test_SampleLogs_NoRules_KeepsEverything(t *testing.T) {
	logs := []*logs_core.LogItem{{ID: uuid.New(), Level: "debug"}, {ID: uuid.New(), Level: "info"}}
	kept, counts := sampleLogs(logs, nil)
	require.Len(t, kept, 2)
	require.Nil(t, counts)
}

// A rule with a pattern (from Logs › Volume & noise) samples only that
// pattern's logs of its service and level; the rest of them are kept.
func Test_SampleLogs_RuleWithPattern_SamplesOnlyThatPattern(t *testing.T) {
	rules := projects_models.LogSampleRules{{
		Service: "web", Level: "info", Pattern: logs_core.PatternHash("GET /static/app.js 200 in 12 ms"), Rate: 0,
	}}
	static := &logs_core.LogItem{
		ID: uuid.New(), Level: "info", Message: "GET /static/app.js 200 in 48 ms", Fields: map[string]any{"service_name": "web"},
	}
	other := &logs_core.LogItem{
		ID: uuid.New(), Level: "info", Message: "order 42 confirmed", Fields: map[string]any{"service_name": "web"},
	}
	otherService := &logs_core.LogItem{
		ID: uuid.New(), Level: "info", Message: "GET /static/app.js 200 in 48 ms", Fields: map[string]any{"service_name": "api"},
	}
	kept, _ := sampleLogs([]*logs_core.LogItem{static, other, otherService}, rules)
	require.Equal(t, []*logs_core.LogItem{other, otherService}, kept)
}

// A rule saved with a pattern's version 1 hash still matches the logs that
// version 2 regrouped, and a rule with the version 2 hash matches them too.
func Test_SampleLogs_WhenARuleHasAVersion1PatternHash_StillMatchesRegroupedLogs(t *testing.T) {
	message := `order placed {"customer":"Ada Lovelace","city":"Contoso"}`
	require.NotEqual(t, logs_core.MessagePatternOf(message, 1), logs_core.MessagePattern(message))
	for _, hash := range []string{logs_core.PatternHashOf(logs_core.MessagePatternOf(message, 1)), logs_core.PatternHash(message)} {
		rules := projects_models.LogSampleRules{{Pattern: hash, Rate: 0}}
		log := &logs_core.LogItem{ID: uuid.New(), Level: logs_core.LogLevelInfo, Message: message}
		kept, _ := sampleLogs([]*logs_core.LogItem{log}, rules)
		require.Empty(t, kept, hash)
	}
	other := &logs_core.LogItem{ID: uuid.New(), Level: logs_core.LogLevelInfo, Message: "cache warmed"}
	rules := projects_models.LogSampleRules{{Pattern: logs_core.PatternHash(message), Rate: 0}}
	kept, _ := sampleLogs([]*logs_core.LogItem{other}, rules)
	require.Len(t, kept, 1)
}

func sampledOne(rule projects_models.LogSampleRule, log *logs_core.LogItem) bool {
	log.ID = uuid.New()
	if log.Level == "" {
		log.Level = logs_core.LogLevelInfo
	}
	kept, _ := sampleLogs([]*logs_core.LogItem{log}, projects_models.LogSampleRules{rule})
	return len(kept) == 1
}

// A 5xx request or a crash logged without a level is stored as info, so a
// rule that drops info lines matched it.
func Test_SampleLogs_WhenALineTellsOfAFailure_KeepsIt(t *testing.T) {
	dropInfo := projects_models.LogSampleRule{Level: "info", Rate: 0}
	for _, message := range []string{
		"GET /api/orders 500 in 12 ms",
		`203.0.113.7 - - [30/Dec/2026:10:11:12 +0000] "GET /orders/12 HTTP/1.1" 502 157 "-" "curl/8.5.0"`,
		`{"msg":"request done","status":503}`,
		`msg="request done" path=/orders status=504`,
		"panic: runtime error: index out of range",
		"Traceback (most recent call last):",
		"java.lang.NullPointerException: order is null",
		"FATAL could not open the ledger",
	} {
		require.True(t, sampledOne(dropInfo, &logs_core.LogItem{Message: message}), message)
	}
	for field, value := range map[string]string{
		"http_response_status_code": "500", "status": "503 Service Unavailable", "DownstreamStatus": "502",
		"res_statusCode": "500", "upstream_status": "504", "exception_type": "TimeoutError",
	} {
		require.True(
			t,
			sampledOne(dropInfo, &logs_core.LogItem{Message: "done", Fields: map[string]any{field: value}}),
			field,
		)
	}

	for _, message := range []string{
		"GET /api/orders 200 in 500 ms", "GET /api/orders 200 in 12 ms", "0 failed, 512 passed",
		`{"msg":"done","exception":null,"panics":0}`, "sync done exception= '' fatal=false", "took 5000 ms", "503 rows read",
	} {
		require.False(t, sampledOne(dropInfo, &logs_core.LogItem{Message: message}), message)
	}
	for field, value := range map[string]string{
		"status": "200", "status_code": "50012", "exception_type": "", "duration_ms": "500",
	} {
		require.False(
			t,
			sampledOne(dropInfo, &logs_core.LogItem{Message: "done", Fields: map[string]any{field: value}}),
			field,
		)
	}
}

// A pattern rule saved before 5xx had a pattern of its own keeps them too.
func Test_SampleLogs_WhenAnOlderPatternCoversEveryStatus_KeepsServerErrors(t *testing.T) {
	failed := "GET /api/orders/7 500 in 12 ms"
	rule := projects_models.LogSampleRule{
		Pattern: logs_core.PatternHashOf(logs_core.MessagePatternOf(failed, 3)),
		Rate:    0,
	}

	require.True(t, sampledOne(rule, &logs_core.LogItem{Message: failed}))
	require.False(t, sampledOne(rule, &logs_core.LogItem{Message: "GET /api/orders/7 200 in 12 ms"}))
}

// AI usage events never show in Logs: a rule for info lines cut tokens and cost.
func Test_SampleLogs_AIUsageEvents_AreNeverDropped(t *testing.T) {
	event := &logs_core.LogItem{
		Message: "api_request",
		Fields:  map[string]any{"scope_name": "com.anthropic.claude_code"},
	}
	require.Equal(t, logs_core.StreamAILogs, logs_core.StreamOf(event))
	require.True(t, sampledOne(projects_models.LogSampleRule{Level: "info", Rate: 0}, event))
}

func Test_SampleLogs_RuleForLogsWithoutAService_LeavesNamedServicesAlone(t *testing.T) {
	log := func(service, pod string) *logs_core.LogItem {
		fields := map[string]any{}
		if service != "" {
			fields["service_name"] = service
		}
		if pod != "" {
			fields["k8s_pod_name"] = pod
		}
		return &logs_core.LogItem{Message: "health check ok", Fields: fields}
	}
	const pod = "payments-api-5c8b6d7f9-m4tqz"
	workload := projects_models.LogSampleRule{Service: logs_core.SourceWithoutService(pod), Rate: 0}
	require.False(t, sampledOne(workload, log("", pod)))
	require.True(t, sampledOne(workload, log("payments-api", pod)), "it has a service name")
	require.True(t, sampledOne(workload, log("", "checkout-5c8b6d7f9-m4tqz")))
	require.True(t, sampledOne(workload, log("", "")))

	none := projects_models.LogSampleRule{Service: logs_core.NoServiceSource, Rate: 0}
	require.False(t, sampledOne(none, log("", "")))
	require.True(t, sampledOne(none, log("payments-api", "")))
	require.True(t, sampledOne(none, log("", pod)))

	named := projects_models.LogSampleRule{Service: "payments-api", Rate: 0}
	require.True(t, sampledOne(named, log("", pod)), "a rule for a service never took lines without one")
}

func Test_SampleLogs_CountsWhatEachRuleDid(t *testing.T) {
	message := `order placed {"customer":"Ada Lovelace","city":"Contoso"}`
	rules := projects_models.LogSampleRules{
		{Level: "debug", Rate: 0},
		{Pattern: logs_core.PatternHashOf(logs_core.MessagePatternOf(message, 1)), Rate: 0},
		{Service: "web", Rate: 1},
	}
	logs := []*logs_core.LogItem{
		{ID: uuid.New(), Level: "debug", Message: "a"},
		{ID: uuid.New(), Level: "debug", Message: "panic: b"},
		{ID: uuid.New(), Level: "info", Message: message},
		{ID: uuid.New(), Level: "info", Message: "c", Fields: map[string]any{"service_name": "web"}},
		{ID: uuid.New(), Level: "info", Message: "d"},
	}

	kept, counts := sampleLogs(logs, rules)

	require.Len(t, kept, 3)
	require.Equal(t, []ingestion.SampledCount{
		{Matched: 2, Removed: 1}, {Matched: 1, Removed: 1, OlderPattern: true}, {Matched: 1},
	}, counts)
}

func Test_RateLimitCost_ChargesKeptLinesAndATenthOfDroppedOnes(t *testing.T) {
	require.Equal(t, 0, rateLimitCost(0, 0))
	require.Equal(t, 1, rateLimitCost(0, 9))
	require.Equal(t, 25, rateLimitCost(5, 200))
	for total := range 60 {
		for dropped := range total + 1 {
			require.LessOrEqual(t, rateLimitCost(0, total), rateLimitCost(total-dropped, dropped),
				"the check before converting never refuses what the limit takes")
		}
	}
}

func Benchmark_SampleLogs_5k(b *testing.B) {
	logs := make([]*logs_core.LogItem, 5000)
	for i := range logs {
		logs[i] = &logs_core.LogItem{
			ID:    uuid.New(),
			Level: logs_core.LogLevelInfo,
			Message: fmt.Sprintf(
				`GET /api/orders/%d 200 in %d ms for customer c-%d, cache miss, region eu-west-1`,
				i,
				i%900,
				i,
			),
			Fields: map[string]any{"k8s_pod_name": "payments-api-5c8b6d7f9-m4tqz", "k8s_namespace_name": "shop"},
		}
	}
	for name, rule := range map[string]projects_models.LogSampleRule{
		"other-service": {Service: "web", Rate: 0},
		"other-level":   {Level: "debug", Rate: 0},
		"other-pattern": {Pattern: "0123456789ab", Rate: 0},
		"dropped":       {Level: "info", Rate: 0},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				sampleLogs(logs, projects_models.LogSampleRules{rule})
			}
		})
	}
}
