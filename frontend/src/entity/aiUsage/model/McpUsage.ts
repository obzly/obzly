export interface McpUsageSummary {
  calls: number;
  users: number;
  tokens: number;
  failed: number;
  refused: number;
  bytes: number;
  /** Durations are recorded since v1.3.4; 0 when no call in the range has one. */
  p50Ms: number;
  p95Ms: number;
}

export interface McpUsagePoint {
  /** Bucket start, Unix ms. */
  bucket: number;
  calls: number;
  failed: number;
}

export interface McpUsageRow {
  key: string;
  calls: number;
  failed: number;
  refused: number;
  users: number;
  p95Ms: number;
  bytes: number;
  lastSeen: number;
}

export interface McpUsage {
  summary: McpUsageSummary;
  timeseries: McpUsagePoint[];
  bucketSeconds: number;
  tools: McpUsageRow[];
  users: McpUsageRow[];
  clients: McpUsageRow[];
  projects: McpUsageRow[];
  failures: McpUsageRow[];
  all: boolean;
}

export interface McpUsageParams {
  from: string;
  to: string;
  /** Every user's calls (administrators only). */
  all?: boolean;
}
