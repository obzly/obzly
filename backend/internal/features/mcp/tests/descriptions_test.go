package mcp_server_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// example is a query form a tool description teaches, as a query to run over
// describedLogs and the number it must give: rows matched, or the count selected.
type example struct {
	text, query string
	want        int
}

// Three logs: an error of checkout, an info line of cart whose duration is not
// a number, and a fatal one two hours old without fields.
var sqlExamples = []example{
	{"WITH ... SELECT", "WITH found AS (SELECT * FROM logs WHERE level = 'error') SELECT count(*) FROM found", 1},
	{"logs(timestamp, level, message, client_ip, trace_id, span_id, fields)",
		"SELECT count(*) FROM (SELECT timestamp, level, message, client_ip, trace_id, span_id, fields FROM logs)", 3},
	{"now() AT TIME ZONE 'UTC' - INTERVAL 1 HOUR",
		"SELECT count(*) FROM logs WHERE timestamp >= now() AT TIME ZONE 'UTC' - INTERVAL 1 HOUR", 2},
	{"'2026-12-29 10:00:00'", "SELECT count(*) FROM logs WHERE timestamp <> '2026-12-29 10:00:00'", 3},
	{"time_bucket(INTERVAL '5 minutes', timestamp)", "SELECT sum(n) FROM (SELECT time_bucket(INTERVAL '5 minutes', " +
		"timestamp) AS bucket, count(*) AS n FROM logs GROUP BY bucket ORDER BY bucket)", 3},
	// Before the bare JSON read it contains.
	{"TRY_CAST(json_extract_string(fields, '$.duration_ms') AS DOUBLE)",
		"SELECT count(*) FROM logs WHERE TRY_CAST(json_extract_string(fields, '$.duration_ms') AS DOUBLE) > 500", 1},
	{"json_extract_string(fields, '$.service_name')",
		"SELECT count(*) FROM logs WHERE json_extract_string(fields, '$.service_name') = 'checkout'", 1},
	{"(fields->>'service_name')",
		"SELECT count(*) FROM logs WHERE level = 'error' AND (fields->>'service_name') = 'checkout'", 1},
	{`"end"`, `SELECT "end" FROM (SELECT count(*) AS "end" FROM logs)`, 3},
	{`"window"`, `SELECT "window" FROM (SELECT count(*) AS "window" FROM logs)`, 3},
	{"an unknown name gives NULL",
		"SELECT count(*) FROM logs WHERE json_extract_string(fields, '$.no_such_field') IS NULL", 3},
}

var searchExamples = []example{
	{"(level=error OR level=fatal)", "(level=error OR level=fatal)", 2},
	{"level=error", "level=error", 1},
	{"pattern_hash=<hash>", "pattern_hash=3f2a", 0},
	{"field:value (contains)", "service_name:check", 1},
	{"field:* (has the field)", "service_name:*", 2},
	{"field=value", "service_name=checkout", 1},
	{"field!=value", "level!=error", 2},
	{"field>=n works on timestamp", "timestamp>=2026-01-01T00:00:00Z", 3},
	{"on fields promoted as numbers", "duration_ms>=500", 1},
	{"else matches nothing", "retries>=1", 0},
	{"-term", "-payment", 1},
	{"NOT term", "NOT payment", 1},
	{"quoted phrases", `"payment failed"`, 1},
	{"a bare word searches the message", "payment", 2},
}

var (
	sqlForm    = regexp.MustCompile(`\w\([^)]|->>|"|'[0-9$]|\b(?:INTERVAL|CAST|WHERE)\b`)
	searchForm = regexp.MustCompile(`\b[a-zA-Z_]+(?:!=|>=|<=|[=:])[^\s=].*`)
	// notSearch are the name=value texts of the descriptions that are no search.
	notSearch = strings.NewReplacer("cursor=nextCursor", "", "partial:true", "", "obzly://", "")
)

// The descriptions teach assistants their SQL and search syntax: every example
// in them runs, and one that isn't in the lists above fails the test.
func Test_ToolDescriptions_EverySQLExample_Works(t *testing.T) {
	session, projectID := describedLogs(t)
	texts := descriptionTexts(t)

	for _, sql := range sqlExamples {
		assert.Contains(t, texts["query_logs_sql.sql"], sql.text, "remove the example here too")
		answer := callText(t, session, "query_logs_sql", map[string]any{
			"project": projectID, "since": "6h", "sql": sql.query})
		var result struct{ Rows [][]any }
		require.NoError(t, json.Unmarshal([]byte(answer), &result), sql.text)
		require.Len(t, result.Rows, 1, sql.text)
		assert.EqualValues(t, sql.want, result.Rows[0][0], sql.text)
	}

	for _, name := range []string{"query_logs_sql.sql", "query_result_sql.sql"} {
		assert.NotRegexp(t, sqlForm, without(texts[name], sqlExamples), "%s: add this example to sqlExamples", name)
		delete(texts, name)
	}
	for name, text := range texts {
		assert.NotRegexp(t, `->>|json_extract|\bCAST\(`, text, "%s: SQL examples belong in query_logs_sql", name)
	}
}

func Test_ToolDescriptions_EverySearchExample_Works(t *testing.T) {
	session, projectID := describedLogs(t)
	texts := descriptionTexts(t)
	allTexts := ""
	for _, text := range texts {
		allTexts += text + "\n"
	}

	for _, search := range searchExamples {
		assert.Contains(t, allTexts, search.text, "remove the example here too")
		answer := callText(t, session, "search_logs", map[string]any{
			"project": projectID, "since": "6h", "query": search.query})
		var result struct{ Returned int }
		require.NoError(t, json.Unmarshal([]byte(answer), &result), search.text)
		assert.Equal(t, search.want, result.Returned, search.text)
	}

	for name, text := range texts {
		assert.NotRegexp(t, searchForm, notSearch.Replace(without(text, searchExamples)),
			"%s: add this example to searchExamples", name)
	}
}

// What the descriptions say doesn't exist or isn't allowed.
func Test_ToolDescriptions_WhatTheySayAboutColumnsAndComments_IsTrue(t *testing.T) {
	session, projectID := describedLogs(t)
	texts := descriptionTexts(t)

	require.Contains(t, texts["query_logs_sql"], "logs has no id or pattern_hash column")
	require.Contains(t, texts["query_logs_sql.sql"], "no comments")
	for _, sql := range []string{"SELECT id FROM logs", "SELECT pattern_hash FROM logs", "SELECT 1 FROM logs -- note"} {
		callError(t, session, "query_logs_sql", map[string]any{"project": projectID, "sql": sql})
	}

	const columns = "timestamp, level, message, fields (JSON), trace_id, span_id, client_ip, id"
	require.Contains(t, texts["query_result_sql.sql"], columns)
	var found struct{ QueryID string }
	require.NoError(t, json.Unmarshal([]byte(callText(t, session, "search_logs", map[string]any{
		"project": projectID, "since": "6h"})), &found))
	callText(t, session, "query_result_sql", map[string]any{"queryId": found.QueryID,
		"sql": "SELECT " + strings.Replace(columns, " (JSON)", "", 1) + " FROM result"})
}

// describedLogs is a session of a member whose project has the examples' logs.
func describedLogs(t *testing.T) (*mcp.ClientSession, string) {
	t.Helper()
	router := createRouter()
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("Examples "+uuid.NewString()[:8], owner, router)
	test_utils.MakePostRequest(t, router, "/api/v1/projects/"+project.ID.String()+"/promoted-fields",
		"Bearer "+owner.Token, map[string]string{"field": "duration_ms", "type": "number"}, http.StatusOK)
	projectID := project.ID

	now := time.Now().UTC()
	items := []*logs_core.LogItem{
		{ID: uuid.New(), ProjectID: projectID, Timestamp: now.Add(-2 * time.Minute), Level: logs_core.LogLevelError,
			Message: "payment failed", Fields: map[string]any{"service_name": "checkout", "duration_ms": 750, "retries": 2}},
		{ID: uuid.New(), ProjectID: projectID, Timestamp: now.Add(-time.Minute), Level: logs_core.LogLevelInfo,
			Message: "payment retried", Fields: map[string]any{"service_name": "cart", "duration_ms": "n/a"}},
		{ID: uuid.New(), ProjectID: projectID, Timestamp: now.Add(-2 * time.Hour), Level: logs_core.LogLevelFatal,
			Message: "out of memory"},
	}
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
	require.NoError(t, repository.ForceFlush())
	return connect(t, server.URL, createToken(t, router, owner)), projectID.String()
}

// descriptionTexts are every tool's description (by tool) and its arguments'
// (tool.argument), write tools included.
func descriptionTexts(t *testing.T) map[string]string {
	t.Helper()
	env := newWriteEnv(t)
	tools, err := connect(t, env.baseURL, env.token).ListTools(context.Background(), nil)
	require.NoError(t, err)
	texts := map[string]string{}
	for _, tool := range tools.Tools {
		texts[tool.Name] = tool.Description
		addArgumentTexts(texts, tool.Name, tool.InputSchema)
	}
	require.Contains(t, texts, "query_logs_sql.sql")
	require.Contains(t, texts, "add_dashboard_panel.panel.query")
	return texts
}

func addArgumentTexts(texts map[string]string, path string, schema any) {
	object, _ := schema.(map[string]any)
	if items, ok := object["items"]; ok {
		addArgumentTexts(texts, path, items)
	}
	properties, _ := object["properties"].(map[string]any)
	for name, property := range properties {
		argument, _ := property.(map[string]any)
		texts[path+"."+name], _ = argument["description"].(string)
		addArgumentTexts(texts, path+"."+name, property)
	}
}

func without(text string, examples []example) string {
	for _, known := range examples {
		text = strings.ReplaceAll(text, known.text, "")
	}
	return text
}
