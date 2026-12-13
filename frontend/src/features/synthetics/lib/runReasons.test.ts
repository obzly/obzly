import { describe, expect, it } from 'vitest';

import type { RunResult } from '../../../entity/synthetics';
import {
  NO_CODE,
  codeKey,
  failureReason,
  matchesResult,
  recentRunFilters,
  recentRunRows,
  runReason,
} from './runReasons';

const run = (overrides: Partial<RunResult> = {}): RunResult => ({
  check: 'Checkout',
  type: 'http',
  target: 'https://shop.example.com',
  location: 'aws-us-east-1',
  probe: 'p1',
  startedAt: '2026-12-04T10:00:00Z',
  status: 'up',
  durationMs: 120,
  ...overrides,
});

describe('failureReason', () => {
  it('names the recorded reason, the status code for a status check', () => {
    expect(failureReason(run({ status: 'down', reason: 'response_timeout' }))).toBe(
      'Response timeout',
    );
    expect(failureReason(run({ status: 'down', reason: 'http_status', httpStatus: 503 }))).toBe(
      'HTTP 503',
    );
    expect(
      failureReason(
        run({
          status: 'down',
          reason: 'assertion',
          assertions: [{ description: 'Body contains "ok"', severity: 'fail', passed: false }],
        }),
      ),
    ).toBe('Body contains "ok" failed');
  });

  it('reads the error of runs from probes before reasons', () => {
    expect(failureReason(run({ status: 'down', error: 'timed out' }))).toBe('Timeout');
  });
});

describe('runReason and matchesResult', () => {
  const retried = run({
    attempts: 2,
    retried: [{ startedAt: '2026-12-04T09:59:45Z', reason: 'connection_reset', durationMs: 30 }],
  });

  it('marks a run that passed on a retry, with what failed first', () => {
    expect(runReason(retried)).toBe('Retried: Connection reset');
    expect(runReason(run())).toBe('');
    expect(matchesResult(retried, 'retried')).toBe(true);
    expect(matchesResult(retried, 'up')).toBe(true);
    expect(matchesResult(run(), 'retried')).toBe(false);
    expect(matchesResult(run({ status: 'down' }), 'down')).toBe(true);
  });
});

describe('recentRunRows and recentRunFilters', () => {
  const newest = run({ startedAt: '2026-12-04T10:03:00Z', httpStatus: 200 });
  const failedLately = run({
    startedAt: '2026-12-04T10:00:00Z',
    status: 'down',
    httpStatus: 502,
    reason: 'http_status',
  });
  const failedEarlier = run({
    startedAt: '2026-12-03T08:00:00Z',
    status: 'down',
    reason: 'dns',
    location: 'aws-ap-south-1',
  });

  it('adds the older failures to the newest runs, once each, newest first', () => {
    const rows = recentRunRows([newest, failedLately], [failedLately, failedEarlier]);
    expect(rows).toEqual([newest, failedLately, failedEarlier]);
  });

  it('offers the codes and reasons the rows hold', () => {
    const filters = recentRunFilters([newest, failedLately, failedEarlier]);
    expect(filters.codes).toEqual([
      { text: '200', value: '200' },
      { text: '502', value: '502' },
      { text: 'No response', value: NO_CODE },
    ]);
    expect(filters.reasons.map((reason) => reason.value)).toEqual(['DNS', 'HTTP 502']);
    expect(codeKey(failedEarlier)).toBe(NO_CODE);
  });
});
