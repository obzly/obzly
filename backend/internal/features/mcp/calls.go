package mcp_server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/util/logger"
	"obzly/internal/util/rate_limit"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every tool call and resource read ends in one log line and one audit entry,
// failed and refused ones too, with the kind of failure. Only a write's
// preview, the question to its user and a declined write leave neither. No
// argument values are kept, but for the site and project in an audit entry
// and the arguments of a write that ran; nor argument or tool names this
// server doesn't know: those can be anything the user (or a prompt-injected
// agent) wrote.

// Failure kinds, besides canceled, timeout and site_<status> (failureKind).
const (
	kindBadArguments   = "bad_arguments"
	kindMissingSite    = "missing_site"
	kindMissingProject = "missing_project"
	kindQueryID        = "query_id"
	kindScope          = "scope"
	kindRateLimited    = "rate_limited"
	kindTooLarge       = "too_large"
	kindInternal       = "internal"
)

const (
	callTool     = "tool"
	callResource = "resource"
	callWrite    = "write"
	unknownName  = "unknown"

	maxPanicFrames = 32
	// Rate-limited calls are recorded once per token and limitNoteEvery.
	limitNoteEvery = time.Minute
	maxLimitNotes  = 10_000
)

// callError is a failure with its kind; without one, its cause has it. Its
// text is for the agent.
type callError struct {
	kind, message string
	cause         error
}

// mcpCall is one tool call or resource read: who makes it and what its log
// line and audit entry say. callMiddleware puts it in the context.
type mcpCall struct {
	kind, name string
	user       *users_models.User
	info       *auth.TokenInfo
	client     string
	progress   bool
	started    time.Time
	arguments  argumentNames
	// limited: the rate limits were applied. recorded: it has its log line.
	limited, recorded, failed bool
	// The query job it started or asked for.
	jobID, jobStatus string
	jobCreated       time.Time
	// pickedSite was filled in for a missing site; siteChoices are the
	// sites to name in the error when there are several.
	pickedSite  string
	siteChoices []string
	// queryNote says how its search query was read (parseSearch).
	queryNote string
}

type mcpCallKey struct{}

// argumentNames stand in for the arguments of a call that never reached its
// tool: the names it gave that the tool has.
type argumentNames []string

// toolArguments is what the middleware needs to know of a tool's arguments.
type toolArguments struct {
	names []string
	// needsSite: site is required on a control plane and read from the
	// arguments. False for write tools: they never get a site picked.
	needsSite bool
}

var (
	knownTools sync.Map // name -> toolArguments, filled by wrap and wrapWrite

	// callLogger is the app's logger; a test swaps it.
	callLogger = logger.GetLogger

	limitNotes = rate_limit.NewKeyedLimiter[uuid.UUID](1, 1, maxLimitNotes)

	errCallRejected = &callError{kind: kindBadArguments, message: "rejected before the tool ran: unknown name, or " +
		"arguments that don't match its schema"}
	errNeedsWriteAccess = &scopeError{"a write tool, called without write access"}
)

func (e *callError) Error() string { return e.message }

func (e *callError) Unwrap() error { return e.cause }

// internalErrorf is a failure of this server, not of the call.
func internalErrorf(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return &callError{kind: kindInternal, message: err.Error(), cause: err}
}

// callMiddleware is the outermost one: it turns a panic anywhere below into
// an error and records the failures no tool or resource recorded itself, such
// as arguments the SDK rejects.
func callMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		ctx, call := callOf(ctx, req)
		result, err := guarded(method, func() (mcp.Result, error) { return next(ctx, method, req) })
		if call.kind == "" || call.user == nil {
			return result, err
		}
		if call.recorded {
			if err != nil && !call.failed {
				callLogger().Error("mcp result doesn't match the tool's output schema", "tool", call.name)
			}
			return result, err
		}
		if tool, ok := result.(*mcp.CallToolResult); err == nil && (!ok || tool == nil || !tool.IsError) {
			return result, nil
		}

		var own *callError
		ownError := errors.As(err, &own) || isScopeError(err)
		// Before recording, so refused calls can't flood the audit log.
		if limitErr := call.limit(); limitErr != nil {
			err, ownError = limitErr, true
		}
		reason := err
		if !ownError {
			reason = errCallRejected
			// Bad arguments come back as a result; an error means this server has no such tool.
			if call.kind == callWrite && err != nil {
				reason = errNeedsWriteAccess
			}
		}
		if !call.recorded {
			call.record(call.arguments, 0, reason)
		}
		if ownError && call.kind != callResource {
			return errorResult(err), nil
		}
		return result, err
	}
}

// callOf is the context's call, or a new one for req (added to the context).
func callOf(ctx context.Context, req mcp.Request) (context.Context, *mcpCall) {
	if call := callFrom(ctx); call != nil {
		return ctx, call
	}
	call := &mcpCall{started: time.Now()}
	var header http.Header
	if extra := req.GetExtra(); extra != nil {
		header = extra.Header
		if extra.TokenInfo != nil {
			call.info = extra.TokenInfo
			call.user, _ = extra.TokenInfo.Extra[userExtraKey].(*users_models.User)
		}
	}
	session, _ := req.GetSession().(*mcp.ServerSession)
	call.client = clientName(session, header)
	switch typed := req.(type) {
	case *mcp.CallToolRequest:
		call.kind, call.name = callTool, unknownName
		if typed.Params == nil {
			break
		}
		if tool, ok := toolArgumentsOf(typed.Params.Name); ok {
			call.name, call.arguments = typed.Params.Name, tool.given(typed.Params.Arguments)
			if toolsetOfTool(call.name) == access_tokens.ToolsetWrite {
				call.kind = callWrite
			}
		}
	case *mcp.ReadResourceRequest:
		call.kind, call.name = callResource, unknownName
	}
	return context.WithValue(ctx, mcpCallKey{}, call), call
}

func callFrom(ctx context.Context) *mcpCall {
	call, _ := ctx.Value(mcpCallKey{}).(*mcpCall)
	return call
}

// noteJob names the query job a call is about in its log line.
func noteJob(ctx context.Context, job *logs_queryjobs.JobDTO) {
	if call := callFrom(ctx); call != nil && jobIDPattern.MatchString(job.ID) {
		call.jobID, call.jobStatus, call.jobCreated = job.ID, job.Status, job.CreatedAt
	}
}

// limit applies the rate limits, once per call, and records a call they refuse.
func (c *mcpCall) limit() error {
	if c.limited {
		return nil
	}
	c.limited = true
	err := checkRateLimits(c.user.ID, c.tokenID())
	if err != nil {
		c.recordLimited(err)
	}
	return err
}

// recordLimited records a rate-limited call, unless one of this token just was.
func (c *mcpCall) recordLimited(err error) {
	key := c.tokenID()
	if key == uuid.Nil {
		key = c.user.ID
	}
	if limitNotes.TakeN(key, 1, 1/limitNoteEvery.Seconds(), 1) {
		c.record(argumentNames(nil), 0, err)
	}
	c.recorded, c.failed = true, true
}

// record writes the call's log line and audit entry.
func (c *mcpCall) record(input any, resultBytes int, err error) {
	c.log(input, err)
	auditToolCall(c.kind, c.name, c.user.ID, c.info, input, resultBytes, err,
		callMeta{duration: time.Since(c.started), client: c.client})
}

func (c *mcpCall) log(input any, err error) {
	c.recorded, c.failed = true, err != nil
	message, key := "mcp tool call", "tool"
	switch c.kind {
	case callResource:
		message, key = "mcp resource read", "resource"
	case callWrite:
		message = "mcp write tool call"
	}
	clientID, _ := c.info.Extra[clientIDExtraKey].(string)
	client, _ := truncateUTF8(strings.TrimSpace(c.client), maxAuditedName)
	attrs := []any{key, c.name, "userId", c.user.ID, "tokenId", c.tokenID(), "clientId", clientID, "client", client,
		"ms", time.Since(c.started).Milliseconds(), "progress", c.progress, "ok", err == nil}
	if c.jobID != "" {
		attrs = append(attrs, "jobId", c.jobID)
	}
	if c.jobStatus != "" {
		attrs = append(attrs, "queryStatus", c.jobStatus, "jobAgeMs", time.Since(c.jobCreated).Milliseconds())
	}
	if names, ok := input.(argumentNames); ok && len(names) > 0 {
		attrs = append(attrs, "arguments", strings.Join(names, ","))
	}
	if err != nil {
		attrs = append(attrs, "failure", failureKind(err), "reason", failureReason(err))
	}
	callLogger().Info(message, attrs...)
}

func (c *mcpCall) tokenID() uuid.UUID {
	id, _ := c.info.Extra[tokenIDExtraKey].(uuid.UUID)
	return id
}

// guarded runs fn and turns a panic in it into an error: the SDK runs calls on
// goroutines of its own, where a panic ends the whole process.
func guarded[T any](name string, fn func() (T, error)) (out T, err error) {
	defer func() {
		if cause := recover(); cause != nil {
			reference := uuid.NewString()
			callLogger().Error("mcp call panicked", "call", name, "reference", reference,
				"panic", panicText(cause), "stack", panicStack())
			err = &callError{kind: kindInternal, message: "internal error (reference " + reference +
				", for the administrator to find it in the server's log)"}
		}
	}()
	return fn()
}

// panicText leaves out what a panic was given, which can hold argument values;
// the runtime's own panics say what went wrong.
func panicText(cause any) string {
	if runtimeErr, ok := cause.(runtime.Error); ok {
		return failureReason(runtimeErr)
	}
	return fmt.Sprintf("%T", cause)
}

// panicStack is where the panic happened, without the arguments debug.Stack prints.
func panicStack() string {
	callers := make([]uintptr, maxPanicFrames)
	frames := runtime.CallersFrames(callers[:runtime.Callers(3, callers)])
	var stack []string
	for {
		frame, more := frames.Next()
		stack = append(stack, fmt.Sprintf("%s %s:%d", frame.Function, frame.File, frame.Line))
		if !more {
			return strings.Join(stack, "; ")
		}
	}
}

func errorResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}

// rememberTool keeps a tool's argument names, read from its argument struct
// like its input schema.
func rememberTool[In any](name string, write bool) {
	var tool toolArguments
	arguments, byQueryID := reflect.TypeFor[In](), reflect.TypeFor[queryIDArgs]()
	takesSite, queryNamesSite := false, arguments == byQueryID
	for _, field := range reflect.VisibleFields(arguments) {
		if field.Anonymous {
			takesSite = takesSite || field.Type == reflect.TypeFor[siteArg]()
			queryNamesSite = queryNamesSite || field.Type == byQueryID
			continue
		}
		if tag, _, _ := strings.Cut(field.Tag.Get("json"), ","); tag != "" && tag != "-" {
			tool.names = append(tool.names, tag)
		}
	}
	tool.needsSite = takesSite && !queryNamesSite && !write
	knownTools.Store(name, tool)
}

func toolArgumentsOf(name string) (toolArguments, bool) {
	known, _ := knownTools.Load(name)
	tool, ok := known.(toolArguments)
	return tool, ok
}

// given is the tool's own argument names among raw's.
func (a toolArguments) given(raw json.RawMessage) argumentNames {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	var names argumentNames
	for _, name := range a.names {
		if _, ok := fields[name]; ok {
			names = append(names, name)
		}
	}
	return names
}
