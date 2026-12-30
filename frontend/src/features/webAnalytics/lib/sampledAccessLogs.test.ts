import { describe, expect, it } from 'vitest';

import { areAccessLogsSampled } from './sampledAccessLogs';

describe('areAccessLogsSampled', () => {
  const rule = { service: '', level: '', rate: 0.1 };

  it('notices rules that may drop requests', () => {
    expect(areAccessLogsSampled([rule])).toBe(true);
    expect(areAccessLogsSampled([{ ...rule, service: 'web', level: 'info' }])).toBe(true);
    const request = { ...rule, level: 'info', pattern: 'a1', patternText: '"GET <path>" 2xx' };
    expect(areAccessLogsSampled([request])).toBe(true);
  });

  it('leaves out rules that cannot', () => {
    expect(areAccessLogsSampled([])).toBe(false);
    expect(
      areAccessLogsSampled([
        { ...rule, rate: 1 },
        { ...rule, level: 'debug' },
        { ...rule, level: 'info', pattern: 'a1', patternText: 'cache warmed in <num> ms' },
      ]),
    ).toBe(false);
  });
});
