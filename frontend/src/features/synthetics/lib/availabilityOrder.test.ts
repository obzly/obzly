import { describe, expect, it } from 'vitest';

import { type AvailabilityRow, byAvailability } from './availabilityOrder';
import type { MonitorStatus } from './status';

const row = (name: string, status: MonitorStatus, uptime?: number): AvailabilityRow<string> => ({
  item: name,
  name,
  status,
  uptime,
});
const names = (rows: AvailabilityRow<string>[]) =>
  byAvailability(rows, (a, b) => a.localeCompare(b)).map((r) => r.item);

describe('byAvailability', () => {
  it('puts monitors down, impacted or degraded now first, each part by lowest uptime', () => {
    expect(
      names([
        row('checkout', 'up', 0.97),
        row('search', 'warn', 0.999),
        row('login', 'down', 0.995),
        row('cart', 'impacted', 0.98),
        row('docs', 'up', 0.9),
      ]),
    ).toEqual(['cart', 'login', 'search', 'docs', 'checkout']);
  });

  it('lists monitors without uptime last, then by status and name', () => {
    expect(
      names([
        row('new', 'none'),
        row('paused', 'off'),
        row('api', 'up', 1),
        row('admin', 'maintenance', 1),
        row('blog', 'up', 1),
      ]),
    ).toEqual(['admin', 'api', 'blog', 'new', 'paused']);
  });
});
