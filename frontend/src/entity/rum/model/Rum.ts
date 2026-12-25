export interface RumApp {
  id: string;
  name: string;
  /** Visible in the page by design: it can only send visitor data for this app. */
  publicKey: string;
  allowedOrigins: string[];
  /** Percent of sessions kept, 1 to 100. */
  sampleRate: number;
  rateLimitsEnabled: boolean;
  dailyLimit: number;
  traceEnabled: boolean;
  traceOrigins: string[];
  waitForConsent: boolean;
  rememberSession: boolean;
  countryEnabled: boolean;
  enabled: boolean;
  createdAt: string;
  updatedAt: string;
  lastEventAt: string | null;
  eventsToday: number;
  /** Stored size of today's events. */
  bytesToday: number;
  refusedToday: number;
}

export type RumAppRequest = Pick<
  RumApp,
  | 'name'
  | 'allowedOrigins'
  | 'sampleRate'
  | 'rateLimitsEnabled'
  | 'dailyLimit'
  | 'traceEnabled'
  | 'traceOrigins'
  | 'waitForConsent'
  | 'rememberSession'
  | 'countryEnabled'
  | 'enabled'
>;

export interface RumAppsResponse {
  apps: RumApp[];
  canManage: boolean;
  /** Set when every visitor would look like one address (TRUSTED_PROXIES). */
  clientIpWarning: string | null;
}

export type RumRange = '1h' | '24h' | '7d' | '30d';
export type RumFilterType = 'page' | 'browser' | 'device' | 'country' | 'release';

export interface RumFilter {
  type: RumFilterType;
  value: string;
}

export interface RumQuery {
  app: string;
  range: RumRange;
  filter?: RumFilter;
}

// Everywhere below, null means not measured or not available for this range and
// filter. Strings such as pages, messages and URLs come from visitors: untrusted.

/** p75 over events; good, needsImprovement and poor are counts. */
export interface RumDist {
  p75: number | null;
  count: number;
  good: number;
  needsImprovement: number;
  poor: number;
}

export interface RumVitals {
  lcp: RumDist;
  inp: RumDist;
  cls: RumDist;
  fcp: RumDist;
  ttfb: RumDist;
}

export interface RumTotals {
  views: number;
  /** Approximate over summaries (7 and 30 days). */
  sessions: number;
  errorSessions: number;
  requests: number;
  failedRequests: number;
}

export interface RumSeriesPoint {
  time: string;
  views: number;
  errors: number;
  lcp: number | null;
  inp: number | null;
  cls: number | null;
}

export interface RumShare {
  key: string;
  views: number;
}

export interface RumPageRow {
  page: string;
  views: number;
  lcp: number | null;
  inp: number | null;
  cls: number | null;
  ttfb: number | null;
  errorSessions: number;
}

export interface RumReleaseRow {
  release: string;
  views: number;
  lcp: number | null;
  errorSessions: number;
}

export interface RumErrorRow {
  group: string;
  name: string;
  message: string;
  page: string;
  count: number;
  sessions: number;
  firstSeen: string | null;
  /** First seen within the last 24 hours. */
  isNew: boolean;
}

export interface RumRequestRow {
  method: string;
  url: string;
  calls: number;
  failed: number;
  p75: number | null;
  traceId: string | null;
  traceAt: string | null;
}

export interface RumOverview {
  from: string;
  to: string;
  bucketSeconds: number;
  partial: boolean;
  totals: RumTotals;
  previous: RumTotals | null;
  vitals: RumVitals;
  previousVitals: RumVitals | null;
  series: RumSeriesPoint[];
  pages: RumPageRow[] | null;
  errors: RumErrorRow[] | null;
  requests: RumRequestRow[] | null;
  browsers: RumShare[] | null;
  devices: RumShare[] | null;
  countries: RumShare[] | null;
  releases: RumReleaseRow[] | null;
}

export interface RumPagesResponse {
  pages: RumPageRow[] | null;
  /** Everything past the page limit, together. */
  other: RumPageRow | null;
  /** Part of the range has no numbers, or less viewed pages were only counted together. */
  partial?: boolean;
}

export interface RumLcpParts {
  ttfb: number | null;
  delay: number | null;
  load: number | null;
  render: number | null;
}

export interface RumPageDetail {
  overview: RumOverview;
  lcpParts: RumLcpParts | null;
  lcpElement: string | null;
  requests: RumRequestRow[] | null;
}

export interface RumErrorsResponse {
  errors: RumErrorRow[] | null;
  /** Part of the range has no numbers, or less frequent errors were left out. */
  partial?: boolean;
}

export interface RumCount {
  key: string;
  count: number;
}

export interface RumSessionRow {
  id: string;
  startedAt: string;
  durationMs: number;
  views: number;
  errors: number;
  browser: string;
  device: string;
  country: string | null;
  release: string | null;
}

export interface RumErrorDetail {
  error: RumErrorRow;
  stack: string | null;
  browsers: RumCount[] | null;
  devices: RumCount[] | null;
  releases: RumCount[] | null;
  sessions: RumSessionRow[] | null;
}

export interface RumSessionsResponse {
  sessions: RumSessionRow[] | null;
  nextCursor: string | null;
  /** Start of what was read; later than the range's start past 24 hours. */
  from?: string;
}

export interface RumSessionEvent {
  at: string;
  /** view, vitals, error, request or leave. */
  type: string;
  page: string;
  message: string | null;
  name: string | null;
  group: string | null;
  method: string | null;
  url: string | null;
  /** 0 is a network failure. */
  status: number | null;
  durationMs: number | null;
  lcp: number | null;
  traceId: string | null;
}

export interface RumSessionDetail {
  session: RumSessionRow;
  events: RumSessionEvent[] | null;
  truncated: boolean;
}
