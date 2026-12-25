import { describe, expect, it } from 'vitest';

import type { RumDist } from '../../../entity/rum';
import {
  bucketText,
  counted,
  formatLength,
  formatMs,
  formatPercent,
  formatVital,
  ratio,
  shorten,
  splitPercents,
} from './format';

const dist = (good: number, needsImprovement: number, poor: number): RumDist => ({
  p75: 1,
  count: good + needsImprovement + poor,
  good,
  needsImprovement,
  poor,
});

describe('RUM formatting', () => {
  it('formats times without "1000 ms"', () => {
    expect([0, 240.4, 999.6, 4312].map(formatMs)).toEqual(['0 ms', '240 ms', '1.0 s', '4.3 s']);
    expect([400, 252_000, 3_900_000].map(formatLength)).toEqual(['0 s', '4 min 12 s', '1 h 5 min']);
  });

  it('never shows an unmeasured vital as 0', () => {
    expect(formatVital('lcp', null)).toBe('Not reported');
    expect(formatVital('cls', 0)).toBe('0.00');
    expect(formatVital('cls', 0.137)).toBe('0.14');
  });

  it('has no rate without anything to divide by', () => {
    expect(formatPercent(ratio(0, 0))).toBe('n/a');
    expect(formatPercent(ratio(0, 10))).toBe('0.0%');
    expect(formatPercent(ratio(1, 5000))).toBe('<0.1%');
    expect(formatPercent(ratio(251, 11_940))).toBe('2.1%');
  });

  it('splits into whole percents that add up to 100', () => {
    expect(splitPercents(dist(1, 1, 1))).toEqual({ good: 34, needsImprovement: 33, poor: 33 });
    expect(splitPercents(dist(0, 0, 7))).toEqual({ good: 0, needsImprovement: 0, poor: 100 });
    expect(splitPercents(dist(0, 0, 0))).toBeNull();
  });

  it('shortens by characters, not half of one', () => {
    expect(shorten('abc', 3)).toBe('abc');
    expect(shorten('ab😀cd', 4)).toBe('ab😀…');
  });

  it('counts one of something in the singular', () => {
    expect([0, 1, 2100].map((n) => counted(n, 'view'))).toEqual([
      '0 views',
      '1 view',
      '2,100 views',
    ]);
  });

  it('names the bucket', () => {
    expect([60, 300, 3600, 21_600, 86_400].map(bucketText)).toEqual([
      'every minute',
      'every 5 minutes',
      'hourly',
      'every 6 hours',
      'daily',
    ]);
  });
});
