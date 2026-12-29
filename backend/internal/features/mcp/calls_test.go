package mcp_server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/util/rate_limit"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every failed or refused call ends in one log line and one audit entry with
// its kind, and a panic in a tool ends that call only.

// marker stands for what a user writes in arguments: it may never be logged or audited.
const marker = "contoso-secret-marker"

// callRecords holds what a test's calls logged and audited.
type callRecords struct {
	mu    sync.Mutex
	log   bytes.Buffer
	queue chan toolCallAudit
}

// budgetLimiter allows this many calls, then refuses.
type budgetLimiter struct{ left int }

type panicsWhenEncoded struct{}

type projectOnlyArgs struct {
	projectArgs
}

func Test_ToolPanics_ReturnsAnInternalErrorAndTheServerGoesOn(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	tools := map[string]toolFunc[projectOnlyArgs]{
		"panics_with_text": func(_ context.Context, _ *users_models.User, args projectOnlyArgs) (any, error) {
			panic("bad project " + args.Project)
		},
		"panics_at_runtime": func(context.Context, *users_models.User, projectOnlyArgs) (any, error) {
			var none []string
			return none[len(marker)], nil
		},
		"panics_when_encoded": func(context.Context, *users_models.User, projectOnlyArgs) (any, error) {
			return map[string]any{"value": panicsWhenEncoded{}}, nil
		},
	}
	for name, fn := range tools {
		t.Run(name, func(t *testing.T) {
			records := recordCalls(t)
			server := newServer(jsonEngine(t, func(*http.Request) any { return map[string]any{} }), false, "test")
			mcp.AddTool(server, &mcp.Tool{Name: name}, wrap(name, fn))
			session := connectInMemory(t, server)

			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name,
				Arguments: map[string]any{"project": marker}})

			require.NoError(t, err)
			assert.True(t, result.IsError)
			assert.Regexp(t, `^internal error \(reference [0-9a-f-]{36}`, resultText(result))
			assert.NotContains(t, resultText(result), marker)
			reference := strings.Fields(resultText(result))[3]
			assert.Contains(t, records.logged(), "reference="+strings.TrimSuffix(reference, ","))
			assert.Contains(t, records.logged(), "calls_test.go:", "the stack says where")
			entries := records.audited()
			require.Len(t, entries, 1)
			assert.Equal(t, "internal", entries[0].details.Failure)
			assert.Equal(t, name, entries[0].details.Name)
			records.assertNoMarker(t, entries)

			result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
			require.NoError(t, err)
			assert.False(t, result.IsError, "the next call on the same server works")
		})
	}
}

func Test_ResourcePanics_ReturnsAnInternalErrorAndTheServerGoesOn(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	records := recordCalls(t)
	server := newServer(jsonEngine(t, func(*http.Request) any { return map[string]any{} }), false, "test")
	tools := &toolSet{exec: &apiExecutor{}}
	server.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "obzly://projects/{project}/broken/{id}", Name: "broken"},
		tools.resourceHandler("broken", func(_ context.Context, _ *users_models.User, _ string, parts []string) (any, error) {
			panic(errors.New("bad id " + parts[3]))
		}))
	session := connectInMemory(t, server)

	_, err := session.ReadResource(context.Background(),
		&mcp.ReadResourceParams{URI: "obzly://projects/shop/broken/" + marker})

	require.ErrorContains(t, err, "internal error (reference ")
	entries := records.audited()
	require.Len(t, entries, 1)
	assert.Equal(t, "resource", entries[0].details.Kind)
	assert.Equal(t, "broken", entries[0].details.Name)
	assert.Equal(t, "internal", entries[0].details.Failure)
	records.assertNoMarker(t, entries)
	_, err = session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "obzly://sites"})
	assert.NoError(t, err)
}

func Test_WritePanics_IsLoggedAsInternal(t *testing.T) {
	useOpenLimiters(t)
	useConfirmTokens(t, acceptingTokens{})
	records := recordCalls(t)
	handler := wrapWrite("create_silence",
		func(context.Context, *users_models.User, writeCaller, createSilenceArgs) (*writePlan, error) {
			return &writePlan{summary: "Silence", apply: func(context.Context) (any, error) { panic(marker) }}, nil
		})

	_, _, err := handler(context.Background(), writeRequest(uuid.New(), writeScopes(), true),
		createSilenceArgs{confirmArg: confirmArg{Confirm: true, ConfirmToken: "token"}})

	require.ErrorContains(t, err, "internal error (reference ")
	assert.Contains(t, records.logged(), "failure=internal")
	assert.NotContains(t, records.logged(), marker)
}

func Test_FailedCall_IsLoggedAndAuditedWithItsKind(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	project := uuid.NewString()
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/control-plane/sites":
			_, _ = w.Write([]byte(`[{"id":"eu-1"},{"id":"us-1"}]`))
		case strings.HasPrefix(r.URL.Path, "/sites/us-1/"):
			panic("broken " + marker)
		default:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"no answer"}`))
		}
	})
	cases := []struct {
		name, tool    string
		args          map[string]any
		kind, outcome string
		auditedAs     string
		arguments     string
	}{
		{"unknown argument", "query_logs_sql", map[string]any{"site": "eu-1", "project": project, "sql": marker,
			marker: marker}, "bad_arguments", "failed", "query_logs_sql", "site,project,sql"},
		{"wrong type", "search_logs", map[string]any{"query": marker, "limit": marker}, "bad_arguments", "failed",
			"search_logs", "query,limit"},
		{"unknown tool", marker, map[string]any{"query": marker}, "bad_arguments", "failed", "unknown", ""},
		{"refused by the tool", "search_logs", map[string]any{"site": "eu-1", "project": project,
			"format": marker}, "bad_arguments", "failed", "search_logs", ""},
		{"no site", "log_fields", map[string]any{"project": project}, "missing_site", "failed", "log_fields", ""},
		{"no project", "log_fields", map[string]any{"site": "eu-1"}, "missing_project", "failed", "log_fields", ""},
		{"query id", "get_query_result", map[string]any{"queryId": marker}, "query_id", "failed",
			"get_query_result", ""},
		{"toolset", "cost_summary", map[string]any{}, "scope", "refused", "cost_summary", ""},
		{"site limit", "log_fields", map[string]any{"site": "ap-1", "project": project}, "scope", "refused",
			"log_fields", ""},
		{"write tool", "create_silence", map[string]any{"comment": marker}, "scope", "refused", "create_silence", ""},
		{"bug", "log_fields", map[string]any{"site": "us-1", "project": project}, "internal", "failed",
			"log_fields", ""},
		{"site", "log_fields", map[string]any{"site": "eu-1", "project": project}, "site_502", "failed",
			"log_fields", ""},
	}
	newWriteServer(engine, true, "test") // so create_silence is a known name
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			records := recordCalls(t)
			session := connectWithGrant(t, newServer(engine, true, "test"), grantFor(access_tokens.TokenScope{
				Sites: []string{"eu-1", "us-1"}, Toolsets: []string{"core"}}))

			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: test.tool,
				Arguments: test.args})

			assert.True(t, err != nil || result.IsError)
			entries := records.audited()
			require.Len(t, entries, 1)
			assert.Equal(t, test.kind, entries[0].details.Failure)
			assert.Equal(t, test.outcome, entries[0].details.Outcome)
			assert.Equal(t, test.auditedAs, entries[0].details.Name)
			assert.Contains(t, records.logged(), "failure="+test.kind+" ")
			if test.arguments != "" {
				assert.Contains(t, records.logged(), "arguments="+test.arguments+" ")
				assert.Contains(t, entries[0].message, "arguments "+strings.ReplaceAll(test.arguments, ",", " "))
			}
			records.assertNoMarker(t, entries)
		})
	}
}

func Test_RefusedResource_IsLoggedAndAudited(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	for uri, kind := range map[string]string{
		"obzly://projects/" + marker + "/dashboards": "scope",
		"obzly://" + marker:                          "bad_arguments",
	} {
		records := recordCalls(t)
		session := connectWithGrant(t, newServer(http.NotFoundHandler(), false, "test"),
			grantFor(access_tokens.TokenScope{Toolsets: []string{"core"}}))

		_, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})

		require.Error(t, err)
		entries := records.audited()
		require.Len(t, entries, 1, uri)
		assert.Equal(t, "resource", entries[0].details.Kind)
		assert.Equal(t, kind, entries[0].details.Failure)
		records.assertNoMarker(t, entries)
	}
}

func Test_InvalidCallFlood_StaysWithinTheRateLimitAndOneMoreLine(t *testing.T) {
	useLimiter(t, &budgetLimiter{left: 3})
	records := recordCalls(t)
	session := connectInMemory(t, newServer(http.NotFoundHandler(), false, "test"))

	for range 40 {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "query_logs_sql",
			Arguments: map[string]any{marker: marker}})
		require.NoError(t, err)
		assert.True(t, result.IsError)
	}
	for range 10 {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
		require.NoError(t, err)
		assert.Contains(t, resultText(result), "rate limit reached")
	}

	entries := records.audited()
	require.Len(t, entries, 4)
	for _, entry := range entries[:3] {
		assert.Equal(t, "bad_arguments", entry.details.Failure)
	}
	assert.Equal(t, "rate_limited", entries[3].details.Failure)
	assert.Equal(t, 1, strings.Count(records.logged(), "failure=rate_limited"))
	records.assertNoMarker(t, entries)
}

func Test_SuccessfulCall_IsRecordedOnceWithItsQueryJob(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	records := recordCalls(t)
	engine := jsonEngine(t, func(*http.Request) any {
		return logs_queryjobs.JobDTO{ID: "job-7", Kind: "search", Status: "running",
			CreatedAt: time.Now().UTC().Add(-90 * time.Second)}
	})
	session := connectInMemory(t, newServer(engine, false, "test"))

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "search_logs",
		Arguments: map[string]any{"project": uuid.NewString(), "query": marker}})

	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	entries := records.audited()
	require.Len(t, entries, 1)
	assert.Equal(t, "ok", entries[0].details.Outcome)
	line := records.logged()
	assert.Regexp(t, `tool=search_logs .*client=test .*progress=false ok=true jobId=job-7 queryStatus=running `+
		`jobAgeMs=9[0-9]{4}\n`, line)
	records.assertNoMarker(t, entries)
}

func Test_JobFailedWithoutAReason_NamesTheJob(t *testing.T) {
	for status, named := range map[int]bool{500: true, 503: true, 400: false, 408: false} {
		job := &logs_queryjobs.JobDTO{ID: "job-7", Status: "failed", Error: "query failed", ErrorStatus: status}

		_, rowsErr := (&toolSet{}).jobAnswer(queryHandle{}, "q_1", job, nil)
		_, documentErr := documentAnswer(queryHandle{}, "q_1", job)

		for _, err := range []error{rowsErr, documentErr} {
			require.Error(t, err)
			assert.Equal(t, named, strings.Contains(err.Error(), "job-7"), "%d: %v", status, err)
		}
	}
}

func Test_Call_PastItsTimeLimitOrCancelled_KeepsTheCause(t *testing.T) {
	engine := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	busy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"TOO_MANY_CONCURRENT_QUERIES"}`))
	})
	for _, handler := range []http.Handler{engine, busy} {
		exec := &apiExecutor{engine: handler}
		timed, cancelTimed := context.WithTimeout(context.Background(), 20*time.Millisecond)
		left, cancelLeft := context.WithCancel(context.Background())
		time.AfterFunc(20*time.Millisecond, cancelLeft)

		err := exec.siteCall(timed, testUser(), "", http.MethodGet, "/projects", nil, nil, nil)
		assert.Equal(t, "timeout", failureKind(err), err)
		err = exec.siteCall(left, testUser(), "", http.MethodGet, "/projects", nil, nil, nil)
		assert.Equal(t, "canceled", failureKind(err), err)
		cancelTimed()
	}
}

func Test_AllowlistRefusal_LeavesTheArgumentOutOfTheLog(t *testing.T) {
	err := siteCallAllowlist.check(http.MethodGet, "/traces/query/get/"+uuid.NewString()+"/..%2F"+marker)

	require.ErrorIs(t, err, errCallNotAllowed)
	assert.Equal(t, "internal", failureKind(err))
	assert.NotContains(t, failureReason(err), marker)
}

func recordCalls(t *testing.T) *callRecords {
	t.Helper()
	records := &callRecords{queue: make(chan toolCallAudit, 100)}
	log := slog.New(slog.NewTextHandler(records, nil))
	// Started first, so the real writer never reads this test's queue.
	auditStarted.Do(func() { go drainAuditQueue(auditQueue) })
	previousQueue, previousLogger := auditQueue, callLogger
	auditQueue, callLogger = records.queue, func() *slog.Logger { return log }
	t.Cleanup(func() { auditQueue, callLogger = previousQueue, previousLogger })
	return records
}

func (r *callRecords) Write(line []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.Write(line)
}

func (r *callRecords) logged() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.String()
}

func (r *callRecords) audited() []toolCallAudit {
	var entries []toolCallAudit
	for {
		select {
		case entry := <-r.queue:
			entries = append(entries, entry)
		default:
			return entries
		}
	}
}

func (r *callRecords) assertNoMarker(t *testing.T, entries []toolCallAudit) {
	t.Helper()
	assert.NotContains(t, r.logged(), marker)
	for _, entry := range entries {
		details, err := json.Marshal(entry.details)
		require.NoError(t, err)
		assert.NotContains(t, entry.message+string(details), marker)
	}
}

func (l *budgetLimiter) CheckRateLimit(id uuid.UUID, _, burst int) (*rate_limit.RateLimitResult, error) {
	// Two checks per call: the token's and the user's.
	if burst == tokenRateLimitBurst {
		l.left--
	}
	return &rate_limit.RateLimitResult{Allowed: l.left >= 0, RetryAfterSec: 1}, nil
}

func (panicsWhenEncoded) MarshalJSON() ([]byte, error) { panic("encoding " + marker) }
