export type LlmGroupBy =
  'service' | 'model' | 'provider' | 'operation' | 'agent' | 'user' | 'customer' | 'feature';

export interface LlmOverviewParams {
  from: string;
  to: string;
  groupBy: LlmGroupBy;
  bucketSeconds?: number;
  /** 'previous' adds the summary of the equally long window before the range. */
  compare?: 'previous';
}

export interface LlmSummary {
  calls: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  errors: number;
  p50Ms: number;
  p95Ms: number;
  services: number;
  /** Covers models with a price only. */
  costUsd: number;
  /** Models that used tokens but have no price. */
  unpricedModels: string[];
  cacheWriteTokens: number;
  /** What cached input saved against full input prices (priced models only). */
  cacheSavingsUsd: number;
  /** Time to first token, streaming calls only (0 when none reported). */
  ttftP50Ms: number;
  ttftP95Ms: number;
  outputTokensPerSecond: number;
  rateLimited: number;
  finishReasons: LlmFinishReason[];
}

export interface LlmFinishReason {
  reason: string;
  calls: number;
}

export interface LlmTimeseriesPoint {
  bucket: number;
  model: string;
  calls: number;
  inputTokens: number;
  outputTokens: number;
}

export interface LlmBreakdownRow {
  key: string;
  calls: number;
  inputTokens: number;
  outputTokens: number;
  errors: number;
  p95Ms: number;
  /** null when none of the group's tokens have a price. */
  costUsd: number | null;
  hasTokens: boolean;
  unpriced: boolean;
}

export interface LlmOverview {
  summary: LlmSummary;
  timeseries: LlmTimeseriesPoint[];
  bucketSeconds: number;
  groupBy: LlmGroupBy;
  breakdown: LlmBreakdownRow[];
  latestCallAt: number;
  /** The equally long window before the range (compare: 'previous' only). */
  previous?: LlmSummary;
}

/** One call's metadata; message content is never returned. */
export interface LlmCall {
  kind: 'slow' | 'failed';
  timestamp: number;
  service: string;
  operation: string;
  model: string;
  provider: string;
  durationMs: number;
  inputTokens: number;
  outputTokens: number;
  isError: boolean;
  errorType: string;
  finishReasons: string[];
  traceId: string;
  spanId: string;
  serverAddress: string;
  ttftMs: number;
  agentName: string;
}

export interface LlmCallsResponse {
  slowest: LlmCall[];
  failed: LlmCall[];
}

export interface LlmAgentRow {
  name: string;
  runs: number;
  failed: number;
  p50Ms: number;
  p95Ms: number;
  llmCalls: number;
  toolCalls: number;
  toolErrors: number;
  /** Runs that called one tool loopRepeats times or more. */
  loops: number;
  lastRun: number;
  inputTokens: number;
  outputTokens: number;
  costUsd: number | null;
  unpriced: boolean;
}

export interface LlmAgentTool {
  name: string;
  calls: number;
  errors: number;
  p95Ms: number;
  runs: number;
}

export interface LlmAgentRun {
  traceId: string;
  agent: string;
  service: string;
  started: number;
  durationMs: number;
  failed: boolean;
  llmCalls: number;
  toolCalls: number;
  toolErrors: number;
  mostToolRepeats: number;
  loop: boolean;
  conversationId: string;
  inputTokens: number;
  outputTokens: number;
  costUsd: number | null;
  unpricedTokens: boolean;
}

export interface LlmConversation {
  id: string;
  runs: number;
  inputTokens: number;
  outputTokens: number;
  costUsd: number | null;
  unpriced: boolean;
}

export interface LlmAgentsResponse {
  agents: LlmAgentRow[];
  tools: LlmAgentTool[];
  runs: LlmAgentRun[];
  conversations: LlmConversation[];
  loopRepeats: number;
}

export interface LlmEvaluationLabel {
  label: string;
  count: number;
}

export interface LlmEvaluation {
  name: string;
  results: number;
  scored: number;
  average: number;
  min: number;
  max: number;
  errors: number;
  labels: LlmEvaluationLabel[];
  last: number;
}

export interface LlmEvaluationsResponse {
  evaluations: LlmEvaluation[];
}
