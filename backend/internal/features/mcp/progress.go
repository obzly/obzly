package mcp_server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	logs_queryjobs "obzly/internal/features/logs/queryjobs"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Progress notifications (MCP notifications/progress) while a tool waits for
// a query job: only for a tools/call that sends a progressToken, which is
// then answered as an SSE stream - a JSON response can't carry them.

// progressStepSeconds splits a 20 s wait into polls, one notification each.
const progressStepSeconds = 4

type progressKey struct{}

// progressReporter sends one notification: elapsed seconds, what is happening.
type progressReporter func(elapsed float64, message string)

// withProgress gives the tool call a reporter when the client asked for progress.
func withProgress(ctx context.Context, request *mcp.CallToolRequest) context.Context {
	if request == nil || request.Params == nil || request.Session == nil {
		return ctx
	}
	token := request.Params.GetProgressToken()
	if token == nil {
		return ctx
	}
	session := request.Session
	return context.WithValue(ctx, progressKey{}, progressReporter(func(elapsed float64, message string) {
		_ = session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
			ProgressToken: token, Progress: elapsed, Message: message,
		})
	}))
}

func progressOf(ctx context.Context) progressReporter {
	report, _ := ctx.Value(progressKey{}).(progressReporter)
	return report
}

// reportJobProgress tells the client how a job it waits for is doing.
func reportJobProgress(ctx context.Context, job *logs_queryjobs.JobDTO, started time.Time) {
	report := progressOf(ctx)
	if report == nil {
		return
	}
	message := job.Status
	if job.Phase != "" && job.Phase != job.Status {
		message += " (" + job.Phase + ")"
	}
	if job.Rows > 0 {
		message += fmt.Sprintf(", %d rows found", job.Rows)
	}
	if job.SearchedThrough != nil {
		message += ", searched through " + job.SearchedThrough.UTC().Format(time.RFC3339)
	}
	report(time.Since(started).Seconds(), message)
}

// wantsProgress peeks at a POST: true for a tools/call with a progressToken.
// The body is put back for the MCP handler, which enforces its own size limit.
func wantsProgress(r *http.Request) bool {
	if r.Method != http.MethodPost || r.Body == nil {
		return false
	}
	peeked, err := io.ReadAll(io.LimitReader(r.Body, mcp.DefaultMaxRequestBodyBytes+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peeked), r.Body), r.Body}
	if err != nil || len(peeked) > mcp.DefaultMaxRequestBodyBytes {
		return false
	}
	type call struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]any `json:"_meta"`
		} `json:"params"`
	}
	var calls []call
	if bytes.HasPrefix(bytes.TrimSpace(peeked), []byte("[")) {
		if json.Unmarshal(peeked, &calls) != nil {
			return false
		}
	} else {
		var single call
		if json.Unmarshal(peeked, &single) != nil {
			return false
		}
		calls = []call{single}
	}
	for _, c := range calls {
		if c.Method == "tools/call" && c.Params.Meta["progressToken"] != nil {
			return true
		}
	}
	return false
}
