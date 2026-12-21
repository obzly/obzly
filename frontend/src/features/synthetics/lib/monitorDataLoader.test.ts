import { describe, expect, it } from 'vitest';

import type { CheckView, PromQLResponse } from '../../../entity/synthetics';
import {
  type MonitorDataCaches,
  type MonitorDataRequest,
  type Query,
  loadMonitorData,
  rangeAlign,
} from './monitorDataLoader';
import { rangeCache } from './rangeCache';
import type { MonitorData, MonitorDataResult } from './useMonitorData';

const WEEK = 7 * 86400;

const check = (id: string, overrides: Partial<CheckView> = {}): CheckView =>
  ({
    id,
    enabled: true,
    downLocations: 0,
    locations: [],
    intervalSeconds: 60,
    destination: { id: 'd1', siteId: 's1', projectId: 'p1', name: 'Contoso' },
    ...overrides,
  }) as CheckView;

const vector = (values: Record<string, number>, extra: Record<string, string> = {}) =>
  ({
    resultType: 'vector',
    series: Object.entries(values).map(([id, value]) => ({
      labels: { check_id: id, ...extra },
      points: [{ timestamp: '2026-12-21T00:00:00Z', value }],
    })),
  }) as PromQLResponse;

const deferred = <T>() => {
  let resolve!: (value: T) => void;
  let reject!: (reason: Error) => void;
  const promise = new Promise<T>((yes, no) => {
    resolve = yes;
    reject = no;
  });
  return { promise, resolve, reject };
};

interface Sent {
  query: string;
  alignSeconds?: number;
}

/** A destination whose p95 query waits for the test; every other query answers at once. */
const fakeDestination = (ids: string[]) => {
  const p95 = deferred<PromQLResponse>();
  const sent: Sent[] = [];
  const ones = Object.fromEntries(ids.map((id) => [id, 1]));
  const query: Query = {
    instant: (text, { alignSeconds } = {}) => {
      sent.push({ query: text, alignSeconds });
      if (text.includes('quantile_over_time')) return p95.promise;
      if (text.includes('cert_expiry')) return Promise.resolve(vector({}));
      if (text.includes('synthetics_warn'))
        return Promise.resolve(vector(Object.fromEntries(ids.map((id) => [id, 0]))));
      if (text.includes('sum_over_time(synthetics_up'))
        return Promise.resolve(vector(Object.fromEntries(ids.map((id) => [id, 0.98]))));
      return Promise.resolve(vector(ones, { location: 'loc-a' }));
    },
    ranged: (text) => {
      sent.push({ query: text });
      return Promise.resolve({ resultType: 'matrix', series: [] });
    },
  };
  return { query, p95, sent };
};

const caches = (): MonitorDataCaches => ({
  values: rangeCache(),
  p95: rangeCache(),
  previous: rangeCache(),
});

const emptyResult = (): MonitorDataResult => ({
  data: new Map(),
  errors: [],
  loading: true,
  from: 0,
  to: 0,
  stepSeconds: 0,
});

/** Runs a load against a local "state", like the hook's setResult. */
const start = (
  checks: CheckView[],
  query: Query,
  options: Partial<MonitorDataRequest> = {},
  initial = emptyResult(),
) => {
  const state = { current: initial };
  let shown!: () => void;
  const shownYet = new Promise<void>((resolve) => (shown = resolve));
  const done = loadMonitorData(
    {
      checks,
      seconds: WEEK,
      maintenance: [],
      queriesFor: () => query,
      caches: caches(),
      signal: new AbortController().signal,
      keepP95: false,
      onShown: () => shown(),
      ...options,
    },
    (next) => {
      state.current = next(state.current);
    },
  );
  return { state, shownYet, done };
};

const monitor = (result: MonitorDataResult, id: string): MonitorData => result.data.get(id)!;

describe('loadMonitorData', () => {
  it('shows status and uptime while the p95 is still loading, then the p95', async () => {
    const destination = fakeDestination(['c1', 'c2']);
    const { state, shownYet, done } = start([check('c1'), check('c2')], destination.query);

    await shownYet;
    expect(state.current.loading).toBe(false);
    expect(state.current.p95Loading).toBe(true);
    expect(monitor(state.current, 'c1').uptime).toBe(0.98);
    expect(monitor(state.current, 'c1').state.status).toBe('up');
    expect(monitor(state.current, 'c1').p95State).toBe('loading');
    expect(monitor(state.current, 'c1').p95Ms).toBeUndefined();

    destination.p95.resolve(vector({ c1: 0.25 }));
    await done;
    expect(state.current.p95Loading).toBe(false);
    expect(monitor(state.current, 'c1').p95Ms).toBe(250);
    expect(monitor(state.current, 'c1').p95State).toBeUndefined();
    // No timings: a dash, not "loading" forever.
    expect(monitor(state.current, 'c2').p95Ms).toBeUndefined();
    expect(monitor(state.current, 'c2').p95State).toBeUndefined();
    expect(monitor(state.current, 'c1').uptime).toBe(0.98);
  });

  it('keeps uptime and status when the p95 query fails', async () => {
    const destination = fakeDestination(['c1']);
    const { state, shownYet, done } = start([check('c1')], destination.query);

    await shownYet;
    destination.p95.reject(new Error('the PromQL query timed out'));
    await done;
    expect(monitor(state.current, 'c1').p95State).toBe('failed');
    expect(monitor(state.current, 'c1').uptime).toBe(0.98);
    expect(monitor(state.current, 'c1').state.status).toBe('up');
    expect(state.current.errors).toEqual([]);
    expect(state.current.p95Loading).toBe(false);
  });

  it('asks one p95 query per destination for its monitors, aligned like uptime', async () => {
    const destination = fakeDestination(['c1', 'c2', 'c3']);
    const { done } = start([check('c1'), check('c2'), check('c3')], destination.query);
    destination.p95.resolve(vector({ c1: 0.1, c2: 0.2, c3: 0.3 }));
    await done;

    const p95 = destination.sent.filter((item) => item.query.includes('quantile_over_time'));
    expect(p95).toHaveLength(1);
    expect(p95[0].alignSeconds).toBe(300);
    const uptime = destination.sent.find((item) =>
      item.query.startsWith('sum by (check_id) (sum_over_time(synthetics_up[604800s]))'),
    );
    expect(uptime?.alignSeconds).toBe(300);
    // Status now isn't shared: it reads the last few minutes.
    const status = destination.sent.find((item) => item.query.includes('last_over_time'));
    expect(status?.alignSeconds).toBeUndefined();
  });

  it('keeps the shown p95 on a refresh until the new one arrives', async () => {
    const first = fakeDestination(['c1']);
    const loaded = start([check('c1')], first.query);
    first.p95.resolve(vector({ c1: 0.3 }));
    await loaded.done;

    const second = fakeDestination(['c1']);
    const refresh = start([check('c1')], second.query, { keepP95: true }, loaded.state.current);
    await refresh.shownYet;
    expect(monitor(refresh.state.current, 'c1').p95Ms).toBe(300);
    expect(monitor(refresh.state.current, 'c1').p95State).toBeUndefined();
    second.p95.resolve(vector({ c1: 0.4 }));
    await refresh.done;
    expect(monitor(refresh.state.current, 'c1').p95Ms).toBe(400);
  });

  it('shows nothing from a load that was replaced', async () => {
    const destination = fakeDestination(['c1']);
    const controller = new AbortController();
    const { state, shownYet, done } = start([check('c1')], destination.query, {
      signal: controller.signal,
    });
    await shownYet;
    const shown = state.current;
    controller.abort();
    destination.p95.resolve(vector({ c1: 0.3 }));
    await done;
    expect(state.current).toBe(shown);
  });
});

describe('rangeAlign', () => {
  it('rounds a minute in an hour and 5 minutes from a day up', () => {
    expect(rangeAlign(3600)).toBe(60);
    expect(rangeAlign(86400)).toBe(300);
    expect(rangeAlign(WEEK)).toBe(300);
  });
});
