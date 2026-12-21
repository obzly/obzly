import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// apiHelper reads the page's origin through constants.ts.
vi.hoisted(() => {
  (globalThis as unknown as { window: unknown }).window = {
    location: { origin: 'http://localhost:4005', reload: () => {} },
  };
});

const { apiHelper } = await import('./apiHelper');
const { accessTokenHelper } = await import('./accessTokenHelper');
const { invalidateGetCache } = await import('./getCache');

let calls: { url: string; method: string }[] = [];

beforeEach(() => {
  calls = [];
  invalidateGetCache();
  accessTokenHelper.saveAccessToken('Bearer user-a');
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit) => {
      calls.push({ url, method: init.method ?? 'GET' });
      await new Promise((resolve) => setTimeout(resolve, 5));
      return new Response(JSON.stringify({ n: calls.length, items: [3, 1, 2] }), { status: 200 });
    }),
  );
});

afterEach(() => vi.unstubAllGlobals());

const gets = () => calls.filter((call) => call.method === 'GET').length;

describe('apiHelper GETs', () => {
  it('sends one request for identical GETs made together, with an answer per caller', async () => {
    const [a, b] = await Promise.all([
      apiHelper.fetchGetJson<{ items: number[] }>('http://localhost:4005/api/v1/projects'),
      apiHelper.fetchGetJson<{ items: number[] }>('http://localhost:4005/api/v1/projects'),
    ]);
    expect(gets()).toBe(1);
    a.items.sort();
    expect(b.items).toEqual([3, 1, 2]);
  });

  it('asks again after a sign-out and for another user', async () => {
    const url = 'http://localhost:4005/api/v1/users/me';
    await apiHelper.fetchGetJson(url);
    accessTokenHelper.cleanAccessToken();
    await apiHelper.fetchGetJson(url);
    accessTokenHelper.saveAccessToken('Bearer user-b');
    await apiHelper.fetchGetJson(url);
    expect(gets()).toBe(3);
  });

  it('asks again after a write', async () => {
    const url = 'http://localhost:4005/api/v1/projects/dashboards/p1';
    await apiHelper.fetchGetJson(url);
    await apiHelper.fetchPostJson(url);
    await apiHelper.fetchGetJson(url);
    expect(gets()).toBe(2);
  });
});
