import { describe, expect, it, vi } from 'vitest';

import { loadCurrent } from './loadCurrent';

const deferred = <T>() => {
  let resolve!: (value: T) => void;
  let reject!: (reason: Error) => void;
  const promise = new Promise<T>((ok, no) => {
    resolve = ok;
    reject = no;
  });
  return { promise, resolve, reject };
};

describe('loading the selected project’s settings', () => {
  it('drops the answers of a project that is no longer selected', async () => {
    const first = deferred<string>();
    const second = deferred<string>();
    const loaded = vi.fn();
    const failed = vi.fn();
    const leaveFirst = loadCurrent(() => first.promise, { loaded, failed });
    leaveFirst();
    loadCurrent(() => second.promise, { loaded, failed });
    second.resolve('second project');
    await second.promise;
    first.resolve('first project');
    await first.promise;
    expect(loaded.mock.calls).toEqual([['second project']]);

    const third = deferred<string>();
    loadCurrent(() => third.promise, { loaded, failed })();
    third.reject(new Error('unavailable'));
    await third.promise.catch(() => undefined);
    expect(failed).not.toHaveBeenCalled();
  });

  it('reports a failure instead of loading anything', async () => {
    const loaded = vi.fn();
    const failed = vi.fn();
    loadCurrent(() => Promise.reject(new Error('unavailable')), { loaded, failed });
    await vi.waitFor(() => expect(failed).toHaveBeenCalledWith(new Error('unavailable')));
    expect(loaded).not.toHaveBeenCalled();
  });
});
