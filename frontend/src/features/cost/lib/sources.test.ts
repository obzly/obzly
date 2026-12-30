import { describe, expect, it } from 'vitest';

import type { SourceStatus } from '../../../entity/cost';
import { isSourceGone, missingDays } from './sources';

const now = new Date('2026-12-30T10:00:00Z');
const source = (over: Partial<SourceStatus>): SourceStatus => ({
  projectId: 'p',
  connectionId: 'conn-1',
  connectionName: 'Contoso-Prod',
  provider: 'aws',
  source: 'api',
  rows: 1,
  deliveredAt: '2026-12-01T10:00:00Z',
  ...over,
});

describe('isSourceGone', () => {
  it('follows the Site when it knows the connection stopped', () => {
    expect(isSourceGone(source({ retired: true }), undefined, now)).toBe(true);
  });

  it('recognises a connection deleted earlier, never one that is known or still delivers', () => {
    expect(isSourceGone(source({}), ['conn-2'], now)).toBe(true);
    expect(isSourceGone(source({}), ['conn-1'], now)).toBe(false);
    expect(isSourceGone(source({ deliveredAt: '2026-12-29T22:00:00Z' }), [], now)).toBe(false);
  });

  it('decides nothing while the connections are unknown', () => {
    expect(isSourceGone(source({}), undefined, now)).toBe(false);
  });
});

describe('missingDays', () => {
  it('names single days and ranges, the latest three at most', () => {
    expect(
      missingDays([
        ['2026-12-10', '2026-12-10'],
        ['2026-12-14', '2026-12-16'],
      ]),
    ).toBe('2026-12-10, 2026-12-14 to 2026-12-16');
    const days = ['01', '03', '05', '07'].map((day): [string, string] => [day, day]);
    expect(missingDays(days)).toBe('03, 05, 07 and earlier days');
  });
});
