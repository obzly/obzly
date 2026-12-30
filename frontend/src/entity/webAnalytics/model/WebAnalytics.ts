// Mirrors backend internal/features/webanalytics/dto.go.

export interface WebAnalyticsAttribute {
  name: string;
  value: string;
}

export interface WebAnalyticsSource {
  key: string;
  name: string;
  defaultName: string;
  /** obzly_source, k8s_workload, service, k8s_cluster, host or unidentified. */
  identifiedBy: string;
  identity: WebAnalyticsAttribute[];
  kind: string;
  /** The log format, e.g. "combined", "JSON (Envoy)", "OTel names"; "" when unknown. */
  format: string;
  /** Normalized field name → the name it was read from. */
  fields: Record<string, string>;
  /** Every name each field was read from, the most used first; missing on a Site of an older release. */
  allFields?: Record<string, string[]>;
  where: string;
  hosts: string[];
  requests: number;
  share: number;
  /** Missing on a Site of an older release. */
  hasBytes?: boolean;
  hasReferrer: boolean;
  hasUserAgent: boolean;
  hasDuration: boolean;
  hasTls: boolean;
  /** Most addresses are private and nothing forwarded is logged: a load balancer's, not visitors'. */
  privateClients?: boolean;
  /** false: only counted when picked. */
  countInTotals?: boolean;
  mergedFrom: string[];
  /** What the merged sources' logs are identified by; missing on a Site of an older release. */
  merged?: { key: string; identifiedBy: string; identity: WebAnalyticsAttribute[] }[];
  mergedInto?: string;
  firstSeen: string;
  lastSeen: string;
}

export interface WebAnalyticsTotals {
  requests: number;
  /** null when no selected source logs client addresses. */
  visitors: number | null;
  failed: number;
  notFound: number;
  bytes: number;
  /** false: no selected source logs a response size, and bytes is 0. */
  bytesKnown?: boolean;
  botRequests: number;
  /** null when no selected source logs a duration. */
  p95Ms: number | null;
  durationSources: string[];
  /** null when the range has hours summarised before page views were counted. */
  pageViews?: number | null;
}

/** Whole hours of the range against the same hours of the period before. */
export interface WebAnalyticsComparison {
  from: string;
  to: string;
  previousFrom: string;
  previousTo: string;
  /** Hours each side has, fewer than from–to when some aren't summarised; 0 under 2 hours. */
  hours: number;
  current: WebAnalyticsTotals;
  previous: WebAnalyticsTotals;
}

export interface WebAnalyticsBucket {
  start: string;
  live: boolean;
  requests: number;
  status2xx: number;
  status3xx: number;
  status4xx: number;
  status5xx: number;
  other: number;
  bytes: number;
  visitors: number;
}

export interface WebAnalyticsRow {
  key: string;
  hits: number;
  visitors?: number;
  bytes: number;
  errors5xx: number;
  lastSeen?: string;
  tag?: string;
  country?: string;
}

export interface WebAnalyticsPanels {
  pages: WebAnalyticsRow[];
  notFound: WebAnalyticsRow[];
  static: WebAnalyticsRow[];
  referrers: WebAnalyticsRow[];
  ips: WebAnalyticsRow[];
  browsers: WebAnalyticsRow[];
  systems: WebAnalyticsRow[];
  devices: WebAnalyticsRow[];
  countries: WebAnalyticsRow[];
  vhosts: WebAnalyticsRow[];
  methods: WebAnalyticsRow[];
  protocols: WebAnalyticsRow[];
  tls: WebAnalyticsRow[];
  status: WebAnalyticsRow[];
  crawlers?: WebAnalyticsRow[];
}

export interface WebAnalyticsGeo {
  enabled: boolean;
  available: boolean;
  databaseType?: string;
  attribution: string;
  error?: string;
}

export interface WebAnalyticsReport {
  from: string;
  to: string;
  bucketSeconds: number;
  rollups: {
    used: boolean;
    hours: number;
    from: string | null;
    to: string | null;
    lastBuiltAt: string | null;
    missing: number;
  };
  live: {
    from: string;
    to: string;
    rows: number;
    durationMs: number;
    cached: boolean;
    /** Part of the live range didn't fit the read's time budget and is left out. */
    partial?: boolean;
  };
  sources: WebAnalyticsSource[];
  selected: string[];
  hosts: { host: string; requests: number }[];
  totals: WebAnalyticsTotals;
  previous: WebAnalyticsTotals | null;
  /** null: too few hours to compare; missing: a Site of an older release. */
  comparison?: WebAnalyticsComparison | null;
  summaries?: { enabled: boolean; until: string | null; started: boolean };
  series: WebAnalyticsBucket[];
  heatmap: { hour: string; requests: number }[];
  panels: WebAnalyticsPanels;
  geo: WebAnalyticsGeo;
  ipMode: WebAnalyticsIpMode;
  excludeBots: boolean;
}

export type WebAnalyticsIpMode = 'truncate' | 'hash' | 'full';

export interface WebAnalyticsSettings {
  ipMode: WebAnalyticsIpMode;
  /** 0 = like the logs. */
  retentionDays: number;
  logRetentionDays: number;
  excludeBots: boolean;
  staticExtensions: string;
  geoEnabled: boolean;
  geo: WebAnalyticsGeo;
  sources: WebAnalyticsSource[];
  build: { hour: string; builtAt: string; durationMs: number; rowsRead: number } | null;
  storage: { hours: number; bytes: number };
  schema: { name: string; label: string; aliases: string[] }[];
  canManage: boolean;
  buildDelayMinutes: number;
  buildEnabled?: boolean;
  /** When summaries stop unless someone opens the report; null when switched off. */
  summariesUntil?: string | null;
  failedHours?: number;
}

export interface WebAnalyticsSettingsUpdate {
  ipMode?: WebAnalyticsIpMode;
  retentionDays?: number;
  excludeBots?: boolean;
  staticExtensions?: string;
  geoEnabled?: boolean;
  buildEnabled?: boolean;
  sources?: { key: string; name: string; mergedInto: string; countInTotals?: boolean }[];
}

export interface WebAnalyticsReportRequest {
  from: string;
  to?: string;
  sources?: string[];
  host?: string;
}
