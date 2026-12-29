package mcp_server

import (
	"context"
	"net/http"
	"testing"

	logs_queryjobs "obzly/internal/features/logs/queryjobs"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ParseSearch_FormThatWouldBeMisread_IsRefusedWithTheRightOne(t *testing.T) {
	const list, spaces = "(level=error OR level=fatal)", "level=error or timestamp>="
	for query, advice := range map[string]string{
		`level:(error OR fatal)`:                list,
		`service_name=api level=(error fatal)`:  list,
		`-level: (error OR fatal)`:              list,
		`level IN (error, fatal)`:               list,
		`level not in ("error", "fatal")`:       list,
		`level=error && service_name=checkout`:  "AND and OR",
		`level=error||level=fatal`:              "AND and OR",
		`"a b" && "c d"`:                        "AND and OR",
		`message=~time.*out`:                    "regex",
		`message !~ "time.*out"`:                "regex",
		`level = error`:                         spaces,
		`level == error`:                        spaces,
		`level =error`:                          spaces,
		`level= error`:                          spaces,
		`level: error`:                          spaces,
		`level :error`:                          spaces,
		`service_name != "check out"`:           spaces,
		`(level=error AND duration_ms >= 500)`:  spaces,
		`duration_ms >500`:                      spaces,
		`duration_ms < -5`:                      spaces,
		`service_name= AND host: web-1`:         spaces,
		`Error: connection refused`:             "double quotes",
		`service_name!= level= error`:           spaces,
		`duration_ms>= -5`:                      spaces,
		`url= https://example.com/a`:            spaces,
		`host= localhost:8080`:                  spaces,
		`timestamp>= level=error`:               spaces,
		`level in (error OR fatal)`:             list,
		`k8s_pod_name in (web-1 OR web-2)`:      list,
		`service IN (checkout)`:                 list,
		`host in (web-1, web-2)`:                list,
		`(level=error)&&(service_name=cart)`:    "AND and OR",
		`level=error&& timeout`:                 "AND and OR",
		`level=error||fatal`:                    "AND and OR",
		`level=error&&timeout`:                  "AND and OR",
		`error||level=fatal`:                    "AND and OR",
		`level=error||NOT level=info`:           "AND and OR",
		`status in (500 502)`:                   list,
		`status in (500 OR 502)`:                list,
		`namespace in ("payments")`:             list,
		`host not in (web-1)`:                   list,
		`image= nginx:latest`:                   spaces,
		`service_name= checkout:v2`:             spaces,
		`arn= arn:aws:iam::1:role/x`:            spaces,
		`message= failed:timeout`:               spaces,
		"level=error\nAND\tservice_name = cart": spaces,
	} {
		_, err := parseSearch(context.Background(), query)

		require.Error(t, err, query)
		assert.Contains(t, err.Error(), advice, query)
		assert.Contains(t, err.Error(), "double quotes", query)
		assert.Equal(t, kindBadArguments, failureKind(err), query)
	}
}

// The same characters in quotes are text, and other text has them too.
func Test_ParseSearch_QuotedOrUnambiguousText_IsAccepted(t *testing.T) {
	for _, query := range []string{
		"",
		`"level:(error OR fatal)"`,
		`"level IN (error, fatal)"`,
		`message:"a && b || c"`,
		`message="x =~ y"`,
		`"level = error" AND "Error: connection refused"`,
		`"say \"a = b\" && go"`,
		`(level=error OR level=fatal) AND service_name:check`,
		`level=error AND (timeout OR refused)`,
		`NOT (level=info) -level:debug`,
		`duration_ms>=500 duration_ms<900 timestamp>=2026-09-23T06:40:00Z`,
		`trace_id:* AND host!=web-1`,
		`service_name= AND level=error`,
		`(service_name= OR service_name=)`,
		`url:https://example.com/a?b=c&d=e`,
		`listening :8080`,
		`error <nil>`,
		`moved a => b`,
		`login in progress`,
		`service_name!= level=error`,
		`service_name= -level=debug`,
		`service_name= -timeout`,
		`service_name!= NOT level=info`,
		`timeout in (level=error OR level=fatal)`,
		`logged in (admin OR root)`,
		`LOGGED IN (level=error OR level=fatal)`,
		`url:/x?a=1&&b=2`,
		`message:a||b`,
		`url=/x?a=1&&b=2`,
		`service_name= level:error`,
	} {
		_, err := parseSearch(context.Background(), query)

		assert.NoError(t, err, query)
	}
	_, err := parseSearch(context.Background(), `message:"a = b`)
	assert.ErrorContains(t, err, "unterminated quote")
}

func Test_SearchLogs_TrailingStar_RunsWithANote(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	session := connectInMemory(t, newServer(jsonEngine(t, func(*http.Request) any {
		return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "done", ExpiresAt: inAnHour()}
	}), false, "test"))
	for query, noted := range map[string]bool{
		`service_name:check*`:        true,
		`(level=error AND time*)`:    true,
		`trace_id:* message:time*`:   true,
		`*`:                          true,
		`trace_id:* AND (level:*)`:   false,
		`message:"5 *" level=error`:  false,
		`message:a*b AND level=info`: false,
	} {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "search_logs",
			Arguments: map[string]any{"project": uuid.NewString(), "query": query}})

		require.NoError(t, err)
		require.False(t, result.IsError, resultText(result))
		note := result.StructuredContent.(map[string]any)["note"]
		assert.Contains(t, note, "totalMatches is null", "the search's own note stays")
		if noted {
			assert.Contains(t, note, starNote, query)
		} else {
			assert.NotContains(t, note, starNote, query)
		}
	}
}

func Test_ParseSearch_TextThatMayMeanMore_IsNoted(t *testing.T) {
	for query, note := range map[string]string{
		`message:time*`:                       starNote,
		`timeout||refused`:                    andOrNote,
		`url:/x?a=1&&b=2`:                     andOrNote,
		`host in (web-1 OR web-2)`:            inNote,
		`logged in (admin OR root)`:           inNote,
		`path= key=value`:                     noValueNote,
		`a||b*`:                               starNote + " " + andOrNote,
		`timeout in (level=error OR timeout)`: "",
		`service_name= -level=debug`:          "",
		`service_name= AND "a && b" "in (x)"`: "",
		`level=error timeout`:                 "",
	} {
		call := &mcpCall{}

		_, err := parseSearch(context.WithValue(context.Background(), mcpCallKey{}, call), query)

		require.NoError(t, err, query)
		assert.Equal(t, note, call.queryNote, query)
	}
}

func Test_EveryToolWithASearchQuery_RefusesMisreadSyntax(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	records := recordCalls(t)
	session := connectInMemory(t, newServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a refused search reached %s", r.URL.Path)
	}), false, "test"))
	for _, tool := range []string{"search_logs", "log_context", "log_patterns", "log_pattern_trends", "explain_logs",
		"log_health_map"} {
		args := map[string]any{"project": uuid.NewString(), "query": "level = " + marker}
		if tool == "log_context" {
			args["logId"], args["timestamp"] = uuid.NewString(), "2026-12-01T10:00:00Z"
		}

		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})

		require.NoError(t, err)
		assert.True(t, result.IsError, tool)
		assert.Contains(t, resultText(result), "no spaces around an operator", tool)
	}
	assert.NotContains(t, records.logged(), marker)

	_, err := buildPanel(context.Background(), panelArg{Title: "Errors", Query: "level = error"})
	assert.ErrorContains(t, err, "no spaces around an operator")
}

// A saved query is a parsed tree, whatever its text would look like.
func Test_RunSavedQuery_TextLikeARefusedForm_StillRuns(t *testing.T) {
	dashboardID := uuid.NewString()
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		if r.Method == http.MethodGet {
			return map[string]any{"id": dashboardID, "title": "Checkout", "tabs": []any{map[string]any{
				"panels": []any{map[string]any{"id": "p1", "title": "Odd", "source": "logs", "query": map[string]any{
					"type": "condition", "condition": map[string]any{
						"field": "message", "operator": "contains", "value": "level = (a && b)"},
				}}},
			}}}
		}
		return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "done", ExpiresAt: inAnHour()}
	})

	_, err := site.tools(false).runSavedQuery(context.Background(), testUser(), runSavedQueryArgs{
		projectArgs: aProject(), SavedQueryID: dashboardID + savedIDSeparator + "p1"})

	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, site.last().Method)
}
