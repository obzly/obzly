package mcp_server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	audit_logs "obzly/internal/features/audit_logs"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every read tool call and resource read gets an audit log entry, so what a
// token (or a prompt-injected agent) read can be traced afterwards. Entries
// name the tool, site, project, token and outcome, and carry a digest of the
// arguments, never their values: those can hold queries quoting sensitive
// text. Writes are queued and written by one goroutine, off the call's path.

// callMeta is what the wrapper knows about a call beyond its arguments.
type callMeta struct {
	duration time.Duration
	client   string
}

// toolCallAudit is one call to record; tokenID is the token or OAuth grant.
type toolCallAudit struct {
	userID  uuid.UUID
	tokenID *uuid.UUID
	message string
	details audit_logs.MCPCallDetails
}

const (
	// auditQueueSize bounds entries waiting for the database; past it an
	// entry is dropped (and counted in the app log) rather than slowing calls.
	auditQueueSize = 4096
	// maxAuditedName caps a site or project argument (and the client name) in an entry.
	maxAuditedName = 100
)

var (
	auditQueue   = make(chan toolCallAudit, auditQueueSize)
	auditStarted sync.Once
	auditDropped atomic.Int64
	// writeToolCallAudit stores an entry (a test may swap it).
	writeToolCallAudit = func(entry toolCallAudit) {
		audit_logs.GetAuditLogService().WriteMCPActivity(entry.message, entry.userID, entry.tokenID, entry.details)
	}
)

// auditToolCall queues an audit entry for a tool call (kind "tool"), a write
// that didn't run (kind "write") or a resource read (kind "resource").
func auditToolCall(
	kind, name string, userID uuid.UUID, info *auth.TokenInfo, input any, resultBytes int, err error, meta callMeta,
) {
	auditStarted.Do(func() { go drainAuditQueue(auditQueue) })
	entry := toolCallAudit{
		userID: userID, tokenID: grantIDOf(info), message: toolCallMessage(kind, name, info, input, resultBytes, err),
		details: callDetails(kind, name, input, resultBytes, err, meta),
	}
	select {
	case auditQueue <- entry:
	default:
		if dropped := auditDropped.Add(1); dropped == 1 || dropped%1000 == 0 {
			logger.GetLogger().Warn("mcp audit queue full: entries dropped", "dropped", dropped)
		}
	}
}

func drainAuditQueue(queue <-chan toolCallAudit) {
	for entry := range queue {
		writeToolCallAudit(entry)
	}
}

func toolCallMessage(kind, name string, info *auth.TokenInfo, input any, resultBytes int, err error) string {
	var parts []string
	if fields := argumentFields(input); fields != nil {
		for _, key := range []string{"site", "project"} {
			if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
				shown, _ := truncateUTF8(value, maxAuditedName)
				parts = append(parts, fmt.Sprintf("%s %q", key, shown))
			}
		}
	}
	if names, ok := input.(argumentNames); !ok {
		parts = append(parts, "arguments sha256:"+argumentsDigest(input))
	} else if len(names) > 0 {
		parts = append(parts, "arguments "+strings.Join(names, " "))
	}
	outcome := fmt.Sprintf("ok, %d bytes returned", resultBytes)
	if err != nil {
		outcome = "failed (" + failureKind(err) + ")"
		var api *apiError
		switch {
		case isScopeError(err):
			outcome = "refused (outside the token's scope)"
		case errors.As(err, &api) && api.status > 0:
			outcome = fmt.Sprintf("failed (status %d)", api.status)
		}
	}
	caller := "an unknown token"
	if info != nil {
		caller = callerFrom(info).describe()
	}
	said := outcome
	if len(parts) > 0 {
		said = strings.Join(parts, ", ") + "; " + outcome
	}
	return fmt.Sprintf("MCP %s %s by %s: %s", kind, name, caller, said)
}

// argumentsDigest identifies the arguments (to match calls) without them.
func argumentsDigest(input any) string {
	sum := sha256.Sum256([]byte(auditArgs(input)))
	return hex.EncodeToString(sum[:8])
}

func argumentFields(input any) map[string]any {
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil
	}
	var fields map[string]any
	if json.Unmarshal(encoded, &fields) != nil {
		return nil
	}
	return fields
}

// callDetails is the structured part of an entry, listed per token.
func callDetails(kind, name string, input any, resultBytes int, err error, meta callMeta) audit_logs.MCPCallDetails {
	details := audit_logs.MCPCallDetails{
		Kind: kind, Name: name, Outcome: "ok", Bytes: resultBytes, DurationMs: meta.duration.Milliseconds(),
	}
	details.Client, _ = truncateUTF8(strings.TrimSpace(meta.client), maxAuditedName)
	if fields := argumentFields(input); fields != nil {
		site, _ := fields["site"].(string)
		project, _ := fields["project"].(string)
		if uri, ok := fields["uri"].(string); ok && project == "" {
			project = projectOfResourceURI(uri)
		}
		details.Site, _ = truncateUTF8(strings.TrimSpace(site), maxAuditedName)
		details.Project, _ = truncateUTF8(strings.TrimSpace(project), maxAuditedName)
	}
	if err != nil {
		details.Outcome, details.Failure = "failed", failureKind(err)
		var api *apiError
		switch {
		case isScopeError(err):
			details.Outcome = "refused"
		case errors.As(err, &api):
			details.Status = api.status
		}
	}
	return details
}

// clientName is the name the MCP client gives itself (its clientInfo). Before
// protocol 2026-07-28 only initialize carries it, which a stateless server
// doesn't remember: then it is the User-Agent up to its comment. Characters
// that don't show are left out.
func clientName(session *mcp.ServerSession, header http.Header) string {
	name := ""
	if session != nil {
		if params := session.InitializeParams(); params != nil && params.ClientInfo != nil {
			name = params.ClientInfo.Name
		}
	}
	if strings.TrimSpace(name) == "" {
		name, _, _ = strings.Cut(header.Get("User-Agent"), "(")
	}
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, "")))
}

// grantIDOf is the token (or OAuth grant) an entry is listed under.
func grantIDOf(info *auth.TokenInfo) *uuid.UUID {
	if grant := grantFromInfo(info); grant != nil {
		return &grant.grantID
	}
	if info != nil {
		if tokenID, ok := info.Extra[tokenIDExtraKey].(uuid.UUID); ok {
			return &tokenID
		}
	}
	return nil
}

// projectOfResourceURI is the project segment of obzly://[sites/{site}/]projects/{project}/...
func projectOfResourceURI(uri string) string {
	parts := strings.Split(strings.TrimPrefix(uri, resourceScheme), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "projects" {
			project, _ := url.PathUnescape(parts[i+1])
			return project
		}
	}
	return ""
}
