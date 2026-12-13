import type { RunResult, RunStatus } from '../../../entity/synthetics';
import { failedStepNote } from './multiStep';

/** Labels of the probe's failure reasons (spec.Reason* in backend internal/synthetics/spec). */
export const REASON_LABEL: Record<string, string> = {
  dns: 'DNS',
  dns_timeout: 'DNS timeout',
  connection_refused: 'Connection refused',
  connection_reset: 'Connection reset',
  unreachable: 'Unreachable',
  connect_timeout: 'Connect timeout',
  tls: 'TLS',
  tls_timeout: 'TLS timeout',
  certificate: 'Certificate',
  response_timeout: 'Response timeout',
  body_timeout: 'Body timeout',
  timeout: 'Timeout',
  http_status: 'Status code',
  assertion: 'Assertion',
  dns_answer: 'DNS answer',
  packet_loss: 'Packet loss',
  blocked: 'Address not allowed',
  config: 'Configuration',
  unsupported: 'Unsupported on probe',
  error: 'Error',
};

/** Recent runs' Result filter: the statuses, and runs that passed only on a retry. */
export type ResultFilter = RunStatus | 'retried';

export const RESULT_FILTERS: { text: string; value: ResultFilter }[] = [
  { text: 'Up', value: 'up' },
  { text: 'Passed on retry', value: 'retried' },
  { text: 'Degraded', value: 'warn' },
  { text: 'Down', value: 'down' },
];

/** The Code filter's value for runs without an HTTP status (no response, or not HTTP). */
export const NO_CODE = 'none';

/** A short label for why a run wasn't green. */
export const failureReason = (run: RunResult): string => {
  if (run.unsupported) return REASON_LABEL.unsupported;
  if (run.steps?.length) {
    const note = failedStepNote(run);
    if (note) return note.charAt(0).toUpperCase() + note.slice(1);
  }
  if (run.reason) {
    if (run.reason === 'http_status' && run.httpStatus) return `HTTP ${run.httpStatus}`;
    if (run.reason === 'assertion') {
      const failed = run.assertions?.find((assertion) => !assertion.passed);
      if (failed) return `${failed.description} failed`;
    }
    return REASON_LABEL[run.reason] ?? run.reason;
  }
  // Runs from probes before failure reasons were recorded.
  if (run.error) {
    const error = run.error.toLowerCase();
    if (error.includes('timed out') || error.includes('deadline')) return 'Timeout';
    if (error.includes('resolve') || error.includes('no such host')) return 'DNS';
    if (error.includes('refused')) return 'Connection refused';
    if (error.includes('certificate') || error.includes('tls')) return 'TLS';
    return run.error.length > 40 ? `${run.error.slice(0, 39)}…` : run.error;
  }
  const failed = run.assertions?.find((assertion) => !assertion.passed);
  return failed ? failed.description : run.status === 'warn' ? 'Warning' : 'Failed';
};

/** The Recent runs Reason column: why it failed, or what failed before a retry passed. */
export const runReason = (run: RunResult): string => {
  if (run.status !== 'up') return failureReason(run);
  const first = run.retried?.[0];
  if (!first) return '';
  return `Retried: ${first.reason ? (REASON_LABEL[first.reason] ?? first.reason) : 'failed'}`;
};

export const passedOnRetry = (run: RunResult): boolean =>
  run.status === 'up' && (run.retried?.length ?? 0) > 0;

export const matchesResult = (run: RunResult, filter: ResultFilter): boolean =>
  filter === 'retried' ? passedOnRetry(run) : run.status === filter;

export const codeKey = (run: RunResult): string =>
  run.httpStatus ? String(run.httpStatus) : NO_CODE;

const runKey = (run: RunResult) => `${run.startedAt}|${run.location}`;

/**
 * The newest runs plus the older failures (which reach over the whole range), newest first and
 * each once, so filtering Recent runs by a failure finds them all.
 */
export const recentRunRows = (runs: RunResult[], failures: RunResult[]): RunResult[] => {
  const seen = new Set<string>();
  const rows: RunResult[] = [];
  for (const run of [...runs, ...failures]) {
    const key = runKey(run);
    if (seen.has(key)) continue;
    seen.add(key);
    rows.push(run);
  }
  return rows.sort((a, b) => Date.parse(b.startedAt) - Date.parse(a.startedAt));
};

/** Filter options from what the rows hold: codes ascending (no response last), reasons by label. */
export const recentRunFilters = (rows: RunResult[]) => {
  const codes = new Set<string>();
  const reasons = new Set<string>();
  for (const row of rows) {
    codes.add(codeKey(row));
    const reason = runReason(row);
    if (reason) reasons.add(reason);
  }
  return {
    codes: [...codes]
      .sort((a, b) => (a === NO_CODE ? 1 : b === NO_CODE ? -1 : Number(a) - Number(b)))
      .map((code) => ({ text: code === NO_CODE ? 'No response' : code, value: code })),
    reasons: [...reasons].sort().map((reason) => ({ text: reason, value: reason })),
  };
};
