import { describe, expect, it } from 'vitest';

import type { Session } from './Session';
import { ONGOING_MS, isOngoing, mainSubject, otherServices } from './incident';

const NOW = Date.UTC(2026, 11, 29, 12);

// What an older Site sends: none of the newer fields.
const session = (extra: Partial<Session> = {}): Session => ({
  id: 's1',
  projectId: 'p1',
  serviceName: 'checkout',
  windowStart: new Date(NOW - 3_600_000).toISOString(),
  windowEnd: new Date(NOW).toISOString(),
  triggerType: 'error_log',
  createdAt: new Date(NOW - 3_600_000).toISOString(),
  ...extra,
});

describe('isOngoing', () => {
  it('holds for 15 minutes after the last failure', () => {
    const endedAgo = (ms: number) => session({ windowEnd: new Date(NOW - ms).toISOString() });
    expect(isOngoing(endedAgo(ONGOING_MS), NOW)).toBe(true);
    expect(isOngoing(endedAgo(ONGOING_MS + 1), NOW)).toBe(false);
  });

  it('holds for the quiet period the Site sends', () => {
    // An hourly monitor: twice its interval plus 5 minutes.
    const quietSeconds = 125 * 60;
    const endedAgo = (ms: number) =>
      session({ monitorId: 'm1', quietSeconds, windowEnd: new Date(NOW - ms).toISOString() });
    expect(isOngoing(endedAgo(quietSeconds * 1000), NOW)).toBe(true);
    expect(isOngoing(endedAgo(quietSeconds * 1000 + 1), NOW)).toBe(false);
  });

  it('never holds for less than 15 minutes', () => {
    const windowEnd = new Date(NOW - ONGOING_MS).toISOString();
    expect(isOngoing(session({ windowEnd, quietSeconds: 0 }), NOW)).toBe(true);
  });
});

describe('mainSubject', () => {
  it('keeps monitors apart from each other and from a service with the same name', () => {
    const keys = [
      session(),
      session({ monitorId: 'm1' }),
      session({ monitorId: 'm2' }),
      session({ monitorId: 'm1' }),
    ].map((s) => mainSubject(s).key);
    expect(new Set(keys).size).toBe(3);
    expect(mainSubject(session({ monitorId: 'm1' })).name).toBe('checkout');
  });
});

describe('otherServices', () => {
  it('leaves out the main service, and is empty for monitors and older Sites', () => {
    const services = ['cart', 'checkout', 'payments'];
    expect(otherServices(session({ services }))).toEqual(['cart', 'payments']);
    expect(otherServices(session({ services, monitorId: 'm1' }))).toEqual([]);
    expect(otherServices(session())).toEqual([]);
  });
});
