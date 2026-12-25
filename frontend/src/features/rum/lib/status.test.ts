import { describe, expect, it } from 'vitest';

import type { RumApp } from '../../../entity/rum';
import { ago, appStatus } from './status';

const NOW = Date.parse('2026-12-25T12:00:00Z');

const app = (overrides: Partial<RumApp>) =>
  ({
    enabled: true,
    rateLimitsEnabled: true,
    dailyLimit: 1000,
    eventsToday: 5,
    bytesToday: 2000,
    lastEventAt: '2026-12-25T11:59:00Z',
    ...overrides,
  }) as RumApp;

describe('appStatus', () => {
  it.each([
    [{}, 'Receiving'],
    [{ lastEventAt: '2026-12-25T09:00:00Z' }, 'No recent data'],
    [{ lastEventAt: null }, 'No recent data'],
    [{ enabled: false }, 'Turned off'],
    [{ eventsToday: 1000 }, 'Daily limit reached'],
    [{ bytesToday: 1000 * 2048 }, 'Daily limit reached'],
    [{ bytesToday: 1000 * 2048 - 1 }, 'Receiving'],
    [{ eventsToday: 1000, rateLimitsEnabled: false }, 'Receiving'],
  ])('%j is %s', (overrides, label) => {
    expect(appStatus(app(overrides), NOW).label).toBe(label);
  });

  it('does not claim nothing ever arrived', () => {
    expect(ago(null)).toBe('None lately');
  });
});
