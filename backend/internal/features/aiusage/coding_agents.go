package aiusage

import (
	"context"
	"sort"

	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
)

// Coding agents besides Claude Code (which has its own view), from their
// OTel log events in StreamAILogs. Field names are as stored (dots to "_").
const (
	AgentCodex  = "codex"
	AgentGemini = "gemini_cli"

	maxCodingAgentRows = 50
)

// CodingAgentRowDTO is one agent's use over the range. Codex reports its
// own cost estimate (codex.turn_cost); Gemini CLI's is from model prices.
type CodingAgentRowDTO struct {
	Agent           string   `json:"agent"`
	Sessions        int64    `json:"sessions"`
	Users           int64    `json:"users"`
	Requests        int64    `json:"requests"`
	Errors          int64    `json:"errors"`
	InputTokens     int64    `json:"inputTokens"`
	OutputTokens    int64    `json:"outputTokens"`
	CachedTokens    int64    `json:"cachedTokens"`
	ReasoningTokens int64    `json:"reasoningTokens"`
	P95Ms           float64  `json:"p95Ms"`
	ToolCalls       int64    `json:"toolCalls"`
	ToolFailures    int64    `json:"toolFailures"`
	Prompts         int64    `json:"prompts"`
	LastSeen        int64    `json:"lastSeen"`
	CostUSD         *float64 `json:"costUsd"`
	// CostSource: "reported" (the agent's estimate) or "prices".
	CostSource     string   `json:"costSource"`
	UnpricedModels []string `json:"unpricedModels"`
}

// CodingAgentBreakdownDTO is one user, model or tool of an agent.
type CodingAgentBreakdownDTO struct {
	Agent    string   `json:"agent"`
	Key      string   `json:"key"`
	Requests int64    `json:"requests"`
	Tokens   int64    `json:"tokens"`
	Failures int64    `json:"failures"`
	CostUSD  *float64 `json:"costUsd"`
}

type CodingAgentsResponseDTO struct {
	Agents []CodingAgentRowDTO       `json:"agents"`
	Users  []CodingAgentBreakdownDTO `json:"users"`
	Models []CodingAgentBreakdownDTO `json:"models"`
	Tools  []CodingAgentBreakdownDTO `json:"tools"`
}

// codingAgentQuery is how one agent's events read: which event is a model
// response and the fields of its tokens, model, user and session.
type codingAgentQuery struct {
	agent, prefix                     string
	response, responseFilter          string
	input, output, cached, reasoning  string
	model, user, session, duration    string
	errorEvent, errorFilter           string
	toolEvent, toolName, toolSuccess  string
	promptEvent, costEvent, costField string
	// billedReasoning: reasoning tokens are billed on top of output tokens
	// (Gemini's thoughts); OpenAI counts them inside output tokens.
	billedReasoning bool
}

var codingAgentQueries = []codingAgentQuery{
	{
		agent: AgentCodex, prefix: "codex.",
		response: "codex.sse_event", responseFilter: str("event_kind") + " = 'response.completed'",
		input: "input_token_count", output: "output_token_count", cached: "cached_token_count",
		reasoning: "reasoning_token_count", model: "model", user: "user_email", session: "conversation_id",
		duration:   "duration_ms",
		errorEvent: "codex.api_request", errorFilter: "(" + str("error_message") + " IS NOT NULL OR " +
			num("http_response_status_code") + " >= 400)",
		toolEvent: "codex.tool_result", toolName: "tool_name", toolSuccess: "success",
		promptEvent: "codex.user_prompt", costEvent: "codex.turn_cost", costField: "usage_estimated_usd",
	},
	{
		agent: AgentGemini, prefix: "gemini_cli.",
		response: "gemini_cli.api_response", responseFilter: "true",
		input: "input_token_count", output: "output_token_count", cached: "cached_content_token_count",
		reasoning: "thoughts_token_count", model: "model", user: "user_email", session: "session_id",
		duration:   "duration_ms",
		errorEvent: "gemini_cli.api_error", errorFilter: "true",
		toolEvent: "gemini_cli.tool_call", toolName: "function_name", toolSuccess: "success",
		promptEvent: "gemini_cli.user_prompt", billedReasoning: true,
	},
}

// GetCodingAgents summarizes Codex CLI and Gemini CLI use.
func (s *AIUsageService) GetCodingAgents(
	_ context.Context, projectID uuid.UUID, filter *UsageFilter, user *users_models.User,
) (*CodingAgentsResponseDTO, error) {
	if err := s.authorize(projectID, user, filter); err != nil {
		return nil, err
	}
	prices, err := loadPrices(projectID)
	if err != nil {
		return nil, err
	}
	response := &CodingAgentsResponseDTO{
		Agents: []CodingAgentRowDTO{}, Users: []CodingAgentBreakdownDTO{}, Models: []CodingAgentBreakdownDTO{},
		Tools: []CodingAgentBreakdownDTO{},
	}
	for _, q := range codingAgentQueries {
		results, err := logs_core.GetAIRepository().ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
			From: filter.From, To: filter.To, MessagePrefix: q.prefix, ScanBudget: s.scanBudget(),
			Statements: []logs_core.ScopedSQLStatement{{SQL: codingAgentSQL(q)}},
		})
		if err != nil {
			return nil, err
		}
		addCodingAgent(response, q, results[0].Rows, prices)
	}
	for _, list := range []*[]CodingAgentBreakdownDTO{&response.Users, &response.Models, &response.Tools} {
		sort.Slice(*list, func(i, j int) bool {
			a, b := (*list)[i], (*list)[j]
			if a.Requests != b.Requests {
				return a.Requests > b.Requests
			}
			return a.Agent+a.Key < b.Agent+b.Key
		})
		if len(*list) > maxCodingAgentRows {
			*list = (*list)[:maxCodingAgentRows]
		}
	}
	return response, nil
}

// codingAgentSQL: section tag, key, then numbers. "total" is one row;
// "user" and "model" rows split responses, failed requests and reported cost
// (with tokens per user and model for priced cost); "tool" rows count tool
// calls and failures.
func codingAgentSQL(q codingAgentQuery) string {
	tokens := func(field string) string { return "coalesce(" + num(field) + ", 0)" }
	cost := "0"
	if q.costEvent != "" {
		cost = "coalesce(sum(" + num(q.costField) + ") FILTER (WHERE ev = " + quote(q.costEvent) + "), 0)"
	}
	isResponse := "ev = " + quote(q.response) + " AND " + q.responseFilter
	keys := "coalesce(" + str(q.model) + ", '') AS model, coalesce(" + str(q.user) + ", '') AS usr"
	reportedCost := ""
	if q.costEvent != "" {
		reportedCost = `
	UNION ALL SELECT ` + keys + `, 0, 0, 0, 0, 0, 0, coalesce(` + num(q.costField) + `, 0) FROM e WHERE ev = ` +
			quote(q.costEvent)
	}
	return `WITH e AS (SELECT timestamp AS ts, message AS ev, fields::JSON AS f FROM logs),
r AS (
	SELECT ts, ` + keys + `,
		` + tokens(q.input) + ` AS input, ` + tokens(q.output) + ` AS output, ` + tokens(q.cached) + ` AS cached,
		` + tokens(q.reasoning) + ` AS reasoning, ` + num(q.duration) + ` AS duration
	FROM e WHERE ` + isResponse + `
),
b AS (
	SELECT model, usr, 1 AS req, 0 AS fail, input, output, cached, reasoning, 0.0 AS cost FROM r
	UNION ALL SELECT ` + keys + `, 0, 1, 0, 0, 0, 0, 0.0 FROM e WHERE ev = ` + quote(q.errorEvent) + ` AND ` +
		q.errorFilter + reportedCost + `
)
SELECT 'total', '',
	(SELECT count(*) FROM r), (SELECT count(*) FROM e WHERE ev = ` + quote(q.errorEvent) + ` AND ` + q.errorFilter + `),
	(SELECT coalesce(sum(input), 0) FROM r), (SELECT coalesce(sum(output), 0) FROM r),
	(SELECT coalesce(sum(cached), 0) FROM r), (SELECT coalesce(sum(reasoning), 0) FROM r),
	(SELECT coalesce(quantile_cont(duration, 0.95), 0) FROM r),
	count(*) FILTER (WHERE ev = ` + quote(q.toolEvent) + `),
	count(*) FILTER (WHERE ev = ` + quote(q.toolEvent) + ` AND ` + str(q.toolSuccess) + ` = 'false'),
	count(*) FILTER (WHERE ev = ` + quote(q.promptEvent) + `),
	count(DISTINCT ` + str(q.session) + `), count(DISTINCT ` + str(q.user) + `),
	coalesce(epoch_ms(max(ts)::TIMESTAMP), 0)::BIGINT, ` + cost + `
FROM e
UNION ALL
SELECT 'user', usr, sum(req)::BIGINT, sum(fail)::BIGINT, sum(input), sum(output), sum(cached), sum(reasoning), 0, 0, 0, 0, 0, 0, 0,
	sum(cost)
FROM b GROUP BY usr
UNION ALL
SELECT 'model', model, sum(req)::BIGINT, sum(fail)::BIGINT, sum(input), sum(output), sum(cached), sum(reasoning), 0, 0, 0, 0, 0, 0, 0,
	sum(cost)
FROM b GROUP BY model
UNION ALL
SELECT 'user_model', usr || chr(31) || model, count(*), 0, sum(input), sum(output), sum(cached), sum(reasoning),
	0, 0, 0, 0, 0, 0, 0, 0
FROM r GROUP BY usr, model
UNION ALL
SELECT 'tool', coalesce(` + str(q.toolName) + `, ''), count(*),
	count(*) FILTER (WHERE ` + str(q.toolSuccess) + ` = 'false'), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0
FROM e WHERE ev = ` + quote(q.toolEvent) + ` GROUP BY 2`
}

func addCodingAgent(response *CodingAgentsResponseDTO, q codingAgentQuery, rows [][]any, prices []*ModelPrice) {
	row := CodingAgentRowDTO{Agent: q.agent, CostSource: "prices", UnpricedModels: []string{}}
	userCost := map[string]*float64{}
	unpriced := map[string]bool{}
	var pricedTotal *float64
	addCost := func(into **float64, cost float64) {
		if *into == nil {
			*into = new(float64)
		}
		**into += cost
	}
	for _, r := range rows {
		key := toString(r[1])
		switch toString(r[0]) {
		case "total":
			row.Requests, row.Errors = toInt(r[2]), toInt(r[3])
			row.InputTokens, row.OutputTokens = int64(toFloat(r[4])), int64(toFloat(r[5]))
			row.CachedTokens, row.ReasoningTokens = int64(toFloat(r[6])), int64(toFloat(r[7]))
			row.P95Ms, row.ToolCalls, row.ToolFailures = toFloat(r[8]), toInt(r[9]), toInt(r[10])
			row.Prompts, row.Sessions, row.Users, row.LastSeen = toInt(r[11]), toInt(r[12]), toInt(r[13]), toInt(r[14])
			if q.costEvent != "" && toFloat(r[15]) > 0 {
				reported := toFloat(r[15])
				row.CostUSD, row.CostSource = &reported, "reported"
			}
		case "user":
			user := CodingAgentBreakdownDTO{
				Agent: q.agent, Key: key, Requests: toInt(r[2]), Failures: toInt(r[3]),
				Tokens: int64(toFloat(r[4]) + toFloat(r[5])),
			}
			if reported := toFloat(r[15]); reported > 0 {
				user.CostUSD = &reported
			}
			response.Users = append(response.Users, user)
		case "model":
			model := CodingAgentBreakdownDTO{
				Agent: q.agent, Key: key, Requests: toInt(r[2]), Failures: toInt(r[3]),
				Tokens: int64(toFloat(r[4]) + toFloat(r[5])),
			}
			// Gemini and Codex count cached tokens inside the input.
			if price := matchPrice(prices, key); price != nil {
				cost := price.cost(toFloat(r[4]), billedOutput(q, r), toFloat(r[6]), 0)
				model.CostUSD = &cost
				addCost(&pricedTotal, cost)
			} else if toFloat(r[4])+toFloat(r[5]) > 0 {
				unpriced[key] = true
			}
			if reported := toFloat(r[15]); reported > 0 {
				model.CostUSD = &reported
			}
			response.Models = append(response.Models, model)
		case "user_model":
			user, model, _ := cutUnit(key)
			if price := matchPrice(prices, model); price != nil {
				cost := price.cost(toFloat(r[4]), billedOutput(q, r), toFloat(r[6]), 0)
				ptr := userCost[user]
				addCost(&ptr, cost)
				userCost[user] = ptr
			}
		case "tool":
			response.Tools = append(response.Tools, CodingAgentBreakdownDTO{
				Agent: q.agent, Key: key, Requests: toInt(r[2]), Failures: toInt(r[3]),
			})
		}
	}
	if row.CostSource == "prices" {
		row.CostUSD = pricedTotal
		for model := range unpriced {
			row.UnpricedModels = append(row.UnpricedModels, model)
		}
		sort.Strings(row.UnpricedModels)
		for i := range response.Users {
			if user := &response.Users[i]; user.Agent == q.agent {
				user.CostUSD = userCost[user.Key]
			}
		}
	}
	if row.Requests > 0 || row.Prompts > 0 || row.ToolCalls > 0 {
		response.Agents = append(response.Agents, row)
	}
}

// billedOutput is a row's output tokens as billed: with reasoning tokens
// when the agent's provider bills them on top.
func billedOutput(q codingAgentQuery, r []any) float64 {
	if q.billedReasoning {
		return toFloat(r[5]) + toFloat(r[7])
	}
	return toFloat(r[5])
}

func cutUnit(key string) (string, string, bool) {
	for i := range len(key) {
		if key[i] == 31 {
			return key[:i], key[i+1:], true
		}
	}
	return key, "", false
}
