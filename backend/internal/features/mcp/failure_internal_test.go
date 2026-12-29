package mcp_server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"obzly/internal/util/logger"

	"github.com/stretchr/testify/assert"
)

// A failed call's log says why without what the user asked for: quoted
// values and long numbers are left out, and the text is cut short.
func Test_FailureKindAndReason_ClassifyWithoutQuotingTheRequest(t *testing.T) {
	siteErr := &apiError{status: 400, message: `Binder Error: column "card_number" not found near 'contoso-4111111111111111'`}

	assert.Equal(t, "site_400", failureKind(fmt.Errorf("query failed: %w", siteErr)))
	assert.Equal(t, "canceled", failureKind(context.Canceled))
	assert.Equal(t, "timeout", failureKind(fmt.Errorf("search: %w", context.DeadlineExceeded)))
	assert.Equal(t, "bad_arguments", failureKind(errors.New("format must be json or compact")))
	assert.Equal(t, "too_large", failureKind(fmt.Errorf("trace: %w", errResponseTooLarge)))
	reason := failureReason(siteErr)
	assert.Equal(t, "Binder Error: column [left out: may quote stored data or the query]", reason)
	// %q escapes a quote in the value, which must not end the quoted part early.
	own := fmt.Errorf("filterValue must not be %q", `x" contoso secret`)
	assert.NotRegexp(t, "contoso|secret", failureReason(own))
	long := failureReason(errors.New(strings.Repeat("too many rows ", 40)))
	assert.LessOrEqual(t, len(long), maxFailureReason+len("…"))
}

// DuckDB quotes names without escaping the quotes in them, and a PromQL error
// escapes them: neither may end the quoted part early.
func Test_FailureReason_QuotesWithinQuotes_LeaveNoQueryText(t *testing.T) {
	for message, want := range map[string]string{
		`invalid query: Parser Error: syntax error at or near ""contoso-secret name""`: "Parser Error: syntax error",
		`invalid query: Binder Error: Referenced column "a"contoso-secret name" not found in FROM clause!` +
			"\n\nLINE 1: SELECT \"a\"\"contoso-secret name\" FROM logs\n               ^": "Binder Error: Referenced column",
		`invalid query: query reads "Binder Error: contoso-secret name": only table logs can be queried`: "query reads",
		`project "Parser Error: contoso-secret name" not found`:                                          "project",
		`invalid PromQL: 1:4: parse error: unexpected string "\"contoso-secret name\""`:                  "parse error: unexpected string",
	} {
		reason := failureReason(&apiError{status: 400, message: message})
		assert.NotRegexp(t, "contoso|secret|name", reason)

		var out bytes.Buffer
		logger.New(&out).Info("mcp tool call", "reason", reason)
		assert.NotRegexp(t, "contoso|secret|name", out.String())
		assert.Contains(t, out.String(), want)
	}
}
