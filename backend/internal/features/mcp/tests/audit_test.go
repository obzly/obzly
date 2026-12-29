package mcp_server_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	audit_logs "obzly/internal/features/audit_logs"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Read calls left only an app log line: each now leaves an audit entry with
// the tool, project, token and outcome, and a digest instead of the arguments.
func Test_MCP_ReadToolCalls_AreAuditedWithoutTheirArguments(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProject("Audited "+uuid.NewString()[:8], owner, router)
	session := connect(t, server.URL, createToken(t, router, owner))
	secret := "fabrikam-payroll-" + uuid.NewString()[:8]

	callText(t, session, "list_projects", map[string]any{"name": secret})
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "query_logs_sql", Arguments: map[string]any{"project": project.ID.String(), "sql": "SELECT '" + secret +
			"' FROM pg_settings", "since": "1h"},
	})
	require.NoError(t, err)
	require.True(t, result.IsError)

	var entries []audit_logs.AuditLog
	require.Eventually(t, func() bool {
		entries = nil
		return storage.GetDb().Where("user_id = ? AND message LIKE ?", owner.UserID, "MCP tool %").
			Order("created_at").Find(&entries).Error == nil && len(entries) == 2
	}, 5*time.Second, 50*time.Millisecond)

	listed, queried := entries[0].Message, entries[1].Message
	assert.Contains(t, listed, `MCP tool list_projects by access token "test agent"`)
	assert.Contains(t, listed, "arguments sha256:")
	assert.Regexp(t, `ok, \d+ bytes returned`, listed)
	assert.Contains(t, queried, "MCP tool query_logs_sql")
	assert.Contains(t, queried, `project "`+project.ID.String()+`"`)
	assert.Contains(t, queried, "failed")
	for _, message := range []string{listed, queried} {
		assert.NotContains(t, message, secret)
		assert.NotContains(t, message, "SELECT")
	}
}

// Before protocol 2026-07-28 a call doesn't carry the client's name, and the
// server is stateless: its User-Agent stands in.
func Test_MCP_ClientName_IsAuditedOnEveryProtocol(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	token := createToken(t, router, owner)
	call := func(userAgent string) {
		request, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`))
		require.NoError(t, err)
		request.Header = http.Header{"Authorization": {"Bearer " + token}, "Content-Type": {"application/json"},
			"Accept": {"application/json, text/event-stream"}, "Mcp-Protocol-Version": {"2025-06-18"},
			"User-Agent": {userAgent}}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, http.StatusOK, response.StatusCode)
	}

	callText(t, connect(t, server.URL, token), "whoami", nil)
	call("Contoso Agent/1.2 (+https://contoso.example.com; ops@contoso.example.com)")
	call("agent\xff\u202e\u200b/" + strings.Repeat("x", 300))

	var entries []audit_logs.AuditLog
	require.Eventually(t, func() bool {
		entries = nil
		return storage.GetDb().Where("user_id = ? AND message LIKE ?", owner.UserID, "MCP tool whoami %").
			Order("created_at").Find(&entries).Error == nil && len(entries) == 3
	}, 5*time.Second, 50*time.Millisecond)
	var clients []string
	for _, entry := range entries {
		var details audit_logs.MCPCallDetails
		require.NotNil(t, entry.Details)
		require.NoError(t, json.Unmarshal([]byte(*entry.Details), &details))
		clients = append(clients, details.Client)
	}
	assert.Equal(t, []string{"test", "Contoso Agent/1.2", "agent/" + strings.Repeat("x", 94) + "…"}, clients)
}
