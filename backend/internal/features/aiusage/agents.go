package aiusage

import (
	"context"
	"sort"
	"strconv"

	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
)

const (
	// loopToolRepeats: a run that calls one tool this many times is flagged
	// as a possible loop.
	loopToolRepeats   = 10
	maxAgentRows      = 100
	maxAgentRuns      = 20
	maxConversations  = 20
	agentStringFields = 4
)

// AgentRowDTO is one agent's runs. A run is a trace with an agent span
// (gen_ai.operation.name invoke_agent and the like), named after its first
// agent span; its model and tool calls are the trace's.
type AgentRowDTO struct {
	Name       string  `json:"name"`
	Runs       int64   `json:"runs"`
	Failed     int64   `json:"failed"`
	P50Ms      float64 `json:"p50Ms"`
	P95Ms      float64 `json:"p95Ms"`
	LLMCalls   int64   `json:"llmCalls"`
	ToolCalls  int64   `json:"toolCalls"`
	ToolErrors int64   `json:"toolErrors"`
	// Loops: runs that called one tool loopToolRepeats times or more.
	Loops        int64    `json:"loops"`
	LastRun      int64    `json:"lastRun"`
	InputTokens  int64    `json:"inputTokens"`
	OutputTokens int64    `json:"outputTokens"`
	CostUSD      *float64 `json:"costUsd"`
	Unpriced     bool     `json:"unpriced"`
}

type AgentToolDTO struct {
	Name   string  `json:"name"`
	Calls  int64   `json:"calls"`
	Errors int64   `json:"errors"`
	P95Ms  float64 `json:"p95Ms"`
	Runs   int64   `json:"runs"`
}

// AgentRunDTO is one run among the failed, then the slowest.
type AgentRunDTO struct {
	TraceID         string   `json:"traceId"`
	Agent           string   `json:"agent"`
	Service         string   `json:"service"`
	Started         int64    `json:"started"`
	DurationMs      float64  `json:"durationMs"`
	Failed          bool     `json:"failed"`
	LLMCalls        int64    `json:"llmCalls"`
	ToolCalls       int64    `json:"toolCalls"`
	ToolErrors      int64    `json:"toolErrors"`
	MostToolRepeats int64    `json:"mostToolRepeats"`
	Loop            bool     `json:"loop"`
	ConversationID  string   `json:"conversationId"`
	InputTokens     int64    `json:"inputTokens"`
	OutputTokens    int64    `json:"outputTokens"`
	CostUSD         *float64 `json:"costUsd"`
	UnpricedTokens  bool     `json:"unpricedTokens"`
}

// ConversationDTO is a gen_ai.conversation.id's model use across its runs.
type ConversationDTO struct {
	ID           string   `json:"id"`
	Runs         int64    `json:"runs"`
	InputTokens  int64    `json:"inputTokens"`
	OutputTokens int64    `json:"outputTokens"`
	CostUSD      *float64 `json:"costUsd"`
	Unpriced     bool     `json:"unpriced"`
}

type AgentsResponseDTO struct {
	Agents        []AgentRowDTO     `json:"agents"`
	Tools         []AgentToolDTO    `json:"tools"`
	Runs          []AgentRunDTO     `json:"runs"`
	Conversations []ConversationDTO `json:"conversations"`
	LoopRepeats   int               `json:"loopRepeats"`
}

// tokenSums is one model's tokens for an agent, run or conversation.
type tokenSums struct {
	input, output, cached, cacheWrite float64
}

// GetLLMAgents summarizes agent runs: per agent, per tool, the notable
// runs and the costliest conversations. Never returns message content.
func (s *AIUsageService) GetLLMAgents(
	ctx context.Context, projectID uuid.UUID, filter *UsageFilter, user *users_models.User,
) (*AgentsResponseDTO, error) {
	if err := s.authorize(projectID, user, filter); err != nil {
		return nil, err
	}
	prices, err := loadPrices(projectID)
	if err != nil {
		return nil, err
	}
	rows, err := cachedQueryLLM(ctx, projectID, filter.From, filter.To, s.scanBudget(), agentsSQL())
	if err != nil {
		return nil, err
	}
	return buildAgents(rows, prices), nil
}

// agentsSQL is every section of the agents view in one statement over
// "genai": tag, four strings, then ten numbers.
func agentsSQL() string {
	loops := strconv.Itoa(loopToolRepeats)
	tokens := `sum(coalesce(input_tokens, 0)), sum(coalesce(output_tokens, 0)), sum(coalesce(cached_tokens, 0)),
	sum(coalesce(cache_write_tokens, 0))`
	pad := func(n int) string {
		out := ""
		for range n {
			out += ", NULL"
		}
		return out
	}
	return `WITH runs AS (
	SELECT trace_id,
		coalesce(nullif(arg_min(agent_name, ts) FILTER (WHERE kind = 'agent'), ''),
			arg_min(service, ts) FILTER (WHERE kind = 'agent')) AS agent,
		arg_min(service, ts) FILTER (WHERE kind = 'agent') AS service,
		epoch_ms(min(ts) FILTER (WHERE kind = 'agent')::TIMESTAMP) AS started,
		arg_min(duration_ms, ts) FILTER (WHERE kind = 'agent') AS duration_ms,
		coalesce(bool_or(is_error) FILTER (WHERE kind = 'agent'), false) AS failed,
		count(*) FILTER (WHERE kind = 'inference') AS llm_calls,
		count(*) FILTER (WHERE kind = 'tool') AS tool_calls,
		count(*) FILTER (WHERE kind = 'tool' AND is_error) AS tool_errors,
		coalesce(max(nullif(conversation_id, '')), '') AS conversation
	FROM genai GROUP BY trace_id
	HAVING count(*) FILTER (WHERE kind = 'agent') > 0
),
repeats AS (
	SELECT trace_id, max(n) AS most FROM (
		SELECT trace_id, tool_name, count(*) AS n FROM genai WHERE kind = 'tool' GROUP BY 1, 2
	) GROUP BY 1
),
r AS (SELECT runs.*, coalesce(repeats.most, 0) AS most FROM runs LEFT JOIN repeats USING (trace_id)),
top_runs AS (SELECT * FROM r ORDER BY failed DESC, duration_ms DESC LIMIT ` + strconv.Itoa(maxAgentRuns) + `),
calls AS (
	SELECT genai.*, r.agent AS run_agent, r.conversation AS run_conversation
	FROM genai JOIN r USING (trace_id) WHERE genai.kind = 'inference'
),
top_conversations AS (
	SELECT run_conversation FROM calls WHERE run_conversation <> ''
	GROUP BY 1 ORDER BY sum(coalesce(input_tokens, 0) + coalesce(output_tokens, 0)) DESC
	LIMIT ` + strconv.Itoa(maxConversations) + `
)
SELECT 'agent', agent, '', '', '', count(*), count(*) FILTER (WHERE failed),
	quantile_cont(duration_ms, 0.5), quantile_cont(duration_ms, 0.95), sum(llm_calls), sum(tool_calls),
	sum(tool_errors), count(*) FILTER (WHERE most >= ` + loops + `), max(started), NULL
FROM r GROUP BY agent
UNION ALL
SELECT 'run', trace_id, agent, service, conversation, started, duration_ms, failed::INTEGER, llm_calls,
	tool_calls, tool_errors, most` + pad(3) + `
FROM top_runs
UNION ALL
SELECT 'tool', tool_name, '', '', '', count(*), count(*) FILTER (WHERE is_error),
	quantile_cont(duration_ms, 0.95), count(DISTINCT trace_id)` + pad(6) + `
FROM genai WHERE kind = 'tool' GROUP BY tool_name
UNION ALL
SELECT 'agent_cost', run_agent, model, '', '', ` + tokens + `` + pad(6) + `
FROM calls GROUP BY run_agent, model
UNION ALL
SELECT 'run_cost', trace_id, model, '', '', ` + tokens + `` + pad(6) + `
FROM calls WHERE trace_id IN (SELECT trace_id FROM top_runs) GROUP BY trace_id, model
UNION ALL
SELECT 'conversation', run_conversation, model, '', '', ` + tokens + `, count(DISTINCT trace_id)` + pad(5) + `
FROM calls WHERE run_conversation IN (SELECT run_conversation FROM top_conversations)
GROUP BY run_conversation, model`
}

func buildAgents(rows [][]any, prices []*ModelPrice) *AgentsResponseDTO {
	response := &AgentsResponseDTO{
		Agents: []AgentRowDTO{}, Tools: []AgentToolDTO{}, Runs: []AgentRunDTO{}, Conversations: []ConversationDTO{},
		LoopRepeats: loopToolRepeats,
	}
	agents := map[string]*AgentRowDTO{}
	runs := map[string]*AgentRunDTO{}
	conversations := map[string]*ConversationDTO{}
	agentTokens := map[string]map[string]tokenSums{}
	runTokens := map[string]map[string]tokenSums{}
	conversationTokens := map[string]map[string]tokenSums{}
	addTokens := func(into map[string]map[string]tokenSums, key, model string, n []any) {
		if into[key] == nil {
			into[key] = map[string]tokenSums{}
		}
		into[key][model] = tokenSums{toFloat(n[0]), toFloat(n[1]), toFloat(n[2]), toFloat(n[3])}
	}
	for _, r := range rows {
		tag, key, sub, extra, extra2 := toString(r[0]), toString(r[1]), toString(r[2]), toString(r[3]), toString(r[4])
		n := r[1+agentStringFields:]
		switch tag {
		case "agent":
			agents[key] = &AgentRowDTO{
				Name: key, Runs: toInt(n[0]), Failed: toInt(n[1]), P50Ms: toFloat(n[2]), P95Ms: toFloat(n[3]),
				LLMCalls: toInt(n[4]), ToolCalls: toInt(n[5]), ToolErrors: toInt(n[6]), Loops: toInt(n[7]),
				LastRun: toInt(n[8]),
			}
		case "run":
			runs[key] = &AgentRunDTO{
				TraceID: key, Agent: sub, Service: extra, ConversationID: extra2, Started: toInt(n[0]),
				DurationMs: toFloat(n[1]), Failed: toInt(n[2]) == 1, LLMCalls: toInt(n[3]), ToolCalls: toInt(n[4]),
				ToolErrors: toInt(n[5]), MostToolRepeats: toInt(n[6]), Loop: toInt(n[6]) >= loopToolRepeats,
			}
		case "tool":
			response.Tools = append(response.Tools, AgentToolDTO{
				Name: key, Calls: toInt(n[0]), Errors: toInt(n[1]), P95Ms: toFloat(n[2]), Runs: toInt(n[3]),
			})
		case "agent_cost":
			addTokens(agentTokens, key, sub, n)
		case "run_cost":
			addTokens(runTokens, key, sub, n)
		case "conversation":
			addTokens(conversationTokens, key, sub, n)
			conversation := conversations[key]
			if conversation == nil {
				conversation = &ConversationDTO{ID: key}
				conversations[key] = conversation
			}
			conversation.Runs = max(conversation.Runs, toInt(n[4]))
		}
	}

	for name, agent := range agents {
		agent.InputTokens, agent.OutputTokens, agent.CostUSD, agent.Unpriced = priceTokens(agentTokens[name], prices)
		response.Agents = append(response.Agents, *agent)
	}
	for id, run := range runs {
		run.InputTokens, run.OutputTokens, run.CostUSD, run.UnpricedTokens = priceTokens(runTokens[id], prices)
		response.Runs = append(response.Runs, *run)
	}
	for id, conversation := range conversations {
		conversation.InputTokens, conversation.OutputTokens, conversation.CostUSD, conversation.Unpriced =
			priceTokens(conversationTokens[id], prices)
		response.Conversations = append(response.Conversations, *conversation)
	}

	sort.Slice(response.Agents, func(i, j int) bool {
		if response.Agents[i].Runs != response.Agents[j].Runs {
			return response.Agents[i].Runs > response.Agents[j].Runs
		}
		return response.Agents[i].Name < response.Agents[j].Name
	})
	if len(response.Agents) > maxAgentRows {
		response.Agents = response.Agents[:maxAgentRows]
	}
	sort.Slice(response.Tools, func(i, j int) bool {
		if response.Tools[i].Calls != response.Tools[j].Calls {
			return response.Tools[i].Calls > response.Tools[j].Calls
		}
		return response.Tools[i].Name < response.Tools[j].Name
	})
	if len(response.Tools) > maxAgentRows {
		response.Tools = response.Tools[:maxAgentRows]
	}
	sort.Slice(response.Runs, func(i, j int) bool {
		a, b := response.Runs[i], response.Runs[j]
		if a.Failed != b.Failed {
			return a.Failed
		}
		return a.DurationMs > b.DurationMs
	})
	sort.Slice(response.Conversations, func(i, j int) bool {
		a, b := response.Conversations[i], response.Conversations[j]
		if costOf(a.CostUSD) != costOf(b.CostUSD) {
			return costOf(a.CostUSD) > costOf(b.CostUSD)
		}
		return a.InputTokens+a.OutputTokens > b.InputTokens+b.OutputTokens
	})
	return response
}

// priceTokens totals tokens by model: the cost of priced models (nil when
// none is priced) and whether any model with tokens has no price.
func priceTokens(byModel map[string]tokenSums, prices []*ModelPrice) (int64, int64, *float64, bool) {
	var input, output float64
	var cost *float64
	unpriced := false
	for model, sums := range byModel {
		input += sums.input
		output += sums.output
		if sums.input == 0 && sums.output == 0 {
			continue
		}
		price := matchPrice(prices, model)
		if price == nil {
			unpriced = true
			continue
		}
		if cost == nil {
			cost = new(float64)
		}
		*cost += price.cost(sums.input, sums.output, sums.cached, sums.cacheWrite)
	}
	return int64(input), int64(output), cost, unpriced
}

func costOf(cost *float64) float64 {
	if cost == nil {
		return -1
	}
	return *cost
}
