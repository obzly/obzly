package rum_reports

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"obzly/internal/query"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// The page reads a 400 on a filtered long range as "remove the filter".
func Test_RespondError_QueryTooLarge_Is422(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)

	respondError(ctx, &query.ScanBudgetError{Planned: 2 << 30, Budget: 1 << 30})

	require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
	require.Contains(t, recorder.Body.String(), "QUERY_TOO_LARGE")
}
