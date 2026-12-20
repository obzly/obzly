export type CodingAgentName = 'codex' | 'gemini_cli';

export interface CodingAgentRow {
  agent: CodingAgentName;
  sessions: number;
  users: number;
  requests: number;
  errors: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  reasoningTokens: number;
  p95Ms: number;
  toolCalls: number;
  toolFailures: number;
  prompts: number;
  lastSeen: number;
  costUsd: number | null;
  /** 'reported': the agent's own estimate (Codex); 'prices': the project's model prices. */
  costSource: 'reported' | 'prices';
  unpricedModels: string[];
}

export interface CodingAgentBreakdown {
  agent: CodingAgentName;
  key: string;
  requests: number;
  tokens: number;
  failures: number;
  costUsd: number | null;
}

export interface CodingAgentsResponse {
  agents: CodingAgentRow[];
  users: CodingAgentBreakdown[];
  models: CodingAgentBreakdown[];
  tools: CodingAgentBreakdown[];
}
