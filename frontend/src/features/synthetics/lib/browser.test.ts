import { describe, expect, it } from 'vitest';

import type { Probe } from '../../../entity/synthetics';
import { formatVital, locationsWithoutBrowser, rateVital, vitalsOf } from './browser';

const probe = (location: string, browser: boolean): Probe => ({
  id: location,
  name: location,
  location,
  description: '',
  version: '1.3.1',
  lastSeenAt: null,
  createdAt: '2026-12-13T10:00:00Z',
  online: true,
  checks: 0,
  members: [],
  browser,
});

describe('locationsWithoutBrowser', () => {
  const probes = [probe('aws-eu-west-1', true), probe('office', false)];

  it('lists the chosen locations without a browser, unknown ones too', () => {
    expect(locationsWithoutBrowser(['aws-eu-west-1', 'office', 'gone'], probes)).toEqual([
      'office',
      'gone',
    ]);
  });

  it('is fine with every location while one has a browser', () => {
    expect(locationsWithoutBrowser([], probes)).toEqual([]);
    expect(locationsWithoutBrowser([], [probe('office', false)])).toEqual(['office']);
  });
});

describe('web vitals', () => {
  it('rates against the published limits', () => {
    expect(rateVital('lcp', 2500)).toBe('good');
    expect(rateVital('lcp', 2501)).toBe('needs improvement');
    expect(rateVital('ttfb', 1801)).toBe('poor');
    expect(rateVital('cls', 0.1)).toBe('good');
    expect(rateVital('cls', 0.3)).toBe('poor');
  });

  it('formats times and the unitless layout shift, zero included', () => {
    expect(formatVital('lcp', 1840)).toBe('1.84 s');
    expect(formatVital('cls', 0.04567)).toBe('0.046');
    expect(formatVital('cls', 0)).toBe('0');
    expect(formatVital('cls')).toBe('—');
    expect(vitalsOf({ lcpMs: 900, cls: 0 })).toEqual({
      lcp: 900,
      fcp: undefined,
      ttfb: undefined,
      cls: 0,
    });
  });
});
