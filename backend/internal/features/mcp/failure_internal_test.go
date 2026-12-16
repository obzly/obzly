package mcp_server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A failed call's log says why without what the user asked for: quoted
// values and long numbers are left out, and the text is cut short.
func Test_FailureKindAndReason_ClassifyWithoutQuotingTheRequest(t *testing.T) {
	siteErr := &apiError{status: 400, message: `Binder Error: column "card_number" not found near 'contoso-4111111111111111'`}

	assert.Equal(t, "site_400", failureKind(fmt.Errorf("query failed: %w", siteErr)))
	assert.Equal(t, "canceled", failureKind(context.Canceled))
	assert.Equal(t, "timeout", failureKind(fmt.Errorf("search: %w", context.DeadlineExceeded)))
	assert.Equal(t, "refused", failureKind(errors.New("format must be json or compact")))
	reason := failureReason(siteErr)
	assert.Equal(t, "Binder Error: column … not found near …", reason)
	long := failureReason(errors.New(strings.Repeat("too many rows ", 40)))
	assert.LessOrEqual(t, len(long), maxFailureReason+len("…"))
}
