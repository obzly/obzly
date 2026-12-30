export type RetentionSignal = 'logs' | 'traces' | 'metrics';

// Keeps `rate` of the logs of `service` (any if empty) at `level` (any if
// empty) with message pattern `pattern` (any if absent); the first matching rule wins.
export interface LogSampleRule {
  /** A service name, or for logs without one "k8s_workload=<name>" or "(no service)". */
  service: string;
  level: string;
  /** A message pattern's pattern_hash (rules made on Logs › Volume & noise). */
  pattern?: string;
  /** That pattern's template, for display. */
  patternText?: string;
  rate: number;
}

/** What the rule for this service, level and pattern did in the last 24 hours. */
export interface LogSampleStats {
  service: string;
  level: string;
  pattern?: string;
  matched: number;
  removed: number;
  /** Some lines matched as they were grouped by an earlier version. */
  olderPattern: boolean;
  lastMatchedAt: string;
}

// One signal's retention and sampling for a project. Zero days mean the
// project's log retention.
export interface RetentionPolicy {
  projectId: string;
  signal: RetentionSignal;
  retentionDays: number;
  // metrics: keep 5 m / 1 h rollups this long after samples age out (0: off)
  rollupDays: number;
  // traces: share kept besides error and slow traces (1: all)
  sampleRate: number;
  // traces: always keep a trace with a span this slow (0: off)
  slowMs: number;
  // logs: head sampling at ingest
  sampleRules: LogSampleRule[];
  updatedAt?: string;
  /** logs: rules that matched something; missing from Sites before v1.3.11, null when unknown. */
  sampleStats?: LogSampleStats[] | null;
}
