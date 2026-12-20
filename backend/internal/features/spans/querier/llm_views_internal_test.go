package spans_querier

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_WithViews_JoinsTheStatementsOwnWithList(t *testing.T) {
	assert.Equal(t, "WITH genai AS (x), "+llmView+"\nSELECT 1", withViews("genai AS (x)", "SELECT 1"))
	assert.Equal(t, "WITH genai AS (x), "+llmView+",\nruns AS (SELECT 1) SELECT * FROM runs",
		withViews("genai AS (x)", "  with runs AS (SELECT 1) SELECT * FROM runs"))
	assert.Equal(t, "WITH genai AS (x), "+llmView+"\nwithin", withViews("genai AS (x)", "within"),
		"only the WITH keyword")
}

func Test_LLMCallsSQL_InlinesOnlyNormalAttributeNames(t *testing.T) {
	assert.Contains(t, llmCallsSQL("tenant_id", ""), "'$.tenant_id'")
	injected := llmCallsSQL("x') OR 1=1 --", "a.b")
	assert.NotContains(t, injected, "OR 1=1")
	assert.NotContains(t, injected, "'$.a.b'")
}
