/** The opt-in scope that adds the MCP write tools; every token also has mcp:read. */
export const MCP_WRITE_SCOPE = 'mcp:write';

/** Toolsets a token can be given; core is always on, write comes with write access. */
export const TOOLSET_CORE = 'core';
export const TOOLSET_WRITE = 'write';
/** Stored on tokens from before toolsets existed: every toolset. */
export const TOOLSET_ALL = 'all';

export interface ToolsetInfo {
  name: string;
  title: string;
  description: string;
}

/** What a token or connected app may reach over MCP; empty sites or projects mean all. */
export interface TokenScope {
  sites: string[];
  projects: string[];
  toolsets: string[];
}

/** MCP calls over the last activityDays days. */
export interface TokenActivity {
  calls: number;
  failed: number;
  lastCallAt?: string | null;
}

/** One MCP call in a token's recent activity. */
export interface TokenCall {
  createdAt: string;
  kind: 'tool' | 'resource' | 'write';
  name: string;
  site?: string;
  project?: string;
  outcome: 'ok' | 'failed' | 'refused';
  status?: number;
  bytes?: number;
}

export interface AccessToken {
  id: string;
  name: string;
  tokenPrefix: string;
  scopes: string[];
  expiresAt: string;
  lastUsedAt?: string | null;
  createdAt: string;
  scope: TokenScope;
  activity?: TokenActivity | null;
}

export interface CreateAccessTokenResponse {
  // Full token value, shown once.
  token: string;
  accessToken: AccessToken;
}

export interface ListAccessTokensResponse {
  accessTokens: AccessToken[];
  writeAvailable: boolean;
  toolsets: ToolsetInfo[];
  activityDays: number;
}
