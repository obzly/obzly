import type { PatternChange } from './PatternChanges';
import type { QueryNode } from './QueryNode';
import type { TimeRange } from './TimeRange';

// The Logs page's Patterns, Volume & noise and Health map tabs and its
// "Explain this spike" panel (all read per-minute counts on the Site).

export type PatternTrendChange = 'new' | 'spike' | 'drop' | '';

export interface PatternTrendsRequest {
  query?: QueryNode | null;
  timeRange: Required<TimeRange>;
  /** Whole minutes; omitted picks one giving at most 60 buckets. */
  bucketMs?: number;
  limit?: number;
}

export interface PatternTrend {
  hash: string;
  pattern: string;
  sample: string;
  level: string;
  services: string[];
  /** Without any service name: the workloads of the pods logging it lately. */
  workloads?: string[];
  count: number;
  /** Lines per bucket, one per PatternTrendsResponse.buckets. */
  series: number[];
  /** Lines in the compared window (comparedFrom to comparedTo). */
  yesterday: number;
  /** Lines in the 7 days before the range. */
  previousWeek: number;
  /** Lines there would be if nothing had changed; missing from Sites before v1.3.11. */
  expected?: number;
  change: PatternTrendChange;
}

export interface PatternTrendsResponse {
  bucketMs: number;
  buckets: string[];
  total: number;
  distinct: number;
  /** Lines per bucket of the patterns not listed. */
  other: number[];
  newCount: number;
  spikeCount: number;
  dropCount: number;
  patterns: PatternTrend[];
  partial: boolean;
  /** Set when the comparison reaches back before the current pattern version: regrouped patterns are left out of new and dropping. */
  patternVersionSince?: string;
  /** Some of the newest logs couldn't be read: counts are too low. */
  incomplete?: boolean;
  /** The window `yesterday` counts; missing from Sites before v1.3.11 (24 h earlier). */
  comparedFrom?: string;
  comparedTo?: string;
  /** The project's logs start too late to tell changes. */
  notEnoughHistory?: boolean;
}

export interface ExplainRequest {
  query?: QueryNode | null;
  current: Required<TimeRange>;
  baseline: Required<TimeRange>;
  minCount?: number;
}

/** k8s_replicaset is derived from pod names; it filters as k8s_pod_name containing it. */
export interface ExplainField {
  field: string;
  value: string;
  current: number;
  baseline: number;
  currentShare: number;
  baselineShare: number;
}

export interface ExplainResponse {
  currentTotal: number;
  baselineTotal: number;
  fields: ExplainField[];
  /** The range has clearly fewer lines: fields and patterns tell what went missing. */
  shrank?: boolean;
  /** The message patterns behind the change; missing from Sites before v1.3.11. */
  patterns?: PatternChange[];
  partial: boolean;
  /** Some of the newest logs couldn't be read: counts are too low. */
  incomplete?: boolean;
}

/** Who logged the lines; all but `name` is missing from Sites before v1.3.11. */
export interface VolumeSource {
  /** The service or, with `workload`, the pods' workload; '' for neither. */
  name: string;
  workload?: boolean;
  /** What a sampling rule for these lines names as their service. */
  source?: string;
  /** Rough stored size of its lines. */
  bytesPerLine?: number;
}

export interface VolumeService extends VolumeSource {
  /** Lines over the listed days. */
  total: number;
  /** Lines in the last 7 full days, and in the 7 before (missing: not stored that far back). */
  last7Days: number;
  previous7Days?: number;
}

export interface VolumeSeries extends VolumeSource {
  counts: number[];
  total: number;
  /** The services outside the top ones, together. */
  other?: boolean;
}

export interface NoisyPattern {
  hash: string;
  pattern: string;
  sample: string;
  service: string;
  level: string;
  /** Lines over the last 7 days. */
  count: number;
  /** Lines in the last 24 hours (Sites before v1.3.11: an average over the days). */
  perDay: number;
  /** The rest is missing from Sites before v1.3.11. */
  workload?: string;
  /** What a sampling rule for these lines names as their service. */
  source?: string;
  /** hash, then the pattern's hashes in earlier versions, which a rule may still have. */
  hashes?: string[];
  /** Lines a day in the days before; missing when unknown. */
  usualPerDay?: number;
  /** Rough stored size of its lines. */
  bytesPerLine?: number;
}

export interface VolumeResponse {
  days: string[];
  services: VolumeSeries[];
  /** Lines per level over the last 7 days. */
  levels: { name: string; count: number }[];
  today: number;
  yesterdaySoFar: number;
  /** Stored (compressed) bytes per line; 0 when unknown. */
  bytesPerLine: number;
  rawBytesPerLine: number;
  storedBytes: number;
  noisy: NoisyPattern[];
  partial: boolean;
  /** Some of the newest logs couldn't be read: counts are too low. */
  incomplete?: boolean;
  /** The services with most lines, of serviceCount; missing from Sites before v1.3.11. */
  topServices?: VolumeService[];
  serviceCount?: number;
  /** The first log still stored. */
  oldestStored?: string;
  /** How long logs are kept; 0 for ever. */
  retentionDays?: number;
}

export type HealthMapGroupBy = 'k8s' | 'host' | 'service';

export interface HealthMapRequest {
  query?: QueryNode | null;
  timeRange: Required<TimeRange>;
  groupBy: HealthMapGroupBy;
}

export interface HealthTile {
  name: string;
  total: number;
  errors: number;
  warnings: number;
  /** Lines in the same window 24 h earlier. */
  previous: number;
}

export interface HealthGroup {
  name: string;
  total: number;
  tiles: HealthTile[];
}

export interface HealthMapResponse {
  groupBy: HealthMapGroupBy;
  groups: HealthGroup[];
  hiddenTiles: number;
  partial: boolean;
  /** Some of the newest logs couldn't be read, so counts are too low. */
  incomplete?: boolean;
}
