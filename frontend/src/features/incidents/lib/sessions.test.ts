import { describe, expect, it } from 'vitest';

import type { Session } from '../../../entity/correlation';
import { countSubjects, isImpactPartial, openPerBucket, signalGap } from './sessions';

const NOW = Date.UTC(2026, 11, 29, 12);
const HOUR = 3_600_000;
const iso = (ms: number) => new Date(ms).toISOString();

const session = (serviceName: string, extra: Partial<Session> = {}): Session => ({
  id: serviceName,
  projectId: 'p1',
  serviceName,
  windowStart: iso(NOW - HOUR),
  windowEnd: iso(NOW),
  triggerType: 'error_log',
  createdAt: iso(NOW - HOUR),
  ...extra,
});

describe('countSubjects', () => {
  it('counts two monitors with one name as two', () => {
    const subjects = countSubjects([
      session('Contoso home page', { monitorId: 'm1' }),
      session('Contoso home page', { monitorId: 'm2' }),
      session('Contoso home page', { monitorId: 'm2' }),
    ]);
    expect(subjects.map(({ key, count }) => [key, count])).toEqual([
      ['monitor:m2', 2],
      ['monitor:m1', 1],
    ]);
  });

  it('counts every service of an incident once', () => {
    const subjects = countSubjects([
      session('checkout', { services: ['checkout', 'payments'] }),
      session('payments'),
    ]);
    expect(subjects.map(({ name, count }) => [name, count])).toEqual([
      ['payments', 2],
      ['checkout', 1],
    ]);
  });
});

describe('openPerBucket', () => {
  const from = NOW - 4 * HOUR;

  it('counts an incident in every slice it was open', () => {
    const sessions = [
      session('checkout', { windowStart: iso(NOW - 2.5 * HOUR), windowEnd: iso(NOW - 1.5 * HOUR) }),
      session('search', { windowStart: iso(NOW - 0.5 * HOUR), windowEnd: iso(NOW) }),
    ];
    expect(openPerBucket(sessions, from, NOW, 4)).toEqual([0, 1, 1, 1]);
  });

  it('shows one opened days before the range as open all along, not as a spike at its start', () => {
    const old = session('checkout', { windowStart: iso(NOW - 90 * HOUR), windowEnd: iso(NOW) });
    expect(openPerBucket([old], from, NOW, 4)).toEqual([1, 1, 1, 1]);
  });

  it('leaves out one that ended before the range', () => {
    const past = session('checkout', {
      windowStart: iso(NOW - 9 * HOUR),
      windowEnd: iso(NOW - 5 * HOUR),
    });
    expect(openPerBucket([past], from, NOW, 4)).toEqual([0, 0, 0, 0]);
  });
});

describe('signalGap', () => {
  it('is empty when every signal is shown, or an older Site sent no count', () => {
    expect(signalGap(300, 300)).toBeUndefined();
    expect(signalGap(12, undefined)).toBeUndefined();
  });

  it('places the gap after the first 100', () => {
    expect(signalGap(300, 4321)).toEqual({
      hidden: 4021,
      text: `Showing the first 100 and the latest 200 of ${(4321).toLocaleString()} signals`,
      index: 100,
    });
  });

  it('claims no place for the gap when the numbers differ', () => {
    expect(signalGap(250, 400)).toEqual({ hidden: 150, text: 'Showing 250 of 400 signals' });
  });
});

describe('isImpactPartial', () => {
  it('is true only when counting started after the incident did', () => {
    expect(isImpactPartial(iso(NOW - 72 * HOUR), iso(NOW - 24 * HOUR))).toBe(true);
    expect(isImpactPartial(iso(NOW - HOUR), iso(NOW - HOUR))).toBe(false);
  });
});
