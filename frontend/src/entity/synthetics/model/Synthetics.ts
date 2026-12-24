export type CheckType = 'http' | 'browser' | 'multi' | 'tls' | 'tcp' | 'dns' | 'icmp';
export type RunStatus = 'up' | 'warn' | 'down';
export type StepStatus = RunStatus | 'skipped';
export type ExtractSource = 'json' | 'header' | 'status' | 'regex' | 'body';
export type AssertionKind =
  | 'status'
  | 'response_time_ms'
  | 'header'
  | 'json'
  | 'body'
  // Browser checks only, next to status.
  | 'load_time_ms'
  | 'lcp_ms'
  | 'cls'
  | 'element'
  | 'text'
  | 'title'
  | 'page_errors';
export type AssertionOp = 'equals' | 'in' | 'below' | 'contains' | 'matches' | 'exists' | 'none';
export type Severity = 'fail' | 'warn';

export interface Assertion {
  kind: AssertionKind;
  op: AssertionOp;
  name?: string;
  path?: string;
  value?: string;
  values?: number[];
  number?: number;
  severity?: Severity;
}

export interface HTTPRequest {
  method: string;
  url: string;
  headers?: Record<string, string>;
  body?: string;
  followRedirects?: boolean;
}

export interface TLSOptions {
  verify?: boolean;
  warnDays?: number;
  failDays?: number;
  minProtocol?: string;
  verifyHostname?: boolean;
}

export interface DNSOptions {
  recordType?: string;
  resolver?: string;
  expectAnyOf?: string[];
}

export interface ICMPOptions {
  count?: number;
  maxLossRatio?: number;
  rttWarnMs?: number;
}

/** A value a step keeps for later steps as {{name}}; path is the JSON path, header name or regex. */
export interface Extract {
  name: string;
  from: ExtractSource;
  path?: string;
  secret?: boolean;
}

/** One request of a multi-step check. */
export interface Step {
  name: string;
  request: HTTPRequest;
  assertions?: Assertion[];
  extract?: Extract[];
  /** Runs even after an earlier step failed (clean-up). */
  continueOnFailure?: boolean;
  timeoutSeconds?: number;
}

export type Viewport = 'desktop' | 'mobile';
export type WaitFor = 'load' | 'network_idle' | 'selector';

/** How a browser check loads its page. */
export interface BrowserOptions {
  viewport?: Viewport;
  waitFor?: WaitFor;
  /** The CSS selector waitFor 'selector' waits for. */
  selector?: string;
  /** Keep a picture of a failed run; on unless false. */
  screenshot?: boolean;
  /** Also keep pictures of runs that didn't fail. */
  screenshotEveryRun?: boolean;
}

export interface Definition {
  type: CheckType;
  target?: string;
  request?: HTTPRequest;
  assertions?: Assertion[];
  tls?: TLSOptions;
  dns?: DNSOptions;
  icmp?: ICMPOptions;
  timeoutSeconds: number;
  /** Tries again after a failure; unset: 1 (0 for multi-step). */
  retries?: number;
  /** Multi-step only. */
  steps?: Step[];
  variables?: Record<string, string>;
  /** Cookies carry between steps unless false. */
  cookies?: boolean;
  browser?: BrowserOptions;
}

export interface DestinationRef {
  id: string;
  name: string;
  siteId: string;
  projectId: string;
}

export interface SecretState {
  name: string;
  stored: boolean;
}

export type AlertNotify = 'down' | 'degraded';

/** Channels from Obzly settings; none means the monitor sends no alerts. */
export interface CheckAlerts {
  channelIds: string[];
  notify: AlertNotify | '';
  certDays: number;
  repeatSeconds: number;
}

export interface CheckView {
  id: string;
  name: string;
  type: CheckType;
  enabled: boolean;
  /** A path such as "Payments/EU"; empty at the top level. */
  folder: string;
  parentIds: string[];
  alerts: CheckAlerts;
  intervalSeconds: number;
  downLocations: number;
  locations: string[];
  destination: DestinationRef;
  definition: Definition;
  secrets: SecretState[];
  version: number;
  createdAt: string;
  updatedAt: string;
  /** A browser monitor's locations without a live probe that has a browser: it doesn't run there. */
  noBrowserAt?: string[];
}

export interface CheckRequest {
  name: string;
  enabled: boolean;
  intervalSeconds: number;
  downLocations: number;
  locations: string[];
  destinationId: string;
  definition: Definition;
  folder?: string;
  parentIds?: string[];
  alerts?: CheckAlerts;
  secrets?: Record<string, string>;
  version?: number;
}

export interface Probe {
  id: string;
  name: string;
  location: string;
  description: string;
  version: string;
  lastSeenAt: string | null;
  createdAt: string;
  online: boolean;
  checks: number;
  /** The group's instances heard from in the last 24 h. */
  members: ProbeMember[];
  /** A live instance has a browser, so the location runs browser monitors. */
  browser: boolean;
}

export interface ProbeMember {
  name: string;
  version: string;
  checks: number;
  firstSeen: string;
  lastSeenAt: string;
  /** Heard from within the last minute, so it runs its share. */
  live: boolean;
  /** It has a working browser. */
  browser: boolean;
  browsers: ProbeBrowser[];
}

/** A probe's browser: its version, or why it doesn't work. */
export interface ProbeBrowser {
  name: string;
  version?: string;
  problem?: 'starting' | 'unreachable' | 'sandbox' | 'options' | 'failed';
}

export interface ProbeTokenResponse {
  probe: Probe;
  token: string;
}

export interface Destination {
  id: string;
  name: string;
  siteId: string;
  projectId: string;
  otlpUrl: string;
  apiKeyHint: string;
  createdAt: string;
}

export interface DestinationRequest {
  name: string;
  siteId: string;
  projectId: string;
  otlpUrl: string;
  apiKey: string;
}

export interface ImportError {
  line?: number;
  monitor?: string;
  /** The maintenance window the problem is in. */
  window?: string;
  message: string;
}

export interface ImportPreview {
  create: string[];
  update: { name: string; changes: string[] }[];
  unchanged: string[];
  delete: string[];
  secrets: SecretState[];
  errors: ImportError[];
  applied: boolean;
  /** Maintenance windows (only changed when the file has a maintenance list). */
  maintenance?: {
    create: string[];
    update: { name: string; changes: string[] }[];
    unchanged: string[];
    delete: string[];
  };
}

export interface TLSInfo {
  subject: string;
  issuer: string;
  sans?: string[];
  notAfter: string;
  daysLeft: number;
  protocol: string;
  cipher: string;
  verified: boolean;
  verifyError?: string;
  selfSigned?: boolean;
}

export interface AssertionResult {
  /** The assertion's kind (status, header, ...). */
  kind?: string;
  description: string;
  severity: Severity;
  passed: boolean;
  actual?: string;
}

export interface RunResult {
  checkId?: string;
  check: string;
  type: CheckType;
  target: string;
  location: string;
  probe: string;
  startedAt: string;
  status: RunStatus;
  error?: string;
  /** Why a run that wasn't green failed or warned (dns, response_timeout, http_status, ...). */
  reason?: string;
  /** Tries this run took, when more than one. */
  attempts?: number;
  /** The failed tries before the last, oldest first. */
  retried?: AttemptResult[];
  unsupported?: boolean;
  durationMs: number;
  phasesMs?: Record<string, number>;
  httpStatus?: number;
  responseBytes?: number;
  redirects?: number;
  headers?: Record<string, string>;
  bodySnippet?: string;
  resolvedIps?: string[];
  tls?: TLSInfo;
  dnsAnswers?: string[];
  icmp?: { sent: number; received: number; lossRatio: number; rttAvgMs: number; jitterMs: number };
  assertions?: AssertionResult[];
  fromControlPlane?: boolean;
  /** A multi-step run's steps in order, skipped ones too. */
  steps?: StepResult[];
  browser?: BrowserResult;
}

/** What a browser run saw. The counts cover the whole run; the lists hold the first few. */
export interface BrowserResult {
  finalUrl?: string;
  title?: string;
  viewport?: Viewport;
  loadMs?: number;
  lcpMs?: number;
  fcpMs?: number;
  ttfbMs?: number;
  cls?: number;
  requests?: number;
  pageErrorCount?: number;
  pageErrors?: string[];
  consoleErrorCount?: number;
  consoleErrors?: string[];
  failedRequestCount?: number;
  failedRequests?: FailedRequest[];
  /** A screenshot stored on the destination's Site. */
  screenshotId?: string;
  /** The picture itself (base64 JPEG), for tests only: those store nothing. */
  screenshot?: string;
  /** Why there is no screenshot. */
  screenshotNote?: string;
}

export interface FailedRequest {
  url: string;
  type?: string;
  status?: number;
  error?: string;
  /** The probe's egress rules refused the address. */
  blocked?: boolean;
}

/** A failed try of a run that was tried again. */
export interface AttemptResult {
  startedAt: string;
  reason?: string;
  error?: string;
  httpStatus?: number;
  durationMs: number;
}

export interface StepResult {
  /** Counts from 1. */
  index: number;
  name: string;
  status: StepStatus;
  method: string;
  url: string;
  httpStatus?: number;
  durationMs: number;
  phasesMs?: Record<string, number>;
  responseBytes?: number;
  redirects?: number;
  error?: string;
  /** Kept for steps that didn't pass only. */
  bodySnippet?: string;
  assertions?: AssertionResult[];
  /** A secret value is listed by name only. */
  extracted?: { name: string; value?: string; secret?: boolean }[];
  /** Ran after an earlier step failed (continue on failure). */
  afterFailure?: boolean;
}

export type TestTaskStatus =
  'queued' | 'done' | 'no_probe' | 'no_browser' | 'expired' | 'not_found';

export interface TestRun {
  id: string;
  tasks: {
    id: string;
    location: string;
    probe: string;
    status: TestTaskStatus;
    result?: RunResult;
  }[];
}

export interface TestRequest {
  checkId?: string;
  check: CheckRequest;
  locations?: string[];
  fromControlPlane?: boolean;
}

export interface PromQLPoint {
  timestamp: string;
  value: number;
}

export interface PromQLSeries {
  labels: Record<string, string>;
  points: PromQLPoint[];
}

export interface PromQLResponse {
  resultType: string;
  series: PromQLSeries[];
  scalar?: number;
  stepSeconds?: number;
  /** More series matched than the limit; the rest were dropped. */
  truncated?: boolean;
}

export interface PromQLRequest {
  query: string;
  start?: string;
  end?: string;
  stepSeconds?: number;
  instant?: boolean;
  /** Series limit (older Sites ignore it and stop at 100). */
  maxSeries?: number;
  /**
   * Instant queries: the Site evaluates at the end rounded down to a multiple
   * of this (10 to 300 s) and shares the result until the next one. Older
   * Sites ignore it.
   */
  alignSeconds?: number;
}
