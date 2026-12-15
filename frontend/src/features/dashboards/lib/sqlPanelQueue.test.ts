import { afterEach, describe, expect, it, vi } from 'vitest';

import { StreamFrameError } from '../../../shared/api/ndjsonStream';
import { BUSY_RETRY_DELAYS_MS, MAX_RUNNING_SQL_PANELS, runSqlPanelQuery } from './sqlPanelQueue';

const deferred = () => {
  let resolve!: (value: string) => void;
  const promise = new Promise<string>((r) => (resolve = r));
  return { promise, resolve };
};

const busy = () => new StreamFrameError('too little memory is free', 429);

afterEach(() => {
  vi.useRealTimers();
});

describe('runSqlPanelQuery', () => {
  it('runs only a few at a time and starts the next as one finishes', async () => {
    const signal = new AbortController().signal;
    const queries = Array.from({ length: MAX_RUNNING_SQL_PANELS + 2 }, deferred);
    let started = 0;
    const results = queries.map((q) =>
      runSqlPanelQuery(() => {
        started++;
        return q.promise;
      }, signal),
    );

    await Promise.resolve();
    expect(started).toBe(MAX_RUNNING_SQL_PANELS);

    queries[0].resolve('first');
    await expect(results[0]).resolves.toBe('first');
    await vi.waitFor(() => expect(started).toBe(MAX_RUNNING_SQL_PANELS + 1));

    queries.slice(1).forEach((q, i) => q.resolve(`q${i}`));
    await Promise.all(results);
    expect(started).toBe(queries.length);
  });

  it('tries again while the Site is busy', async () => {
    vi.useFakeTimers();
    const run = vi.fn().mockRejectedValueOnce(busy()).mockResolvedValueOnce('rows');
    const result = runSqlPanelQuery(run, new AbortController().signal);

    await vi.advanceTimersByTimeAsync(BUSY_RETRY_DELAYS_MS[0]);
    await expect(result).resolves.toBe('rows');
    expect(run).toHaveBeenCalledTimes(2);
  });

  it('gives up after its retries, and never retries other errors', async () => {
    vi.useFakeTimers();
    const alwaysBusy = vi.fn().mockRejectedValue(busy());
    const result = runSqlPanelQuery(alwaysBusy, new AbortController().signal);
    const settled = expect(result).rejects.toThrow('too little memory');
    await vi.advanceTimersByTimeAsync(BUSY_RETRY_DELAYS_MS.reduce((a, b) => a + b, 0));
    await settled;
    expect(alwaysBusy).toHaveBeenCalledTimes(BUSY_RETRY_DELAYS_MS.length + 1);

    const broken = vi.fn().mockRejectedValue(new StreamFrameError('invalid query', 400));
    await expect(runSqlPanelQuery(broken, new AbortController().signal)).rejects.toThrow(
      'invalid query',
    );
    expect(broken).toHaveBeenCalledTimes(1);
  });

  it('drops a waiting query that is cancelled and frees its place', async () => {
    const signal = new AbortController().signal;
    const holders = Array.from({ length: MAX_RUNNING_SQL_PANELS }, deferred);
    const held = holders.map((h) => runSqlPanelQuery(() => h.promise, signal));

    const cancel = new AbortController();
    const cancelled = runSqlPanelQuery(() => Promise.resolve('never'), cancel.signal);
    const next = vi.fn().mockResolvedValue('next');
    const queued = runSqlPanelQuery(next, signal);
    cancel.abort();
    await expect(cancelled).rejects.toThrow('cancelled');

    holders.forEach((h) => h.resolve('done'));
    await Promise.all(held);
    await expect(queued).resolves.toBe('next');
  });
});
