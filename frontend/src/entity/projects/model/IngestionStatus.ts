export type IngestionHealth = 'sending' | 'quiet' | 'stopped';

/** rum: visitors' browser events, one source per web app. */
export type IngestionSignal = 'logs' | 'traces' | 'metrics' | 'rum';

export type SourceIdentifiedBy =
  'obzly_source' | 'k8s_workload' | 'service' | 'k8s_cluster' | 'host' | 'unidentified';

export interface IngestionSignalStatus {
  signal: IngestionSignal;
  health: IngestionHealth;
  firstSeen: string;
  lastSeen: string;
  /** Records (logs, spans, metric data points) accepted in the rate window. */
  recentCount: number;
  perMinute: number;
}

export interface IngestionSourceLocation {
  host?: string;
  cluster?: string;
  namespace?: string;
  workloadKind?: string;
  workload?: string;
  serviceName?: string;
  serviceNamespace?: string;
  sdkLanguage?: string;
}

export interface IngestionSource {
  id: string;
  name: string;
  identifiedBy: SourceIdentifiedBy;
  /** Data Sources catalog id, when recognisable. */
  dataSource?: string;
  location: IngestionSourceLocation;
  health: IngestionHealth;
  firstSeen: string;
  lastSeen: string;
  signals: IngestionSignalStatus[];
}

/** Records a receiver refused for one signal and reason. */
export interface IngestionRefusal {
  signal: IngestionSignal;
  /** An error code such as RATE_LIMIT_EXCEEDED or LOG_TOO_LARGE, or OTHER. */
  reason: string;
  count: number;
  lastAt: string;
  /** The sender was told to retry (429/503): late, not lost. Otherwise dropped. */
  retried: boolean;
  /**
   * Who sent them, most first (at most 5). Only refusals of single records (such as
   * MESSAGE_EMPTY) know their source; absent from older Sites.
   */
  sources?: RefusedSource[];
}

/** One source's share of a refusal; id and name match the source in IngestionStatus.sources. */
export interface RefusedSource {
  id: string;
  name: string;
  identifiedBy: SourceIdentifiedBy;
  location: IngestionSourceLocation;
  count: number;
  lastAt: string;
}

/** Enough of a refused record to recognise it. */
export interface RefusedSample {
  receivedAt: string;
  /** The record's own timestamp and level, as sent. */
  timestamp?: string;
  level?: string;
  /** The first 200 characters of its message. */
  message?: string;
  /** What a message of only whitespace was made of: "empty", "3 spaces". */
  blank?: string;
  messageBytes: number;
  /** Up to 20 of its fields (normalized names), values cut to 200 characters. */
  fields?: Record<string, string>;
}

export interface RefusedSourceDetail extends RefusedSource {
  /** Its newest refused records, at most 5. */
  samples: RefusedSample[];
}

/** Who sent the records refused for one signal and reason, with samples. */
export interface RefusalDetail {
  signal: IngestionSignal;
  reason: string;
  windowHours: number;
  count: number;
  lastAt: string;
  retried: boolean;
  /** How many of count the sources account for (whole refused requests have no source). */
  attributed: number;
  sources: RefusedSourceDetail[];
}

export interface IngestionStatus {
  /** At most 200 of each health state when truncated. */
  sources: IngestionSource[];
  truncated: boolean;
  /** Sources per health state, listed or not; absent from Sites before v1.3.10. */
  totals?: Record<IngestionHealth, number>;
  generatedAt: string;
  quietAfterMinutes: number;
  stoppedAfterHours: number;
  rateWindowMinutes: number;
  /** Refused in the last refusedWindowHours, most first; absent from older Sites. */
  refused?: IngestionRefusal[];
  refusedWindowHours?: number;
}
