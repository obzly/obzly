package spans_querier

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
	"obzly/internal/util/attrnames"

	"github.com/google/uuid"
)

// maxLLMResultRows caps what one LLM calls statement returns.
const maxLLMResultRows = 10_000

// llmView: "llm" is the model calls among "genai", every GenAI span.
const llmView = "llm AS (SELECT * FROM genai WHERE kind = 'inference')"

// QueryLLMCalls runs request.SQL over "llm", the project's LLM call spans in
// the range, and "genai", those plus agent, tool and retrieval spans. Fragments extract only the columns in spans_core.LLMCallColumns
// (never content attributes such as gen_ai.input.messages), so neither the
// statement nor its caller can reach message text.
func (q *SpanQuerier) QueryLLMCalls(
	ctx context.Context,
	projectID uuid.UUID,
	request *spans_core.LLMCallsQueryDTO,
) (*spans_core.LLMCallsResultDTO, error) {
	from := clampToRepresentableRange(request.From)
	to := clampToRepresentableRange(request.To)
	result := &spans_core.LLMCallsResultDTO{Rows: [][]any{}}
	tail, records, err := q.inputs(ctx, projectID, from, to, segments.PruningHints{})
	if err != nil {
		return nil, err
	}

	maxRows := maxLLMResultRows
	if request.MaxRows > 0 {
		maxRows = request.MaxRows
	}
	extract := llmCallsSQL(request.CustomerAttribute, request.FeatureAttribute)
	whereArgs := []any{projectID.String(), from, to}
	_, err = q.runContext(ctx, query.Request{
		Segments:     records,
		LocalFiles:   tail,
		FragmentSQL:  extract,
		FragmentArgs: whereArgs,
		FinalSQL:     withViews("genai AS (SELECT * FROM "+query.ResultsPlaceholder+")", request.SQL),
		FinalArgs:    request.Args,
		SingleSQL:    withViews("genai AS ("+extract+")", request.SQL),
		SingleArgs:   append(append([]any{}, whereArgs...), request.Args...),
		ScanBudget:   request.ScanBudget,
	}, func(rows *sql.Rows) error {
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		for rows.Next() {
			if len(result.Rows) >= maxRows {
				result.Truncated = true
				break
			}
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				return fmt.Errorf("failed to scan LLM calls row: %w", err)
			}
			result.Rows = append(result.Rows, values)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to query LLM calls: %w", err)
	}
	return result, nil
}

// withViews puts the genai and llm views before statement, joining its own
// WITH list when it has one.
func withViews(genai, statement string) string {
	views := "WITH " + genai + ", " + llmView
	trimmed := strings.TrimLeft(statement, " \t\r\n")
	if len(trimmed) > 5 && strings.EqualFold(trimmed[:4], "with") && strings.ContainsAny(trimmed[4:5], " \t\r\n") {
		return views + ",\n" + trimmed[5:]
	}
	return views + "\n" + statement
}

// llmCallsSQL extracts GenAI spans, with the GenAI semantic conventions'
// current attribute names first and the older ones as fallbacks. kind sorts
// operations: usage on agent and workflow spans repeats their model calls',
// so only "inference" rows count tokens and cost. customer and feature are
// the project's chosen attributes, inlined only when already normal
// ([A-Za-z0-9_]), else empty.
func llmCallsSQL(customer, feature string) string {
	attr := func(key string) string { return "json_extract_string(attributes, '$." + key + "')" }
	// NULL for NaN and infinity too: JSON has neither, so one emptied the whole answer.
	num := func(key string) string {
		number := "TRY_CAST(" + attr(key) + " AS DOUBLE)"
		return "(CASE WHEN isfinite(" + number + ") THEN " + number + " END)"
	}
	chosen := func(key string) string {
		if key == "" || !attrnames.IsNormal(key) {
			return "''"
		}
		return "coalesce(" + attr(key) + ", '')"
	}
	operation := "lower(" + attr("gen_ai_operation_name") + ")"
	return `SELECT
	start_time AS ts,
	service_name AS service,
	` + attr("gen_ai_operation_name") + ` AS operation,
	CASE
		WHEN ` + operation + ` IN ('invoke_agent', 'create_agent', 'invoke_workflow', 'invoke_runner', 'plan', 'agent_call')
			OR ` + operation + ` LIKE 'invoke\_%' ESCAPE '\' THEN 'agent'
		WHEN ` + operation + ` IN ('execute_tool', 'tool_call') THEN 'tool'
		WHEN ` + operation + ` = 'retrieval' OR ` + operation + ` LIKE '%memory%' THEN 'retrieval'
		WHEN ` + operation + ` = 'user_prompt' THEN 'other'
		ELSE 'inference'
	END AS kind,
	coalesce(nullif(` + attr("gen_ai_request_model") + `, ''), ` + attr("gen_ai_response_model") + `, '') AS model,
	coalesce(` + attr("gen_ai_response_model") + `, '') AS response_model,
	coalesce(nullif(` + attr("gen_ai_provider_name") + `, ''), ` + attr("gen_ai_system") + `, '') AS provider,
	coalesce(` + num("gen_ai_usage_input_tokens") + `, ` + num("gen_ai_usage_prompt_tokens") + `) AS input_tokens,
	coalesce(` + num("gen_ai_usage_output_tokens") + `, ` + num("gen_ai_usage_completion_tokens") + `) AS output_tokens,
	` + num("gen_ai_usage_cache_read_input_tokens") + ` AS cached_tokens,
	coalesce(` + num("gen_ai_usage_cache_write_input_tokens") + `, ` + num("gen_ai_usage_cache_creation_input_tokens") + `) AS cache_write_tokens,
	` + num("gen_ai_usage_reasoning_output_tokens") + ` AS reasoning_tokens,
	` + num("gen_ai_response_time_to_first_chunk") + ` * 1000 AS ttft_ms,
	(status_code = 'ERROR' OR ` + attr("error_type") + ` IS NOT NULL) AS is_error,
	coalesce(` + attr("error_type") + `, '') AS error_type,
	coalesce(` + attr("gen_ai_response_finish_reasons") + `, '') AS finish_reasons,
	(epoch_ns(end_time) - epoch_ns(start_time)) / 1000000.0 AS duration_ms,
	trace_id,
	span_id,
	parent_span_id,
	coalesce(` + attr("server_address") + `, '') AS server_address,
	coalesce(` + attr("user_id") + `, ` + attr("enduser_id") + `, '') AS user_id,
	coalesce(nullif(` + attr("gen_ai_agent_name") + `, ''), ` + attr("gen_ai_main_agent_name") + `, '') AS agent_name,
	coalesce(` + attr("gen_ai_tool_name") + `, '') AS tool_name,
	coalesce(` + attr("gen_ai_conversation_id") + `, '') AS conversation_id,
	` + chosen(customer) + ` AS customer,
	` + chosen(feature) + ` AS feature
FROM ` + query.SourcePlaceholder + `
WHERE project_id = ? AND start_time >= ? AND start_time <= ?
	AND contains(attributes, 'gen_ai_operation_name') AND ` + attr("gen_ai_operation_name") + ` IS NOT NULL`
}
