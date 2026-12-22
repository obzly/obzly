package aiusage_tests

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"obzly/internal/features/aicontent"
	"obzly/internal/features/aiusage"
	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"
	projects_testing "obzly/internal/features/projects/testing"
	spans_core "obzly/internal/features/spans/core"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The rollup answers (built hours plus raw edges) must equal the raw answer
// for the same range: an hour boundary, a partial first hour, the open hour,
// every filter and grouping.
func Test_GetOverview_WithBuiltHours_MatchesTheRawAnswer(t *testing.T) {
	project, user, hours := setupRollupEvents(t)
	buildAll(t, project.ID, "events")
	require.NotZero(t, builtHours(t, project.ID, "events"))

	from, to := hours[0].Add(-30*time.Minute), time.Now().UTC()
	for _, request := range []aiusage.OverviewRequest{
		{},
		{GroupBy: "user"},
		{BucketSeconds: 3600},
		{BucketSeconds: 10800, Compare: aiusage.ComparePrevious},
		{UsageFilter: aiusage.UsageFilter{User: "b@example.com"}},
		{UsageFilter: aiusage.UsageFilter{Model: "claude-opus-5-5"}, GroupBy: "user"},
		{UsageFilter: aiusage.UsageFilter{Terminal: "vscode"}},
	} {
		request.From, request.To = from, to
		raw, rolled, hoursRead := overviewBoth(t, project.ID, user, request)
		assert.Equal(t, normalized(t, raw), normalized(t, rolled), "request %+v", request)
		assert.GreaterOrEqual(t, hoursRead, 4.0, "built hours were read: %+v", request)
	}
}

// A row that arrives after its hour was built lands in a new segment: the
// hour is read raw until it is rebuilt, so the answer still counts it.
func Test_GetOverview_WithALateRowInABuiltHour_CountsIt(t *testing.T) {
	project, user, hours := setupRollupEvents(t)
	buildAll(t, project.ID, "events")
	from, to := hours[0].Add(-30*time.Minute), time.Now().UTC()
	request := aiusage.OverviewRequest{UsageFilter: aiusage.UsageFilter{From: from, To: to}}
	before, _, built := overviewBoth(t, project.ID, user, request)
	require.GreaterOrEqual(t, built, 4.0)

	storeEvents(t, project.ID, apiRequest(hours[1].Add(30*time.Minute), "late@example.com", "claude-opus-5-5",
		"vscode", "session-late", 70000, 42))

	request.To = to.Add(time.Second) // past the 30 s cache
	raw, rolled, hoursRead := overviewBoth(t, project.ID, user, request)
	assert.Equal(t, before.Summary.Requests+1, raw.Summary.Requests)
	assert.Equal(t, normalized(t, raw), normalized(t, rolled))
	assert.Equal(t, built-1, hoursRead, "the late row's hour is read raw")

	rebuilt, err := aiusage.GetRollupBuilder().BuildProject(context.Background(), project.ID, "events")
	require.NoError(t, err)
	assert.Positive(t, rebuilt, "the stale hour is built again")
	request.To = to.Add(2 * time.Second)
	raw, rolled, hoursRead = overviewBoth(t, project.ID, user, request)
	assert.Equal(t, normalized(t, raw), normalized(t, rolled))
	assert.Equal(t, built, hoursRead, "rebuilt")
}

// Closed hours are read from the rollup (a changed rollup shows); ranges
// without a whole hour, minute buckets and AI_USAGE_ROLLUPS=false read raw.
func Test_GetOverview_ReadsClosedHoursFromTheRollupOnlyWhereItApplies(t *testing.T) {
	project, user, hours := setupRollupEvents(t)
	buildAll(t, project.ID, "events")
	from, to := hours[0].Add(-30*time.Minute), time.Now().UTC()
	request := aiusage.OverviewRequest{UsageFilter: aiusage.UsageFilter{From: from, To: to}}
	raw, _, _ := overviewBoth(t, project.ID, user, request)

	var inHour2 int64
	for _, point := range raw.Timeseries {
		if point.Bucket >= hours[2].UnixMilli() && point.Bucket < hours[3].UnixMilli() {
			inHour2 += point.Requests
		}
	}
	require.Positive(t, inHour2)
	emptyCells, err := gzipped([]byte("[]"))
	require.NoError(t, err)
	require.NoError(t, storage.GetDb().Exec(
		`UPDATE ai_usage_rollup_parts SET data = ? WHERE project_id = ? AND kind = 'events' AND hour = ?`,
		emptyCells, project.ID, hours[2]).Error)

	request.To = to.Add(time.Second)
	raw, rolled, _ := overviewBoth(t, project.ID, user, request)
	assert.Equal(t, raw.Summary.Requests-inHour2, rolled.Summary.Requests, "hour 2 came from its rollup")

	for _, short := range []aiusage.OverviewRequest{
		{UsageFilter: aiusage.UsageFilter{From: hours[2].Add(10 * time.Minute), To: hours[2].Add(50 * time.Minute)}},
		{UsageFilter: aiusage.UsageFilter{From: from, To: to.Add(2 * time.Second)}, BucketSeconds: 60},
	} {
		raw, rolled, hoursRead := overviewBoth(t, project.ID, user, short)
		assert.Equal(t, normalized(t, raw), normalized(t, rolled), "read raw: %+v", short)
		assert.Zero(t, hoursRead, "read raw: %+v", short)
	}

	off, err := aiusage.GetAIUsageService().WithRollups(false).GetOverview(context.Background(), project.ID,
		&aiusage.OverviewRequest{UsageFilter: aiusage.UsageFilter{From: from, To: to.Add(3 * time.Second)}}, user)
	require.NoError(t, err)
	assert.Equal(t, raw.Summary.Requests, off.Summary.Requests, "rollups off: raw")
}

func Test_GetLLMOverview_WithBuiltHours_MatchesTheRawAnswerForEveryGrouping(t *testing.T) {
	_, project, token := setupProjectWithLLMSpans(t)
	user := userOf(t, token)
	_, err := aicontent.Save(project.ID, aicontent.SettingsRequest{
		ContentSamplePercent: 100, ContentRetentionDays: 7, CustomerAttribute: "tenant.id",
	}, users_testing.CreateTestUser(users_enums.UserRoleMember).UserID)
	require.NoError(t, err)
	t.Cleanup(func() { aicontent.ForgetCached(project.ID) })

	// Ends an hour ago: an hour that has only just closed is not built yet.
	hour := time.Now().UTC().Truncate(time.Hour).Add(-5 * time.Hour)
	for _, base := range []time.Time{
		hour.Add(-10 * time.Minute), hour.Add(30 * time.Minute), hour.Add(time.Hour), // spans across the boundary
		hour.Add(2*time.Hour + 15*time.Minute), hour.Add(3*time.Hour + 45*time.Minute),
	} {
		seedLLMSpans(t, project.ID, base)
	}
	seedVariedLLMCalls(t, project.ID, hour.Add(90*time.Minute))
	buildAll(t, project.ID, "llm")
	require.NotZero(t, builtHours(t, project.ID, "llm"))

	from, to := hour.Add(-30*time.Minute), time.Now().UTC()
	for _, groupBy := range []string{"service", "model", "provider", "operation", "agent", "user", "customer",
		"feature"} {
		for _, bucket := range []int64{0, 3600} {
			request := aiusage.LLMOverviewRequest{From: from, To: to, GroupBy: groupBy, BucketSeconds: bucket,
				Compare: aiusage.ComparePrevious}
			raw, err := aiusage.GetAIUsageService().WithRollups(false).GetLLMOverview(
				context.Background(), project.ID, &request, user)
			require.NoError(t, err)
			request.BucketSeconds = bucket
			read := llmHoursRead()
			rolled, err := aiusage.GetAIUsageService().WithRollups(true).GetLLMOverview(
				context.Background(), project.ID, &request, user)
			require.NoError(t, err)
			assert.Equal(t, normalized(t, raw), normalized(t, rolled), "groupBy %s, bucket %d", groupBy, bucket)
			assert.GreaterOrEqual(t, llmHoursRead()-read, 4.0, "built hours were read")
		}
	}
}

func Test_GetLLMOverview_WithALateSpanInABuiltHour_CountsIt(t *testing.T) {
	_, project, token := setupProjectWithLLMSpans(t)
	user := userOf(t, token)
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	seedLLMSpans(t, project.ID, hour.Add(20*time.Minute))
	buildAll(t, project.ID, "llm")

	from, to := hour.Add(-time.Hour), time.Now().UTC()
	before := llmOverview(t, project.ID, user, false, from, to)
	read := llmHoursRead()
	llmOverview(t, project.ID, user, true, from, to)
	built := llmHoursRead() - read
	require.GreaterOrEqual(t, built, 2.0)
	seedVariedLLMCalls(t, project.ID, hour.Add(40*time.Minute))
	raw := llmOverview(t, project.ID, user, false, from, to.Add(time.Second))
	read = llmHoursRead()
	rolled := llmOverview(t, project.ID, user, true, from, to.Add(time.Second))
	assert.Greater(t, raw.Summary.Calls, before.Summary.Calls)
	assert.Equal(t, normalized(t, raw), normalized(t, rolled))
	assert.Equal(t, built-1, llmHoursRead()-read, "the late span's hour is read raw")
}

// setupRollupEvents stores Claude Code events over four closed hours, the
// half hour before them and the open hour; hours are the four.
func setupRollupEvents(t *testing.T) (*projects_models.Project, *users_models.User, []time.Time) {
	t.Helper()
	router := createRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("AI rollup "+uuid.NewString()[:8], owner.Token, router)
	first := time.Now().UTC().Truncate(time.Hour).Add(-5 * time.Hour)
	hours := []time.Time{first, first.Add(time.Hour), first.Add(2 * time.Hour), first.Add(3 * time.Hour)}

	var items []*logs_core.LogItem
	add := func(item ...*logs_core.LogItem) { items = append(items, item...) }
	// Before the range (the compare window) and in its partial first hour.
	add(apiRequest(first.Add(-2*time.Hour), "c@example.com", "claude-sonnet-4-5", "", "session-c0", 30000, 1))
	add(apiRequest(first.Add(-10*time.Minute), "b@example.com", "claude-haiku-4-5", "screen", "session-b0", 11000, 2))
	for i, hour := range hours {
		n := int64(i + 1)
		add(
			apiRequest(hour.Add(10*time.Minute), "a@example.com", "claude-opus-5-5", "vscode", "session-a", 100000*n, 300*n),
			apiRequest(hour.Add(25*time.Minute), "b@example.com", "claude-haiku-4-5", "screen", "session-b", 20000*n, 120*n+7),
			apiRequest(hour.Add(59*time.Minute+59*time.Second+999*time.Millisecond), "c@example.com",
				"claude-sonnet-4-5", "", fmt.Sprintf("session-c%d", i), 5000*n, 80*n+3),
			// Exactly on the hour: the next hour's (or the open hour's) row.
			apiRequest(hour.Add(time.Hour), "a@example.com", "claude-haiku-4-5", "vscode", "session-a", 7000*n, 50*n+1),
			event(project.ID, hour.Add(11*time.Minute), "user_prompt",
				map[string]any{"session_id": "session-a", "user_email": "a@example.com", "terminal_type": "vscode"}),
			event(project.ID, hour.Add(12*time.Minute), "tool_result", map[string]any{"session_id": "session-a",
				"user_email": "a@example.com", "terminal_type": "vscode", "tool_name": "Bash", "success": "true",
				"duration_ms": fmt.Sprint(20 * n)}),
			event(project.ID, hour.Add(13*time.Minute), "tool_result", map[string]any{"session_id": "session-b",
				"user_email": "b@example.com", "terminal_type": "screen", "tool_name": "Bash", "success": "false",
				"duration_ms": fmt.Sprint(35*n + 1)}),
			event(project.ID, hour.Add(14*time.Minute), "tool_decision", map[string]any{"session_id": "session-a",
				"user_email": "a@example.com", "terminal_type": "vscode", "tool_name": "Edit", "decision": "reject"}),
		)
		if i < 3 { // fewer Read results than Bash ones: no tie in the tools' order
			add(event(project.ID, hour.Add(15*time.Minute), "tool_result", map[string]any{"session_id": "session-a",
				"user_email": "a@example.com", "terminal_type": "vscode", "tool_name": "Read", "success": "true",
				"duration_ms": "5"}))
		}
		for range i + 1 {
			add(event(project.ID, hour.Add(30*time.Minute), "api_error", map[string]any{"session_id": "session-b",
				"user_email": "b@example.com", "terminal_type": "screen", "model": "claude-haiku-4-5",
				"status_code": "529", "error": "Overloaded"}))
		}
	}
	add(event(project.ID, hours[1].Add(31*time.Minute), "api_error", map[string]any{"session_id": "session-a",
		"user_email": "a@example.com", "model": "claude-opus-5-5", "status_code": "400", "error": "Bad request"}))
	add(apiRequest(time.Now().UTC().Add(-time.Minute), "b@example.com", "claude-opus-5-5", "screen", "session-b9",
		90000, 9))
	storeEvents(t, project.ID, items...)
	return project, userOf(t, owner.Token), hours
}

func apiRequest(at time.Time, user, model, terminal, session string, costMicros, ttft int64) *logs_core.LogItem {
	fields := map[string]any{
		"session_id": session, "user_email": user, "model": model, "cost_usd_micros": fmt.Sprint(costMicros),
		"input_tokens": fmt.Sprint(costMicros / 100), "output_tokens": fmt.Sprint(costMicros / 1000),
		"cache_read_tokens": fmt.Sprint(costMicros / 50), "cache_creation_tokens": "3",
		"duration_ms": fmt.Sprint(ttft * 4), "ttft_ms": fmt.Sprint(ttft),
	}
	if terminal != "" {
		fields["terminal_type"] = terminal
	}
	return &logs_core.LogItem{ID: uuid.New(), Timestamp: at, Level: logs_core.LogLevelInfo,
		Message: "claude_code.api_request", Fields: fields}
}

func event(projectID uuid.UUID, at time.Time, name string, fields map[string]any) *logs_core.LogItem {
	return &logs_core.LogItem{ID: uuid.New(), ProjectID: projectID, Timestamp: at, Level: logs_core.LogLevelInfo,
		Message: "claude_code." + name, Fields: fields}
}

func storeEvents(t *testing.T, projectID uuid.UUID, items ...*logs_core.LogItem) {
	t.Helper()
	for _, item := range items {
		item.ProjectID = projectID
	}
	repository := logs_core.GetAIRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
	require.NoError(t, repository.ForceFlush())
}

// seedVariedLLMCalls stores 40 model calls of varied durations and TTFTs.
func seedVariedLLMCalls(t *testing.T, projectID uuid.UUID, base time.Time) {
	t.Helper()
	var spans []*spans_core.Span
	for i := range 40 {
		start := base.Add(time.Duration(i) * 7 * time.Second)
		duration := time.Duration(200+i*i*37) * time.Millisecond
		spans = append(spans, &spans_core.Span{
			ID: uuid.New(), ProjectID: projectID, TraceID: uuid.NewString()[:32], SpanID: uuid.NewString()[:16],
			Name: "chat", ServiceName: fmt.Sprintf("svc-%d", i%3), Kind: spans_core.SpanKindClient, StartTime: start,
			EndTime: start.Add(duration), StatusCode: spans_core.StatusCodeOK, Attributes: map[string]any{
				"gen_ai.operation.name": "chat", "gen_ai.provider.name": "openai",
				"gen_ai.request.model":      []string{"gpt-4.1-mini", "claude-sonnet-4-5"}[i%2],
				"gen_ai.usage.input_tokens": int64(100 + i), "gen_ai.usage.output_tokens": int64(10 + i),
				"gen_ai.response.time_to_first_chunk": 0.05 + float64(i)/100, "user.id": fmt.Sprintf("u%d", i%5),
				"tenant.id": []string{"contoso", "fabrikam"}[i%2], "gen_ai.response.finish_reasons": []any{"stop"},
			},
		})
	}
	repository := spans_core.GetSpanCoreRepository()
	require.NoError(t, repository.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: spans}))
	require.NoError(t, repository.ForceFlush())
}

// buildAll builds every due hour of the project.
func buildAll(t *testing.T, projectID uuid.UUID, kind string) {
	t.Helper()
	for range 40 {
		built, err := aiusage.GetRollupBuilder().BuildProject(context.Background(), projectID, kind)
		require.NoError(t, err)
		if built == 0 {
			return
		}
	}
	t.Fatal("hours still due after 40 passes")
}

func builtHours(t *testing.T, projectID uuid.UUID, kind string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, storage.GetDb().Raw(
		"SELECT count(*) FROM ai_usage_rollup_hours WHERE project_id = ? AND kind = ? AND usable",
		projectID, kind).Scan(&count).Error)
	return count
}

// overviewBoth is the overview raw, then with rollups and the built hours that read.
func overviewBoth(
	t *testing.T, projectID uuid.UUID, user *users_models.User, request aiusage.OverviewRequest,
) (*aiusage.OverviewResponseDTO, *aiusage.OverviewResponseDTO, float64) {
	t.Helper()
	rawRequest, rolledRequest := request, request
	raw, err := aiusage.GetAIUsageService().WithRollups(false).GetOverview(
		context.Background(), projectID, &rawRequest, user)
	require.NoError(t, err)
	read := testutil.ToFloat64(telemetry.AIUsageRollupHoursRead.WithLabelValues("events"))
	rolled, err := aiusage.GetAIUsageService().WithRollups(true).GetOverview(
		context.Background(), projectID, &rolledRequest, user)
	require.NoError(t, err)
	return raw, rolled, testutil.ToFloat64(telemetry.AIUsageRollupHoursRead.WithLabelValues("events")) - read
}

func llmHoursRead() float64 {
	return testutil.ToFloat64(telemetry.AIUsageRollupHoursRead.WithLabelValues("llm"))
}

func llmOverview(
	t *testing.T, projectID uuid.UUID, user *users_models.User, rollups bool, from, to time.Time,
) *aiusage.LLMOverviewResponseDTO {
	t.Helper()
	response, err := aiusage.GetAIUsageService().WithRollups(rollups).GetLLMOverview(context.Background(), projectID,
		&aiusage.LLMOverviewRequest{From: from, To: to}, user)
	require.NoError(t, err)
	return response
}

func userOf(t *testing.T, token string) *users_models.User {
	t.Helper()
	user, err := users_services.GetUserService().GetUserFromToken(token)
	require.NoError(t, err)
	return user
}

// normalized is v as JSON values with floats rounded to 9 significant
// digits (sums added in another order differ in their last bits).
func normalized(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	var decoded any
	require.NoError(t, json.Unmarshal(data, &decoded))
	var round func(any) any
	round = func(v any) any {
		switch typed := v.(type) {
		case float64:
			if typed == 0 {
				return typed
			}
			scale := math.Pow(10, 8-math.Floor(math.Log10(math.Abs(typed))))
			return math.Round(typed*scale) / scale
		case []any:
			for i := range typed {
				typed[i] = round(typed[i])
			}
		case map[string]any:
			for k := range typed {
				typed[k] = round(typed[k])
			}
		}
		return v
	}
	return round(decoded)
}

func gzipped(data []byte) ([]byte, error) {
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	err := writer.Close()
	return buffer.Bytes(), err
}

// An hour with more groups than a partial statement may return is recorded
// as not rolled up, and read raw.
func Test_BuildHour_WithMoreGroupsThanAPartialHolds_IsReadRaw(t *testing.T) {
	project, user, hours := setupRollupEvents(t)

	builder := aiusage.GetRollupBuilder().WithMaxPartialRows(2)
	require.NoError(t, builder.BuildHour(context.Background(), project.ID, "events", hours[1], 0))
	var usable []bool
	require.NoError(t, storage.GetDb().Raw(
		"SELECT usable FROM ai_usage_rollup_hours WHERE project_id = ? AND kind = 'events'", project.ID).
		Scan(&usable).Error)
	assert.Equal(t, []bool{false}, usable)

	request := aiusage.OverviewRequest{UsageFilter: aiusage.UsageFilter{From: hours[1], To: hours[2]}}
	raw, rolled, hoursRead := overviewBoth(t, project.ID, user, request)
	assert.Zero(t, hoursRead)
	assert.Equal(t, normalized(t, raw), normalized(t, rolled))

	// LLM calls: the spans querier says when it stopped at the cap.
	llmHour := hours[1]
	seedLLMSpans(t, project.ID, llmHour.Add(20*time.Minute))
	require.NoError(t, builder.BuildHour(context.Background(), project.ID, "llm", llmHour, 0))
	require.NoError(t, storage.GetDb().Raw(
		"SELECT usable FROM ai_usage_rollup_hours WHERE project_id = ? AND kind = 'llm'", project.ID).
		Scan(&usable).Error)
	assert.Equal(t, []bool{false}, usable)
	read := llmHoursRead()
	llmOverview(t, project.ID, user, true, llmHour, llmHour.Add(time.Hour))
	assert.Zero(t, llmHoursRead()-read)
}

// Measures a 7-day overview raw and from rollups on synthetic events
// (AI_USAGE_ROLLUP_MEASURE=1; AI_USAGE_ROLLUP_EVENTS_PER_HOUR, default 600).
func Test_Measure_SevenDayOverview_RawAndFromRollups(t *testing.T) {
	if os.Getenv("AI_USAGE_ROLLUP_MEASURE") == "" {
		t.Skip("set AI_USAGE_ROLLUP_MEASURE=1 to measure")
	}
	perHour := 600
	if n, err := strconv.Atoi(os.Getenv("AI_USAGE_ROLLUP_EVENTS_PER_HOUR")); err == nil && n > 0 {
		perHour = n
	}
	router := createRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("AI measure "+uuid.NewString()[:8], owner.Token, router)
	user := userOf(t, owner.Token)
	now := time.Now().UTC()
	from, to := now.Add(-7*24*time.Hour), now
	random := rand.New(rand.NewPCG(7, 7))
	names := []string{"api_request", "api_request", "api_request", "tool_result", "tool_result", "tool_decision",
		"user_prompt", "api_error"}
	var times []time.Time
	for hour := from.Truncate(time.Hour); hour.Before(now); hour = hour.Add(time.Hour) {
		items := make([]*logs_core.LogItem, 0, perHour)
		for i := range perHour {
			at := hour.Add(time.Duration(random.Int64N(int64(time.Hour))))
			if at.After(now) {
				continue
			}
			u := random.IntN(20)
			fields := map[string]any{
				"session_id": fmt.Sprintf("session-%d-%d", u, at.YearDay()), "user_email": fmt.Sprintf("dev%d@example.com", u),
				"terminal_type": []string{"vscode", "iterm", "screen"}[u%3], "organization_id": "contoso",
				"user_account_uuid": uuid.NewString(), "app_version": "2.1.0", "os_type": "darwin",
				"host_arch": "arm64", "service_name": "claude-code", "event_sequence": fmt.Sprint(i),
				"prompt_id": uuid.NewString(),
			}
			name := names[random.IntN(len(names))]
			switch name {
			case "api_request":
				fields["model"] = []string{"claude-opus-5-5", "claude-sonnet-4-5", "claude-haiku-4-5", "o3"}[random.IntN(4)]
				fields["cost_usd_micros"] = fmt.Sprint(random.IntN(400000))
				fields["input_tokens"], fields["output_tokens"] = fmt.Sprint(random.IntN(20000)), fmt.Sprint(random.IntN(4000))
				fields["cache_read_tokens"], fields["cache_creation_tokens"] = fmt.Sprint(random.IntN(90000)), "0"
				fields["duration_ms"], fields["ttft_ms"] = fmt.Sprint(500+random.IntN(30000)), fmt.Sprint(200+random.IntN(3000))
			case "tool_result", "tool_decision":
				fields["tool_name"] = []string{"Bash", "Read", "Edit", "Grep", "Write"}[random.IntN(5)]
				fields["success"], fields["decision"] = []string{"true", "false"}[random.IntN(2)], "accept"
				fields["duration_ms"] = fmt.Sprint(random.IntN(5000))
			case "user_prompt":
				fields["prompt"], fields["prompt_length"] = "<REDACTED>", fmt.Sprint(random.IntN(2000))
			case "api_error":
				fields["model"], fields["status_code"], fields["error"] = "claude-opus-5-5", "529", "Overloaded"
			}
			items = append(items, event(project.ID, at, name, fields))
			times = append(times, at)
		}
		storeEvents(t, project.ID, items...)
	}
	request := func(to time.Time) *aiusage.OverviewRequest {
		return &aiusage.OverviewRequest{UsageFilter: aiusage.UsageFilter{From: from, To: to}}
	}
	scanned := func() float64 { return testutil.ToFloat64(telemetry.QueryScannedBytes.WithLabelValues("ai_logs")) }

	bytesBefore, started := scanned(), time.Now()
	raw, err := aiusage.GetAIUsageService().WithRollups(false).GetOverview(context.Background(), project.ID,
		request(to), user)
	require.NoError(t, err)
	rawTime, rawBytes := time.Since(started), scanned()-bytesBefore

	started = time.Now()
	buildAll(t, project.ID, "events")
	buildTime := time.Since(started)
	var stored struct{ Hours, Bytes int64 }
	require.NoError(t, storage.GetDb().Raw(`SELECT count(*) AS hours, coalesce(sum(bytes), 0) AS bytes
		FROM ai_usage_rollup_hours WHERE project_id = ?`, project.ID).Scan(&stored).Error)

	read := testutil.ToFloat64(telemetry.AIUsageRollupHoursRead.WithLabelValues("events"))
	bytesBefore, started = scanned(), time.Now()
	rolled, err := aiusage.GetAIUsageService().WithRollups(true).GetOverview(context.Background(), project.ID,
		request(to.Add(time.Second)), user)
	require.NoError(t, err)
	rolledTime, rolledBytes := time.Since(started), scanned()-bytesBefore
	hoursRead := testutil.ToFloat64(telemetry.AIUsageRollupHoursRead.WithLabelValues("events")) - read
	assert.Equal(t, normalized(t, raw), normalized(t, rolled))

	first, end := from.Truncate(time.Hour).Add(time.Hour), from.Truncate(time.Hour).Add(time.Hour)
	end = end.Add(time.Duration(hoursRead) * time.Hour)
	rawRows := 0
	for _, at := range times {
		if at.Before(first) || !at.Before(end) {
			rawRows++
		}
	}
	t.Logf("7-day overview, %d events (%d per hour, %d stored hours, %d rollup bytes, built in %s)",
		len(times), perHour, stored.Hours, stored.Bytes, buildTime.Round(time.Millisecond))
	t.Logf("raw:     %d rows, %.0f segment bytes, %s", len(times), rawBytes, rawTime.Round(time.Millisecond))
	t.Logf("rollups: %.0f hours from rollups, %d raw rows, %.0f segment bytes, %s", hoursRead, rawRows, rolledBytes,
		rolledTime.Round(time.Millisecond))
}
