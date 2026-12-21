import { beforeEach, describe, expect, it } from 'vitest';

import { GET_CACHE_TTL_MS, invalidateGetCache, sharedGet } from './getCache';

const deferred = () => {
  let resolve!: (text: string) => void;
  const promise = new Promise<string>((r) => (resolve = r));
  return { promise, resolve };
};

describe('sharedGet', () => {
  beforeEach(() => invalidateGetCache());

  it('sends identical GETs made at the same time once', async () => {
    const answer = deferred();
    let loads = 0;
    const load = () => {
      loads++;
      return answer.promise;
    };
    const first = sharedGet('/projects', undefined, load);
    const second = sharedGet('/projects', new AbortController().signal, load);
    answer.resolve('[1]');
    expect(await Promise.all([first, second])).toEqual(['[1]', '[1]']);
    expect(loads).toBe(1);
  });

  it('reuses an answer only for a moment', async () => {
    let now = 1_000;
    let loads = 0;
    const load = async () => `${++loads}`;
    expect(await sharedGet('/stats', undefined, load, () => now)).toBe('1');
    now += GET_CACHE_TTL_MS - 1;
    expect(await sharedGet('/stats', undefined, load, () => now)).toBe('1');
    now += 1;
    expect(await sharedGet('/stats', undefined, load, () => now)).toBe('2');
  });

  it('keeps nothing across a sign-out or another user', async () => {
    const before = deferred();
    let loads = 0;
    const first = sharedGet('/users/me', undefined, () => {
      loads++;
      return before.promise;
    });
    // Signed out while the first user's request is still running.
    invalidateGetCache();
    const second = sharedGet('/users/me', undefined, async () => {
      loads++;
      return 'second user';
    });
    before.resolve('first user');
    expect(await first).toBe('first user');
    expect(await second).toBe('second user');
    // The first user's late answer wasn't remembered for the second.
    expect(await sharedGet('/users/me', undefined, async () => 'fresh')).toBe('second user');
    expect(loads).toBe(2);
  });

  it('cancels only the caller that cancelled, and the request when all have', async () => {
    const answer = deferred();
    let requestSignal: AbortSignal | undefined;
    const load = (signal: AbortSignal) => {
      requestSignal = signal;
      return answer.promise;
    };
    const a = new AbortController();
    const b = new AbortController();
    const first = sharedGet('/traces', a.signal, load);
    const second = sharedGet('/traces', b.signal, load);

    a.abort();
    await expect(first).rejects.toMatchObject({ name: 'AbortError' });
    expect(requestSignal?.aborted).toBe(false);

    b.abort();
    await expect(second).rejects.toMatchObject({ name: 'AbortError' });
    expect(requestSignal?.aborted).toBe(true);

    // The cancelled request isn't joined later.
    expect(await sharedGet('/traces', undefined, async () => 'new')).toBe('new');
  });

  it('gives every caller the failure of a shared request, and remembers none', async () => {
    let loads = 0;
    const load = async () => {
      loads++;
      throw new Error('Site unavailable');
    };
    await expect(
      Promise.all([sharedGet('/x', undefined, load), sharedGet('/x', undefined, load)]),
    ).rejects.toThrow('Site unavailable');
    await expect(sharedGet('/x', undefined, load)).rejects.toThrow('Site unavailable');
    expect(loads).toBe(2);
  });
});
